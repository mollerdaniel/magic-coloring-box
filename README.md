# Olivia & Nils Målarlåda (`magic-coloring-box`)

Voice-driven children's coloring book generator in pure stdlib Go.
Supports **Swedish (`sv`)** and **German (`de`)** with embedded studio-style voice prompts, adaptive VAD silence detection, a saved **Ritbok / Malbuch** gallery, and direct **AirPrint / IPP (`image/pwg-raster`)** printing.

---

## Ubuntu VPS Install & Auto-Update Guide

### 1. Push to GitHub (`magic-coloring-box`)
From this folder on your workstation:

```sh
git init && git branch -M main
git add .
git commit -m "Initial magic-coloring-box setup"
git remote add origin https://github.com/<YOUR_USER>/magic-coloring-box.git
git push -u origin main
```

GitHub Actions (`.github/workflows/release.yml`) will automatically run `go test ./...`, build `magic-coloring-box-linux-amd64` + `magic-coloring-box-linux-arm64`, and publish them to the `latest` release on every push to `main`.

> **Verify secrets are excluded:** `.gitignore` ignores `*.env`, `.env*`, `start-live.bat`, `bin/`, `models/`, `generated/`, and compiled binaries.

---

### 2. One-Line Install on the Ubuntu VPS (Public Repo — No Token Needed!)
SSH into your Ubuntu VPS and run:

```sh
curl -fsSL "https://raw.githubusercontent.com/<YOUR_USER>/magic-coloring-box/main/deploy/setup-vps.sh" \
  | sudo GITHUB_REPO="<YOUR_USER>/magic-coloring-box" bash
```

*(If you ever switch to a **private** repo later, create a read-only Fine-grained PAT with `Contents: Read`, pass `GITHUB_TOKEN`, and fetch via `api.github.com/repos/.../contents/deploy/setup-vps.sh`.)*

This installs:
- `/opt/magic-coloring-box/update-vps.sh`
- `/etc/systemd/system/magic-coloring-box.service`
- `/etc/systemd/system/magic-coloring-box-update.service` & `.timer` (checks GitHub `latest` every 5 min with no API rate limits)
- `/etc/magic-coloring-box/magic-coloring-box.env` (`chmod 600`, pre-filled with `GITHUB_REPO`)
- `/var/lib/magic-coloring-box/generated/` (persistent storage for saved drawings)

---

### 3. Configure Secrets on the VPS
Edit `/etc/magic-coloring-box/magic-coloring-box.env`:

```sh
sudo nano /etc/magic-coloring-box/magic-coloring-box.env
```

Set at least:
```dotenv
GEMINI_API_KEY=<YOUR_GEMINI_API_KEY>
DEV_MODE=false
STT_PROVIDER=gemini
PRINTER_MODE=ipp
PRINTER_IPV4=true
PRINTER_URL=http://<YOUR_HOME_DDNS_OR_IP>:1631/ipp/print
```

*(If printing over WAN via a MikroTik IPv4 port-forward, restrict the NAT rule to `src-address=<VPS_PUBLIC_IPV4>` and keep `PRINTER_IPV4=true`.)*

---

### 4. Download First Binary & Start Services
```sh
sudo /opt/magic-coloring-box/update-vps.sh
sudo systemctl start magic-coloring-box.service magic-coloring-box-update.timer
```

---

### 5. Expose via Tailscale HTTPS (Required for iPhone/iPad Microphone)
```sh
sudo tailscale serve --bg 8080
```
Open `https://<your-vps>.<your-tailnet>.ts.net` in iPhone Safari → **Share → Add to Home Screen**.

---

## Useful VPS Operations

```sh
# Live server logs
sudo journalctl -u magic-coloring-box.service -f

# Check auto-updater logs & timer
sudo journalctl -u magic-coloring-box-update.service -n 30
sudo systemctl list-timers magic-coloring-box-update.timer

# Trigger an immediate update check
sudo /opt/magic-coloring-box/update-vps.sh

# Restart app after editing /etc/magic-coloring-box/magic-coloring-box.env
sudo systemctl restart magic-coloring-box.service
```

---

## Local Development (Windows)

- Copy/configure `start-live.bat` (gitignored) with `GEMINI_API_KEY`, `DEV_MODE=true` (defaults UI to fake image + prompt popup), and `STT_PROVIDER=gemini` (or `auto` for local Whisper).
- Run tests:
  ```powershell
  go test -v ./...
  ```
- See `AGENTS.md` for architecture details and how static voice assets (`assets/audio/{sv,de}/`) are generated.
