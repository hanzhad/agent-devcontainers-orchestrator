#!/usr/bin/env bash
set -euo pipefail

# Unified POSIX installer for agent-devcontainers-orchestrator (ado client + core stack).

DEFAULT_REPO="hanzhad/agent-devcontainers-orchestrator"
DEFAULT_CONTAINER="devcontainer-orchestrator"
DEFAULT_SOCKET="/run/devcontainer-orchestrator/orchestrator.sock"
MCP_SERVER_KEY="agent-devcontainers-orchestrator"

DETECT_ONLY=0 ASSUME_YES=0 DRY_RUN=0 JSON_OUT=0 NO_START=0
CONTAINER_EXPLICIT=0 CLIENTS_EXPLICIT=0
ROLE="" TRANSPORT="" SOCKET_PATH="" SSH_TARGET="" CORE_DIR="" BIN_DIR="" CONFIG_PATH="" WORKSPACE_ROOT="" DOWNLOAD_BASE_URL=""
CONTAINER="${DEFAULT_CONTAINER}" VERSION="latest" REPO="${DEFAULT_REPO}"
CLIENTS=()
TMP_DIR=""
CLEANUP_FILES=()

cleanup() {
  local f
  for f in "${CLEANUP_FILES[@]+"${CLEANUP_FILES[@]}"}"; do
    [[ -e "${f}" ]] && rm -f "${f}"
  done
  if [[ -n "${TMP_DIR}" && -d "${TMP_DIR}" ]]; then
    rm -rf "${TMP_DIR}"
  fi
  return 0
}
trap cleanup EXIT
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
require_val() { [[ -n "${2:-}" ]] || die "$1 requires a non-empty value"; }

usage() {
  cat <<'EOF'
Usage: install.sh [OPTIONS]

Install the ado client binary, client.json config, MCP client entries, and/or core compose stack.

Options:
  --detect                     Print environment detection info without modifying files
  --yes, -y                    Skip interactive prompts and use flags/defaults
  --dry-run                    Print planned actions without creating or modifying files
  --json                       Emit machine-readable JSON output
  --role <both|client|core>    Components to install (default: detected recommendation)
  --transport <docker|unix|ssh> Client transport mode (default: detected recommendation)
  --container <name>           Core container name (default: devcontainer-orchestrator)
  --socket <path>              Unix socket path for client.json
  --ssh-target <user@host>     SSH target for ssh transport
  --core-dir <dir>             Directory for core docker-compose.yml
  --bin-dir <dir>              Directory for ado binary (default: ~/.local/bin)
  --config <path>              Path to client.json (default: ~/.config/ado/client.json)
  --workspace-root <dir>       Default workspace_root in client.json
  --version <ver>              Release tag or "latest" (default: latest)
  --repo <owner/repo>          GitHub repository (default: hanzhad/agent-devcontainers-orchestrator)
  --download-base-url <url>    Override release artifact base URL (file:// or https://)
  --client <name>              Wire MCP client (repeatable): claude-code, cursor, windsurf,
                               antigravity, codex, opencode, gemini-cli, vscode
  --no-start                   Skip running docker compose up -d for core role
  -h, --help                   Show this help message and exit
EOF
}

is_valid_client() {
  case "$1" in
    claude-code|cursor|windsurf|antigravity|codex|opencode|gemini-cli|vscode) return 0 ;;
    *) return 1 ;;
  esac
}

