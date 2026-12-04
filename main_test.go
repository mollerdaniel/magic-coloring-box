package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type spyPrinter struct {
	called bool
	path   string
	copies int
}

func (s *spyPrinter) Print(filePath string, copies int) error {
	s.called = true
	s.path = filePath
	s.copies = copies
	return nil
}

func TestDryRunAudioProcessAndPrint(t *testing.T) {
	outDir := t.TempDir()
	cfg := Config{
		Port:        ":0",
		DryRun:      true,
		PrinterName: "TestPrinter",
		OutputDir:   outDir,
	}
	brain := newBrain(cfg)
	spy := &spyPrinter{}
	brain.printer = spy

	router := newRouter(brain, cfg)

	// 1. Test /health
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /health, got %d", rec.Code)
	}

	// 2. Test /api/v1/process with multipart audio
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("audio", "test.webm")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("fake audio bytes"))
	mw.Close()

	req = httptest.NewRequest(http.MethodPost, "/api/v1/process", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/process, got %d: %s", rec.Code, rec.Body.String())
	}

	var procRes ProcessResult
	if err := json.Unmarshal(rec.Body.Bytes(), &procRes); err != nil {
		t.Fatalf("decode process response: %v", err)
	}
	if procRes.ImageID == "" || !strings.HasPrefix(procRes.ImageURL, "/generated/") {
		t.Fatalf("unexpected process result: %+v", procRes)
	}

	// Verify generated PNG exists and is served by /generated/
	req = httptest.NewRequest(http.MethodGet, procRes.ImageURL, nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 serving %s, got %d", procRes.ImageURL, rec.Code)
	}
	if rec.Body.Len() < 100 {
		t.Fatalf("expected valid PNG bytes, got %d bytes", rec.Body.Len())
	}

	// 3. Test /api/v1/print
	printBody, _ := json.Marshal(map[string]string{"imageId": procRes.ImageID})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/print?copies=2", bytes.NewReader(printBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/print, got %d: %s", rec.Code, rec.Body.String())
	}
	if !spy.called || spy.copies != 2 || !strings.HasSuffix(spy.path, procRes.ImageID+".png") {
		t.Fatalf("printer not called as expected: %+v", spy)
	}
}

