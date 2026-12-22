#!/usr/bin/env bash
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SRC="${SRC:-${SCRIPT_DIR}}"
OUT="${OUT:-${SCRIPT_DIR}/dist}"
mkdir -p "${OUT}"
VER="$(sed -n 's/.*pluginVersion[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "${SRC}/config.go" | head -n1)"
if [[ -z "${VER}" ]]; then
  echo "Failed to parse pluginVersion from config.go" >&2
  exit 1
fi
TMP_NAME=".codex-wake-planner-v${VER}.so.tmp"
FINAL_NAME="codex-wake-planner-v${VER}.so"
docker run --rm \
  -v "${SRC}:/src" \
  -v "${OUT}:/out" \
  -w /src \
  golang:1.24-bookworm \
  sh -c "go test -v ./... && CGO_ENABLED=1 go build -buildmode=c-shared -ldflags='-s -w' -o /out/${TMP_NAME} ."
rm -f "${OUT}/.codex-wake-planner-v${VER}.h" "${OUT}/.codex-wake-planner-v${VER}.so.h" "${OUT}/codex-wake-planner.h"
chmod 644 "${OUT}/${TMP_NAME}"
mv -f "${OUT}/${TMP_NAME}" "${OUT}/${FINAL_NAME}"
ls -la "${OUT}/${FINAL_NAME}"
file "${OUT}/${FINAL_NAME}" 2>/dev/null || true
