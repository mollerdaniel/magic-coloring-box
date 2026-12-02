package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	gcsDefaultAPIBase     = "https://storage.googleapis.com"
	gcsDefaultMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	gcsDefaultTokenURI    = "https://oauth2.googleapis.com/token"
	gcsStorageScope       = "https://www.googleapis.com/auth/devstorage.read_write"
	gcsIndexTTL           = 5 * time.Minute
	gcsPresignTTL         = 15 * time.Minute
)

// GCSStore stores generated coloring pages and a RAM-cached index.json in Google Cloud Storage.
type GCSStore struct {
	bucket        string
	prefix        string
	apiBase       string
	metadataURL   string
	presignedURLs bool
	httpClient    *http.Client

	clientEmail string
	privateKey  *rsa.PrivateKey
	tokenURI    string

	tokenMu     sync.Mutex
	accessToken string
	tokenExpiry time.Time

	writeMu        sync.Mutex
	cacheMu        sync.RWMutex
	indexLoaded    bool
	indexItems     []GalleryItem
	indexFetchedAt time.Time
	indexTTL       time.Duration
}

type serviceAccountKey struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

// NewGCSStore initializes a pure-stdlib Google Cloud Storage gallery backend.
func NewGCSStore(cfg Config) (*GCSStore, error) {
	bucket := strings.TrimSpace(cfg.GCSBucket)
	if bucket == "" {
		return nil, fmt.Errorf("GCS_BUCKET is empty")
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.GCSPrefix), "/")
	if prefix == "" {
		prefix = "drawings"
	}

	s := &GCSStore{
		bucket:        bucket,
		prefix:        prefix,
		apiBase:       gcsDefaultAPIBase,
		metadataURL:   gcsDefaultMetadataURL,
		presignedURLs: cfg.GCSPresignedURLs,
		httpClient:    &http.Client{Timeout: 30 * time.Second},
		indexTTL:      gcsIndexTTL,
	}

	credPath := strings.TrimSpace(cfg.GCSCredentialsFile)
	if credPath != "" {
		raw, err := os.ReadFile(credPath)
		if err != nil {
			return nil, fmt.Errorf("read GCS credentials %s: %w", credPath, err)
		}
		var sa serviceAccountKey
		if err := json.Unmarshal(raw, &sa); err != nil {
			return nil, fmt.Errorf("parse GCS credentials JSON: %w", err)
		}
		if sa.ClientEmail == "" || sa.PrivateKey == "" {
			return nil, fmt.Errorf("GCS credentials JSON missing client_email or private_key")
		}
		key, err := parseRSAPrivateKeyPEM(sa.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("parse GCS private_key: %w", err)
		}
		s.clientEmail = sa.ClientEmail
		s.privateKey = key
		s.tokenURI = sa.TokenURI
		if s.tokenURI == "" {
			s.tokenURI = gcsDefaultTokenURI
		}
	}

	if s.presignedURLs && s.privateKey == nil {
		return nil, fmt.Errorf("GCS_PRESIGNED_URLS=true requires GCS_CREDENTIALS_FILE (or GOOGLE_APPLICATION_CREDENTIALS) with a service account private key")
	}

	return s, nil
}

func parseRSAPrivateKeyPEM(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, fmt.Errorf("invalid PEM block")
	}
	if keyAny, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := keyAny.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("PKCS8 key is not RSA")
		}
		return rsaKey, nil
	}
	if rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rsaKey, nil
	}
	return nil, fmt.Errorf("unsupported RSA private key format")
}

func (s *GCSStore) objectName(fileName string) string {
	clean := path.Base(strings.TrimSpace(fileName))
	if s.prefix == "" {
		return clean
	}
	return s.prefix + "/" + clean
}

func (s *GCSStore) indexObjectName() string {
	return s.objectName("index.json")
}

func (s *GCSStore) getAccessToken(ctx context.Context) (string, error) {
	if envTok := strings.TrimSpace(os.Getenv("GCS_ACCESS_TOKEN")); envTok != "" {
		return envTok, nil
	}

	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()

	if s.accessToken != "" && time.Now().Add(60*time.Second).Before(s.tokenExpiry) {
		return s.accessToken, nil
	}

	if s.privateKey != nil && s.clientEmail != "" {
		tok, exp, err := s.fetchServiceAccountToken(ctx)
		if err != nil {
			return "", err
		}
		s.accessToken = tok
		s.tokenExpiry = exp
		return tok, nil
	}

	tok, exp, err := s.fetchMetadataToken(ctx)
	if err != nil {
		return "", fmt.Errorf("GCS auth failed (set GCS_CREDENTIALS_FILE or run on GCP with metadata server): %w", err)
	}
	s.accessToken = tok
	s.tokenExpiry = exp
	return tok, nil
}

