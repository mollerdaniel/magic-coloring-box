package main

import (
	"flag"
	"os"
	"strconv"
)

// Config holds runtime settings for the Magic Coloring Machine server.
type Config struct {
	Port             string
	DryRun           bool
	DevMode          bool
	AppPassword      string
	PrinterName      string
	PrinterMode      string
	PrinterURL       string
	PrinterIPv4      bool
	OutputDir          string
	GCSBucket          string
	GCSPrefix          string
	GCSCredentialsFile string
	GCSPresignedURLs   bool
	GeminiAPIKey       string
	GeminiTextModel  string
	GeminiImageModel string
	STTProvider      string
	STTURL           string
	STTAutoStart     bool
	WhisperServerBin string
	WhisperBin       string
	WhisperModel     string
	WhisperLang      string
	FFmpegBin        string
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func defaultWhisperModel() string {
	if _, err := os.Stat("models/ggml-small.bin"); err == nil {
		return "models/ggml-small.bin"
	}
	return "models/ggml-base.bin"
}

func envBoolOrDefault(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

func loadConfig() Config {
	// If GEMINI_API_KEY is not set, default DryRun to true unless explicitly overridden.
	apiKey := os.Getenv("GEMINI_API_KEY")
	defaultDryRun := apiKey == ""

	cfg := Config{
		Port:             envOrDefault("PORT", ":8080"),
		DryRun:           envBoolOrDefault("DRY_RUN", defaultDryRun),
		DevMode:          envBoolOrDefault("DEV_MODE", false),
		AppPassword:      envOrDefault("APP_PASSWORD", ""),
		PrinterName:        envOrDefault("PRINTER_NAME", ""),
		PrinterMode:      envOrDefault("PRINTER_MODE", "auto"),
		PrinterURL:       envOrDefault("PRINTER_URL", ""),
		PrinterIPv4:      envBoolOrDefault("PRINTER_IPV4", false),
		OutputDir:          envOrDefault("OUTPUT_DIR", "generated"),
		GCSBucket:          envOrDefault("GCS_BUCKET", ""),
		GCSPrefix:          envOrDefault("GCS_PREFIX", "drawings"),
		GCSCredentialsFile: envOrDefault("GCS_CREDENTIALS_FILE", os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")),
		GCSPresignedURLs:   envBoolOrDefault("GCS_PRESIGNED_URLS", false),
		GeminiAPIKey:       apiKey,
		GeminiTextModel:  envOrDefault("GEMINI_TEXT_MODEL", "gemini-3.8-flash"),
		GeminiImageModel: envOrDefault("GEMINI_IMAGE_MODEL", "gemini-nano-banana-2.1"),
		STTProvider:      envOrDefault("STT_PROVIDER", "gemini"),
		STTURL:           envOrDefault("STT_URL", "http://127.0.0.1:8081/inference"),
		STTAutoStart:     envBoolOrDefault("STT_AUTO_START", true),
		WhisperServerBin: envOrDefault("WHISPER_SERVER_BIN", "whisper-server"),
		WhisperBin:       envOrDefault("WHISPER_BIN", "whisper-cli"),
		WhisperModel:     envOrDefault("WHISPER_MODEL", defaultWhisperModel()),
		WhisperLang:      envOrDefault("WHISPER_LANG", "sv"),
		FFmpegBin:        envOrDefault("FFMPEG_BIN", "ffmpeg"),
	}

	flag.StringVar(&cfg.Port, "port", cfg.Port, "HTTP listen address (e.g. :8080)")
	flag.BoolVar(&cfg.DryRun, "dry-run", cfg.DryRun, "Use simulated AI/printing instead of real APIs and CUPS")
	flag.BoolVar(&cfg.DevMode, "dev-mode", cfg.DevMode, "Default UI image mode to fake (prompt popup + offline image) while keeping real STT/prompt")
	flag.StringVar(&cfg.AppPassword, "app-password", cfg.AppPassword, "Optional password/PIN required for API & gallery access (APP_PASSWORD)")
	flag.StringVar(&cfg.PrinterName, "printer", cfg.PrinterName, "CUPS/AirPrint printer name (empty for system default)")
	flag.StringVar(&cfg.PrinterMode, "printer-mode", cfg.PrinterMode, "Printer backend: auto, ipp, cups")
	flag.StringVar(&cfg.PrinterURL, "printer-url", cfg.PrinterURL, "Direct AirPrint/IPP endpoint (e.g. http://printer.local:631/ipp/print)")
	flag.BoolVar(&cfg.PrinterIPv4, "printer-ipv4", cfg.PrinterIPv4, "Force IPv4 (tcp4) when connecting to PRINTER_URL")
	flag.StringVar(&cfg.OutputDir, "output-dir", cfg.OutputDir, "Directory for generated coloring pages")
	flag.StringVar(&cfg.GCSBucket, "gcs-bucket", cfg.GCSBucket, "Optional Google Cloud Storage bucket for gallery images & index.json (GCS_BUCKET)")
	flag.StringVar(&cfg.GCSPrefix, "gcs-prefix", cfg.GCSPrefix, "Object key prefix inside GCS bucket (GCS_PREFIX)")
	flag.StringVar(&cfg.GCSCredentialsFile, "gcs-credentials-file", cfg.GCSCredentialsFile, "Path to GCP Service Account JSON key (GCS_CREDENTIALS_FILE / GOOGLE_APPLICATION_CREDENTIALS)")
	flag.BoolVar(&cfg.GCSPresignedURLs, "gcs-presigned-urls", cfg.GCSPresignedURLs, "Return 15-min GCS V4 signed URLs instead of proxying via /generated/ (requires Service Account JSON)")
	flag.StringVar(&cfg.STTProvider, "stt-provider", cfg.STTProvider, "STT backend: auto, whisper, http, gemini, sim")
	flag.StringVar(&cfg.STTURL, "stt-url", cfg.STTURL, "Local HTTP STT endpoint (whisper-server / faster-whisper)")
	flag.BoolVar(&cfg.STTAutoStart, "stt-auto-start", cfg.STTAutoStart, "Automatically start whisper-server if binary and model are present")
	flag.StringVar(&cfg.WhisperServerBin, "whisper-server-bin", cfg.WhisperServerBin, "Path to local whisper-server binary")
	flag.StringVar(&cfg.WhisperBin, "whisper-bin", cfg.WhisperBin, "Path to local whisper.cpp CLI binary")
	flag.StringVar(&cfg.WhisperModel, "whisper-model", cfg.WhisperModel, "Path to whisper.cpp ggml model file")
	flag.StringVar(&cfg.WhisperLang, "whisper-lang", cfg.WhisperLang, "Whisper language code (e.g. sv, en, auto)")
	flag.Parse()

	return cfg
}