add_client() {
  local item c existing
  IFS=',' read -r -a items <<< "$1"
  for item in "${items[@]}"; do
    c="${item// /}"
    [[ -n "${c}" ]] || continue
    is_valid_client "${c}" || die "Unsupported --client value: ${c}"
    for existing in "${CLIENTS[@]+"${CLIENTS[@]}"}"; do
      [[ "${existing}" == "${c}" ]] && continue 2
    done
    CLIENTS+=("${c}")
  done
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --detect) DETECT_ONLY=1; shift ;;
      --yes|-y) ASSUME_YES=1; shift ;;
      --dry-run) DRY_RUN=1; shift ;;
      --json) JSON_OUT=1; shift ;;
      --no-start) NO_START=1; shift ;;
      --role) require_val "$1" "${2:-}"; ROLE="$2"; shift 2 ;;
      --transport) require_val "$1" "${2:-}"; TRANSPORT="$2"; shift 2 ;;
      --container) require_val "$1" "${2:-}"; CONTAINER="$2"; CONTAINER_EXPLICIT=1; shift 2 ;;
      --socket) require_val "$1" "${2:-}"; SOCKET_PATH="$2"; shift 2 ;;
      --ssh-target) require_val "$1" "${2:-}"; SSH_TARGET="$2"; shift 2 ;;
      --core-dir) require_val "$1" "${2:-}"; CORE_DIR="$2"; shift 2 ;;
      --bin-dir) require_val "$1" "${2:-}"; BIN_DIR="$2"; shift 2 ;;
      --config) require_val "$1" "${2:-}"; CONFIG_PATH="$2"; shift 2 ;;
      --workspace-root) require_val "$1" "${2:-}"; WORKSPACE_ROOT="$2"; shift 2 ;;
      --version) require_val "$1" "${2:-}"; VERSION="$2"; shift 2 ;;
      --repo) require_val "$1" "${2:-}"; REPO="$2"; shift 2 ;;
      --download-base-url) require_val "$1" "${2:-}"; DOWNLOAD_BASE_URL="$2"; shift 2 ;;
      --client) require_val "$1" "${2:-}"; CLIENTS_EXPLICIT=1; add_client "$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) die "Unknown option: $1" ;;
    esac
  done
}

detect_os() {
  case "$(uname -s 2>/dev/null || echo Linux)" in
    Linux*) printf 'linux' ;;
    Darwin*) printf 'darwin' ;;
    *) die "Unsupported OS: $(uname -s 2>/dev/null || echo unknown)" ;;
  esac
}

detect_arch() {
  case "$(uname -m 2>/dev/null || echo unknown)" in
    x86_64|amd64) printf 'amd64' ;;
    aarch64|arm64) printf 'arm64' ;;
    *) die "Unsupported architecture: $(uname -m 2>/dev/null || echo unknown)" ;;
  esac
}

detect_is_wsl() {
  [[ -n "${WSL_DISTRO_NAME:-}" || -n "${WSL_INTEROP:-}" ]] && return 0
  [[ -r /proc/version ]] && grep -qiE '(microsoft|wsl)' /proc/version 2>/dev/null
}

client_config_path() {
  local client="$1" os_name="$2" cfg_home="${XDG_CONFIG_HOME:-${HOME}/.config}"
  case "${client}" in
    claude-code) printf '%s/.claude.json' "${HOME}" ;;
    cursor) printf '%s/.cursor/mcp.json' "${HOME}" ;;
    windsurf) printf '%s/.codeium/windsurf/mcp_config.json' "${HOME}" ;;
    antigravity) printf '%s/.gemini/config/mcp_config.json' "${HOME}" ;;
    codex) printf '%s/.codex/config.toml' "${HOME}" ;;
    opencode) printf '%s/opencode/opencode.json' "${cfg_home}" ;;
    gemini-cli) printf '%s/.gemini/settings.json' "${HOME}" ;;
    vscode)
      if [[ "${os_name}" == "darwin" ]]; then
        printf '%s/Library/Application Support/Code/User/mcp.json' "${HOME}"
      else
        printf '%s/Code/User/mcp.json' "${cfg_home}"
      fi ;;
    *) die "Unknown client: ${client}" ;;
  esac
}

client_is_detected() {
  local client="$1" os_name="$2" cfg_home="${XDG_CONFIG_HOME:-${HOME}/.config}"
  case "${client}" in
    claude-code) [[ -d "${HOME}/.claude" || -f "${HOME}/.claude.json" ]] ;;
    cursor) [[ -d "${HOME}/.cursor" ]] ;;
    windsurf) [[ -d "${HOME}/.codeium/windsurf" ]] ;;
    antigravity) [[ -d "${HOME}/.gemini/config" ]] ;;
    codex) [[ -d "${HOME}/.codex" ]] ;;
    opencode) [[ -d "${cfg_home}/opencode" || -d "${HOME}/.opencode" ]] ;;
    gemini-cli) [[ -f "${HOME}/.gemini/settings.json" ]] ;;
    vscode)
      if [[ "${os_name}" == "darwin" ]]; then [[ -d "${HOME}/Library/Application Support/Code/User" ]]
      else [[ -d "${cfg_home}/Code/User" ]]; fi ;;
    *) return 1 ;;
  esac
}