func (s *GCSStore) fetchServiceAccountToken(ctx context.Context) (string, time.Time, error) {
	now := time.Now()
	headerJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimJSON, _ := json.Marshal(map[string]any{
		"iss":   s.clientEmail,
		"scope": gcsStorageScope,
		"aud":   s.tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.privateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign JWT: %w", err)
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("invalid token response")
	}
	exp := now.Add(time.Duration(parsed.ExpiresIn) * time.Second)
	if parsed.ExpiresIn <= 0 {
		exp = now.Add(55 * time.Minute)
	}
	return parsed.AccessToken, exp, nil
}

func (s *GCSStore) fetchMetadataToken(ctx context.Context) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.metadataURL, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("metadata HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("invalid metadata token response")
	}
	return parsed.AccessToken, time.Now().Add(time.Duration(parsed.ExpiresIn) * time.Second), nil
}

func (s *GCSStore) uploadObject(ctx context.Context, objectName, contentType string, data []byte) error {
	tok, err := s.getAccessToken(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/upload/storage/v1/b/%s/o?uploadType=media&name=%s",
		strings.TrimRight(s.apiBase, "/"),
		url.PathEscape(s.bucket),
		url.QueryEscape(objectName),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", contentType)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GCS upload %s: %w", objectName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("GCS upload %s HTTP %d: %s", objectName, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	return nil
}

func (s *GCSStore) downloadObject(ctx context.Context, objectName string, maxBytes int64) ([]byte, string, int, error) {
	tok, err := s.getAccessToken(ctx)
	if err != nil {
		return nil, "", 0, err
	}
	u := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media",
		strings.TrimRight(s.apiBase, "/"),
		url.PathEscape(s.bucket),
		url.PathEscape(objectName),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, "", 0, fmt.Errorf("GCS download %s: %w", objectName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", http.StatusNotFound, fmt.Errorf("GCS object %s not found", objectName)
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", resp.StatusCode, fmt.Errorf("GCS download %s HTTP %d: %s", objectName, resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, "", resp.StatusCode, err
	}
	return data, resp.Header.Get("Content-Type"), resp.StatusCode, nil
}

func (s *GCSStore) deleteObject(ctx context.Context, objectName string) error {
	tok, err := s.getAccessToken(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/storage/v1/b/%s/o/%s",
		strings.TrimRight(s.apiBase, "/"),
		url.PathEscape(s.bucket),
		url.PathEscape(objectName),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GCS delete %s: %w", objectName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("GCS delete %s HTTP %d: %s", objectName, resp.StatusCode, strings.TrimSpace(string(errBody)))
}

// SignedURL generates a GCS V4 signed GET URL (GOOG4-RSA-SHA256) for direct browser download.
func (s *GCSStore) SignedURL(objectName string, expires time.Duration) (string, error) {
	if s.privateKey == nil || s.clientEmail == "" {
		return "", fmt.Errorf("signed URL requires service account private key")
	}
	sec := int64(expires.Seconds())
	if sec < 1 {
		sec = 60
	}
	if sec > 7*24*3600 {
		sec = 7 * 24 * 3600
	}

	now := time.Now().UTC()
	dateStamp := now.Format("20060102")
	amzDate := now.Format("20060102T150405Z")
	credentialScope := dateStamp + "/auto/storage/goog4_request"
	credential := s.clientEmail + "/" + credentialScope

	escapedSegments := strings.Split(strings.TrimLeft(objectName, "/"), "/")
	for i, seg := range escapedSegments {
		escapedSegments[i] = url.PathEscape(seg)
	}
	canonicalURI := "/" + url.PathEscape(s.bucket) + "/" + strings.Join(escapedSegments, "/")

	queryPairs := [][2]string{
		{"X-Goog-Algorithm", "GOOG4-RSA-SHA256"},
		{"X-Goog-Credential", credential},
		{"X-Goog-Date", amzDate},
		{"X-Goog-Expires", strconv.FormatInt(sec, 10)},
		{"X-Goog-SignedHeaders", "host"},
	}
	var qBuf strings.Builder
	for i, kv := range queryPairs {
		if i > 0 {
			qBuf.WriteByte('&')
		}
		qBuf.WriteString(url.QueryEscape(kv[0]))
		qBuf.WriteByte('=')
		qBuf.WriteString(url.QueryEscape(kv[1]))
	}
	canonicalQuery := qBuf.String()

	canonicalReq := "GET\n" +
		canonicalURI + "\n" +
		canonicalQuery + "\n" +
		"host:storage.googleapis.com\n\n" +
		"host\n" +
		"UNSIGNED-PAYLOAD"

	reqHash := sha256.Sum256([]byte(canonicalReq))
	stringToSign := "GOOG4-RSA-SHA256\n" +
		amzDate + "\n" +
		credentialScope + "\n" +
		hex.EncodeToString(reqHash[:])

	stsHash := sha256.Sum256([]byte(stringToSign))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.privateKey, crypto.SHA256, stsHash[:])
	if err != nil {
		return "", fmt.Errorf("sign GCS URL: %w", err)
	}

	return fmt.Sprintf("%s%s?%s&X-Goog-Signature=%s",
		strings.TrimRight(s.apiBase, "/"),
		canonicalURI,
		canonicalQuery,
		hex.EncodeToString(sig),
	), nil
}

func sortGalleryItems(items []GalleryItem) {
	sort.Slice(items, func(i, j int) bool {
		ti, ei := time.Parse(time.RFC3339, items[i].CreatedAt)
		tj, ej := time.Parse(time.RFC3339, items[j].CreatedAt)
		if ei == nil && ej == nil && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if items[i].CreatedAt != items[j].CreatedAt {
			return items[i].CreatedAt > items[j].CreatedAt
		}
		return items[i].ImageID > items[j].ImageID
	})
}

func (s *GCSStore) loadIndexLocked(ctx context.Context, forceRefresh bool) ([]GalleryItem, error) {
	s.cacheMu.RLock()
	fresh := s.indexLoaded && !forceRefresh && (s.indexTTL <= 0 || time.Since(s.indexFetchedAt) < s.indexTTL)
	if fresh {
		cp := append([]GalleryItem(nil), s.indexItems...)
		s.cacheMu.RUnlock()
		return cp, nil
	}
	s.cacheMu.RUnlock()

	raw, _, status, err := s.downloadObject(ctx, s.indexObjectName(), 16<<20)
	var items []GalleryItem
	if err != nil {
		if status != http.StatusNotFound {
			return nil, err
		}
		items = []GalleryItem{}
	} else if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("parse GCS index.json: %w", err)
		}
	}
	sortGalleryItems(items)

	s.cacheMu.Lock()
	s.indexItems = append([]GalleryItem(nil), items...)
	s.indexLoaded = true
	s.indexFetchedAt = time.Now()
	s.cacheMu.Unlock()

	return items, nil
}

