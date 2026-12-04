package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html assets
var frontendAssets embed.FS

const (
	defaultPrintCooldown = 4 * time.Second
	maxAudioUploadBytes  = 2 << 20  // 2 MB (~2x max 30s 16kHz mono WAV = 0.96 MB)
	maxJSONBodyBytes     = 64 << 10 // 64 KB for JSON endpoints
	maxTextInputChars    = 500
	maxConcurrentProcess = 2
	maxProcessPerMinute  = 12
)

// Brain orchestrates speech-to-text, prompt optimization, image generation, and printing.
type Brain struct {
	stt              STTProvider
	sttName          string
	prompt           PromptProvider
	promptName       string
	image            ImageProvider
	simImage         ImageProvider
	imageName        string
	defaultImageMode string
	printer          Printer
	outputDir        string
	cleanup          func()

	printMu       sync.Mutex
	printBusy     bool
	lastPrintAt   time.Time
	printCooldown time.Duration
}

type ProcessResult struct {
	ImageID     string `json:"imageId"`
	ImageURL    string `json:"imageUrl"`
	Text        string `json:"text"`
	Prompt      string `json:"prompt"`
	CreatedAt   string `json:"createdAt,omitempty"`
	ImageMode   string `json:"imageMode,omitempty"`
	ImageEngine string `json:"imageEngine,omitempty"`
}

type GalleryItem struct {
	ImageID   string `json:"imageId"`
	ImageURL  string `json:"imageUrl"`
	Text      string `json:"text"`
	Prompt    string `json:"prompt,omitempty"`
	CreatedAt string `json:"createdAt"`
}

func selectSTTProvider(cfg Config) (STTProvider, string, func()) {
	mode := strings.ToLower(strings.TrimSpace(cfg.STTProvider))
	if mode == "sim" {
		return &SimSTT{}, "sim", func() {}
	}

	switch mode {
	case "whisper":
		return &WhisperSTT{
			WhisperBin:   cfg.WhisperBin,
			WhisperModel: cfg.WhisperModel,
			Language:     cfg.WhisperLang,
			FFmpegBin:    cfg.FFmpegBin,
		}, "whisper-cli", func() {}
	case "http":
		cleanup, started := startManagedWhisperServer(cfg)
		name := "http-stt"
		if started {
			name = "whisper-server(managed)"
		}
		return &HTTPSTT{
			Endpoint:  cfg.STTURL,
			Language:  cfg.WhisperLang,
			FFmpegBin: cfg.FFmpegBin,
		}, name, cleanup
	case "gemini":
		var fallback STTProvider
		if _, ok := resolveLocalBinary(cfg.WhisperBin); ok {
			if _, statErr := os.Stat(cfg.WhisperModel); statErr == nil {
				fallback = &WhisperSTT{
					WhisperBin:   cfg.WhisperBin,
					WhisperModel: cfg.WhisperModel,
					Language:     cfg.WhisperLang,
					FFmpegBin:    cfg.FFmpegBin,
				}
			}
		}
		if cfg.DryRun || cfg.GeminiAPIKey == "" {
			if fallback != nil {
				return fallback, "whisper-cli", func() {}
			}
			return &SimSTT{}, "sim", func() {}
		}
		return &GeminiSTT{
			APIKey:   cfg.GeminiAPIKey,
			Model:    cfg.GeminiTextModel,
			Language: cfg.WhisperLang,
			Fallback: fallback,
		}, "gemini-audio", func() {}
	default: // "auto": managed whisper-server -> whisper-cli -> gemini-audio (if !DryRun) -> sim
		if cleanup, ok := startManagedWhisperServer(cfg); ok {
			return &HTTPSTT{
				Endpoint:  cfg.STTURL,
				Language:  cfg.WhisperLang,
				FFmpegBin: cfg.FFmpegBin,
			}, "whisper-server(managed)", cleanup
		}
		if _, ok := resolveLocalBinary(cfg.WhisperBin); ok {
			if _, statErr := os.Stat(cfg.WhisperModel); statErr == nil {
				return &WhisperSTT{
					WhisperBin:   cfg.WhisperBin,
					WhisperModel: cfg.WhisperModel,
					Language:     cfg.WhisperLang,
					FFmpegBin:    cfg.FFmpegBin,
				}, "whisper-cli", func() {}
			}
		}
		if !cfg.DryRun && cfg.GeminiAPIKey != "" {
			return &GeminiSTT{
				APIKey:   cfg.GeminiAPIKey,
				Model:    cfg.GeminiTextModel,
				Language: cfg.WhisperLang,
			}, "gemini-audio", func() {}
		}
		log.Printf("ℹ️  [STT:auto] Local whisper (%s/%s + %s) not found; using simulated STT",
			cfg.WhisperServerBin, cfg.WhisperBin, cfg.WhisperModel)
		return &SimSTT{}, "sim", func() {}
	}
}