json_escape() {
  local s="$1"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\r'/\\r}"
  s="${s//$'\t'/\\t}"
  printf '"%s"' "${s}"
}

json_string_array() {
  local out="[" first=1 item
  for item in "$@"; do
    [[ "${first}" -eq 0 ]] && out+=", "
    first=0
    out+="$(json_escape "${item}")"
  done
  printf '%s]' "${out}"
}

detect_env() {
  DET_OS="$(detect_os)"
  DET_ARCH="$(detect_arch)"
  DET_IS_WSL=false; detect_is_wsl && DET_IS_WSL=true
  DET_HAS_DOCKER=false; command -v docker >/dev/null 2>&1 && DET_HAS_DOCKER=true
  DET_HAS_COMPOSE=false
  [[ "${DET_HAS_DOCKER}" == "true" ]] && docker compose version >/dev/null 2>&1 && DET_HAS_COMPOSE=true
  DET_HAS_SSH=false; command -v ssh >/dev/null 2>&1 && DET_HAS_SSH=true
  DET_CORE_RUNNING=false
  if [[ "${DET_HAS_DOCKER}" == "true" ]] && docker ps --format '{{.Names}}' 2>/dev/null | grep -Fxq "${CONTAINER}"; then
    DET_CORE_RUNNING=true
  fi
  local def_bin="${BIN_DIR:-${HOME}/.local/bin}"
  local def_cfg="${CONFIG_PATH:-${ADO_CONFIG:-${XDG_CONFIG_HOME:-${HOME}/.config}/ado/client.json}}"
  DET_EXISTING_ADO=""
  if [[ -x "${def_bin}/ado" ]]; then DET_EXISTING_ADO="${def_bin}/ado"
  elif command -v ado >/dev/null 2>&1; then DET_EXISTING_ADO="$(command -v ado)"; fi
  DET_EXISTING_CONFIG=""; [[ -f "${def_cfg}" ]] && DET_EXISTING_CONFIG="${def_cfg}"

  DET_CLIENTS=()
  local c
  for c in claude-code cursor windsurf antigravity codex opencode gemini-cli vscode; do
    client_is_detected "${c}" "${DET_OS}" && DET_CLIENTS+=("${c}")
  done

  if [[ "${DET_HAS_COMPOSE}" == "true" || "${DET_HAS_DOCKER}" == "true" ]]; then
    DET_REC_ROLE="both"; DET_REC_TRANSPORT="docker"
  elif [[ "${DET_HAS_SSH}" == "true" ]]; then
    DET_REC_ROLE="client"; DET_REC_TRANSPORT="ssh"
  else
    DET_REC_ROLE="client"; DET_REC_TRANSPORT="unix"
  fi
}