func (s *GCSStore) saveIndexLocked(ctx context.Context, items []GalleryItem) error {
	sortGalleryItems(items)
	raw, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	if err := s.uploadObject(ctx, s.indexObjectName(), "application/json", raw); err != nil {
		return err
	}
	s.cacheMu.Lock()
	s.indexItems = append([]GalleryItem(nil), items...)
	s.indexLoaded = true
	s.indexFetchedAt = time.Now()
	s.cacheMu.Unlock()
	return nil
}

func (s *GCSStore) withResolvedURL(item GalleryItem) GalleryItem {
	if !s.presignedURLs {
		return item
	}
	fileName := path.Base(item.ImageURL)
	if fileName == "" || fileName == "." || fileName == "/" {
		fileName = item.ImageID + ".png"
	}
	if signed, err := s.SignedURL(s.objectName(fileName), gcsPresignTTL); err == nil {
		item.ImageURL = signed
	}
	return item
}

// AddItem uploads the image bytes to GCS and updates index.json (and the RAM cache).
func (s *GCSStore) AddItem(ctx context.Context, item GalleryItem, imgData []byte, contentType string) (GalleryItem, error) {
	fileName := path.Base(item.ImageURL)
	if fileName == "" || fileName == "." {
		fileName = item.ImageID + ".png"
		item.ImageURL = "/generated/" + fileName
	}
	if contentType == "" {
		contentType = contentTypeForExt(filepath.Ext(fileName))
	}

	if err := s.uploadObject(ctx, s.objectName(fileName), contentType, imgData); err != nil {
		return item, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	items, err := s.loadIndexLocked(ctx, false)
	if err != nil {
		return item, err
	}
	filtered := make([]GalleryItem, 0, len(items)+1)
	filtered = append(filtered, item)
	for _, existing := range items {
		if existing.ImageID != item.ImageID {
			filtered = append(filtered, existing)
		}
	}
	if err := s.saveIndexLocked(ctx, filtered); err != nil {
		return item, err
	}
	return s.withResolvedURL(item), nil
}

// ListItems returns up to limit items from the RAM-cached index.json (loading from GCS on cold start / TTL expiry).
func (s *GCSStore) ListItems(ctx context.Context, limit int) ([]GalleryItem, error) {
	s.cacheMu.RLock()
	fresh := s.indexLoaded && (s.indexTTL <= 0 || time.Since(s.indexFetchedAt) < s.indexTTL)
	var items []GalleryItem
	if fresh {
		items = append([]GalleryItem(nil), s.indexItems...)
		s.cacheMu.RUnlock()
	} else {
		s.cacheMu.RUnlock()
		s.writeMu.Lock()
		var err error
		items, err = s.loadIndexLocked(ctx, false)
		s.writeMu.Unlock()
		if err != nil {
			return nil, err
		}
	}

	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]GalleryItem, len(items))
	for i, it := range items {
		out[i] = s.withResolvedURL(it)
	}
	return out, nil
}