func selectPrinter(cfg Config) (Printer, string) {
	mode := strings.ToLower(strings.TrimSpace(cfg.PrinterMode))
	if mode == "cups" {
		return &CUPSPrinter{PrinterName: cfg.PrinterName, DryRun: cfg.DryRun}, "cups"
	}
	if mode == "ipp" || cfg.PrinterURL != "" {
		return &IPPPrinter{Endpoint: cfg.PrinterURL, PrinterName: cfg.PrinterName, DryRun: cfg.DryRun, ForceIPv4: cfg.PrinterIPv4}, "airprint-ipp"
	}
	if runtime.GOOS == "windows" {
		return &IPPPrinter{Endpoint: cfg.PrinterURL, PrinterName: cfg.PrinterName, DryRun: cfg.DryRun, ForceIPv4: cfg.PrinterIPv4}, "airprint-ipp"
	}
	if _, err := exec.LookPath("lp"); err != nil {
		return &IPPPrinter{Endpoint: cfg.PrinterURL, PrinterName: cfg.PrinterName, DryRun: cfg.DryRun, ForceIPv4: cfg.PrinterIPv4}, "airprint-ipp"
	}
	return &CUPSPrinter{PrinterName: cfg.PrinterName, DryRun: cfg.DryRun}, "cups"
}

func newBrain(cfg Config) *Brain {
	simImg := &SimImage{OutputDir: cfg.OutputDir}
	rulePrompt := &RulePrompt{}
	printer, _ := selectPrinter(cfg)
	stt, sttName, cleanup := selectSTTProvider(cfg)

	defaultImgMode := "real"
	if cfg.DevMode {
		defaultImgMode = "fake"
	}

	if cfg.DryRun {
		return &Brain{
			stt:              stt,
			sttName:          sttName,
			prompt:           rulePrompt,
			promptName:       "rule",
			image:            simImg,
			simImage:         simImg,
			imageName:        "sim-png",
			defaultImageMode: defaultImgMode,
			printer:          printer,
			outputDir:        cfg.OutputDir,
			cleanup:          cleanup,
		}
	}

	imageName := "gemini:" + cfg.GeminiImageModel
	if cfg.GeminiAPIKey == "" {
		imageName = "sim-png"
	}

	return &Brain{
		stt:     stt,
		sttName: sttName,
		prompt: &GeminiPrompt{
			APIKey:   cfg.GeminiAPIKey,
			Model:    cfg.GeminiTextModel,
			Fallback: rulePrompt,
		},
		promptName: "gemini:" + cfg.GeminiTextModel,
		image: &GeminiImage{
			APIKey:    cfg.GeminiAPIKey,
			Model:     cfg.GeminiImageModel,
			OutputDir: cfg.OutputDir,
			Fallback:  simImg,
		},
		simImage:         simImg,
		imageName:        imageName,
		defaultImageMode: defaultImgMode,
		printer:          printer,
		outputDir:        cfg.OutputDir,
		cleanup:          cleanup,
		printCooldown:    defaultPrintCooldown,
	}
}

func (b *Brain) ProcessAudio(audioPath string) (ProcessResult, error) {
	return b.ProcessAudioWithOptions(audioPath, "", "")
}

func (b *Brain) ProcessAudioWithMode(audioPath, imageMode string) (ProcessResult, error) {
	return b.ProcessAudioWithOptions(audioPath, imageMode, "")
}

