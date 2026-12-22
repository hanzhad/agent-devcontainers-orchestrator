#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT_DIR}"

BANNED_LEGACY_PATTERN='(engine\.Dockerfile|engine-entrypoint\.sh|project\.env|repos\.json|install\.sh|install-mcp\.(sh|ps1)|devcontainer-orchestrator\.sh|SLOT_REPOS_FILE|SLOT_COPY_FILES|LIVE_SERVICE|LIVE_ENV_FILE|machine_max|session_max|--toolbox|detect_project_stack|run --live)'
LEGACY_ALLOWED_PATH_REGEX='^\./(deploy/install\.sh|\.github/workflows/release\.yml|README\.md|docs/HOW_TO_USE\.md):'
BANNED_OLD_NAMES_PATTERN='(dev-engine|DEV_ENGINE_|ENGINE_SOCKET|ENGINE_IMAGE|/run/dev-engine|engine\.sock)'
BANNED_ECOSYSTEM_PATTERN='(delivery-gate|pr-gate|ops-console|slot-watch|handbook)'
BANNED_IDE_PATTERN='(visual[ _-]?studio[ _-]?code|vs[ _-]code|customizations\.vscode|cursor|windsurf|antigravity|jetbrains|intellij)'
IDE_ALLOWED_PATH_REGEX='^\./(deploy/install\.sh|deploy/install\.ps1|README\.md|docs/HOW_TO_USE\.md):'
BANNED_AUTH_V3_PATTERN='(profiles\.json|agent\.env|SigningSourceAuto|pin-vault|ProjectAuthConfig|(contracts\.|type[[:space:]]+)IdentityProfile([^A-Za-z0-9_]|$)|IdentityProfilesFile|ProfileAuthProvider|contracts\.AuthProviderV3|FORGE_AUTH|FORGE_SECRET_|FORGE_APP_|GIT_SIGNING_|populateAuthTelemetryFromAgentEnv|readProjectIdentity)'

echo "Scanning repository for banned legacy symbols and external coupling..."
FAIL=0

scan_pattern() {
  local label="$1"
  local pattern="$2"
  local exclude_regex="${3:-}"
  local matches
  matches=$(grep -rnEI \
    --exclude-dir='.git' \
    --exclude-dir='tests' \
    --exclude='check-contracts.sh' \
    -- "${pattern}" . || true)
  if [[ -n "${exclude_regex}" && -n "${matches}" ]]; then
    matches=$(printf '%s\n' "${matches}" | grep -Ev -- "${exclude_regex}" || true)
  fi
  if [[ -n "${matches}" ]]; then
    echo "ERROR: Found banned ${label}:"
    echo "${matches}"
    FAIL=1
  fi
}

scan_pattern "legacy symbols" "${BANNED_LEGACY_PATTERN}" "${LEGACY_ALLOWED_PATH_REGEX}"
scan_pattern "renamed dev-engine symbols" "${BANNED_OLD_NAMES_PATTERN}"
scan_pattern "external ecosystem references" "${BANNED_ECOSYSTEM_PATTERN}"
scan_pattern "IDE or harness references outside allowlisted installer/docs" "${BANNED_IDE_PATTERN}" "${IDE_ALLOWED_PATH_REGEX}"

scan_repo_wide_auth_v3() {
  if [[ -e "internal/auth/profiles.go" ]]; then
    echo "ERROR: Deleted legacy file internal/auth/profiles.go still exists"
    FAIL=1
  fi
  local dir
  for dir in internal cmd; do
    if [[ -d "${dir}" ]]; then
      local keygen_matches
      keygen_matches=$(find "${dir}" -path "${dir}/.git" -prune -o -type f -name '*.go' ! -name '*_test.go' \
        -exec grep -nIE -- 'generateEd25519Keypair' /dev/null {} + || true)
      if [[ -n "${keygen_matches}" ]]; then
        echo "ERROR: Found generateEd25519Keypair in production code:"
        echo "${keygen_matches}"
        FAIL=1
      fi
    fi
  done
  local auth_matches
  auth_matches=$(find . -path './.git' -prune -o -type f \
    ! -path './scripts/check-contracts.sh' \
    ! -path './tests/acceptance/contracts_and_validator_test.go' \
    -exec grep -nIE -- "${BANNED_AUTH_V3_PATTERN}" /dev/null {} + || true)
  if [[ -n "${auth_matches}" ]]; then
    echo "ERROR: Found banned Auth v3 legacy symbols or references:"
    echo "${auth_matches}"
    FAIL=1
  fi
}

scan_repo_wide_auth_v3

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