print_detect() {
  if [[ "${JSON_OUT}" -eq 1 ]]; then
    printf '{\n  "os": %s,\n  "arch": %s,\n  "is_wsl": %s,\n  "has_docker": %s,\n  "has_docker_compose": %s,\n  "has_ssh": %s,\n  "core_running": %s,\n  "existing_ado": %s,\n  "existing_config": %s,\n  "detected_clients": %s,\n  "recommended_role": %s,\n  "recommended_transport": %s\n}\n' \
      "$(json_escape "${DET_OS}")" "$(json_escape "${DET_ARCH}")" "${DET_IS_WSL}" \
      "${DET_HAS_DOCKER}" "${DET_HAS_COMPOSE}" "${DET_HAS_SSH}" "${DET_CORE_RUNNING}" \
      "$(json_escape "${DET_EXISTING_ADO}")" "$(json_escape "${DET_EXISTING_CONFIG}")" \
      "$(json_string_array "${DET_CLIENTS[@]+"${DET_CLIENTS[@]}"}")" \
      "$(json_escape "${DET_REC_ROLE}")" "$(json_escape "${DET_REC_TRANSPORT}")"
  else
    printf 'os: %s\narch: %s\nis_wsl: %s\nhas_docker: %s\nhas_docker_compose: %s\nhas_ssh: %s\ncore_running: %s\nexisting_ado: %s\nexisting_config: %s\ndetected_clients: %s\nrecommended_role: %s\nrecommended_transport: %s\n' \
      "${DET_OS}" "${DET_ARCH}" "${DET_IS_WSL}" "${DET_HAS_DOCKER}" "${DET_HAS_COMPOSE}" \
      "${DET_HAS_SSH}" "${DET_CORE_RUNNING}" "${DET_EXISTING_ADO:-none}" "${DET_EXISTING_CONFIG:-none}" \
      "${DET_CLIENTS[*]:-none}" "${DET_REC_ROLE}" "${DET_REC_TRANSPORT}"
  fi
}

run_wizard() {
  local ans
  read -r -p "Install role [both|client|core] (${ROLE}): " ans || true
  [[ -n "${ans}" ]] && ROLE="${ans}"
  if [[ "${ROLE}" == "client" || "${ROLE}" == "both" ]]; then
    read -r -p "Transport [docker|unix|ssh] (${TRANSPORT}): " ans || true
    [[ -n "${ans}" ]] && TRANSPORT="${ans}"
    if [[ "${TRANSPORT}" == "ssh" ]]; then
      read -r -p "SSH target (user@host) [${SSH_TARGET}]: " ans || true
      [[ -n "${ans}" ]] && SSH_TARGET="${ans}"
    elif [[ "${TRANSPORT}" == "docker" ]]; then
      read -r -p "Core container name [${CONTAINER}]: " ans || true
      [[ -n "${ans}" ]] && CONTAINER="${ans}"
    elif [[ "${TRANSPORT}" == "unix" ]]; then
      local def_sock="${SOCKET_PATH:-${DEFAULT_SOCKET}}"
      read -r -p "Unix socket path [${def_sock}]: " ans || true
      SOCKET_PATH="${ans:-${def_sock}}"
    fi
    if [[ "${CLIENTS_EXPLICIT}" -eq 0 ]]; then
      read -r -p "MCP clients (comma-separated, or 'none') [${DET_CLIENTS[*]:-none}]: " ans || true
      if [[ "${ans}" == "none" ]]; then CLIENTS=()
      elif [[ -n "${ans}" ]]; then CLIENTS=(); add_client "${ans}"; fi
    fi
  fi
  if [[ "${ROLE}" == "core" || "${ROLE}" == "both" ]]; then
    read -r -p "Core compose directory [${CORE_DIR}]: " ans || true
    if [[ -n "${ans}" ]]; then CORE_DIR="${ans}"; fi
  fi
}

resolve_defaults() {
  [[ -n "${ROLE}" ]] || ROLE="${DET_REC_ROLE}"
  [[ -n "${TRANSPORT}" ]] || TRANSPORT="${DET_REC_TRANSPORT}"
  [[ -n "${BIN_DIR}" ]] || BIN_DIR="${HOME}/.local/bin"
  [[ -n "${CONFIG_PATH}" ]] || CONFIG_PATH="${ADO_CONFIG:-${XDG_CONFIG_HOME:-${HOME}/.config}/ado/client.json}"
  [[ -n "${CORE_DIR}" ]] || CORE_DIR="${XDG_DATA_HOME:-${HOME}/.local/share}/ado/core"
  if [[ -z "${DOWNLOAD_BASE_URL}" ]]; then
    if [[ "${VERSION}" == "latest" ]]; then
      DOWNLOAD_BASE_URL="https://github.com/${REPO}/releases/latest/download"
    else
      DOWNLOAD_BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
    fi
  fi
  DOWNLOAD_BASE_URL="${DOWNLOAD_BASE_URL%/}"
  [[ "${CLIENTS_EXPLICIT}" -eq 0 && ${#DET_CLIENTS[@]} -gt 0 ]] && CLIENTS=("${DET_CLIENTS[@]}")
  [[ -t 0 && "${ASSUME_YES}" -eq 0 ]] && run_wizard
  case "${ROLE}" in both|client|core) ;; *) die "Invalid --role: ${ROLE}" ;; esac
  if [[ "${ROLE}" == "client" || "${ROLE}" == "both" ]]; then
    case "${TRANSPORT}" in docker|unix|ssh) ;; *) die "Invalid --transport: ${TRANSPORT}" ;; esac
    if [[ "${TRANSPORT}" == "ssh" && -z "${SSH_TARGET}" ]]; then
      die "--ssh-target is required for ssh transport"
    fi
  fi
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | awk '{print $1}'
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"
  else die "No SHA-256 tool available"; fi
}