func (b *Brain) ProcessAudioWithOptions(audioPath, imageMode, lang string) (ProcessResult, error) {
	start := time.Now()
	var text string
	var err error
	if langSTT, ok := b.stt.(LangSTTProvider); ok && lang != "" {
		text, err = langSTT.TranscribeWithLang(audioPath, lang)
	} else {
		text, err = b.stt.Transcribe(audioPath)
	}
	if err != nil {
		log.Printf("❌ [STT:%s] Failed after %s: %v", b.sttName, time.Since(start).Round(time.Millisecond), err)
		return ProcessResult{}, fmt.Errorf("speech-to-text: %w", err)
	}
	log.Printf("🎙️  [STT:%s lang=%s] Transcribed in %s -> %q", b.sttName, lang, time.Since(start).Round(time.Millisecond), text)
	return b.ProcessTextWithMode(text, imageMode)
}

func (b *Brain) ProcessText(text string) (ProcessResult, error) {
	return b.ProcessTextWithMode(text, "real")
}

func (b *Brain) ProcessTextWithMode(text, imageMode string) (ProcessResult, error) {
	mode := strings.ToLower(strings.TrimSpace(imageMode))
	if mode != "fake" && mode != "real" {
		if b.defaultImageMode == "fake" {
			mode = "fake"
		} else {
			mode = "real"
		}
	}

	pStart := time.Now()
	optPrompt, err := b.prompt.OptimizePrompt(text)
	if err != nil {
		log.Printf("❌ [Prompt:%s] Failed after %s: %v", b.promptName, time.Since(pStart).Round(time.Millisecond), err)
		return ProcessResult{Text: text}, fmt.Errorf("prompt optimization: %w", err)
	}
	log.Printf("✍️  [Prompt:%s] Optimized in %s -> %q", b.promptName, time.Since(pStart).Round(time.Millisecond), optPrompt)

	imgProvider := b.image
	imgEngine := b.imageName
	if mode == "fake" && b.simImage != nil {
		imgProvider = b.simImage
		imgEngine = "sim-png(fake)"
	}

	iStart := time.Now()
	imgID, imgPath, err := imgProvider.GenerateImage(optPrompt)
	if err != nil {
		log.Printf("❌ [Image:%s] Failed after %s: %v", imgEngine, time.Since(iStart).Round(time.Millisecond), err)
		return ProcessResult{Text: text, Prompt: optPrompt, ImageMode: mode, ImageEngine: imgEngine}, fmt.Errorf("image generation: %w", err)
	}
	log.Printf("🖼️  [Image:%s] Saved %s in %s", imgEngine, imgPath, time.Since(iStart).Round(time.Millisecond))

	ext := filepath.Ext(imgPath)
	if ext == "" {
		ext = ".png"
	}
	nowISO := time.Now().Format(time.RFC3339)
	res := ProcessResult{
		ImageID:     imgID,
		ImageURL:    "/generated/" + imgID + ext,
		Text:        text,
		Prompt:      optPrompt,
		CreatedAt:   nowISO,
		ImageMode:   mode,
		ImageEngine: imgEngine,
	}
	b.saveGalleryMetadata(GalleryItem{
		ImageID:   res.ImageID,
		ImageURL:  res.ImageURL,
		Text:      res.Text,
		Prompt:    res.Prompt,
		CreatedAt: res.CreatedAt,
	})
	return res, nil
}

func (b *Brain) saveGalleryMetadata(item GalleryItem) {
	metaPath := filepath.Join(b.outputDir, item.ImageID+".json")
	raw, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		log.Printf("⚠️  Could not marshal metadata for %s: %v", item.ImageID, err)
		return
	}
	if err := os.WriteFile(metaPath, raw, 0644); err != nil {
		log.Printf("⚠️  Could not save metadata %s: %v", metaPath, err)
	}
}

