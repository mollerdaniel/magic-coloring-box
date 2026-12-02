#!/usr/bin/env bash
set -euo pipefail

ENV_FILE="/etc/magic-coloring-box/magic-coloring-box.env"
INSTALL_BIN="/opt/magic-coloring-box/magic-coloring-box"
SHA_FILE="/opt/magic-coloring-box/magic-coloring-box.sha256"
case "$(uname -m)" in
  aarch64|arm64) ASSET_NAME="magic-coloring-box-linux-arm64" ;;
  *) ASSET_NAME="magic-coloring-box-linux-amd64" ;;
esac

if [[ -f "$ENV_FILE" ]]; then
  set -a
  # shellcheck disable=SC1090
  source "$ENV_FILE"
  set +a
fi

if [[ -z "${GITHUB_REPO:-}" || "$GITHUB_REPO" == REPLACE_WITH_* ]]; then
  echo "GITHUB_REPO is not configured in $ENV_FILE" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

if [[ -n "${GITHUB_TOKEN:-}" && "$GITHUB_TOKEN" != REPLACE_WITH_* ]]; then
  AUTH_HEADER=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
  API_URL="https://api.github.com/repos/${GITHUB_REPO}/releases/tags/latest"
  RELEASE_JSON="$(curl -fsSL "${AUTH_HEADER[@]}" -H "Accept: application/vnd.github+json" "$API_URL")"

  extract_asset_url() {
    local name="$1"
    echo "$RELEASE_JSON" | grep -B2 -A20 "\"name\": \"${name}\"" | grep '"url":' | head -n1 | sed -E 's/.*"url": "([^"]+)".*/\1/'
  }

  BIN_URL="$(extract_asset_url "$ASSET_NAME")"
  SHA_URL="$(extract_asset_url "${ASSET_NAME}.sha256")"
  if [[ -z "$BIN_URL" || -z "$SHA_URL" ]]; then
    echo "Could not find ${ASSET_NAME} release assets in ${GITHUB_REPO}@latest" >&2
    exit 1
  fi

  curl -fsSL "${AUTH_HEADER[@]}" -H "Accept: application/octet-stream" "$SHA_URL" -o "${TMP_DIR}/remote.sha256"
  REMOTE_SHA="$(awk '{print $1}' "${TMP_DIR}/remote.sha256")"
  LOCAL_SHA="$(cat "$SHA_FILE" 2>/dev/null || true)"
  if [[ -n "$REMOTE_SHA" && "$REMOTE_SHA" == "$LOCAL_SHA" && -x "$INSTALL_BIN" ]]; then
    exit 0
  fi
  echo "New magic-coloring-box build detected (${REMOTE_SHA:0:12}), downloading..."
  curl -fsSL "${AUTH_HEADER[@]}" -H "Accept: application/octet-stream" "$BIN_URL" -o "${TMP_DIR}/magic-coloring-box.new"
else
  # Public repo: direct release download URLs (no GitHub API rate limits, no token needed)
  BASE_DL="https://github.com/${GITHUB_REPO}/releases/download/latest"
  curl -fsSL "${BASE_DL}/${ASSET_NAME}.sha256" -o "${TMP_DIR}/remote.sha256"
  REMOTE_SHA="$(awk '{print $1}' "${TMP_DIR}/remote.sha256")"
  LOCAL_SHA="$(cat "$SHA_FILE" 2>/dev/null || true)"
  if [[ -n "$REMOTE_SHA" && "$REMOTE_SHA" == "$LOCAL_SHA" && -x "$INSTALL_BIN" ]]; then
    exit 0
  fi
  echo "New magic-coloring-box build detected (${REMOTE_SHA:0:12}), downloading..."
  curl -fsSL "${BASE_DL}/${ASSET_NAME}" -o "${TMP_DIR}/magic-coloring-box.new"
fi
echo "${REMOTE_SHA}  ${TMP_DIR}/magic-coloring-box.new" | sha256sum -c -

chmod 0755 "${TMP_DIR}/magic-coloring-box.new"
mv -f "${TMP_DIR}/magic-coloring-box.new" "$INSTALL_BIN"
echo "$REMOTE_SHA" > "$SHA_FILE"

systemctl restart magic-coloring-box.service
echo "Updated and restarted magic-coloring-box.service (${REMOTE_SHA:0:12})."