fetch_file() {
  local url="$1" dest="$2"
  if [[ "${url}" == file://* ]]; then
    local src="${url#file://}"
    [[ -f "${src}" ]] || die "Local artifact not found: ${src}"
    cp -f "${src}" "${dest}"
  elif command -v curl >/dev/null 2>&1; then curl -fsSL "${url}" -o "${dest}"
  elif command -v wget >/dev/null 2>&1; then wget -qO "${dest}" "${url}"
  else die "Neither curl nor wget is available to download ${url}"; fi
}

verify_checksum() {
  local sums_file="$1" artifact="$2" target="$3" expected actual
  expected="$(awk -v f="${artifact}" '{n=$2; sub(/^\*/,"",n); if (n==f){print $1; exit}}' "${sums_file}")"
  [[ -n "${expected}" ]] || die "Checksum entry for ${artifact} missing in SHA256SUMS"
  actual="$(sha256_file "${target}")"
  [[ "${actual}" == "${expected}" ]] || die "SHA-256 mismatch for ${artifact}: expected ${expected}, got ${actual}"
}

atomic_install_file() {
  local src="$1" dest="$2" mode="$3" dir tmp
  dir="$(dirname "${dest}")"; mkdir -p "${dir}"
  tmp="$(mktemp "${dir}/.ado-install.XXXXXX")"
  CLEANUP_FILES+=("${tmp}")
  cp -f "${src}" "${tmp}"; chmod "${mode}" "${tmp}"; mv -f "${tmp}" "${dest}"
}

write_client_config() {
  local dir tmp container_val=""
  dir="$(dirname "${CONFIG_PATH}")"; mkdir -p "${dir}"
  tmp="$(mktemp "${dir}/.client.json.XXXXXX")"
  CLEANUP_FILES+=("${tmp}")
  [[ "${TRANSPORT}" == "docker" || "${CONTAINER_EXPLICIT}" -eq 1 ]] && container_val="${CONTAINER}"
  {
    printf '{\n  "version": 1,\n  "transport": %s' "$(json_escape "${TRANSPORT}")"
    [[ -n "${container_val}" ]] && printf ',\n  "container": %s' "$(json_escape "${container_val}")"
    [[ -n "${SSH_TARGET}" ]] && printf ',\n  "ssh_target": %s' "$(json_escape "${SSH_TARGET}")"
    [[ -n "${SOCKET_PATH}" ]] && printf ',\n  "socket_path": %s' "$(json_escape "${SOCKET_PATH}")"
    [[ -n "${WORKSPACE_ROOT}" ]] && printf ',\n  "workspace_root": %s' "$(json_escape "${WORKSPACE_ROOT}")"
    printf '\n}\n'
  } > "${tmp}"
  chmod 0600 "${tmp}"; mv -f "${tmp}" "${CONFIG_PATH}"
}

wire_json_mcp_client() {
  local target="$1" root_key="$2" schema="$3" ado_bin="$4" dir tmp
  dir="$(dirname "${target}")"; mkdir -p "${dir}"
  tmp="$(mktemp "${dir}/.mcp-merge.XXXXXX")"
  CLEANUP_FILES+=("${tmp}")
  if command -v python3 >/dev/null 2>&1; then
    python3 - "${target}" "${root_key}" "${MCP_SERVER_KEY}" "${ado_bin}" "${schema}" > "${tmp}" <<'PY'
import json, os, sys
target, root_key, server_key, ado_bin, schema = sys.argv[1:6]
data = {}
if os.path.exists(target):
    raw = open(target, "r", encoding="utf-8").read().strip()
    if raw: data = json.loads(raw)
if not isinstance(data, dict): raise SystemExit(f"Expected JSON object in {target}")
section = data.setdefault(root_key, {})
if not isinstance(section, dict): raise SystemExit(f"Expected object at '{root_key}' in {target}")
section[server_key] = ({"type": "local", "command": [ado_bin, "mcp"]}
                       if schema == "opencode" else {"command": ado_bin, "args": ["mcp"]})
print(json.dumps(data, indent=2, ensure_ascii=False))
PY
  elif command -v jq >/dev/null 2>&1; then
    local existing="{}" entry
    [[ -s "${target}" ]] && existing="$(cat "${target}")"
    if [[ "${schema}" == "opencode" ]]; then entry="$(jq -n --arg c "${ado_bin}" '{type:"local",command:[$c,"mcp"]}')"
    else entry="$(jq -n --arg c "${ado_bin}" '{command:$c,args:["mcp"]}')"; fi
    printf '%s\n' "${existing}" | jq --arg rk "${root_key}" --arg sk "${MCP_SERVER_KEY}" --argjson e "${entry}" \
      '.[$rk] = ((.[$rk] // {}) + {($sk): $e})' > "${tmp}"
  else
    rm -f "${tmp}"; die "Need python3 or jq to merge MCP config at ${target}"
  fi
  mv -f "${tmp}" "${target}"
}

wire_codex_toml() {
  local target="$1" ado_bin="$2" dir tmp
  dir="$(dirname "${target}")"; mkdir -p "${dir}"
  tmp="$(mktemp "${dir}/.codex-merge.XXXXXX")"
  CLEANUP_FILES+=("${tmp}")
  if [[ -f "${target}" ]]; then
    awk '
      BEGIN { skip=0 }
      /^[[:space:]]*\[mcp_servers\.agent-devcontainers-orchestrator(\.[^]]+)?\][[:space:]]*(#.*)?$/ { skip=1; next }
      /^[[:space:]]*\[/ { skip=0 }
      !skip { print }
    ' "${target}" > "${tmp}"
  else : > "${tmp}"; fi
  { [[ -s "${tmp}" ]] && printf '\n'
    printf '[mcp_servers.%s]\ncommand = %s\nargs = ["mcp"]\n' "${MCP_SERVER_KEY}" "$(json_escape "${ado_bin}")"
  } >> "${tmp}"
  mv -f "${tmp}" "${target}"
}

wire_mcp_clients() {
  local ado_bin="${BIN_DIR}/ado" c cfg_path
  for c in "${CLIENTS[@]+"${CLIENTS[@]}"}"; do
    cfg_path="$(client_config_path "${c}" "${DET_OS}")"
    case "${c}" in
      codex) wire_codex_toml "${cfg_path}" "${ado_bin}" ;;
      opencode) wire_json_mcp_client "${cfg_path}" "mcp" "opencode" "${ado_bin}" ;;
      vscode) wire_json_mcp_client "${cfg_path}" "servers" "standard" "${ado_bin}" ;;
      *) wire_json_mcp_client "${cfg_path}" "mcpServers" "standard" "${ado_bin}" ;;
    esac
  done
}

