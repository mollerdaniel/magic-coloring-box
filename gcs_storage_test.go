package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func createTestServiceAccountFile(t *testing.T, tokenURI string) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal PKCS8: %v", err)
	}
	pemBlock := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	sa := serviceAccountKey{
		ClientEmail: "coloring-bot@test-project.iam.gserviceaccount.com",
		PrivateKey:  string(pemBlock),
		TokenURI:    tokenURI,
	}
	raw, _ := json.Marshal(sa)
	p := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(p, raw, 0600); err != nil {
		t.Fatalf("write SA file: %v", err)
	}
	return p
}

func TestGCSStoreRAMCachedIndexProxyAndPresign(t *testing.T) {
	var (
		mu            sync.Mutex
		objects       = map[string][]byte{}
		contentTypes  = map[string]string{}
		indexGetCount atomic.Int32
		tokenReqCount atomic.Int32
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			tokenReqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "mock-gcs-token-123",
				"expires_in":   3600,
			})
			return

		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/storage/v1/b/test-bucket/o"):
			if r.Header.Get("Authorization") != "Bearer mock-gcs-token-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			objName := r.URL.Query().Get("name")
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[objName] = body
			contentTypes[objName] = r.Header.Get("Content-Type")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"` + objName + `"}`))
			return

		case strings.HasPrefix(r.URL.Path, "/storage/v1/b/test-bucket/o/"):
			if r.Header.Get("Authorization") != "Bearer mock-gcs-token-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			escapedName := strings.TrimPrefix(r.URL.Path, "/storage/v1/b/test-bucket/o/")
			objName, err := url.PathUnescape(escapedName)
			if err != nil {
				objName = escapedName
			}
			if r.Method == http.MethodGet {
				if strings.HasSuffix(objName, "/index.json") {
					indexGetCount.Add(1)
				}
				mu.Lock()
				data, ok := objects[objName]
				ct := contentTypes[objName]
				mu.Unlock()
				if !ok {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				_, _ = w.Write(data)
				return
			}
			if r.Method == http.MethodDelete {
				mu.Lock()
				_, ok := objects[objName]
				delete(objects, objName)
				delete(contentTypes, objName)
				mu.Unlock()
				if !ok {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		http.Error(w, "unhandled "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
	}))
	defer srv.Close()

	saPath := createTestServiceAccountFile(t, srv.URL+"/token")
	outDir := t.TempDir()
	cfg := Config{
		DryRun:             true,
		AppPassword:        "kaka",
		OutputDir:          outDir,
		STTProvider:        "sim",
		GCSBucket:          "test-bucket",
		GCSPrefix:          "drawings",
		GCSCredentialsFile: saPath,
		GCSPresignedURLs:   false,
	}

	gcsStore, err := NewGCSStore(cfg)
	if err != nil {
		t.Fatalf("NewGCSStore failed: %v", err)
	}
	gcsStore.apiBase = srv.URL

	brain := newBrain(cfg)
	brain.gcs = gcsStore
	router := newRouter(brain, cfg)

	// 1. Login with APP_PASSWORD=kaka
	authReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"password":"kaka"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authRec := httptest.NewRecorder()
	router.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("auth expected 200, got %d: %s", authRec.Code, authRec.Body.String())
	}
	var authCookie *http.Cookie
	for _, c := range authRec.Result().Cookies() {
		if c.Name == "magic_auth" {
			authCookie = c
		}
	}
	if authCookie == nil {
		t.Fatalf("expected magic_auth cookie")
	}

	// 2. Process text -> generates image, uploads to GCS, updates index.json, removes local temp file
	procReq := httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"en glad snigel"}`))
	procReq.Header.Set("Content-Type", "application/json")
	procReq.AddCookie(authCookie)
	procRec := httptest.NewRecorder()
	router.ServeHTTP(procRec, procReq)
	if procRec.Code != http.StatusOK {
		t.Fatalf("process expected 200, got %d: %s", procRec.Code, procRec.Body.String())
	}
	var procRes ProcessResult
	if err := json.Unmarshal(procRec.Body.Bytes(), &procRes); err != nil {
		t.Fatalf("decode process result: %v", err)
	}
	if !strings.HasPrefix(procRes.ImageURL, "/generated/") {
		t.Fatalf("expected proxy /generated/ URL, got %q", procRes.ImageURL)
	}

	// Local staging file should be removed after GCS upload
	entries, _ := os.ReadDir(outDir)
	if len(entries) != 0 {
		t.Fatalf("expected local outputDir to be empty after GCS upload, got %d files", len(entries))
	}

	// 3. Repeated ListGallery calls should hit RAM cache (indexGetCount stays 1 from initial AddItem load)
	for i := 0; i < 3; i++ {
		galReq := httptest.NewRequest(http.MethodGet, "/api/v1/gallery", nil)
		galReq.AddCookie(authCookie)
		galRec := httptest.NewRecorder()
		router.ServeHTTP(galRec, galReq)
		if galRec.Code != http.StatusOK {
			t.Fatalf("gallery expected 200, got %d", galRec.Code)
		}
		var galRes struct {
			Items []GalleryItem `json:"items"`
		}
		if err := json.Unmarshal(galRec.Body.Bytes(), &galRes); err != nil || len(galRes.Items) != 1 {
			t.Fatalf("expected 1 gallery item, got %+v (err=%v)", galRes, err)
		}
	}
	if got := indexGetCount.Load(); got != 1 {
		t.Fatalf("expected index.json to be fetched only once (RAM cached), got %d fetches", got)
	}
	if got := tokenReqCount.Load(); got != 1 {
		t.Fatalf("expected OAuth token to be cached in RAM, got %d requests", got)
	}

	// 4. Proxy /generated/ serves PNG from GCS when authenticated, 401 when unauthenticated
	unauthImg := httptest.NewRequest(http.MethodGet, procRes.ImageURL, nil)
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, unauthImg)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /generated/, got %d", unauthRec.Code)
	}

	imgReq := httptest.NewRequest(http.MethodGet, procRes.ImageURL, nil)
	imgReq.AddCookie(authCookie)
	imgRec := httptest.NewRecorder()
	router.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || !bytes.HasPrefix(imgRec.Body.Bytes(), []byte("\x89PNG")) {
		t.Fatalf("expected PNG bytes from GCS proxy, got status=%d len=%d", imgRec.Code, imgRec.Body.Len())
	}

	// 5. Presigned URL mode returns GOOG4-RSA-SHA256 signed URL
	gcsStore.presignedURLs = true
	items, err := gcsStore.ListItems(procReq.Context(), 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListItems presigned failed: %v", err)
	}
	if !strings.Contains(items[0].ImageURL, "X-Goog-Algorithm=GOOG4-RSA-SHA256") ||
		!strings.Contains(items[0].ImageURL, "X-Goog-Signature=") {
		t.Fatalf("expected V4 signed URL, got %q", items[0].ImageURL)
	}
	gcsStore.presignedURLs = false

	// 6. Delete removes object from GCS and updates RAM-cached index.json
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/gallery/"+procRes.ImageID, nil)
	delReq.AddCookie(authCookie)
	delRec := httptest.NewRecorder()
	router.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete expected 200, got %d: %s", delRec.Code, delRec.Body.String())
	}
	afterItems, err := gcsStore.ListItems(procReq.Context(), 10)
	if err != nil || len(afterItems) != 0 {
		t.Fatalf("expected empty gallery after delete, got %d items (err=%v)", len(afterItems), err)
	}
}