func TestTextFallbackAndPathTraversalGuard(t *testing.T) {
	outDir := t.TempDir()
	cfg := Config{DryRun: true, OutputDir: outDir}
	brain := newBrain(cfg)
	router := newRouter(brain, cfg)

	// Text fallback
	req := httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"a car, boat, elephant"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on JSON text process, got %d: %s", rec.Code, rec.Body.String())
	}

	// Path traversal attempt on /api/v1/print
	req = httptest.NewRequest(http.MethodPost, "/api/v1/print", strings.NewReader(`{"imageId":"../../etc/passwd"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid/missing imageId, got %d", rec.Code)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGeminiImageParsesInlineData(t *testing.T) {
	outDir := t.TempDir()
	pngStub := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	b64 := base64.StdEncoding.EncodeToString(pngStub)

	mockResp := map[string]any{
		"candidates": []map[string]any{
			{
				"content": map[string]any{
					"parts": []map[string]any{
						{
							"inlineData": map[string]string{
								"mimeType": "image/png",
								"data":     b64,
							},
						},
					},
				},
			},
		},
	}
	rawResp, _ := json.Marshal(mockResp)

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write(rawResp)
			return rec.Result(), nil
		}),
	}

	gi := &GeminiImage{
		APIKey:     "test-key",
		Model:      "gemini-2.5-flash-image",
		OutputDir:  outDir,
		HTTPClient: client,
	}

	id, path, err := gi.GenerateImage("a car and elephant coloring page")
	if err != nil {
		t.Fatalf("GeminiImage.GenerateImage failed: %v", err)
	}
	if id == "" || filepath.Dir(path) != outDir {
		t.Fatalf("unexpected id/path: %s, %s", id, path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, pngStub) {
		t.Fatalf("saved bytes mismatch")
	}
}

func TestHTTPSTTAndGeminiSTTParsing(t *testing.T) {
	tmpAudio := filepath.Join(t.TempDir(), "clip.wav")
	if err := os.WriteFile(tmpAudio, []byte("RIFFfakewav"), 0644); err != nil {
		t.Fatal(err)
	}

	httpSTT := &HTTPSTT{
		Endpoint:  "http://localhost:8081/inference",
		Language:  "sv",
		FFmpegBin: "nonexistent-ffmpeg-binary",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.WriteString(`{"text":"en röd bil och en elefant"}`)
				return rec.Result(), nil
			}),
		},
	}
	txt, err := httpSTT.Transcribe(tmpAudio)
	if err != nil {
		t.Fatalf("HTTPSTT failed: %v", err)
	}
	if txt != "en röd bil och en elefant" {
		t.Fatalf("unexpected HTTPSTT text: %q", txt)
	}

	gemSTT := &GeminiSTT{
		APIKey:   "test-key",
		Model:    "gemini-2.5-flash",
		Language: "sv",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.WriteString(`{"candidates":[{"content":{"parts":[{"text":"en båt och en hund"}]}}]}`)
				return rec.Result(), nil
			}),
		},
	}
	txt, err = gemSTT.Transcribe(tmpAudio)
	if err != nil {
		t.Fatalf("GeminiSTT failed: %v", err)
	}
	if txt != "en båt och en hund" {
		t.Fatalf("unexpected GeminiSTT text: %q", txt)
	}
}

func TestSelectSTTProviderAutoFallbackToGemini(t *testing.T) {
	cfg := Config{
		DryRun:       false,
		STTProvider:  "auto",
		WhisperBin:   "nonexistent-whisper-bin",
		WhisperModel: "nonexistent-model.bin",
		GeminiAPIKey: "test-key",
	}
	_, name, cleanup := selectSTTProvider(cfg)
	defer cleanup()
	if name != "gemini-audio" {
		t.Fatalf("expected auto fallback to gemini-audio, got %q", name)
	}

	// DryRun=true should still allow explicit local STT providers (e.g. whisper or http)
	cfg.DryRun = true
	cfg.STTProvider = "http"
	_, name, cleanup2 := selectSTTProvider(cfg)
	defer cleanup2()
	if name != "http-stt" {
		t.Fatalf("expected DryRun=true with STTProvider=http to select http-stt, got %q", name)
	}
}

func TestGalleryListsSavedDrawingsAndAllowsReprint(t *testing.T) {
	outDir := t.TempDir()
	// Create an older legacy PNG without sidecar JSON
	legacyPath := filepath.Join(outDir, "legacy_old.png")
	if err := os.WriteFile(legacyPath, []byte{0x89, 0x50, 0x4E, 0x47}, 0644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{DryRun: true, OutputDir: outDir, STTProvider: "sim"}
	brain := newBrain(cfg)
	spy := &spyPrinter{}
	brain.printer = spy
	router := newRouter(brain, cfg)

	// Generate a new drawing via text API (saves PNG + JSON sidecar)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"en magisk drake med glass"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on process, got %d: %s", rec.Code, rec.Body.String())
	}

	// Fetch gallery
	req = httptest.NewRequest(http.MethodGet, "/api/v1/gallery", nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/gallery, got %d", rec.Code)
	}

	var payload struct {
		Items []GalleryItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode gallery response: %v", err)
	}
	if len(payload.Items) != 2 {
		t.Fatalf("expected 2 gallery items, got %d: %+v", len(payload.Items), payload.Items)
	}

	// Verify metadata saved for new drawing
	foundWithText := false
	for _, it := range payload.Items {
		if it.Text == "en magisk drake med glass" && strings.HasPrefix(it.ImageURL, "/generated/") {
			foundWithText = true
			// Reprint from gallery item
			body, _ := json.Marshal(map[string]string{"imageId": it.ImageID})
			pReq := httptest.NewRequest(http.MethodPost, "/api/v1/print?copies=3", bytes.NewReader(body))
			pReq.Header.Set("Content-Type", "application/json")
			pRec := httptest.NewRecorder()
			router.ServeHTTP(pRec, pReq)
			if pRec.Code != http.StatusOK {
				t.Fatalf("expected 200 reprinting gallery item, got %d", pRec.Code)
			}
			if !spy.called || spy.copies != 3 {
				t.Fatalf("expected spy printer called with 3 copies, got %+v", spy)
			}
		}
	}
	if !foundWithText {
		t.Fatalf("expected saved drawing metadata in gallery, got %+v", payload.Items)
	}
}

func TestGeminiImageInteractionsAPIAndQuotaError(t *testing.T) {
	outDir := t.TempDir()
	pngStub := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	b64 := base64.StdEncoding.EncodeToString(pngStub)

	// 1. Test modern Interactions API response (steps[].content[] type=image)
	interactionsResp := map[string]any{
		"id":     "int_123",
		"status": "completed",
		"steps": []map[string]any{
			{
				"type": "model_output",
				"content": []map[string]any{
					{
						"type":      "image",
						"mime_type": "image/png",
						"data":      b64,
					},
				},
			},
		},
	}
	rawOK, _ := json.Marshal(interactionsResp)

	gi := &GeminiImage{
		APIKey:    "test-key",
		Model:     "gemini-nano-banana-2.1",
		OutputDir: outDir,
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, "/v1beta/interactions") {
					t.Fatalf("expected /v1beta/interactions endpoint, got %s", r.URL.Path)
				}
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write(rawOK)
				return rec.Result(), nil
			}),
		},
	}

	id, path, err := gi.GenerateImage("a friendly unicorn coloring page")
	if err != nil {
		t.Fatalf("Interactions GenerateImage failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || id == "" || !bytes.Equal(got, pngStub) {
		t.Fatalf("unexpected image output: id=%s err=%v", id, err)
	}

	// 2. Test 429 quota error returns clean JSON error + generated prompt, and imageMode=fake bypasses paid image call
	quotaErrBody := `{"error":{"code":429,"message":"You exceeded your current quota, please check your plan and billing details.\nMore details here.","status":"RESOURCE_EXHAUSTED"}}`
	failingImg := &GeminiImage{
		APIKey:    "test-key",
		Model:     "gemini-nano-banana-2.1",
		OutputDir: outDir,
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusTooManyRequests)
				_, _ = rec.WriteString(quotaErrBody)
				return rec.Result(), nil
			}),
		},
	}
	brain := &Brain{
		stt:        &SimSTT{},
		sttName:    "sim",
		prompt:     &RulePrompt{},
		promptName: "rule",
		image:      failingImg,
		simImage:   &SimImage{OutputDir: outDir},
		imageName:  "gemini:gemini-nano-banana-2.1",
		printer:    &spyPrinter{},
		outputDir:  outDir,
	}
	router := newRouter(brain, Config{OutputDir: outDir, GeminiImageModel: "gemini-nano-banana-2.1"})

	// Real mode -> 429 JSON error with headline message and prompt
	req := httptest.NewRequest(http.MethodPost, "/api/v1/process?imageMode=real", strings.NewReader(`{"text":"en drake"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	var errJSON map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &errJSON); err != nil {
		t.Fatalf("expected JSON error body: %v", err)
	}
	if errJSON["error"] != "You exceeded your current quota, please check your plan and billing details." {
		t.Fatalf("unexpected extracted error message: %v", errJSON["error"])
	}
	if errJSON["prompt"] == "" || errJSON["model"] != "gemini-nano-banana-2.1" {
		t.Fatalf("expected prompt and model in error payload, got %+v", errJSON)
	}

	// Fake mode -> succeeds using simImage and returns prompt
	req = httptest.NewRequest(http.MethodPost, "/api/v1/process?imageMode=fake", strings.NewReader(`{"text":"en drake"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 in fake mode, got %d: %s", rec.Code, rec.Body.String())
	}
	var fakeRes ProcessResult
	if err := json.Unmarshal(rec.Body.Bytes(), &fakeRes); err != nil {
		t.Fatal(err)
	}
	if fakeRes.ImageMode != "fake" || fakeRes.Prompt == "" || fakeRes.ImageURL == "" {
		t.Fatalf("unexpected fake mode result: %+v", fakeRes)
	}
}

func TestDevModeDefaultAndGalleryDelete(t *testing.T) {
	outDir := t.TempDir()
	cfg := Config{DryRun: true, DevMode: true, OutputDir: outDir, STTProvider: "sim"}
	brain := newBrain(cfg)
	router := newRouter(brain, cfg)

	// 1. /health reports devMode=true and defaultImageMode="fake"
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health["devMode"] != true || health["defaultImageMode"] != "fake" {
		t.Fatalf("expected devMode=true and defaultImageMode=fake, got %+v", health)
	}

	// 2. Process without explicit imageMode defaults to "fake" in DevMode
	req = httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"en rymdraket"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var res ProcessResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.ImageMode != "fake" {
		t.Fatalf("expected default imageMode=fake when DevMode=true, got %q", res.ImageMode)
	}

	// 3. DELETE /api/v1/gallery/{id} deletes both image and .json sidecar
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/gallery/"+res.ImageID, nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting gallery item, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(outDir, res.ImageID+".png")); !os.IsNotExist(err) {
		t.Fatalf("expected image file deleted, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, res.ImageID+".json")); !os.IsNotExist(err) {
		t.Fatalf("expected metadata json deleted, got err=%v", err)
	}

	// 4. Path traversal on DELETE is rejected
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/gallery?imageId=../../secret", nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on traversal delete, got %d", rec.Code)
	}
}

func TestIPPPrinterPWGRasterAndPrintJob(t *testing.T) {
	// Generate a real sample coloring PNG via SimImage
	outDir := t.TempDir()
	sim := &SimImage{OutputDir: outDir}
	_, pngPath, err := sim.GenerateImage("test coloring page")
	if err != nil {
		t.Fatal(err)
	}

	var gotContentType string
	var gotBody []byte
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotContentType = r.Header.Get("Content-Type")
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(r.Body)
			gotBody = buf.Bytes()

			// Minimal valid IPP 2.0 successful-ok response (status 0x0000)
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write([]byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x03})
			return rec.Result(), nil
		}),
	}

	printer := &IPPPrinter{
		Endpoint:    "http://192.0.2.10:631/ipp/print",
		PrinterName: "HP_LaserJet_M110w",
		HTTPClient:  client,
	}
	if err := printer.Print(pngPath, 1); err != nil {
		t.Fatalf("IPPPrinter.Print failed: %v", err)
	}
	if gotContentType != "application/ipp" {
		t.Fatalf("expected application/ipp, got %q", gotContentType)
	}
	if !bytes.Contains(gotBody, []byte("image/pwg-raster")) || !bytes.Contains(gotBody, []byte("RaS2")) {
		t.Fatalf("expected IPP Print-Job payload containing image/pwg-raster and RaS2 header")
	}

	// Verify PackBits round-trip on tricky edge cases (single isolated pixels, 128+ literal runs, alternating)
	tricky := make([]byte, 2480)
	for i := range tricky {
		if i < 300 {
			tricky[i] = byte(i % 251) // >128 non-repeating bytes
		} else if i == 300 || i == 302 {
			tricky[i] = 0x42 // isolated 1-byte pixel between 0xFF
		} else {
			tricky[i] = 0xFF
		}
	}
	tricky[301] = 0xFF
	enc := encodePackBitsLine(tricky)
	dec, decErr := decodePWGPackBitsLine(enc, len(tricky))
	if decErr != nil {
		t.Fatalf("decodePWGPackBitsLine failed: %v", decErr)
	}
	if !bytes.Equal(dec, tricky) {
		t.Fatalf("PackBits round-trip mismatch")
	}

	// Verify full PWG Raster A4 page decodes to exact 2480x3508 scanlines
	rasIdx := bytes.Index(gotBody, []byte("RaS2"))
	if rasIdx < 0 {
		t.Fatal("missing RaS2")
	}
	pwg := gotBody[rasIdx:]
	if len(pwg) < 4+1796 {
		t.Fatalf("truncated PWG Raster")
	}
	pos := 4 + 1796
	totalLines := 0
	for pos < len(pwg) {
		rep := int(pwg[pos]) + 1
		pos++
		var lineLen int
		lineDec := make([]byte, 0, 2480)
		for len(lineDec) < 2480 && pos < len(pwg) {
			ctrl := pwg[pos]
			pos++
			if ctrl == 128 {
				t.Fatalf("invalid PWG PackBits control byte 128 at line %d", totalLines)
			}
			if ctrl <= 127 {
				cnt := int(ctrl) + 1
				val := pwg[pos]
				pos++
				for k := 0; k < cnt; k++ {
					lineDec = append(lineDec, val)
				}
			} else {
				cnt := 257 - int(ctrl)
				lineDec = append(lineDec, pwg[pos:pos+cnt]...)
				pos += cnt
			}
		}
		lineLen = len(lineDec)
		if lineLen != 2480 {
			t.Fatalf("line %d decoded width=%d, want 2480", totalLines, lineLen)
		}
		totalLines += rep
	}
	if totalLines != 3508 {
		t.Fatalf("decoded totalLines=%d, want 3508", totalLines)
	}
}

func TestIPPOutOfPaperAndPrintCooldownAntiSpam(t *testing.T) {
	outDir := t.TempDir()
	sim := &SimImage{OutputDir: outDir}
	id, _, err := sim.GenerateImage("anti-spam test")
	if err != nil {
		t.Fatal(err)
	}

	// 1. IPP printer reporting media-empty blocks Print-Job and returns 409 Conflict
	printJobCalled := false
	// Minimal IPP Get-Printer-Attributes response containing printer-state-reasons = "media-empty"
	var attrsResp bytes.Buffer
	attrsResp.Write([]byte{0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x04}) // printer-attributes-tag
	writeIPPAttr(&attrsResp, ippTagKeyword, "printer-state-reasons", "media-empty")
	attrsResp.WriteByte(ippTagEndOfAttrs)

	ipp := &IPPPrinter{
		Endpoint:    "http://192.0.2.10:631/ipp/print",
		PrinterName: "HP_LaserJet_M110w",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				buf := new(bytes.Buffer)
				_, _ = buf.ReadFrom(r.Body)
				raw := buf.Bytes()
				// Operation ID is bytes 2..3: 0x000B = Get-Printer-Attributes, 0x0002 = Print-Job
				if len(raw) >= 4 && raw[2] == 0x00 && raw[3] == 0x02 {
					printJobCalled = true
				}
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write(attrsResp.Bytes())
				return rec.Result(), nil
			}),
		},
	}

	brain := &Brain{
		stt:           &SimSTT{},
		sttName:       "sim",
		prompt:        &RulePrompt{},
		promptName:    "rule",
		image:         sim,
		simImage:      sim,
		printer:       ipp,
		outputDir:     outDir,
		printCooldown: 5000000000, // 5s
	}
	router := newRouter(brain, Config{OutputDir: outDir})

	body, _ := json.Marshal(map[string]string{"imageId": id})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/print?copies=1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when media-empty, got %d: %s", rec.Code, rec.Body.String())
	}
	if printJobCalled {
		t.Fatalf("expected Print-Job NOT to be sent when printer is out of paper")
	}

	// 2. Rapid duplicate /api/v1/print is blocked by server cooldown (429)
	spy := &spyPrinter{}
	brain.printer = spy
	req = httptest.NewRequest(http.MethodPost, "/api/v1/print?copies=1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected first print 200, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/print?copies=1", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on rapid spam print, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestOOMUploadLimitAndProcessRateLimit(t *testing.T) {
	outDir := t.TempDir()
	cfg := Config{DryRun: true, OutputDir: outDir, STTProvider: "sim"}
	brain := newBrain(cfg)
	router := newRouter(brain, cfg)

	// 1. Oversized audio (>2MB) must be rejected with 413 Request Entity Too Large
	var bigBuf bytes.Buffer
	mw := multipart.NewWriter(&bigBuf)
	fw, err := mw.CreateFormFile("audio", "huge.wav")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(bytes.Repeat([]byte("A"), (2<<20)+1024))
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/process", &bigBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >2MB audio upload, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Rate limit (> maxProcessPerMinute, including the oversized attempt above) rejects spam with 429
	for i := 0; i < maxProcessPerMinute-1; i++ {
		rReq := httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"katt"}`))
		rReq.Header.Set("Content-Type", "application/json")
		rRec := httptest.NewRecorder()
		router.ServeHTTP(rRec, rReq)
		if rRec.Code != http.StatusOK {
			t.Fatalf("request %d expected 200, got %d", i, rRec.Code)
		}
	}
	spamReq := httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"katt"}`))
	spamReq.Header.Set("Content-Type", "application/json")
	spamRec := httptest.NewRecorder()
	router.ServeHTTP(spamRec, spamReq)
	if spamRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after exceeding rate limit, got %d", spamRec.Code)
	}
}

func TestOptionalAppPasswordAuth(t *testing.T) {
	outDir := t.TempDir()
	cfg := Config{DryRun: true, AppPassword: "hemlig-familjekod", OutputDir: outDir, STTProvider: "sim"}
	brain := newBrain(cfg)
	router := newRouter(brain, cfg)

	// 1. Unauthenticated requests to gallery, process, print, and generated must be rejected (401)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/gallery", ""},
		{http.MethodDelete, "/api/v1/gallery/page_123", ""},
		{http.MethodPost, "/api/v1/process", `{"text":"hund"}`},
		{http.MethodPost, "/api/v1/print", `{"imageId":"page_123"}`},
		{http.MethodGet, "/generated/page_123.png", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: expected 401, got %d", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Wrong password -> 401
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"password":"fel"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: expected 401, got %d", rec.Code)
	}

	// 3. Correct password -> 200 + magic_auth cookie -> allows process & gallery
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"password":"hemlig-familjekod"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid password: expected 200, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != "magic_auth" {
		t.Fatalf("expected magic_auth cookie, got %+v", cookies)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/process", strings.NewReader(`{"text":"hund"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated process: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/gallery", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated gallery: expected 200, got %d", rec.Code)
	}
}