print_plan() {
  local -a actions=()
  local ado_artifact="ado-${DET_OS}-${DET_ARCH}" c a
  if [[ "${ROLE}" == "client" || "${ROLE}" == "both" ]]; then
    actions+=("download ${DOWNLOAD_BASE_URL}/SHA256SUMS" "download ${DOWNLOAD_BASE_URL}/${ado_artifact}" \
      "verify sha256 ${ado_artifact}" "install ${BIN_DIR}/ado" "write ${CONFIG_PATH}")
    for c in "${CLIENTS[@]+"${CLIENTS[@]}"}"; do
      actions+=("wire-mcp ${c} $(client_config_path "${c}" "${DET_OS}")")
    done
  fi
  if [[ "${ROLE}" == "core" || "${ROLE}" == "both" ]]; then
    [[ "${ROLE}" == "core" ]] && actions+=("download ${DOWNLOAD_BASE_URL}/SHA256SUMS")
    actions+=("download ${DOWNLOAD_BASE_URL}/docker-compose.yml" "verify sha256 docker-compose.yml" "install ${CORE_DIR}/docker-compose.yml")
    [[ "${NO_START}" -eq 0 ]] && actions+=("docker compose -f ${CORE_DIR}/docker-compose.yml up -d")
  fi
  if [[ "${JSON_OUT}" -eq 1 ]]; then
    local dry_bool="false" no_start_bool="false"
    [[ "${DRY_RUN}" -eq 1 ]] && dry_bool="true"
    [[ "${NO_START}" -eq 1 ]] && no_start_bool="true"
    printf '{\n  "dry_run": %s,\n  "role": %s,\n  "transport": %s,\n  "bin_dir": %s,\n  "config": %s,\n  "core_dir": %s,\n  "download_base_url": %s,\n  "clients": %s,\n  "no_start": %s,\n  "actions": %s\n}\n' \
      "${dry_bool}" "$(json_escape "${ROLE}")" "$(json_escape "${TRANSPORT}")" "$(json_escape "${BIN_DIR}")" \
      "$(json_escape "${CONFIG_PATH}")" "$(json_escape "${CORE_DIR}")" "$(json_escape "${DOWNLOAD_BASE_URL}")" \
      "$(json_string_array "${CLIENTS[@]+"${CLIENTS[@]}"}")" "${no_start_bool}" \
      "$(json_string_array "${actions[@]+"${actions[@]}"}")"
  else
    for a in "${actions[@]+"${actions[@]}"}"; do printf '%s\n' "${a}"; done
  fi
}