func (b *Brain) ListGallery(limit int) ([]GalleryItem, error) {
	entries, err := os.ReadDir(b.outputDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []GalleryItem{}, nil
		}
		return nil, err
	}

	type scoredItem struct {
		item GalleryItem
		ts   time.Time
	}
	var items []scoredItem
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			continue
		}
		imageID := strings.TrimSuffix(name, filepath.Ext(name))
		info, statErr := entry.Info()
		modTime := time.Time{}
		if statErr == nil {
			modTime = info.ModTime()
		}

		item := GalleryItem{
			ImageID:   imageID,
			ImageURL:  "/generated/" + name,
			Text:      "",
			CreatedAt: modTime.Format(time.RFC3339),
		}
		ts := modTime

		metaPath := filepath.Join(b.outputDir, imageID+".json")
		if raw, readErr := os.ReadFile(metaPath); readErr == nil {
			var meta GalleryItem
			if json.Unmarshal(raw, &meta) == nil {
				if meta.Text != "" {
					item.Text = meta.Text
				}
				if meta.Prompt != "" {
					item.Prompt = meta.Prompt
				}
				if meta.CreatedAt != "" {
					item.CreatedAt = meta.CreatedAt
					if parsed, parseErr := time.Parse(time.RFC3339, meta.CreatedAt); parseErr == nil {
						ts = parsed
					}
				}
			}
		}

		items = append(items, scoredItem{item: item, ts: ts})
	}

	sort.Slice(items, func(i, j int) bool {
		if !items[i].ts.Equal(items[j].ts) {
			return items[i].ts.After(items[j].ts)
		}
		return items[i].item.ImageID > items[j].item.ImageID
	})

	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}

	out := make([]GalleryItem, 0, len(items))
	for _, s := range items {
		out = append(out, s.item)
	}
	return out, nil
}

