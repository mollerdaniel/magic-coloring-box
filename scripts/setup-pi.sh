#!/usr/bin/env bash
set -euo pipefail

MODEL_NAME="${1:-base}"
INSTALL_DIR="${INSTALL_DIR:-/opt/magic-coloring-machine}"

echo "==> Installing system dependencies (ffmpeg, cups, build tools)..."
sudo apt-get update
sudo apt-get install -y ffmpeg cups git build-essential cmake

echo "==> Building whisper.cpp (whisper-cli & whisper-server)..."
WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT

git clone --depth 1 https://github.com/ggml-org/whisper.cpp.git "$WORKDIR/whisper.cpp"
cd "$WORKDIR/whisper.cpp"
cmake -B build
cmake --build build -j"$(nproc)" --config Release

sudo cp build/bin/whisper-cli /usr/local/bin/whisper-cli
if [ -f build/bin/whisper-server ]; then
  sudo cp build/bin/whisper-server /usr/local/bin/whisper-server
fi

echo "==> Downloading whisper ggml-${MODEL_NAME}.bin model..."
bash ./models/download-ggml-model.sh "${MODEL_NAME}"
sudo mkdir -p "${INSTALL_DIR}/models"
sudo cp "models/ggml-${MODEL_NAME}.bin" "${INSTALL_DIR}/models/ggml-${MODEL_NAME}.bin"

echo "==> Available CUPS printers:"
lpstat -p || true

echo "==> Done! Model saved at ${INSTALL_DIR}/models/ggml-${MODEL_NAME}.bin"