install_client() {
  local ado_artifact="ado-${DET_OS}-${DET_ARCH}"
  fetch_file "${DOWNLOAD_BASE_URL}/SHA256SUMS" "${TMP_DIR}/SHA256SUMS"
  fetch_file "${DOWNLOAD_BASE_URL}/${ado_artifact}" "${TMP_DIR}/${ado_artifact}"
  verify_checksum "${TMP_DIR}/SHA256SUMS" "${ado_artifact}" "${TMP_DIR}/${ado_artifact}"
  atomic_install_file "${TMP_DIR}/${ado_artifact}" "${BIN_DIR}/ado" 0755
  write_client_config
  wire_mcp_clients
}

install_core() {
  [[ -f "${TMP_DIR}/SHA256SUMS" ]] || fetch_file "${DOWNLOAD_BASE_URL}/SHA256SUMS" "${TMP_DIR}/SHA256SUMS"
  fetch_file "${DOWNLOAD_BASE_URL}/docker-compose.yml" "${TMP_DIR}/docker-compose.yml"
  verify_checksum "${TMP_DIR}/SHA256SUMS" "docker-compose.yml" "${TMP_DIR}/docker-compose.yml"
  atomic_install_file "${TMP_DIR}/docker-compose.yml" "${CORE_DIR}/docker-compose.yml" 0644
  if [[ "${NO_START}" -eq 0 ]]; then
    docker compose -f "${CORE_DIR}/docker-compose.yml" up -d
  fi
}

main() {
  parse_args "$@"
  detect_env
  if [[ "${DETECT_ONLY}" -eq 1 ]]; then print_detect; exit 0; fi
  resolve_defaults
  if [[ "${DRY_RUN}" -eq 1 ]]; then print_plan; exit 0; fi
  TMP_DIR="$(mktemp -d)"
  if [[ "${ROLE}" == "client" || "${ROLE}" == "both" ]]; then install_client; fi
  if [[ "${ROLE}" == "core" || "${ROLE}" == "both" ]]; then install_core; fi
  if [[ "${JSON_OUT}" -eq 1 ]]; then print_plan
  else printf 'Installed role=%s successfully.\n' "${ROLE}"; fi
}

main "$@"
