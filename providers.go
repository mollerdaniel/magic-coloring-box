package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// --- Provider Interfaces ---

type STTProvider interface {
	Transcribe(audioPath string) (string, error)
}

// LangSTTProvider is optionally implemented by STT providers that support per-request language switching (e.g. "sv" or "de").
type LangSTTProvider interface {
	TranscribeWithLang(audioPath, lang string) (string, error)
}

type PromptProvider interface {
	OptimizePrompt(userInput string) (string, error)
}

type ImageProvider interface {
	// GenerateImage creates an image for the given prompt and returns its imageID and local file path.
	GenerateImage(prompt string) (imageID string, filePath string, err error)
}

type Printer interface {
	Print(filePath string, copies int) error
}

// --- Simulated / Offline Implementations ---

type SimSTT struct{}

func (s *SimSTT) Transcribe(path string) (string, error) {
	return "en bil, en båt och en elefant", nil
}

type RulePrompt struct{}

func (p *RulePrompt) OptimizePrompt(input string) (string, error) {
	clean := strings.TrimSpace(input)
	if clean == "" {
		clean = "a cute car, a boat, and a happy elephant"
	}
	return fmt.Sprintf(
		"2D coloring book page, clean black outlines only, pure white background, no shading, no gray tones, no gradients: %s",
		clean,
	), nil
}

type SimImage struct {
	OutputDir string
}

// GenerateImage draws a real black-and-white coloring page PNG locally using Go stdlib.
// This avoids broken external placeholder URLs and produces a printable image offline.
func (s *SimImage) GenerateImage(prompt string) (string, string, error) {
	if err := os.MkdirAll(s.OutputDir, 0755); err != nil {
		return "", "", fmt.Errorf("create output dir: %w", err)
	}

	id := fmt.Sprintf("page_%d", time.Now().UnixNano())
	outPath := filepath.Join(s.OutputDir, id+".png")

	const w, h = 800, 1000
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	white := color.RGBA{255, 255, 255, 255}
	black := color.RGBA{20, 20, 20, 255}
	draw.Draw(img, img.Bounds(), &image.Uniform{white}, image.Point{}, draw.Src)

	// Draw border frame
	drawThickRect(img, 30, 30, w-30, h-30, 6, black)

	// Sun in top-right
	drawCircleOutline(img, 650, 150, 55, 5, black)
	for a := 0.0; a < 2*math.Pi; a += math.Pi / 4 {
		x1 := int(650 + 70*math.Cos(a))
		y1 := int(150 + 70*math.Sin(a))
		x2 := int(650 + 95*math.Cos(a))
		y2 := int(150 + 95*math.Sin(a))
		drawThickLine(img, x1, y1, x2, y2, 4, black)
	}

	// Fluffy cloud in top-left
	drawCircleOutline(img, 180, 160, 45, 5, black)
	drawCircleOutline(img, 230, 145, 55, 5, black)
	drawCircleOutline(img, 285, 160, 45, 5, black)
	drawThickLine(img, 175, 205, 290, 205, 5, black)

	// Cute Car in middle
	drawThickRect(img, 170, 460, 630, 580, 6, black)      // Car body
	drawThickRect(img, 250, 370, 520, 460, 6, black)      // Cabin
	drawThickRect(img, 275, 390, 375, 445, 4, black)      // Left window
	drawThickRect(img, 395, 390, 495, 445, 4, black)      // Right window
	drawCircleOutline(img, 270, 585, 50, 6, black)        // Left wheel
	drawCircleOutline(img, 270, 585, 22, 4, black)        // Left hubcap
	drawCircleOutline(img, 530, 585, 50, 6, black)        // Right wheel
	drawCircleOutline(img, 530, 585, 22, 4, black)        // Right hubcap

	// Simple Sailboat at bottom
	drawThickLine(img, 240, 760, 560, 760, 6, black) // Deck
	drawThickLine(img, 240, 760, 300, 840, 6, black) // Hull left
	drawThickLine(img, 560, 760, 500, 840, 6, black) // Hull right
	drawThickLine(img, 300, 840, 500, 840, 6, black) // Hull bottom
	drawThickLine(img, 400, 620, 400, 760, 5, black) // Mast
	drawThickLine(img, 400, 625, 515, 740, 5, black) // Sail right
	drawThickLine(img, 400, 740, 515, 740, 5, black) // Sail bottom

	f, err := os.Create(outPath)
	if err != nil {
		return "", "", fmt.Errorf("create placeholder png: %w", err)
	}
	defer f.Close()

	if err := png.Encode(f, img); err != nil {
		return "", "", fmt.Errorf("encode placeholder png: %w", err)
	}

	return id, outPath, nil
}

