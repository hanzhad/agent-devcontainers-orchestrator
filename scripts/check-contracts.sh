#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

BANNED_LEGACY_PATTERN='(engine\.Dockerfile|engine-entrypoint\.sh|project\.env|repos\.json|install\.sh|SLOT_REPOS_FILE|SLOT_COPY_FILES|LIVE_SERVICE|LIVE_ENV_FILE|machine_max|session_max|--toolbox|detect_project_stack|run --live)'
BANNED_OLD_NAMES_PATTERN='(dev-engine|DEV_ENGINE_|ENGINE_SOCKET|ENGINE_IMAGE|/run/dev-engine|engine\.sock)'
BANNED_COUPLING_PATTERN='(delivery-gate|pr-gate|ops-console|slot-watch|handbook|visual[ _-]?studio[ _-]?code|vs[ _-]code|customizations\.vscode|cursor|windsurf|antigravity|jetbrains|intellij)'

echo "Scanning repository for banned legacy symbols and external coupling..."
FAIL=0

scan_pattern() {
  local label="$1"
  local pattern="$2"
  local matches
  matches=$(grep -rnEI \
    --exclude-dir='.git' \
    --exclude-dir='tests' \
    --exclude='check-contracts.sh' \
    -- "${pattern}" . || true)
  if [[ -n "${matches}" ]]; then
    echo "ERROR: Found banned ${label}:"
    echo "${matches}"
    FAIL=1
  fi
}

scan_pattern "legacy symbols" "${BANNED_LEGACY_PATTERN}"
scan_pattern "renamed dev-engine symbols" "${BANNED_OLD_NAMES_PATTERN}"
scan_pattern "external system or IDE references" "${BANNED_COUPLING_PATTERN}"

if [[ "${FAIL}" -ne 0 ]]; then
  exit 1
fi

echo "Verifying Go race test suite..."
if command -v go >/dev/null 2>&1; then
  CGO_ENABLED=1 go test -race ./...
elif command -v docker >/dev/null 2>&1; then
  docker run --rm -v "${ROOT_DIR}:/src" -w /src -e CGO_ENABLED=1 golang:1.25-bookworm go test -race ./...
else
  echo "ERROR: neither go nor docker is available to run go test -race ./..."
  exit 1
fi

echo "All contract checks passed."