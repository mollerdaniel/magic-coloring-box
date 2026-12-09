# Olivia & Nils Målarlåda (`magic-coloring-box`)

A pure-stdlib Go single-binary kids' coloring page generator:
Voice (`gemini-flash-latest` STT default, or optional local `whisper-server` + `ggml-small.bin`) -> Prompt Optimization (`gemini-flash-latest`) -> Coloring Page (`gemini-nano-banana-3` via Interactions API) -> Direct AirPrint/IPP (`HP LaserJet M110w`).

## Architecture

- `main.go` — HTTP server, `/api/v1/process`, `/api/v1/gallery` (list + `DELETE`), `/api/v1/print` (with server mutex + `defaultPrintCooldown = 4s`), embeds `index.html` and `assets/`.
- `config.go` — Env vars and CLI flags (`DEV_MODE`, `DRY_RUN`, `PRINTER_MODE`, `PRINTER_URL`, `GEMINI_IMAGE_MODEL`, etc.).
- `providers.go` — `HTTPSTT` (`whisper-server`), `WhisperSTT`, `GeminiSTT`, `GeminiPrompt`, `GeminiImage` (Interactions API `/v1beta/interactions`), `CUPSPrinter`, `SimImage`.
- `ipp_printer.go` — Pure-Go AirPrint / IPP Everywhere client (`image/pwg-raster`, `sgray_8` at 300 DPI A4, PWG 5102.4 PackBits compression) with pre-print `Get-Printer-Attributes` checks (paper empty, busy, door open) and mDNS discovery.
- `index.html` — Fairytale touch/iPhone UI, adaptive VAD (850ms grace delay + 3s silence countdown, 30s max), 16kHz PCM WAV recorder, Ritbok gallery, dev/prod toggle, and error/prompt popups.

## Static Audio Assets (`assets/audio/{sv,de}/`)

All spoken Swedish (`sv`) and Standard German (`de`, Hochdeutsch) prompts are pre-generated static MP3 files embedded directly into the Go binary (`//go:embed index.html assets`), so they sound warm and consistent across iOS, Windows, and Raspberry Pi without relying on OS browser TTS:

- `assets/audio/sv/ask.mp3` — *"Hej! Berätta vad ni vill måla!"* / `de/ask.mp3` — *"Hallo! Erzähl mir, was wir malen sollen!"*
- `assets/audio/sv/done.mp3` — *"Tadaa! Er magiska målarbild är klar!"* / `de/done.mp3` — *"Tadaa! Euer magisches Ausmalbild ist fertig!"*
- `assets/audio/sv/print.mp3` — *"Nu trollar vi ut den på skrivaren!"* / `de/print.mp3` — *"Jetzt zaubern wir es auf den Drucker!"*

### How Audio Assets Were Generated

1. **Synthesize WAV via Gemini 3.8 Flash TTS** (`POST https://generativelanguage.googleapis.com/v1beta/interactions`):
   - Model: `gemini-3.8-flash-tts`
   - Voice: `Kore` (`generation_config.speech_config = [{"voice": "Kore"}]`)
   - Style annotation (`speech_metadata`):
     - Swedish (`sv`): `"warm, cheerful, gentle fairy-tale storyteller speaking natural Swedish to young children"`
     - German (`de`): `"warm, cheerful, gentle fairy-tale storyteller speaking natural standard German (Hochdeutsch) to young children"`
   - Output: `response_format = {"type": "audio"}` (returns base64 WAV in `steps[].content[].data`)
2. **Trim & Normalize to 64kbps Mono MP3 via `ffmpeg`**:
   ```sh
   ffmpeg -y -i clip.wav \
     -af "silenceremove=start_periods=1:start_silence=0.05:start_threshold=-45dB,loudnorm=I=-16:TP=-1.5:LRA=11" \
     -ac 1 -ar 24000 -b:a 64k assets/audio/<lang>/clip.mp3
   ```

## Modes & Printing

- **Dev Mode (`DEV_MODE=true`):** Real Whisper STT + real `gemini-flash-latest` prompt optimization, defaults UI to `fake` image mode (shows generated prompt popup + free offline placeholder image). Flip `DEV_MODE=false` in `start-live.bat` for production (`gemini-nano-banana-3`).
- **AirPrint / IPP (`PRINTER_MODE=ipp`):** Converts PNG/JPEG to A4 300-DPI `image/pwg-raster` and checks printer readiness before sending `Print-Job` to avoid building print queues when paper is empty or printer is busy.