func TestGeminiImageModelFallback(t *testing.T) {
	var seenModels []string
	pngPayload := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nfake-png-bytes"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		seenModels = append(seenModels, req.Model)
		if req.Model == "gemini-nano-banana-retired" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"model not found","status":"NOT_FOUND"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"steps": []map[string]any{
				{
					"type": "model",
					"content": []map[string]any{
						{"type": "image", "mime_type": "image/png", "data": pngPayload},
					},
				},
			},
		})
	}))
	defer srv.Close()

	origBase := geminiAPIBase
	geminiAPIBase = srv.URL
	defer func() { geminiAPIBase = origBase }()

	outDir := t.TempDir()
	img := &GeminiImage{
		APIKey:     "test-key",
		Model:      "gemini-nano-banana-retired, gemini-nano-banana-2.1",
		OutputDir:  outDir,
		HTTPClient: srv.Client(),
	}
	id, path, err := img.GenerateImage("a friendly dragon")
	if err != nil {
		t.Fatalf("expected fallback to succeed, got err: %v", err)
	}
	if id == "" || !strings.HasSuffix(path, ".png") {
		t.Fatalf("unexpected generated output: id=%q path=%q", id, path)
	}
	if len(seenModels) != 2 || seenModels[0] != "gemini-nano-banana-retired" || seenModels[1] != "gemini-nano-banana-2.1" {
		t.Fatalf("expected fallback chain [retired, 2.1], got %v", seenModels)
	}
}