// convertToWav16k converts browser audio (webm/ogg/mp4) to 16kHz mono PCM WAV when ffmpeg is available.
// Returns the path to use and an optional cleanup function.
func convertToWav16k(ffmpegBin, audioPath string) (string, func(), error) {
	resolvedFFmpeg, ok := resolveLocalBinary(ffmpegBin)
	if !ok {
		return audioPath, func() {}, nil
	}
	tempWav := audioPath + "_16k.wav"
	ffCmd := exec.Command(
		resolvedFFmpeg,
		"-y", "-i", audioPath,
		"-ar", "16000",
		"-ac", "1",
		"-c:a", "pcm_s16le",
		tempWav,
	)
	if out, err := ffCmd.CombinedOutput(); err != nil {
		return "", func() {}, fmt.Errorf("ffmpeg audio conversion failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return tempWav, func() { _ = os.Remove(tempWav) }, nil
}

// resolveLocalBinary checks PATH, current directory, bin/, and bin/Release/ for a binary name.
func resolveLocalBinary(bin string) (string, bool) {
	if p, err := exec.LookPath(bin); err == nil {
		return p, true
	}
	candidates := []string{
		bin,
		bin + ".exe",
		filepath.Join(".", bin),
		filepath.Join(".", bin+".exe"),
		filepath.Join(".", "bin", bin),
		filepath.Join(".", "bin", bin+".exe"),
		filepath.Join(".", "bin", "Release", bin),
		filepath.Join(".", "bin", "Release", bin+".exe"),
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	return "", false
}

// startManagedWhisperServer launches whisper-server as a child process if the binary and model exist,
// waits for its TCP port to become ready, and returns a cleanup function to stop it on exit.
func startManagedWhisperServer(cfg Config) (func(), bool) {
	if !cfg.STTAutoStart {
		return func() {}, false
	}
	binPath, ok := resolveLocalBinary(cfg.WhisperServerBin)
	if !ok {
		return func() {}, false
	}
	if _, err := os.Stat(cfg.WhisperModel); err != nil {
		return func() {}, false
	}

	hostPort := "127.0.0.1:8081"
	if parsed, err := url.Parse(cfg.STTURL); err == nil && parsed.Host != "" {
		hostPort = parsed.Host
	}
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		host = "127.0.0.1"
		port = "8081"
		hostPort = net.JoinHostPort(host, port)
	}

	// If something is already listening there, reuse it without spawning another process.
	if conn, dialErr := net.DialTimeout("tcp", hostPort, 300*time.Millisecond); dialErr == nil {
		conn.Close()
		log.Printf("🎙️  Reusing existing local STT server at %s", hostPort)
		return func() {}, true
	}

	args := []string{"-m", cfg.WhisperModel, "--host", host, "--port", port}
	if cfg.WhisperLang != "" && cfg.WhisperLang != "auto" {
		args = append(args, "-l", cfg.WhisperLang)
	}

	cmd := exec.Command(binPath, args...)
	if err := cmd.Start(); err != nil {
		log.Printf("⚠️  Could not start managed whisper-server (%s): %v", binPath, err)
		return func() {}, false
	}

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if conn, dialErr := net.DialTimeout("tcp", hostPort, 200*time.Millisecond); dialErr == nil {
			conn.Close()
			log.Printf("🚀 Managed whisper-server started (PID %d) on %s with model %s", cmd.Process.Pid, hostPort, cfg.WhisperModel)
			return func() {
				if cmd.Process != nil {
					log.Printf("🛑 Stopping managed whisper-server (PID %d)...", cmd.Process.Pid)
					_ = cmd.Process.Kill()
					_, _ = cmd.Process.Wait()
				}
			}, true
		}
		time.Sleep(150 * time.Millisecond)
	}

	log.Printf("⚠️  Managed whisper-server did not become ready in time, stopping child process")
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
	return func() {}, false
}

// --- Local Whisper.cpp STT Implementation ---

type WhisperSTT struct {
	WhisperBin   string
	WhisperModel string
	Language     string
	FFmpegBin    string
}

func (w *WhisperSTT) Transcribe(audioPath string) (string, error) {
	return w.TranscribeWithLang(audioPath, w.Language)
}

func (w *WhisperSTT) TranscribeWithLang(audioPath, lang string) (string, error) {
	whisperPath, ok := resolveLocalBinary(w.WhisperBin)
	if !ok {
		return "", fmt.Errorf("whisper binary %q not found in PATH or bin/", w.WhisperBin)
	}
	if _, err := os.Stat(w.WhisperModel); err != nil {
		return "", fmt.Errorf("whisper model %q not found: %w", w.WhisperModel, err)
	}

	wavPath, cleanup, err := convertToWav16k(w.FFmpegBin, audioPath)
	if err != nil {
		return "", err
	}
	defer cleanup()

	useLang := strings.TrimSpace(lang)
	if useLang == "" {
		useLang = w.Language
	}
	args := []string{"-m", w.WhisperModel, "-nt", "-f", wavPath}
	if useLang != "" && useLang != "auto" {
		args = append(args, "-l", useLang)
	}

	cmd := exec.Command(whisperPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("whisper execution failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	text := strings.TrimSpace(stdout.String())
	if text == "" {
		return "", errors.New("whisper returned empty transcription")
	}
	return text, nil
}

// --- Local HTTP STT Implementation (whisper-server / faster-whisper-server) ---

type HTTPSTT struct {
	Endpoint   string
	Language   string
	FFmpegBin  string
	HTTPClient *http.Client
}

func (h *HTTPSTT) Transcribe(audioPath string) (string, error) {
	return h.TranscribeWithLang(audioPath, h.Language)
}

func (h *HTTPSTT) TranscribeWithLang(audioPath, lang string) (string, error) {
	wavPath, cleanup, err := convertToWav16k(h.FFmpegBin, audioPath)
	if err != nil {
		return "", err
	}
	defer cleanup()

	f, err := os.Open(wavPath)
	if err != nil {
		return "", fmt.Errorf("open audio for HTTP STT: %w", err)
	}
	defer f.Close()

	useLang := strings.TrimSpace(lang)
	if useLang == "" {
		useLang = h.Language
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filepath.Base(wavPath))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(fw, f); err != nil {
		return "", err
	}
	_ = mw.WriteField("response_format", "json")
	if useLang != "" && useLang != "auto" {
		_ = mw.WriteField("language", useLang)
	}
	mw.Close()

	client := h.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	req, err := http.NewRequest(http.MethodPost, h.Endpoint, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("HTTP STT request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP STT error (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		// Some whisper-server builds return plain text if response_format isn't json
		txt := strings.TrimSpace(string(respBytes))
		if txt != "" {
			return txt, nil
		}
		return "", fmt.Errorf("decode HTTP STT response: %w", err)
	}
	txt := strings.TrimSpace(parsed.Text)
	if txt == "" {
		return "", errors.New("HTTP STT returned empty transcription")
	}
	return txt, nil
}

// APIError carries a clean user-facing headline error extracted from an upstream API failure.
type APIError struct {
	Code    int
	Status  string
	Message string
	Stage   string
	Model   string
	Raw     string
}

func (e *APIError) Error() string {
	if e.Status != "" {
		return fmt.Sprintf("%s (%d %s): %s", e.Stage, e.Code, e.Status, e.Message)
	}
	if e.Code > 0 {
		return fmt.Sprintf("%s (%d): %s", e.Stage, e.Code, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Stage, e.Message)
}

func parseGeminiAPIError(stage, model string, statusCode int, body []byte) *APIError {
	raw := strings.TrimSpace(string(body))
	ae := &APIError{
		Code:    statusCode,
		Stage:   stage,
		Model:   model,
		Message: raw,
		Raw:     raw,
	}
	var env struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error != nil {
		if env.Error.Code != 0 {
			ae.Code = env.Error.Code
		}
		if env.Error.Status != "" {
			ae.Status = env.Error.Status
		}
		if strings.TrimSpace(env.Error.Message) != "" {
			// Keep the concise first line / primary sentence as headline
			msg := strings.TrimSpace(env.Error.Message)
			if nl := strings.IndexByte(msg, '\n'); nl > 0 {
				msg = strings.TrimSpace(msg[:nl])
			}
			ae.Message = msg
		}
	}
	if ae.Message == "" {
		ae.Message = http.StatusText(statusCode)
	}
	return ae
}

var geminiAPIBase = "https://generativelanguage.googleapis.com"

func parseModelCandidates(spec, fallbackDefault string) []string {
	var out []string
	for _, part := range strings.Split(spec, ",") {
		if m := strings.TrimSpace(part); m != "" {
			out = append(out, m)
		}
	}
	if len(out) == 0 && fallbackDefault != "" {
		return []string{fallbackDefault}
	}
	return out
}

func shouldFallbackModelStatus(statusCode int) bool {
	return statusCode == http.StatusNotFound ||
		statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusInternalServerError ||
		statusCode == http.StatusBadGateway ||
		statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusGatewayTimeout
}

// postGeminiJSON posts JSON to Gemini's generateContent endpoint using x-goog-api-key header
// so the API key is never included in URLs or Go http.Client error messages.
func postGeminiJSON(client *http.Client, model, apiKey string, payload []byte) (int, []byte, error) {
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", strings.TrimRight(geminiAPIBase, "/"), model)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// postGeminiInteraction posts JSON to Gemini's modern Interactions API (used by Nano Banana 2.1 / Pro).
func postGeminiInteraction(client *http.Client, apiKey string, payload []byte) (int, []byte, error) {
	endpoint := strings.TrimRight(geminiAPIBase, "/") + "/v1beta/interactions"
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)
	req.Header.Set("Api-Revision", "2026-05-20")

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// --- Gemini Audio STT Implementation (zero local model setup) ---

type GeminiSTT struct {
	APIKey     string
	Model      string
	Language   string
	HTTPClient *http.Client
	Fallback   STTProvider
}

func (g *GeminiSTT) Transcribe(audioPath string) (string, error) {
	return g.TranscribeWithLang(audioPath, g.Language)
}

func (g *GeminiSTT) TranscribeWithLang(audioPath, lang string) (string, error) {
	useLang := strings.ToLower(strings.TrimSpace(lang))
	if useLang == "" {
		useLang = strings.ToLower(strings.TrimSpace(g.Language))
	}
	if g.APIKey == "" {
		if g.Fallback != nil {
			if lfb, ok := g.Fallback.(LangSTTProvider); ok && useLang != "" {
				return lfb.TranscribeWithLang(audioPath, useLang)
			}
			return g.Fallback.Transcribe(audioPath)
		}
		return "", errors.New("GEMINI_API_KEY is not set")
	}
	audioBytes, err := os.ReadFile(audioPath)
	if err != nil {
		return "", fmt.Errorf("read audio file: %w", err)
	}

	mimeType := "audio/webm"
	switch strings.ToLower(filepath.Ext(audioPath)) {
	case ".wav":
		mimeType = "audio/wav"
	case ".mp4", ".m4a":
		mimeType = "audio/mp4"
	case ".ogg":
		mimeType = "audio/ogg"
	}

	instruction := "Transcribe the spoken words accurately. Output ONLY the exact transcribed text, nothing else."
	switch useLang {
	case "sv":
		instruction = "Transcribe the spoken Swedish (or English) words from this child's voice recording accurately. Output ONLY the exact transcribed text, nothing else."
	case "de":
		instruction = "Transcribe the spoken German (or Swiss German / English) words from this child's voice recording accurately in standard German. Output ONLY the exact transcribed text, nothing else."
	}

	reqBody := map[string]any{
		"contents": []map[string]any{
			{
				"parts": []map[string]any{
					{"text": instruction},
					{
						"inlineData": map[string]string{
							"mimeType": mimeType,
							"data":     base64.StdEncoding.EncodeToString(audioBytes),
						},
					},
				},
			},
		},
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	client := g.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	models := parseModelCandidates(g.Model, "gemini-flash-latest")
	var (
		statusCode int
		body       []byte
	)
	for i, model := range models {
		statusCode, body, err = postGeminiJSON(client, model, g.APIKey, raw)
		if err != nil {
			if i+1 < len(models) {
				log.Printf("⚠️  Gemini STT model %s failed (%v), trying fallback %s", model, err, models[i+1])
				continue
			}
			if g.Fallback != nil {
				log.Printf("⚠️  Gemini STT request failed (%v), using local fallback", err)
				return g.Fallback.Transcribe(audioPath)
			}
			return "", fmt.Errorf("gemini STT request failed: %w", err)
		}
		if statusCode != http.StatusOK {
			if shouldFallbackModelStatus(statusCode) && i+1 < len(models) {
				log.Printf("⚠️  Gemini STT model %s returned HTTP %d, trying fallback %s", model, statusCode, models[i+1])
				continue
			}
			if g.Fallback != nil {
				log.Printf("⚠️  Gemini STT API error (%d), using local fallback", statusCode)
				return g.Fallback.Transcribe(audioPath)
			}
			return "", fmt.Errorf("gemini STT API error (%d): %s", statusCode, string(body))
		}
		break
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", errors.New("gemini STT returned no candidates")
	}

	txt := strings.TrimSpace(parsed.Candidates[0].Content.Parts[0].Text)
	if txt == "" {
		return "", errors.New("gemini STT returned empty transcription")
	}
	return txt, nil
}

// --- Gemini API Implementations ---

type GeminiPrompt struct {
	APIKey     string
	Model      string
	HTTPClient *http.Client
	Fallback   PromptProvider
}

func (g *GeminiPrompt) OptimizePrompt(userInput string) (string, error) {
	if g.APIKey == "" {
		if g.Fallback != nil {
			return g.Fallback.OptimizePrompt(userInput)
		}
		return "", errors.New("GEMINI_API_KEY is not set")
	}

	client := g.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	systemPrompt := `You are a prompt designer for a children's coloring book generator.
Convert the child's spoken request (which may be in Swedish, English, or another language) into a concise English image generation prompt.
Rules:
1. Translate objects to English, but preserve any specific names/words the child wants written in quotes.
2. Specify: "Black and white 2D coloring book page, clean black outlines on a pure white background, no shading, no gray tones, no gradients."
3. Keep all requested items clearly visible and arranged nicely in one scene.
4. Output ONLY the final prompt text, nothing else.`

	reqBody := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": systemPrompt}},
		},
		"contents": []map[string]any{
			{
				"parts": []map[string]string{{"text": userInput}},
			},
		},
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}

	models := parseModelCandidates(g.Model, "gemini-flash-latest")
	var (
		statusCode int
		body       []byte
	)
	for i, model := range models {
		statusCode, body, err = postGeminiJSON(client, model, g.APIKey, raw)
		if err != nil {
			if i+1 < len(models) {
				log.Printf("⚠️ Gemini prompt model %s failed (%v), trying fallback %s", model, err, models[i+1])
				continue
			}
			if g.Fallback != nil {
				log.Printf("⚠️ Gemini prompt optimization failed, using fallback: %v", err)
				return g.Fallback.OptimizePrompt(userInput)
			}
			return "", err
		}
		if statusCode != http.StatusOK {
			if shouldFallbackModelStatus(statusCode) && i+1 < len(models) {
				log.Printf("⚠️ Gemini prompt model %s returned HTTP %d, trying fallback %s", model, statusCode, models[i+1])
				continue
			}
			if g.Fallback != nil {
				log.Printf("⚠️ Gemini prompt API status %d, using fallback", statusCode)
				return g.Fallback.OptimizePrompt(userInput)
			}
			return "", fmt.Errorf("gemini prompt API error (%d): %s", statusCode, string(body))
		}
		break
	}

	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		if g.Fallback != nil {
			return g.Fallback.OptimizePrompt(userInput)
		}
		return "", errors.New("gemini returned no prompt candidates")
	}

	return strings.TrimSpace(parsed.Candidates[0].Content.Parts[0].Text), nil
}

// GeminiImage calls the Gemini Nano Banana image generation model (e.g. gemini-nano-banana-2.1)
// via the modern Interactions API with portrait 3:4 aspect ratio ideal for A4 coloring pages.
type GeminiImage struct {
	APIKey     string
	Model      string
	OutputDir  string
	HTTPClient *http.Client
	Fallback   ImageProvider
}

func (g *GeminiImage) GenerateImage(prompt string) (string, string, error) {
	if g.APIKey == "" {
		if g.Fallback != nil {
			log.Printf("⚠️ GEMINI_API_KEY not set, using local placeholder image generator")
			return g.Fallback.GenerateImage(prompt)
		}
		return "", "", &APIError{Stage: "image", Model: g.Model, Message: "GEMINI_API_KEY är inte satt"}
	}

	if err := os.MkdirAll(g.OutputDir, 0755); err != nil {
		return "", "", fmt.Errorf("create output dir: %w", err)
	}

	client := g.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}

	models := parseModelCandidates(g.Model, "gemini-nano-banana-2.1")
	usedModel := models[0]
	var (
		statusCode int
		body       []byte
		err        error
	)
	for i, model := range models {
		usedModel = model
		reqBody := map[string]any{
			"model": model,
			"input": prompt,
			"response_format": map[string]any{
				"type":         "image",
				"aspect_ratio": "3:4",
				"image_size":   "1K",
			},
		}

		raw, marshalErr := json.Marshal(reqBody)
		if marshalErr != nil {
			return "", "", marshalErr
		}

		statusCode, body, err = postGeminiInteraction(client, g.APIKey, raw)
		if err != nil {
			if i+1 < len(models) {
				log.Printf("⚠️  [Image] Model %s request failed (%v), trying fallback %s", model, err, models[i+1])
				continue
			}
			return "", "", &APIError{Stage: "image", Model: model, Message: err.Error()}
		}
		if statusCode != http.StatusOK {
			if shouldFallbackModelStatus(statusCode) && i+1 < len(models) {
				log.Printf("⚠️  [Image] Model %s returned HTTP %d, trying fallback %s", model, statusCode, models[i+1])
				continue
			}
			return "", "", parseGeminiAPIError("image", model, statusCode, body)
		}
		if i > 0 {
			log.Printf("✅ [Image] Fallback model %s succeeded", model)
		}
		break
	}

	// Parse modern Interactions API response (steps[].content[] with type=="image")
	// and also support classic generateContent response (candidates[].content.parts[].inlineData).
	var parsed struct {
		Steps []struct {
			Type    string `json:"type"`
			Content []struct {
				Type     string `json:"type"`
				MimeType string `json:"mime_type"`
				Data     string `json:"data"`
			} `json:"content"`
		} `json:"steps"`
		Outputs []struct {
			Type     string `json:"type"`
			MimeType string `json:"mime_type"`
			Data     string `json:"data"`
		} `json:"outputs"`
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text       string `json:"text,omitempty"`
					InlineData *struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData,omitempty"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", fmt.Errorf("decode gemini image response: %w", err)
	}

	var b64Data, mimeType string
	for _, step := range parsed.Steps {
		for _, block := range step.Content {
			if block.Type == "image" && block.Data != "" {
				b64Data = block.Data
				mimeType = block.MimeType
			}
		}
	}
	if b64Data == "" {
		for _, out := range parsed.Outputs {
			if out.Type == "image" && out.Data != "" {
				b64Data = out.Data
				mimeType = out.MimeType
			}
		}
	}
	if b64Data == "" {
		for _, cand := range parsed.Candidates {
			for _, part := range cand.Content.Parts {
				if part.InlineData != nil && part.InlineData.Data != "" {
					b64Data = part.InlineData.Data
					mimeType = part.InlineData.MimeType
					break
				}
			}
		}
	}

	if b64Data == "" {
		return "", "", &APIError{Stage: "image", Model: usedModel, Message: "Gemini returnerade ingen bilddata"}
	}

	imgBytes, err := base64.StdEncoding.DecodeString(b64Data)
	if err != nil {
		return "", "", fmt.Errorf("decode base64 image: %w", err)
	}
	id := fmt.Sprintf("page_%d", time.Now().UnixNano())
	ext := ".png"
	if strings.Contains(strings.ToLower(mimeType), "jpeg") || strings.Contains(strings.ToLower(mimeType), "jpg") {
		ext = ".jpg"
	}
	outPath := filepath.Join(g.OutputDir, id+ext)
	if err := os.WriteFile(outPath, imgBytes, 0644); err != nil {
		return "", "", fmt.Errorf("save generated image: %w", err)
	}
	return id, outPath, nil
}

// --- CUPS Printer Implementation ---

type CUPSPrinter struct {
	PrinterName string
	DryRun      bool
}

func (p *CUPSPrinter) Print(filePath string, copies int) error {
	if copies < 1 {
		copies = 1
	}
	if _, err := os.Stat(filePath); err != nil {
		return fmt.Errorf("printable file not found: %w", err)
	}
	if p.DryRun {
		log.Printf("[DryRun] Printing %d copies of %s to %s", copies, filePath, p.PrinterName)
		return nil
	}

	args := []string{}
	if p.PrinterName != "" {
		args = append(args, "-d", p.PrinterName)
	}
	args = append(args, "-n", strconv.Itoa(copies), "-o", "fit-to-page", filePath)

	out, err := exec.Command("lp", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("lp print failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// --- Simple 2D Drawing Helpers for Offline Coloring Page ---

func drawThickRect(img *image.RGBA, x0, y0, x1, y1, thickness int, c color.RGBA) {
	drawThickLine(img, x0, y0, x1, y0, thickness, c)
	drawThickLine(img, x1, y0, x1, y1, thickness, c)
	drawThickLine(img, x1, y1, x0, y1, thickness, c)
	drawThickLine(img, x0, y1, x0, y0, thickness, c)
}

func drawThickLine(img *image.RGBA, x0, y0, x1, y1, thickness int, c color.RGBA) {
	dx := math.Abs(float64(x1 - x0))
	dy := math.Abs(float64(y1 - y0))
	steps := int(math.Max(dx, dy))
	if steps == 0 {
		drawDisc(img, x0, y0, thickness/2, c)
		return
	}
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		x := int(math.Round(float64(x0) + t*float64(x1-x0)))
		y := int(math.Round(float64(y0) + t*float64(y1-y0)))
		drawDisc(img, x, y, thickness/2, c)
	}
}

func drawCircleOutline(img *image.RGBA, cx, cy, r, thickness int, c color.RGBA) {
	steps := r * 8
	if steps < 60 {
		steps = 60
	}
	for i := 0; i < steps; i++ {
		a := 2 * math.Pi * float64(i) / float64(steps)
		x := int(math.Round(float64(cx) + float64(r)*math.Cos(a)))
		y := int(math.Round(float64(cy) + float64(r)*math.Sin(a)))
		drawDisc(img, x, y, thickness/2, c)
	}
}

func drawDisc(img *image.RGBA, cx, cy, r int, c color.RGBA) {
	if r < 1 {
		r = 1
	}
	b := img.Bounds()
	for dy := -r; dy <= r; dy++ {
		for dx := -r; dx <= r; dx++ {
			if dx*dx+dy*dy <= r*r {
				px, py := cx+dx, cy+dy
				if px >= b.Min.X && px < b.Max.X && py >= b.Min.Y && py < b.Max.Y {
					img.SetRGBA(px, py, c)
				}
			}
		}
	}
}
