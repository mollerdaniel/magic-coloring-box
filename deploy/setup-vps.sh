#!/usr/bin/env bash
set -euo pipefail

# One-step VPS installer — works both from a cloned repo AND via:
#   curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" \
#     -H "Accept: application/vnd.github.raw" \
#     "https://api.github.com/repos/$GITHUB_REPO/contents/deploy/setup-vps.sh" \
#     | sudo GITHUB_REPO="$GITHUB_REPO" GITHUB_TOKEN="$GITHUB_TOKEN" bash

BRANCH="${GITHUB_BRANCH:-main}"
GITHUB_REPO="${GITHUB_REPO:-mollerdaniel/magic-coloring-box}"
SCRIPT_DIR=""
if [[ -n "${BASH_SOURCE[0]:-}" && -f "${BASH_SOURCE[0]}" ]]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi

fetch_deploy_file() {
  local name="$1"
  local dest="$2"
  local mode="$3"

  if [[ -n "$SCRIPT_DIR" && -f "${SCRIPT_DIR}/${name}" ]]; then
    install -m "$mode" "${SCRIPT_DIR}/${name}" "$dest"
    return 0
  fi

  if [[ -z "${GITHUB_REPO:-}" ]]; then
    echo "GITHUB_REPO must be set when running setup-vps.sh via curl pipe." >&2
    exit 1
  fi

  local tmp
  tmp="$(mktemp)"
  if [[ -n "${GITHUB_TOKEN:-}" ]]; then
    local url="https://api.github.com/repos/${GITHUB_REPO}/contents/deploy/${name}?ref=${BRANCH}"
    curl -fsSL -H "Authorization: Bearer ${GITHUB_TOKEN}" -H "Accept: application/vnd.github.raw" "$url" -o "$tmp"
  else
    local url="https://raw.githubusercontent.com/${GITHUB_REPO}/${BRANCH}/deploy/${name}"
    curl -fsSL "$url" -o "$tmp"
  fi
  install -m "$mode" "$tmp" "$dest"
  rm -f "$tmp"
}

mkdir -p /opt/magic-coloring-box /etc/magic-coloring-box /var/lib/magic-coloring-box/generated
chmod 0755 /var/lib/magic-coloring-box /var/lib/magic-coloring-box/generated

fetch_deploy_file "update-vps.sh" "/opt/magic-coloring-box/update-vps.sh" "0755"
fetch_deploy_file "magic-coloring-box.service" "/etc/systemd/system/magic-coloring-box.service" "0644"
fetch_deploy_file "magic-coloring-box-update.service" "/etc/systemd/system/magic-coloring-box-update.service" "0644"
fetch_deploy_file "magic-coloring-box-update.timer" "/etc/systemd/system/magic-coloring-box-update.timer" "0644"

if [[ ! -f /etc/magic-coloring-box/magic-coloring-box.env ]]; then
  fetch_deploy_file "magic-coloring-box.env.example" "/etc/magic-coloring-box/magic-coloring-box.env" "0600"
  if [[ -n "${GITHUB_REPO:-}" ]]; then
    sed -i "s|^GITHUB_REPO=.*|GITHUB_REPO=${GITHUB_REPO}|" /etc/magic-coloring-box/magic-coloring-box.env
  fi
  if [[ -n "${GITHUB_TOKEN:-}" ]]; then
    sed -i "s|^GITHUB_TOKEN=.*|GITHUB_TOKEN=${GITHUB_TOKEN}|" /etc/magic-coloring-box/magic-coloring-box.env
  fi
  echo "Created /etc/magic-coloring-box/magic-coloring-box.env — add GEMINI_API_KEY and PRINTER_URL before starting!"
fi

systemctl daemon-reload
systemctl enable magic-coloring-box.service magic-coloring-box-update.timer

echo "Setup complete! Next:"
echo "  1) sudo nano /etc/magic-coloring-box/magic-coloring-box.env"
echo "  2) sudo /opt/magic-coloring-box/update-vps.sh && sudo systemctl start magic-coloring-box.service magic-coloring-box-update.timer"