func TestAuthHardeningAndEndpointAudit(t *testing.T) {
	outDir := t.TempDir()
	cfg := Config{
		DryRun:           true,
		AppPassword:      "strong-family-secret",
		OutputDir:        outDir,
		STTProvider:      "sim",
		PrinterName:      "Private_Printer_Model",
		GeminiImageModel: "gemini-nano-banana-2.1",
	}
	brain := newBrain(cfg)
	router := newRouter(brain, cfg)

	// 1. Unauthenticated /health must not leak printer/model/config info, and must set security headers
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /health, got %d", rec.Code)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing security headers: %v", rec.Header())
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	for _, forbidden := range []string{"printer", "imageModel", "sttEngine", "hasApiKey", "devMode"} {
		if _, exists := health[forbidden]; exists {
			t.Fatalf("unauthenticated /health leaked field %q: %v", forbidden, health)
		}
	}

	// 2. Valid login over HTTPS proxy sets Secure cookie; keep cookie to verify lockout doesn't kick out logged-in users
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"password":"strong-family-secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginRec := httptest.NewRecorder()
	router.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("expected 200 login, got %d", loginRec.Code)
	}
	var authCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == "magic_auth" {
			authCookie = c
		}
	}
	if authCookie == nil || !authCookie.Secure || !authCookie.HttpOnly {
		t.Fatalf("expected Secure+HttpOnly magic_auth cookie, got %+v", authCookie)
	}

	// 3. /generated/ blocks directory listing and .json metadata even when authenticated
	_ = os.WriteFile(filepath.Join(outDir, "page_1.json"), []byte(`{"text":"secret"}`), 0644)
	for _, p := range []string{"/generated/", "/generated/page_1.json"} {
		gReq := httptest.NewRequest(http.MethodGet, p, nil)
		gReq.AddCookie(authCookie)
		gRec := httptest.NewRecorder()
		router.ServeHTTP(gRec, gReq)
		if gRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on %s, got %d", p, gRec.Code)
		}
	}

	// 4. Five wrong Authorization: Bearer attempts must trigger global lockout (blocking Bearer & /api/v1/auth)
	for i := 0; i < 5; i++ {
		bReq := httptest.NewRequest(http.MethodGet, "/api/v1/gallery", nil)
		bReq.Header.Set("Authorization", fmt.Sprintf("Bearer wrong-guess-%d", i))
		bRec := httptest.NewRecorder()
		router.ServeHTTP(bRec, bReq)
		if bRec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i, bRec.Code)
		}
	}

	// Now even the CORRECT Bearer token must be rejected while locked out
	goodBearer := httptest.NewRequest(http.MethodGet, "/api/v1/gallery", nil)
	goodBearer.Header.Set("Authorization", "Bearer strong-family-secret")
	goodRec := httptest.NewRecorder()
	router.ServeHTTP(goodRec, goodBearer)
	if goodRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected locked-out Bearer to be rejected (401), got %d", goodRec.Code)
	}

	// And POST /api/v1/auth must return 429 with Retry-After while locked out
	lockedAuth := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"password":"strong-family-secret"}`))
	lockedAuth.Header.Set("Content-Type", "application/json")
	lockedRec := httptest.NewRecorder()
	router.ServeHTTP(lockedRec, lockedAuth)
	if lockedRec.Code != http.StatusTooManyRequests || lockedRec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 + Retry-After during lockout, got %d (Retry-After=%q)", lockedRec.Code, lockedRec.Header().Get("Retry-After"))
	}

	// Meanwhile, the already-logged-in family member with valid magic_auth cookie still works!
	cookieReq := httptest.NewRequest(http.MethodGet, "/api/v1/gallery", nil)
	cookieReq.AddCookie(authCookie)
	cookieRec := httptest.NewRecorder()
	router.ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusOK {
		t.Fatalf("expected existing valid cookie to keep working during external lockout, got %d", cookieRec.Code)
	}
}

func decodePWGPackBitsLine(enc []byte, width int) ([]byte, error) {
	out := make([]byte, 0, width)
	pos := 0
	for len(out) < width && pos < len(enc) {
		ctrl := enc[pos]
		pos++
		if ctrl == 128 {
			return nil, fmt.Errorf("invalid control byte 128")
		}
		if ctrl <= 127 {
			if pos >= len(enc) {
				return nil, fmt.Errorf("truncated repeat")
			}
			cnt := int(ctrl) + 1
			v := enc[pos]
			pos++
			for k := 0; k < cnt; k++ {
				out = append(out, v)
			}
		} else {
			cnt := 257 - int(ctrl)
			if pos+cnt > len(enc) {
				return nil, fmt.Errorf("truncated literal")
			}
			out = append(out, enc[pos:pos+cnt]...)
			pos += cnt
		}
	}
	if len(out) != width {
		return nil, fmt.Errorf("decoded %d bytes, want %d", len(out), width)
	}
	return out, nil
}