func (b *Brain) resolveImagePath(imageID string) (string, error) {
	cleanID := filepath.Base(strings.TrimSpace(imageID))
	if cleanID == "" || cleanID == "." || cleanID == ".." || strings.ContainsAny(cleanID, `/\`) {
		return "", fmt.Errorf("invalid imageId")
	}
	for _, ext := range []string{".png", ".jpg", ".jpeg"} {
		candidate := filepath.Join(b.outputDir, cleanID+ext)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("image %q not found", cleanID)
}

func (b *Brain) DeleteGalleryItem(imageID string) error {
	imgPath, err := b.resolveImagePath(imageID)
	if err != nil {
		return err
	}
	if err := os.Remove(imgPath); err != nil {
		return fmt.Errorf("delete image %s: %w", imgPath, err)
	}
	cleanID := filepath.Base(strings.TrimSpace(imageID))
	metaPath := filepath.Join(b.outputDir, cleanID+".json")
	if err := os.Remove(metaPath); err != nil && !os.IsNotExist(err) {
		log.Printf("⚠️  Could not remove metadata %s: %v", metaPath, err)
	}
	log.Printf("🗑️  [Gallery] Deleted %s", imgPath)
	return nil
}

func newRouter(brain *Brain, cfg Config) http.Handler {
	mux := http.NewServeMux()
	processSem := make(chan struct{}, maxConcurrentProcess)
	var rateMu sync.Mutex
	var processHits []time.Time
	var authMu sync.Mutex
	var authHits []time.Time
	var authFails []time.Time
	var authLockUntil time.Time

	const (
		authMaxReqPerMin   = 10
		authMaxFailsWindow = 5
		authFailWindow     = 15 * time.Minute
		authLockoutDur     = 5 * time.Minute
	)

	isAuthLockedOut := func(now time.Time) (bool, int) {
		authMu.Lock()
		defer authMu.Unlock()
		if now.Before(authLockUntil) {
			secs := int(time.Until(authLockUntil).Seconds()) + 1
			if secs < 1 {
				secs = 1
			}
			return true, secs
		}
		return false, 0
	}

	recordAuthFailure := func(now time.Time) (locked bool, retrySec int) {
		authMu.Lock()
		defer authMu.Unlock()
		cutoff := now.Add(-authFailWindow)
		kept := authFails[:0]
		for _, ts := range authFails {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		kept = append(kept, now)
		if len(kept) >= authMaxFailsWindow {
			authFails = nil
			authLockUntil = now.Add(authLockoutDur)
			return true, int(authLockoutDur.Seconds())
		}
		authFails = kept
		return false, 0
	}

	resetAuthFailures := func() {
		authMu.Lock()
		authFails = nil
		authLockUntil = time.Time{}
		authMu.Unlock()
	}

	appPass := strings.TrimSpace(cfg.AppPassword)
	expectedCookieVal := ""
	if appPass != "" {
		macKey := sha256.Sum256([]byte("magic-coloring-box-hmac-key:" + appPass))
		mac := hmac.New(sha256.New, macKey[:])
		mac.Write([]byte("magic_auth_v1"))
		expectedCookieVal = hex.EncodeToString(mac.Sum(nil))
	}

	isAuthorized := func(r *http.Request) bool {
		if appPass == "" {
			return true
		}
		// Check signed cookie first so already-logged-in family members are unaffected by external lockouts.
		if c, err := r.Cookie("magic_auth"); err == nil && expectedCookieVal != "" {
			if subtle.ConstantTimeCompare([]byte(c.Value), []byte(expectedCookieVal)) == 1 {
				return true
			}
		}
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			now := time.Now()
			if locked, _ := isAuthLockedOut(now); locked {
				return false
			}
			token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			if subtle.ConstantTimeCompare([]byte(token), []byte(appPass)) == 1 {
				return true
			}
			recordAuthFailure(now)
		}
		return false
	}

	requireAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isAuthorized(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":  "Inloggning krävs 🔒",
					"reason": "unauthorized",
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	uiVersion := ""
	if htmlBytes, err := frontendAssets.ReadFile("index.html"); err == nil {
		sum := sha256.Sum256(htmlBytes)
		uiVersion = hex.EncodeToString(sum[:6])
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, err := frontendAssets.ReadFile("index.html")
		if err != nil {
			http.Error(w, "Frontend not found in binary", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		authed := isAuthorized(r)
		if appPass != "" && !authed {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":        "ok",
				"uiVersion":     uiVersion,
				"authRequired":  true,
				"authenticated": false,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":           "ok",
			"uiVersion":        uiVersion,
			"dryRun":           cfg.DryRun,
			"devMode":          cfg.DevMode,
			"defaultImageMode": brain.defaultImageMode,
			"authRequired":     appPass != "",
			"authenticated":    authed,
			"hasApiKey":        cfg.GeminiAPIKey != "",
			"sttEngine":        brain.sttName,
			"imageModel":       cfg.GeminiImageModel,
			"printer":          cfg.PrinterName,
		})
	})

	mux.HandleFunc("/api/v1/auth", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if appPass == "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": true})
			return
		}
		now := time.Now()
		if locked, retrySec := isAuthLockedOut(now); locked {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", strconv.Itoa(retrySec))
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":         "För många felaktiga försök — vänta några minuter ⏳",
				"retryAfterSec": retrySec,
			})
			return
		}

		authMu.Lock()
		cutoff := now.Add(-1 * time.Minute)
		kept := authHits[:0]
		for _, ts := range authHits {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) >= authMaxReqPerMin {
			authHits = kept
			authMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "För många försök — vänta en minut ⏳"})
			return
		}
		authHits = append(kept, now)
		authMu.Unlock()

		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "Invalid JSON body", http.StatusBadRequest)
			return
		}
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Password)), []byte(appPass)) != 1 {
			locked, retrySec := recordAuthFailure(now)
			time.Sleep(250 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			if locked {
				w.Header().Set("Retry-After", strconv.Itoa(retrySec))
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":         "För många felaktiga försök — vänta några minuter ⏳",
					"retryAfterSec": retrySec,
				})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "Fel kod 🔑"})
			return
		}
		resetAuthFailures()
		isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
		http.SetCookie(w, &http.Cookie{
			Name:     "magic_auth",
			Value:    expectedCookieVal,
			Path:     "/",
			HttpOnly: true,
			Secure:   isHTTPS,
			SameSite: http.SameSiteLaxMode,
			MaxAge:   30 * 24 * 3600,
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": true})
	})

	// Serve embedded static assets (audio clips, etc.)
	mux.Handle("/assets/", http.FileServer(http.FS(frontendAssets)))

	// Serve generated coloring page images locally (protected when APP_PASSWORD is set; no directory listing or .json exposure)
	generatedFS := http.StripPrefix("/generated/", http.FileServer(http.Dir(cfg.OutputDir)))
	mux.Handle("/generated/", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/generated/")
		if rel == "" || strings.Contains(rel, "/") || strings.Contains(rel, `\`) {
			http.NotFound(w, r)
			return
		}
		ext := strings.ToLower(filepath.Ext(rel))
		if ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			http.NotFound(w, r)
			return
		}
		generatedFS.ServeHTTP(w, r)
	})))

	handleGallery := func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			items, err := brain.ListGallery(100)
			if err != nil {
				log.Printf("❌ [Gallery] List failed: %v", err)
				http.Error(w, "Could not list gallery", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": items,
			})
		case http.MethodDelete:
			imageID := strings.TrimPrefix(r.URL.Path, "/api/v1/gallery/")
			if imageID == r.URL.Path || imageID == "" {
				imageID = r.URL.Query().Get("imageId")
			}
			if imageID == "" && r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
				var body struct {
					ImageID string `json:"imageId"`
				}
				if json.NewDecoder(r.Body).Decode(&body) == nil {
					imageID = body.ImageID
				}
			}
			if strings.TrimSpace(imageID) == "" {
				http.Error(w, "Missing imageId", http.StatusBadRequest)
				return
			}
			if err := brain.DeleteGalleryItem(imageID); err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "deleted",
				"imageId": imageID,
			})
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	}
	mux.Handle("/api/v1/gallery", requireAuth(http.HandlerFunc(handleGallery)))
	mux.Handle("/api/v1/gallery/", requireAuth(http.HandlerFunc(handleGallery)))

	mux.Handle("/api/v1/process", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Rate limit & concurrency cap to protect 512MB VPS RAM and API quota
		now := time.Now()
		rateMu.Lock()
		cutoff := now.Add(-1 * time.Minute)
		kept := processHits[:0]
		for _, ts := range processHits {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) >= maxProcessPerMinute {
			processHits = kept
			rateMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": "Lite lugnare! För många bilder på en minut — vänta en liten stund ⏳",
			})
			return
		}
		processHits = append(kept, now)
		rateMu.Unlock()

		select {
		case processSem <- struct{}{}:
			defer func() { <-processSem }()
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": "Målarlådan jobbar redan för fullt — vänta några sekunder! ✨",
			})
			return
		}

		imageMode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("imageMode")))
		lang := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("lang")))
		if lang != "de" && lang != "sv" {
			lang = ""
		}
		contentType := r.Header.Get("Content-Type")
		var res ProcessResult
		var err error

		if strings.Contains(contentType, "application/json") {
			r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
			var body struct {
				Text      string `json:"text"`
				ImageMode string `json:"imageMode"`
				Lang      string `json:"lang"`
			}
			if decErr := json.NewDecoder(r.Body).Decode(&body); decErr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(decErr, &maxErr) {
					http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "Invalid JSON body", http.StatusBadRequest)
				return
			}
			body.Text = strings.TrimSpace(body.Text)
			if body.Text == "" {
				http.Error(w, "Text cannot be empty", http.StatusBadRequest)
				return
			}
			if len([]rune(body.Text)) > maxTextInputChars {
				http.Error(w, "Text too long", http.StatusBadRequest)
				return
			}
			if imageMode == "" {
				imageMode = body.ImageMode
			}
			log.Printf("📩 Received text request (mode=%s): %q", imageMode, body.Text)
			res, err = brain.ProcessTextWithMode(body.Text, imageMode)
		} else {
			r.Body = http.MaxBytesReader(w, r.Body, maxAudioUploadBytes)
			log.Printf("📩 Received audio process request (mode=%s, lang=%s, Content-Length: %d)", imageMode, lang, r.ContentLength)
			if parseErr := r.ParseMultipartForm(maxAudioUploadBytes); parseErr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(parseErr, &maxErr) {
					log.Printf("❌ Audio upload exceeded %d bytes", maxAudioUploadBytes)
					http.Error(w, "Audio file too large (max 2 MB)", http.StatusRequestEntityTooLarge)
					return
				}
				log.Printf("❌ Audio multipart parse failed: %v", parseErr)
				http.Error(w, "Audio upload failed", http.StatusBadRequest)
				return
			}
			file, header, formErr := r.FormFile("audio")
			if formErr != nil {
				log.Printf("❌ Audio upload failed: %v", formErr)
				http.Error(w, "Audio upload failed", http.StatusBadRequest)
				return
			}
			defer file.Close()

			ext := strings.ToLower(filepath.Ext(header.Filename))
			switch ext {
			case ".wav", ".webm", ".mp4", ".m4a", ".ogg":
			default:
				ext = ".webm"
			}
			tmpFile, tmpErr := os.CreateTemp("", "magic-audio-*"+ext)
			if tmpErr != nil {
				log.Printf("❌ Could not create temp audio file: %v", tmpErr)
				http.Error(w, "Could not save audio file", http.StatusInternalServerError)
				return
			}
			tmpPath := tmpFile.Name()
			if _, copyErr := io.Copy(tmpFile, file); copyErr != nil {
				tmpFile.Close()
				os.Remove(tmpPath)
				http.Error(w, "Could not write audio file", http.StatusInternalServerError)
				return
			}
			tmpFile.Close()
			defer os.Remove(tmpPath)

			res, err = brain.ProcessAudioWithOptions(tmpPath, imageMode, lang)
		}

		if err != nil {
			log.Printf("❌ Brain processing failed: %v", err)
			errPayload := map[string]any{
				"error":  err.Error(),
				"text":   res.Text,
				"prompt": res.Prompt,
			}
			httpStatus := http.StatusInternalServerError
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				errPayload["error"] = apiErr.Message
				errPayload["code"] = apiErr.Code
				errPayload["status"] = apiErr.Status
				errPayload["stage"] = apiErr.Stage
				errPayload["model"] = apiErr.Model
				if apiErr.Code >= 400 && apiErr.Code < 600 {
					httpStatus = apiErr.Code
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(httpStatus)
			_ = json.NewEncoder(w).Encode(errPayload)
			return
		}

		log.Printf("🗣️  Text: [%s] -> 🖼️  Image: [%s] (mode=%s)", res.Text, res.ImageURL, res.ImageMode)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})))

	mux.Handle("/api/v1/print", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		copies, _ := strconv.Atoi(r.URL.Query().Get("copies"))
		if copies < 1 {
			copies = 1
		}
		if copies > 5 {
			copies = 5
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		var body struct {
			ImageID string `json:"imageId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ImageID == "" {
			http.Error(w, "Missing imageId in JSON body", http.StatusBadRequest)
			return
		}

		imgPath, err := brain.resolveImagePath(body.ImageID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}

		brain.printMu.Lock()
		if brain.printBusy {
			brain.printMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":         "Skrivaren jobbar redan — vänta några sekunder! 🖨️",
				"reason":        "busy",
				"retryAfterSec": 2,
			})
			return
		}
		if brain.printCooldown > 0 && !brain.lastPrintAt.IsZero() {
			if rem := brain.printCooldown - time.Since(brain.lastPrintAt); rem > 0 {
				secs := int(rem.Seconds()) + 1
				brain.printMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":         fmt.Sprintf("Vänta %d sekunder innan nästa utskrift! ⏳", secs),
					"reason":        "cooldown",
					"retryAfterSec": secs,
				})
				return
			}
		}
		brain.printBusy = true
		brain.printMu.Unlock()

		printErr := brain.printer.Print(imgPath, copies)

		brain.printMu.Lock()
		brain.printBusy = false
		if printErr == nil {
			brain.lastPrintAt = time.Now()
		}
		brain.printMu.Unlock()

		if printErr != nil {
			log.Printf("❌ [Print] Failed (%s, %d copies): %v", imgPath, copies, printErr)
			status := http.StatusInternalServerError
			errMsg := printErr.Error()
			reason := "error"
			var pe *PrintError
			if errors.As(printErr, &pe) {
				if pe.HTTPStatus >= 400 && pe.HTTPStatus < 600 {
					status = pe.HTTPStatus
				}
				errMsg = pe.Message
				reason = pe.Reason
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  errMsg,
				"reason": reason,
			})
			return
		}
		log.Printf("🖨️  [Print] Sent %d copy/copies of %s to %s", copies, imgPath, cfg.PrinterName)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "printed",
			"copies":  copies,
			"imageId": body.ImageID,
		})
	})))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func main() {
	cfg := loadConfig()
	if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
		log.Fatalf("Failed to create output directory %s: %v", cfg.OutputDir, err)
	}

	brain := newBrain(cfg)
	defer func() {
		if brain.cleanup != nil {
			brain.cleanup()
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		if brain.cleanup != nil {
			brain.cleanup()
		}
		os.Exit(0)
	}()

	router := newRouter(brain, cfg)

	srv := &http.Server{
		Addr:              cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	log.Printf("🚀 Magic Coloring Machine started on %s (DryRun=%v, STT=%s, Prompt=%s, Image=%s, Printer=%s)",
		cfg.Port, cfg.DryRun, brain.sttName, brain.promptName, brain.imageName, cfg.PrinterName)
	log.Printf("🌐 Open your browser at http://localhost%s", cfg.Port)
	log.Fatal(srv.ListenAndServe())
}