// ResolveFileName finds the stored filename (e.g. page_123.png) for an imageID.
func (s *GCSStore) ResolveFileName(ctx context.Context, imageID string) (string, error) {
	cleanID := path.Base(strings.TrimSpace(imageID))
	if cleanID == "" || cleanID == "." || cleanID == ".." || strings.ContainsAny(cleanID, `/\`) {
		return "", fmt.Errorf("invalid imageId")
	}
	items, err := s.ListItems(ctx, 0)
	if err != nil {
		return "", err
	}
	for _, it := range items {
		if it.ImageID == cleanID {
			fn := path.Base(it.ImageURL)
			if i := strings.IndexByte(fn, '?'); i >= 0 {
				fn = fn[:i]
			}
			if fn != "" && fn != "." {
				return fn, nil
			}
			return cleanID + ".png", nil
		}
	}
	return "", fmt.Errorf("image %q not found", cleanID)
}

// DeleteItem removes the image object from GCS and updates index.json + RAM cache.
func (s *GCSStore) DeleteItem(ctx context.Context, imageID string) error {
	cleanID := path.Base(strings.TrimSpace(imageID))
	if cleanID == "" || cleanID == "." || cleanID == ".." || strings.ContainsAny(cleanID, `/\`) {
		return fmt.Errorf("invalid imageId")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	items, err := s.loadIndexLocked(ctx, false)
	if err != nil {
		return err
	}

	var found *GalleryItem
	remaining := make([]GalleryItem, 0, len(items))
	for _, it := range items {
		if it.ImageID == cleanID {
			cp := it
			found = &cp
			continue
		}
		remaining = append(remaining, it)
	}
	if found == nil {
		return fmt.Errorf("image %q not found", cleanID)
	}

	fileName := path.Base(found.ImageURL)
	if fileName == "" || fileName == "." {
		fileName = cleanID + ".png"
	}
	if err := s.deleteObject(ctx, s.objectName(fileName)); err != nil {
		return err
	}
	return s.saveIndexLocked(ctx, remaining)
}

// GetImage downloads an image object from GCS for proxy serving or printing.
func (s *GCSStore) GetImage(ctx context.Context, fileName string) ([]byte, string, error) {
	clean := path.Base(strings.TrimSpace(fileName))
	if clean == "" || clean == "." || clean == ".." || strings.ContainsAny(clean, `/\`) {
		return nil, "", fmt.Errorf("invalid image filename")
	}
	data, ct, _, err := s.downloadObject(ctx, s.objectName(clean), 32<<20)
	if err != nil {
		return nil, "", err
	}
	if ct == "" {
		ct = contentTypeForExt(filepath.Ext(clean))
	}
	return data, ct, nil
}

func contentTypeForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	default:
		return "image/png"
	}
}
