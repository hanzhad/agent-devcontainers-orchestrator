#!/usr/bin/env bash
set -euo pipefail

# Harness-agnostic installer for agent-devcontainers-orchestrator-mcp (Plugin-First Hybrid).

readonly VERSION="1.0.5"
readonly DEFAULT_CONTAINER="devcontainer-orchestrator"
readonly DEFAULT_SERVER_NAME="agent-devcontainers-orchestrator-mcp"
readonly ANTIGRAVITY_PLUGIN_SERVER_NAME="mcp"
readonly LEGACY_SERVER_NAME="agent-mcp"
readonly PLUGIN_DIR_NAME="agent-devcontainers-orchestrator"
readonly MCP_BINARY="agent-devcontainers-orchestrator-mcp"

TRANSPORT="auto"
WSL_DISTRO=""
SSH_TARGET=""
SSH_PORT=""
CONTAINER="${DEFAULT_CONTAINER}"
SERVER_NAME=""
SERVER_NAME_EXPLICIT=0
READ_ONLY=0
READ_WRITE=0
HOLDER_PREFIX=""
CLIENTS=()
MODE=""
TARGET_PATH=""
FORMAT=""
PRINT_ONLY=0
DRY_RUN=0
ASSUME_YES=0
UNINSTALL=0
REMOVE_LEGACY=0

usage() {
  cat <<'EOF'
Usage: install-mcp.sh [OPTIONS]

Install, update, print, or uninstall the agent-devcontainers-orchestrator-mcp stdio MCP server.

Transport options:
  --transport <mode>       auto | docker | wsl | ssh (default: auto)
  --wsl-distro <name>      Target WSL distribution (implies --transport wsl)
  --ssh <user@host>        Remote SSH target (implies --transport ssh)
  --ssh-port <1..65535>    SSH port (valid only with ssh transport)
  --container <name>       Target container name (default: devcontainer-orchestrator)

Server options:
  --server-name <name>     MCP server key (default: mcp in antigravity plugin, else agent-devcontainers-orchestrator-mcp)
  --ro                     Pass --ro to agent-devcontainers-orchestrator-mcp (mutually exclusive with --rw)
  --rw                     Pass --rw to agent-devcontainers-orchestrator-mcp (mutually exclusive with --ro)
  --holder-prefix <name>   Pass --holder-prefix <name> to agent-devcontainers-orchestrator-mcp

Client and target options:
  --client <name>          Target client (repeatable):
                           antigravity, claude-code, cursor, windsurf,
                           claude-desktop, gemini-cli, vscode, codex
  --mode <mode>            plugin | config (plugin supported only by antigravity, claude-code)
  --target <path>          Write directly to an arbitrary config file path
  --format <fmt>           mcpServers | servers | toml | json | plugin

Actions:
  --print                  Print generated snippet to stdout without writing files
  --dry-run                Validate existing targets and show planned actions without writing
  --yes, -y                Skip confirmation prompt in auto-detect mode
  --uninstall              Remove installed plugin directory or server key
  --remove-legacy-name     Remove legacy agent-mcp key in config or --target mode
  -h, --help               Show this help message and exit
EOF
}

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

validate_value() {
  local flag="$1"
  local val="$2"
  if [[ -z "${val}" ]]; then
    die "${flag} requires a non-empty value"
  fi
  if [[ "${val}" == *$'\n'* || "${val}" == *$'\r'* ]]; then
    die "${flag} must not contain newline or carriage return characters"
  fi
}

is_valid_client() {
  case "$1" in
    antigravity|claude-code|cursor|windsurf|claude-desktop|gemini-cli|vscode|codex)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

supports_plugin_mode() {
  case "$1" in
    antigravity|claude-code)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

add_client() {
  local client="$1"
  is_valid_client "${client}" || die "Unsupported --client value: ${client}"
  local existing
  for existing in "${CLIENTS[@]+"${CLIENTS[@]}"}"; do
    if [[ "${existing}" == "${client}" ]]; then
      return 0
    fi
  done
  CLIENTS+=("${client}")
}

detect_os() {
  local sys
  sys="$(uname -s 2>/dev/null || echo Linux)"
  case "${sys}" in
    MINGW*|MSYS*|CYGWIN*)
      echo "windows"
      ;;
    Darwin*)
      echo "macos"
      ;;
    *)
      echo "linux"
      ;;
  esac
}

windows_roaming_appdata() {
  if [[ -n "${APPDATA:-}" ]] && command -v cygpath >/dev/null 2>&1; then
    cygpath -u "${APPDATA}"
  else
    printf '%s/AppData/Roaming\n' "${HOME}"
  fi
}

client_default_mode() {
  local client="$1"
  if [[ -n "${MODE}" ]]; then
    echo "${MODE}"
    return 0
  fi
  if supports_plugin_mode "${client}"; then
    echo "plugin"
  else
    echo "config"
  fi
}

client_plugin_dir() {
  local client="$1"
  case "${client}" in
    antigravity)
      printf '%s/.gemini/config/plugins/%s\n' "${HOME}" "${PLUGIN_DIR_NAME}"
      ;;
    claude-code)
      printf '%s/.claude/plugins/%s\n' "${HOME}" "${PLUGIN_DIR_NAME}"
      ;;
    *)
      die "Client ${client} does not support plugin mode"
      ;;
  esac
}

client_config_path() {
  local client="$1"
  local os_kind="$2"
  local cfg_base
  case "${client}" in
    antigravity)
      printf '%s/.gemini/config/mcp_config.json\n' "${HOME}"
      ;;
    claude-code)
      printf '%s/.claude.json\n' "${HOME}"
      ;;
    cursor)
      printf '%s/.cursor/mcp.json\n' "${HOME}"
      ;;
    windsurf)
      printf '%s/.codeium/windsurf/mcp_config.json\n' "${HOME}"
      ;;
    claude-desktop)
      case "${os_kind}" in
        windows)
          cfg_base="$(windows_roaming_appdata)"
          printf '%s/Claude/claude_desktop_config.json\n' "${cfg_base}"
          ;;
        macos)
          printf '%s/Library/Application Support/Claude/claude_desktop_config.json\n' "${HOME}"
          ;;
        *)
          cfg_base="${XDG_CONFIG_HOME:-${HOME}/.config}"
          printf '%s/Claude/claude_desktop_config.json\n' "${cfg_base}"
          ;;
      esac
      ;;
    gemini-cli)
      printf '%s/.gemini/settings.json\n' "${HOME}"
      ;;
    vscode)
      case "${os_kind}" in
        windows)
          cfg_base="$(windows_roaming_appdata)"
          printf '%s/Code/User/mcp.json\n' "${cfg_base}"
          ;;
        macos)
          printf '%s/Library/Application Support/Code/User/mcp.json\n' "${HOME}"
          ;;
        *)
          cfg_base="${XDG_CONFIG_HOME:-${HOME}/.config}"
          printf '%s/Code/User/mcp.json\n' "${cfg_base}"
          ;;
      esac
      ;;
    codex)
      printf '%s/.codex/config.toml\n' "${HOME}"
      ;;
    *)
      die "Unknown client: ${client}"
      ;;
  esac
}

client_config_format() {
  local client="$1"
  case "${client}" in
    vscode) echo "servers" ;;
    codex) echo "toml" ;;
    *) echo "mcpServers" ;;
  esac
}

client_detected() {
  local client="$1"
  local os_kind="$2"
  local cfg_base
  case "${client}" in
    antigravity)
      [[ -d "${HOME}/.gemini/config" ]]
      ;;
    claude-code)
      [[ -d "${HOME}/.claude" || -f "${HOME}/.claude.json" ]]
      ;;
    cursor)
      [[ -d "${HOME}/.cursor" ]]
      ;;
    windsurf)
      [[ -d "${HOME}/.codeium/windsurf" ]]
      ;;
    claude-desktop)
      case "${os_kind}" in
        windows)
          cfg_base="$(windows_roaming_appdata)"
          [[ -d "${cfg_base}/Claude" ]]
          ;;
        macos)
          [[ -d "${HOME}/Library/Application Support/Claude" ]]
          ;;
        *)
          cfg_base="${XDG_CONFIG_HOME:-${HOME}/.config}"
          [[ -d "${cfg_base}/Claude" ]]
          ;;
      esac
      ;;
    gemini-cli)
      [[ -f "${HOME}/.gemini/settings.json" ]]
      ;;
    vscode)
      case "${os_kind}" in
        windows)
          cfg_base="$(windows_roaming_appdata)"
          [[ -d "${cfg_base}/Code/User" ]]
          ;;
        macos)
          [[ -d "${HOME}/Library/Application Support/Code/User" ]]
          ;;
        *)
          cfg_base="${XDG_CONFIG_HOME:-${HOME}/.config}"
          [[ -d "${cfg_base}/Code/User" ]]
          ;;
      esac
      ;;
    codex)
      [[ -d "${HOME}/.codex" ]]
      ;;
    *)
      return 1
      ;;
  esac
}

resolve_server_name() {
  local client="$1"
  local mode="$2"
  if [[ "${SERVER_NAME_EXPLICIT}" -eq 1 ]]; then
    echo "${SERVER_NAME}"
  elif [[ "${client}" == "antigravity" && "${mode}" == "plugin" ]]; then
    echo "${ANTIGRAVITY_PLUGIN_SERVER_NAME}"
  else
    echo "${DEFAULT_SERVER_NAME}"
  fi
}

json_escape() {
  local s="$1"
  local out=""
  local i char hex
  local len=${#s}
  for (( i=0; i<len; i++ )); do
    char="${s:i:1}"
    case "${char}" in
      '\') out+='\\' ;;
      '"') out+='\"' ;;
      $'\b') out+='\b' ;;
      $'\f') out+='\f' ;;
      $'\n') out+='\n' ;;
      $'\r') out+='\r' ;;
      $'\t') out+='\t' ;;
      *)
        printf -v hex '%d' "'${char}" 2>/dev/null || hex=32
        if (( hex >= 0 && hex < 32 )); then
          printf -v char '\\u%04x' "${hex}"
        fi
        out+="${char}"
        ;;
    esac
  done
  printf '"%s"' "${out}"
}

toml_escape() {
  local s="$1"
  local out=""
  local i char hex
  local len=${#s}
  for (( i=0; i<len; i++ )); do
    char="${s:i:1}"
    case "${char}" in
      '\') out+='\\' ;;
      '"') out+='\"' ;;
      $'\b') out+='\b' ;;
      $'\f') out+='\f' ;;
      $'\n') out+='\n' ;;
      $'\r') out+='\r' ;;
      $'\t') out+='\t' ;;
      *)
        printf -v hex '%d' "'${char}" 2>/dev/null || hex=32
        if (( hex >= 0 && hex < 32 )); then
          printf -v char '\\u%04x' "${hex}"
        fi
        out+="${char}"
        ;;
    esac
  done
  printf '"%s"' "${out}"
}

toml_key() {
  local k="$1"
  if [[ -n "${k}" && "${k}" =~ ^[A-Za-z0-9_-]+$ ]]; then
    printf '%s' "${k}"
  else
    toml_escape "${k}"
  fi
}

build_command_payload() {
  local resolved_transport="$1"
  local -a mcp_args=("${MCP_BINARY}")
  if [[ "${READ_ONLY}" -eq 1 ]]; then
    mcp_args+=("--ro")
  elif [[ "${READ_WRITE}" -eq 1 ]]; then
    mcp_args+=("--rw")
  fi
  if [[ -n "${HOLDER_PREFIX}" ]]; then
    mcp_args+=("--holder-prefix" "${HOLDER_PREFIX}")
  fi

  CMD_BIN=""
  CMD_ARGS=()
  case "${resolved_transport}" in
    wsl)
      CMD_BIN="wsl.exe"
      if [[ -n "${WSL_DISTRO}" ]]; then
        CMD_ARGS+=("-d" "${WSL_DISTRO}")
      fi
      CMD_ARGS+=("-e" "docker" "exec" "-i" "${CONTAINER}" "${mcp_args[@]}")
      ;;
    docker)
      CMD_BIN="docker"
      CMD_ARGS+=("exec" "-i" "${CONTAINER}" "${mcp_args[@]}")
      ;;
    ssh)
      CMD_BIN="ssh"
      CMD_ARGS+=("-T")
      if [[ -n "${SSH_PORT}" ]]; then
        CMD_ARGS+=("-p" "${SSH_PORT}")
      fi
      CMD_ARGS+=("${SSH_TARGET}" "docker" "exec" "-i" "${CONTAINER}" "${mcp_args[@]}")
      ;;
    *)
      die "Internal error: unexpected transport ${resolved_transport}"
      ;;
  esac
}

json_args_array() {
  local out="["
  local first=1
  local a
  for a in "${CMD_ARGS[@]}"; do
    if [[ "${first}" -eq 0 ]]; then
      out+=", "
    fi
    first=0
    out+="$(json_escape "${a}")"
  done
  out+="]"
  printf '%s' "${out}"
}

toml_args_array() {
  local out="["
  local first=1
  local a
  for a in "${CMD_ARGS[@]}"; do
    if [[ "${first}" -eq 0 ]]; then
      out+=", "
    fi
    first=0
    out+="$(toml_escape "${a}")"
  done
  out+="]"
  printf '%s' "${out}"
}

render_server_entry_json() {
  local fmt="$1"
  local cmd_q args_q
  cmd_q="$(json_escape "${CMD_BIN}")"
  args_q="$(json_args_array)"
  if [[ "${fmt}" == "servers" ]]; then
    printf '{"type": "stdio", "command": %s, "args": %s}' "${cmd_q}" "${args_q}"
  else
    printf '{"command": %s, "args": %s}' "${cmd_q}" "${args_q}"
  fi
}

render_config_snippet() {
  local fmt="$1"
  local server_name="$2"
  local cmd_q args_q sn_q
  cmd_q="$(json_escape "${CMD_BIN}")"
  args_q="$(json_args_array)"
  sn_q="$(json_escape "${server_name}")"

  case "${fmt}" in
    servers)
      cat <<EOF
{
  "servers": {
    ${sn_q}: {
      "type": "stdio",
      "command": ${cmd_q},
      "args": ${args_q}
    }
  }
}
EOF
      ;;
    mcpServers|json)
      cat <<EOF
{
  "mcpServers": {
    ${sn_q}: {
      "command": ${cmd_q},
      "args": ${args_q}
    }
  }
}
EOF
      ;;
    toml)
      local tk cmd_t args_t
      tk="$(toml_key "${server_name}")"
      cmd_t="$(toml_escape "${CMD_BIN}")"
      args_t="$(toml_args_array)"
      cat <<EOF
[mcp_servers.${tk}]
command = ${cmd_t}
args = ${args_t}
EOF
      ;;
    *)
      die "Unsupported format: ${fmt}"
      ;;
  esac
}

render_antigravity_plugin_json() {
  cat <<EOF
{
  "name": "agent-devcontainers-orchestrator",
  "displayName": "Agent Devcontainers Orchestrator",
  "version": "${VERSION}",
  "description": "Isolated devcontainer slot pool orchestrator and security sandbox MCP server",
  "mcpServers": "./mcp_config.json"
}
EOF
}

render_claude_plugin_json() {
  cat <<EOF
{
  "name": "agent-devcontainers-orchestrator",
  "version": "${VERSION}",
  "description": "Isolated devcontainer slot pool orchestrator and security sandbox MCP server"
}
EOF
}

render_plugin_bundle_print() {
  local client="$1"
  local server_name="$2"
  local cmd_q args_q sn_q
  cmd_q="$(json_escape "${CMD_BIN}")"
  args_q="$(json_args_array)"
  sn_q="$(json_escape "${server_name}")"

  if [[ "${client}" == "claude-code" ]]; then
    cat <<EOF
{
  ".claude-plugin/plugin.json": {
    "name": "agent-devcontainers-orchestrator",
    "version": "${VERSION}",
    "description": "Isolated devcontainer slot pool orchestrator and security sandbox MCP server"
  },
  ".mcp.json": {
    "mcpServers": {
      ${sn_q}: {
        "command": ${cmd_q},
        "args": ${args_q}
      }
    }
  }
}
EOF
  else
    cat <<EOF
{
  "plugin.json": {
    "name": "agent-devcontainers-orchestrator",
    "displayName": "Agent Devcontainers Orchestrator",
    "version": "${VERSION}",
    "description": "Isolated devcontainer slot pool orchestrator and security sandbox MCP server",
    "mcpServers": "./mcp_config.json"
  },
  "mcp_config.json": {
    "mcpServers": {
      ${sn_q}: {
        "command": ${cmd_q},
        "args": ${args_q}
      }
    }
  }
}
EOF
  fi
}

has_python3() {
  command -v python3 >/dev/null 2>&1 || return 1
  python3 -c 'import json' >/dev/null 2>&1
}

has_jq() {
  command -v jq >/dev/null 2>&1 || return 1
  jq -n '{}' >/dev/null 2>&1
}

atomic_write_string() {
  local target_file="$1"
  local content="$2"
  local create_backup="${3:-1}"
  local file_mode="${4:-}"
  local parent_dir tmp_file

  parent_dir="$(dirname "${target_file}")"
  mkdir -p "${parent_dir}"

  if [[ "${create_backup}" -eq 1 && -e "${target_file}" ]]; then
    cp -f "${target_file}" "${target_file}.bak"
  fi

  tmp_file="$(mktemp "${parent_dir}/.install-mcp.XXXXXX")"
  if ! printf '%s\n' "${content}" > "${tmp_file}"; then
    rm -f "${tmp_file}"
    die "Failed writing temporary file for ${target_file}"
  fi
  if [[ -n "${file_mode}" ]]; then
    chmod "${file_mode}" "${tmp_file}" || true
  fi
  if ! mv -f "${tmp_file}" "${target_file}"; then
    rm -f "${tmp_file}"
    die "Failed replacing ${target_file}"
  fi
}

atomic_write_file_from_stdin() {
  local target_file="$1"
  local create_backup="${2:-1}"
  local parent_dir tmp_file

  parent_dir="$(dirname "${target_file}")"
  mkdir -p "${parent_dir}"

  if [[ "${create_backup}" -eq 1 && -e "${target_file}" ]]; then
    cp -f "${target_file}" "${target_file}.bak"
  fi

  tmp_file="$(mktemp "${parent_dir}/.install-mcp.XXXXXX")"
  if ! cat > "${tmp_file}"; then
    rm -f "${tmp_file}"
    die "Failed writing temporary file for ${target_file}"
  fi
  if ! mv -f "${tmp_file}" "${target_file}"; then
    rm -f "${tmp_file}"
    die "Failed replacing ${target_file}"
  fi
}

is_file_empty_or_whitespace() {
  local path="$1"
  [[ ! -s "${path}" ]] && return 0
  [[ -z "$(tr -d '[:space:]' < "${path}")" ]]
}

python_json_helper() {
  local action="$1"
  local target_file="$2"
  local root_key="$3"
  local server_name="$4"
  local payload_json="$5"
  local remove_legacy="$6"

  python3 - "$action" "$target_file" "$root_key" "$server_name" "$payload_json" "$remove_legacy" <<'PY'
import json
import os
import sys

action, target_file, root_key, server_name, payload_json, remove_legacy_s = sys.argv[1:7]
remove_legacy = remove_legacy_s == "1"

if os.path.exists(target_file):
    with open(target_file, "r", encoding="utf-8") as f:
        raw = f.read()
else:
    raw = ""

if raw.strip() == "":
    data = {}
else:
    try:
        data = json.loads(raw)
    except Exception as exc:
        print(f"ERROR: Invalid JSON in {target_file}: {exc}", file=sys.stderr)
        sys.exit(1)

if not isinstance(data, dict):
    print(f"ERROR: JSON root must be an object in {target_file}", file=sys.stderr)
    sys.exit(1)

if root_key in data and not isinstance(data[root_key], dict):
    print(f"ERROR: JSON key '{root_key}' must be an object in {target_file}", file=sys.stderr)
    sys.exit(1)

if action == "validate":
    sys.exit(0)

if action == "uninstall":
    changed = False
    section = data.get(root_key)
    if isinstance(section, dict):
        if server_name in section:
            del section[server_name]
            changed = True
        if remove_legacy and "agent-mcp" in section:
            del section["agent-mcp"]
            changed = True
    if not changed:
        sys.exit(2)
    out = json.dumps(data, indent=2, ensure_ascii=False)
    sys.stdout.write(out)
    sys.exit(0)

if action == "merge":
    payload = json.loads(payload_json)
    section = data.get(root_key)
    if section is None:
        section = {}
        data[root_key] = section
    section[server_name] = payload
    if remove_legacy and server_name != "agent-mcp" and "agent-mcp" in section:
        del section["agent-mcp"]
    out = json.dumps(data, indent=2, ensure_ascii=False)
    sys.stdout.write(out)
    sys.exit(0)

print(f"ERROR: Unknown JSON action: {action}", file=sys.stderr)
sys.exit(1)
PY
}

jq_json_helper() {
  local action="$1"
  local target_file="$2"
  local root_key="$3"
  local server_name="$4"
  local payload_json="$5"
  local remove_legacy="$6"

  local input_json
  if [[ ! -e "${target_file}" ]] || is_file_empty_or_whitespace "${target_file}"; then
    input_json="{}"
  else
    input_json="$(cat "${target_file}")"
  fi

  local validate_filter
  validate_filter='
    if type != "object" then error("root must be a JSON object") else . end
    | if (has($rk) and (.[$rk] | type != "object")) then error("root key must be a JSON object") else . end
  '

  if ! printf '%s\n' "${input_json}" | jq -e --arg rk "${root_key}" "${validate_filter}" >/dev/null 2>&1; then
    printf 'ERROR: Invalid JSON or non-object root/%s in %s\n' "${root_key}" "${target_file}" >&2
    return 1
  fi

  if [[ "${action}" == "validate" ]]; then
    return 0
  fi

  if [[ "${action}" == "uninstall" ]]; then
    local has_key
    has_key="$(printf '%s\n' "${input_json}" | jq -r \
      --arg rk "${root_key}" \
      --arg sn "${server_name}" \
      --arg rl "${remove_legacy}" \
      'if (.[$rk] | type == "object") and ((.[$rk] | has($sn)) or ($rl == "1" and (.[$rk] | has("agent-mcp")))) then "1" else "0" end' | tr -d '\r')"
    if [[ "${has_key}" != "1" ]]; then
      return 2
    fi
    printf '%s\n' "${input_json}" | jq \
      --arg rk "${root_key}" \
      --arg sn "${server_name}" \
      --arg rl "${remove_legacy}" \
      '.[$rk] |= (del(.[$sn]) | if $rl == "1" then del(.["agent-mcp"]) else . end)' | tr -d '\r'
    return 0
  fi

  if [[ "${action}" == "merge" ]]; then
    printf '%s\n' "${input_json}" | jq \
      --arg rk "${root_key}" \
      --arg sn "${server_name}" \
      --arg rl "${remove_legacy}" \
      --argjson payload "${payload_json}" \
      '.[$rk] = ((.[$rk] // {}) + {($sn): $payload})
       | if $rl == "1" and $sn != "agent-mcp" and (.[$rk] | has("agent-mcp")) then .[$rk] |= del(.["agent-mcp"]) else . end' | tr -d '\r'
    return 0
  fi

  die "Unknown jq action: ${action}"
}

python_toml_helper() {
  local action="$1"
  local target_file="$2"
  local server_name="$3"
  local cmd_bin="$4"
  local remove_legacy="$5"
  shift 5
  local -a cmd_args=("$@")

  python3 - "$action" "$target_file" "$server_name" "$cmd_bin" "$remove_legacy" "${cmd_args[@]}" <<'PY'
import os
import re
import sys

action = sys.argv[1]
target_file = sys.argv[2]
server_name = sys.argv[3]
cmd_bin = sys.argv[4]
remove_legacy = sys.argv[5] == "1"
cmd_args = sys.argv[6:]

BARE_KEY_RE = re.compile(r"^[A-Za-z0-9_-]+$")


class TomlError(ValueError):
    pass


class FallbackTomlParser:
    def __init__(self, text: str):
        self.s = text
        self.n = len(text)
        self.i = 0

    def parse(self) -> dict:
        root: dict = {}
        defined_tables = set()
        array_tables = set()
        implicit_tables = set()
        current_table = root
        current_path: tuple = ()

        while True:
            self._skip_ws_and_comments(allow_newlines=True)
            if self.i >= self.n:
                break
            ch = self.s[self.i]
            if ch == "[":
                is_aot = self.i + 1 < self.n and self.s[self.i + 1] == "["
                if is_aot:
                    self.i += 2
                else:
                    self.i += 1
                self._skip_ws_only()
                path = self._parse_key_path()
                self._skip_ws_only()
                if is_aot:
                    if not self.s.startswith("]]", self.i):
                        raise TomlError("Expected ']]' to close array of tables header")
                    self.i += 2
                else:
                    if self.i >= self.n or self.s[self.i] != "]":
                        raise TomlError("Expected ']' to close table header")
                    self.i += 1
                self._expect_line_end()

                tpath = tuple(path)
                if is_aot:
                    parent = self._ensure_table_path(root, tpath[:-1], defined_tables, array_tables, implicit_tables, for_aot=True)
                    last = tpath[-1]
                    existing = parent.get(last)
                    if existing is None:
                        parent[last] = []
                        array_tables.add(tpath)
                    elif tpath not in array_tables or not isinstance(existing, list):
                        raise TomlError(f"Cannot redefine {'.'.join(tpath)} as array of tables")
                    new_elem: dict = {}
                    parent[last].append(new_elem)
                    # Clear child defined_tables for new array element
                    defined_tables = {p for p in defined_tables if not (len(p) > len(tpath) and p[:len(tpath)] == tpath)}
                    implicit_tables = {p for p in implicit_tables if not (len(p) > len(tpath) and p[:len(tpath)] == tpath)}
                    current_table = new_elem
                    current_path = tpath
                else:
                    if tpath in defined_tables or tpath in array_tables:
                        raise TomlError(f"Duplicate table [{'.'.join(tpath)}]")
                    if tpath in implicit_tables:
                        implicit_tables.remove(tpath)
                    tbl = self._ensure_table_path(root, tpath, defined_tables, array_tables, implicit_tables, for_aot=False)
                    defined_tables.add(tpath)
                    current_table = tbl
                    current_path = tpath
            else:
                path = self._parse_key_path()
                self._skip_ws_only()
                if self.i >= self.n or self.s[self.i] != "=":
                    raise TomlError("Expected '=' after key")
                self.i += 1
                self._skip_ws_only()
                val = self._parse_value()
                self._expect_line_end()
                self._assign_dotted_key(current_table, path, val, current_path, defined_tables, implicit_tables)
        return root

    def _ensure_table_path(self, root, tpath, defined_tables, array_tables, implicit_tables, for_aot=False):
        cur = root
        prefix = ()
        for part in tpath:
            prefix = prefix + (part,)
            if part not in cur:
                cur[part] = {}
                implicit_tables.add(prefix)
                cur = cur[part]
            else:
                nxt = cur[part]
                if isinstance(nxt, list) and prefix in array_tables:
                    cur = nxt[-1]
                elif isinstance(nxt, dict):
                    cur = nxt
                else:
                    raise TomlError(f"Key '{'.'.join(prefix)}' is not a table")
        return cur

    def _assign_dotted_key(self, table, path, val, current_path, defined_tables, implicit_tables):
        cur = table
        prefix = current_path
        for part in path[:-1]:
            prefix = prefix + (part,)
            if prefix in defined_tables:
                raise TomlError(f"Cannot add dotted key to already-defined table [{'.'.join(prefix)}]")
            if part not in cur:
                cur[part] = {}
                implicit_tables.add(prefix)
            elif not isinstance(cur[part], dict):
                raise TomlError(f"Key '{part}' is not a table")
            cur = cur[part]
        leaf = path[-1]
        if leaf in cur:
            raise TomlError(f"Duplicate key '{'.'.join(path)}'")
        cur[leaf] = val

    def _skip_ws_only(self):
        while self.i < self.n and self.s[self.i] in (" ", "\t"):
            self.i += 1

    def _skip_ws_and_comments(self, allow_newlines: bool):
        while self.i < self.n:
            ch = self.s[self.i]
            if ch in (" ", "\t"):
                self.i += 1
            elif allow_newlines and ch in ("\r", "\n"):
                self.i += 1
            elif ch == "#":
                while self.i < self.n and self.s[self.i] not in ("\r", "\n"):
                    c = self.s[self.i]
                    if ord(c) < 0x20 and c != "\t":
                        raise TomlError("Invalid control character in comment")
                    self.i += 1
            else:
                break

    def _expect_line_end(self):
        self._skip_ws_only()
        if self.i < self.n and self.s[self.i] == "#":
            while self.i < self.n and self.s[self.i] not in ("\r", "\n"):
                self.i += 1
        if self.i >= self.n:
            return
        if self.s[self.i] == "\r":
            self.i += 1
            if self.i < self.n and self.s[self.i] == "\n":
                self.i += 1
            return
        if self.s[self.i] == "\n":
            self.i += 1
            return
        raise TomlError(f"Unexpected trailing token near: {self.s[self.i:self.i+20]!r}")

    def _parse_key_path(self) -> list:
        parts = [self._parse_single_key()]
        while True:
            self._skip_ws_only()
            if self.i < self.n and self.s[self.i] == ".":
                self.i += 1
                self._skip_ws_only()
                parts.append(self._parse_single_key())
            else:
                break
        return parts

    def _parse_single_key(self) -> str:
        if self.i >= self.n:
            raise TomlError("Unexpected end of input while parsing key")
        ch = self.s[self.i]
        if ch == '"':
            if self.s.startswith('"""', self.i):
                raise TomlError("Multiline strings are not allowed as keys")
            return self._parse_basic_string()
        if ch == "'":
            if self.s.startswith("'''", self.i):
                raise TomlError("Multiline strings are not allowed as keys")
            return self._parse_literal_string()
        start = self.i
        while self.i < self.n and (self.s[self.i].isalnum() or self.s[self.i] in ("_", "-")):
            self.i += 1
        if self.i == start:
            raise TomlError(f"Invalid key near: {self.s[self.i:self.i+20]!r}")
        return self.s[start:self.i]

    def _parse_value(self):
        if self.i >= self.n:
            raise TomlError("Expected value")
        ch = self.s[self.i]
        if ch == '"':
            if self.s.startswith('"""', self.i):
                return self._parse_ml_basic_string()
            return self._parse_basic_string()
        if ch == "'":
            if self.s.startswith("'''", self.i):
                return self._parse_ml_literal_string()
            return self._parse_literal_string()
        if ch == "[":
            return self._parse_array()
        if ch == "{":
            return self._parse_inline_table()
        # Bare value token up to delimiter
        start = self.i
        while self.i < self.n and self.s[self.i] not in (" ", "\t", "\r", "\n", "#", ",", "]", "}"):
            self.i += 1
        token = self.s[start:self.i]
        if not token:
            raise TomlError("Missing value")
        if token == "true":
            return True
        if token == "false":
            return False
        if re.fullmatch(r"[+-]?(inf|nan)", token):
            return float(token)
        if re.fullmatch(r"0x[0-9A-Fa-f](?:_?[0-9A-Fa-f])*", token):
            return int(token.replace("_", ""), 16)
        if re.fullmatch(r"0o[0-7](?:_?[0-7])*", token):
            return int(token.replace("_", ""), 8)
        if re.fullmatch(r"0b[01](?:_?[01])*", token):
            return int(token.replace("_", ""), 2)
        if re.fullmatch(r"[+-]?(?:0|[1-9](?:_?[0-9])*)", token):
            return int(token.replace("_", ""))
        if re.fullmatch(r"[+-]?(?:0|[1-9](?:_?[0-9])*)(?:\.[0-9](?:_?[0-9])*(?:[eE][+-]?[0-9](?:_?[0-9])*)?|[eE][+-]?[0-9](?:_?[0-9])*)", token):
            return float(token.replace("_", ""))
        # Date / datetime / time
        if re.fullmatch(r"\d{4}-\d{2}-\d{2}(?:[Tt ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})?)?", token) or re.fullmatch(r"\d{2}:\d{2}:\d{2}(?:\.\d+)?", token):
            if self.i < self.n and self.s[self.i] == " " and re.fullmatch(r"\d{4}-\d{2}-\d{2}", token):
                # Support space-separated local/offset datetime
                save = self.i
                self.i += 1
                t_start = self.i
                while self.i < self.n and self.s[self.i] not in (" ", "\t", "\r", "\n", "#", ",", "]", "}"):
                    self.i += 1
                t_part = self.s[t_start:self.i]
                if re.fullmatch(r"\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})?", t_part):
                    return f"{token} {t_part}"
                self.i = save
            return token
        raise TomlError(f"Invalid TOML value: {token!r}")

    def _parse_basic_string(self) -> str:
        self.i += 1
        out = []
        while self.i < self.n:
            ch = self.s[self.i]
            if ch == '"':
                self.i += 1
                return "".join(out)
            if ch in ("\r", "\n"):
                raise TomlError("Unclosed basic string")
            if ch == "\\":
                out.append(self._parse_escape(multiline=False))
            else:
                if ord(ch) < 0x20 and ch != "\t":
                    raise TomlError("Invalid control character in string")
                out.append(ch)
                self.i += 1
        raise TomlError("Unclosed basic string")

    def _parse_ml_basic_string(self) -> str:
        self.i += 3
        if self.i < self.n and self.s[self.i] == "\r":
            self.i += 1
        if self.i < self.n and self.s[self.i] == "\n":
            self.i += 1
        out = []
        while self.i < self.n:
            if self.s.startswith('"""', self.i):
                quotes = 0
                while self.i < self.n and self.s[self.i] == '"' and quotes < 5:
                    self.i += 1
                    quotes += 1
                if quotes > 3:
                    out.append('"' * (quotes - 3))
                return "".join(out)
            ch = self.s[self.i]
            if ch == "\\":
                out.append(self._parse_escape(multiline=True))
            else:
                if ord(ch) < 0x20 and ch not in ("\t", "\n", "\r"):
                    raise TomlError("Invalid control character in multiline string")
                out.append(ch)
                self.i += 1
        raise TomlError("Unclosed multiline basic string")

    def _parse_escape(self, multiline: bool) -> str:
        self.i += 1
        if self.i >= self.n:
            raise TomlError("Trailing backslash in string")
        ch = self.s[self.i]
        escapes = {
            "b": "\b",
            "t": "\t",
            "n": "\n",
            "f": "\f",
            "r": "\r",
            '"': '"',
            "\\": "\\",
        }
        if ch in escapes:
            self.i += 1
            return escapes[ch]
        if ch == "u":
            self.i += 1
            hex_s = self.s[self.i:self.i + 4]
            if len(hex_s) < 4 or not re.fullmatch(r"[0-9A-Fa-f]{4}", hex_s):
                raise TomlError("Invalid \\u escape")
            self.i += 4
            return chr(int(hex_s, 16))
        if ch == "U":
            self.i += 1
            hex_s = self.s[self.i:self.i + 8]
            if len(hex_s) < 8 or not re.fullmatch(r"[0-9A-Fa-f]{8}", hex_s):
                raise TomlError("Invalid \\U escape")
            self.i += 8
            return chr(int(hex_s, 16))
        if multiline and ch in (" ", "\t", "\r", "\n"):
            # Line-ending backslash trims whitespace and newlines
            saw_nl = False
            while self.i < self.n and self.s[self.i] in (" ", "\t", "\r", "\n"):
                if self.s[self.i] in ("\r", "\n"):
                    saw_nl = True
                self.i += 1
            if not saw_nl:
                raise TomlError("Invalid escape in multiline string")
            return ""
        raise TomlError(f"Invalid escape sequence: \\{ch}")

    def _parse_literal_string(self) -> str:
        self.i += 1
        start = self.i
        while self.i < self.n:
            ch = self.s[self.i]
            if ch == "'":
                val = self.s[start:self.i]
                self.i += 1
                return val
            if ch in ("\r", "\n"):
                raise TomlError("Unclosed literal string")
            if ord(ch) < 0x20 and ch != "\t":
                raise TomlError("Invalid control character in literal string")
            self.i += 1
        raise TomlError("Unclosed literal string")

    def _parse_ml_literal_string(self) -> str:
        self.i += 3
        if self.i < self.n and self.s[self.i] == "\r":
            self.i += 1
        if self.i < self.n and self.s[self.i] == "\n":
            self.i += 1
        start = self.i
        while self.i < self.n:
            if self.s.startswith("'''", self.i):
                val = self.s[start:self.i]
                quotes = 0
                while self.i < self.n and self.s[self.i] == "'" and quotes < 5:
                    self.i += 1
                    quotes += 1
                if quotes > 3:
                    val += "'" * (quotes - 3)
                return val
            ch = self.s[self.i]
            if ord(ch) < 0x20 and ch not in ("\t", "\n", "\r"):
                raise TomlError("Invalid control character in multiline literal string")
            self.i += 1
        raise TomlError("Unclosed multiline literal string")

    def _parse_array(self) -> list:
        self.i += 1
        arr = []
        while True:
            self._skip_ws_and_comments(allow_newlines=True)
            if self.i >= self.n:
                raise TomlError("Unclosed array")
            if self.s[self.i] == "]":
                self.i += 1
                return arr
            arr.append(self._parse_value())
            self._skip_ws_and_comments(allow_newlines=True)
            if self.i >= self.n:
                raise TomlError("Unclosed array")
            if self.s[self.i] == ",":
                self.i += 1
            elif self.s[self.i] == "]":
                self.i += 1
                return arr
            else:
                raise TomlError("Expected ',' or ']' in array")

    def _parse_inline_table(self) -> dict:
        self.i += 1
        tbl: dict = {}
        self._skip_ws_only()
        if self.i < self.n and self.s[self.i] == "}":
            self.i += 1
            return tbl
        while True:
            self._skip_ws_only()
            path = self._parse_key_path()
            self._skip_ws_only()
            if self.i >= self.n or self.s[self.i] != "=":
                raise TomlError("Expected '=' in inline table")
            self.i += 1
            self._skip_ws_only()
            val = self._parse_value()
            self._assign_dotted_key(tbl, path, val, (), set(), set())
            self._skip_ws_only()
            if self.i >= self.n:
                raise TomlError("Unclosed inline table")
            if self.s[self.i] == ",":
                self.i += 1
            elif self.s[self.i] == "}":
                self.i += 1
                return tbl
            else:
                raise TomlError("Expected ',' or '}' in inline table")


def parse_toml_strict(text: str) -> dict:
    if sys.version_info >= (3, 11):
        import tomllib
        return tomllib.loads(text)
    return FallbackTomlParser(text).parse()


def toml_escape_str(val: str) -> str:
    out = []
    for ch in val:
        code = ord(ch)
        if ch == "\\":
            out.append("\\\\")
        elif ch == '"':
            out.append('\\"')
        elif ch == "\b":
            out.append("\\b")
        elif ch == "\t":
            out.append("\\t")
        elif ch == "\n":
            out.append("\\n")
        elif ch == "\f":
            out.append("\\f")
        elif ch == "\r":
            out.append("\\r")
        elif code < 0x20 or code == 0x7F:
            out.append(f"\\u{code:04x}")
        else:
            out.append(ch)
    return '"' + "".join(out) + '"'


def format_toml_key(k: str) -> str:
    if k and BARE_KEY_RE.match(k):
        return k
    return toml_escape_str(k)


def parse_header_key_path(header_inner: str):
    p = FallbackTomlParser(header_inner)
    p._skip_ws_only()
    path = p._parse_key_path()
    p._skip_ws_only()
    if p.i < p.n:
        raise TomlError("Unexpected tokens in header")
    return path


def parse_statement_key_path(line: str):
    p = FallbackTomlParser(line)
    p._skip_ws_only()
    if p.i >= p.n or p.s[p.i] in ("#", "["):
        return None
    path = p._parse_key_path()
    p._skip_ws_only()
    if p.i < p.n and p.s[p.i] == "=":
        return path
    return None


def scan_line_state(line: str, state: dict):
    """Update multi-line string and bracket/brace nesting state across one line."""
    i = 0
    n = len(line)
    while i < n:
        ml = state["ml"]
        if ml == '"""':
            if line.startswith('"""', i):
                i += 3
                while i < n and line[i] == '"':
                    i += 1
                state["ml"] = None
                continue
            if line[i] == "\\":
                i += 2
                continue
            i += 1
            continue
        if ml == "'''":
            if line.startswith("'''", i):
                i += 3
                while i < n and line[i] == "'":
                    i += 1
                state["ml"] = None
                continue
            i += 1
            continue

        ch = line[i]
        if ch == "#":
            break
        if line.startswith('"""', i):
            state["ml"] = '"""'
            i += 3
            continue
        if line.startswith("'''", i):
            state["ml"] = "'''"
            i += 3
            continue
        if ch == '"':
            i += 1
            while i < n:
                if line[i] == "\\":
                    i += 2
                    continue
                if line[i] == '"':
                    i += 1
                    break
                i += 1
            continue
        if ch == "'":
            i += 1
            while i < n:
                if line[i] == "'":
                    i += 1
                    break
                i += 1
            continue
        if ch == "[":
            state["bracket"] += 1
        elif ch == "]" and state["bracket"] > 0:
            state["bracket"] -= 1
        elif ch == "{":
            state["brace"] += 1
        elif ch == "}" and state["brace"] > 0:
            state["brace"] -= 1
        i += 1


def extract_table_header(line: str):
    """If line is a top-level [table] header (not [[aot]]), return its key path, else None."""
    stripped = line.lstrip(" \t")
    if not stripped.startswith("[") or stripped.startswith("[["):
        return None
    # Walk to matching closing ']' outside quotes
    i = 1
    n = len(stripped)
    while i < n:
        ch = stripped[i]
        if ch == '"':
            i += 1
            while i < n:
                if stripped[i] == "\\":
                    i += 2
                    continue
                if stripped[i] == '"':
                    i += 1
                    break
                i += 1
            continue
        if ch == "'":
            i += 1
            while i < n:
                if stripped[i] == "'":
                    i += 1
                    break
                i += 1
            continue
        if ch == "]":
            inner = stripped[1:i]
            return parse_header_key_path(inner)
        i += 1
    return None


def remove_target_from_toml(text: str, target_keys: set):
    normalized = text.replace("\r\n", "\n").replace("\r", "\n")
    lines = normalized.split("\n")
    if lines and lines[-1] == "":
        lines = lines[:-1]

    out_lines = []
    state = {"ml": None, "bracket": 0, "brace": 0}
    current_section: list = []
    skip_section = False
    skip_stmt = False
    removed = False

    for line in lines:
        at_boundary = state["ml"] is None and state["bracket"] == 0 and state["brace"] == 0

        if at_boundary:
            skip_stmt = False
            stripped = line.lstrip(" \t")
            if stripped.startswith("["):
                if stripped.startswith("[["):
                    # Array-of-tables header starts a new non-target section
                    skip_section = False
                    current_section = []
                    out_lines.append(line)
                    scan_line_state(line, state)
                    continue
                header_path = extract_table_header(line)
                if header_path is not None:
                    current_section = header_path
                    if len(header_path) >= 2 and header_path[0] == "mcp_servers" and header_path[1] in target_keys:
                        skip_section = True
                        removed = True
                    else:
                        skip_section = False
                        out_lines.append(line)
                    scan_line_state(line, state)
                    continue

            if skip_section:
                scan_line_state(line, state)
                continue

            if stripped != "" and not stripped.startswith("#"):
                stmt_path = parse_statement_key_path(line)
                if stmt_path is not None:
                    if current_section == [] and len(stmt_path) >= 2 and stmt_path[0] == "mcp_servers" and stmt_path[1] in target_keys:
                        skip_stmt = True
                        removed = True
                    elif current_section == ["mcp_servers"] and len(stmt_path) >= 1 and stmt_path[0] in target_keys:
                        skip_stmt = True
                        removed = True

            if skip_stmt:
                scan_line_state(line, state)
                continue

            out_lines.append(line)
            scan_line_state(line, state)
        else:
            if not skip_section and not skip_stmt:
                out_lines.append(line)
            scan_line_state(line, state)

    while out_lines and out_lines[-1] == "":
        out_lines.pop()
    return ("\n".join(out_lines) + "\n") if out_lines else "", removed


if os.path.exists(target_file):
    with open(target_file, "r", encoding="utf-8") as f:
        raw = f.read()
else:
    raw = ""

if raw.strip() == "":
    parsed = {}
else:
    try:
        parsed = parse_toml_strict(raw)
    except Exception as exc:
        print(f"ERROR: Invalid TOML in {target_file}: {exc}", file=sys.stderr)
        sys.exit(1)

if not isinstance(parsed, dict) or ("mcp_servers" in parsed and not isinstance(parsed["mcp_servers"], dict)):
    print(f"ERROR: TOML key 'mcp_servers' must be a table in {target_file}", file=sys.stderr)
    sys.exit(1)

if action == "validate":
    sys.exit(0)

target_keys = {server_name}
if remove_legacy:
    target_keys.add("agent-mcp")

if action == "uninstall":
    if raw.strip() == "":
        sys.exit(2)
    cleaned, removed = remove_target_from_toml(raw, target_keys)
    if not removed:
        sys.exit(2)
    if cleaned:
        parse_toml_strict(cleaned)
    sys.stdout.write(cleaned.rstrip("\n"))
    sys.exit(0)

if action == "merge":
    if raw.strip() == "":
        cleaned = ""
    else:
        cleaned, _ = remove_target_from_toml(raw, target_keys)
    args_rendered = ", ".join(toml_escape_str(a) for a in cmd_args)
    section = (
        f"[mcp_servers.{format_toml_key(server_name)}]\n"
        f"command = {toml_escape_str(cmd_bin)}\n"
        f"args = [{args_rendered}]"
    )
    if cleaned:
        new_text = cleaned.rstrip("\n") + "\n\n" + section
    else:
        new_text = section
    parse_toml_strict(new_text + "\n")
    sys.stdout.write(new_text)
    sys.exit(0)

print(f"ERROR: Unknown TOML action: {action}", file=sys.stderr)
sys.exit(1)
PY
}

emit_manual_fallback() {
  local fmt="$1"
  local server_name="$2"
  local target_file="$3"
  printf '\nPaste the following snippet manually into %s:\n\n' "${target_file}"
  render_config_snippet "${fmt}" "${server_name}"
}

validate_json_file() {
  local target_file="$1"
  local root_key="$2"
  local server_name="$3"
  local fmt="$4"
  if has_python3; then
    python_json_helper "validate" "${target_file}" "${root_key}" "${server_name}" "{}" "0"
  elif has_jq; then
    jq_json_helper "validate" "${target_file}" "${root_key}" "${server_name}" "{}" "0"
  else
    printf 'ERROR: python3 or jq is required to parse %s\n' "${target_file}" >&2
    emit_manual_fallback "${fmt}" "${server_name}" "${target_file}"
    return 1
  fi
}

validate_toml_file() {
  local target_file="$1"
  local server_name="$2"
  if has_python3; then
    python_toml_helper "validate" "${target_file}" "${server_name}" "${CMD_BIN}" "0" "${CMD_ARGS[@]}"
  else
    printf 'ERROR: python3 is required to parse TOML file %s\n' "${target_file}" >&2
    emit_manual_fallback "toml" "${server_name}" "${target_file}"
    return 1
  fi
}

apply_json_merge() {
  local target_file="$1"
  local root_key="$2"
  local server_name="$3"
  local fmt="$4"
  local payload_json output rc

  payload_json="$(render_server_entry_json "${fmt}")"
  if has_python3; then
    output="$(python_json_helper "merge" "${target_file}" "${root_key}" "${server_name}" "${payload_json}" "${REMOVE_LEGACY}")"
    rc=$?
  elif has_jq; then
    output="$(jq_json_helper "merge" "${target_file}" "${root_key}" "${server_name}" "${payload_json}" "${REMOVE_LEGACY}")"
    rc=$?
  else
    printf 'ERROR: python3 or jq is required to update %s\n' "${target_file}" >&2
    emit_manual_fallback "${fmt}" "${server_name}" "${target_file}"
    return 1
  fi
  if [[ "${rc}" -ne 0 ]]; then
    return "${rc}"
  fi
  atomic_write_string "${target_file}" "${output}" 1
}

apply_json_uninstall() {
  local target_file="$1"
  local root_key="$2"
  local server_name="$3"
  local fmt="$4"
  local output rc

  if [[ ! -e "${target_file}" ]] || is_file_empty_or_whitespace "${target_file}"; then
    printf 'Nothing to remove in %s\n' "${target_file}"
    return 0
  fi

  if has_python3; then
    set +e
    output="$(python_json_helper "uninstall" "${target_file}" "${root_key}" "${server_name}" "{}" "${REMOVE_LEGACY}")"
    rc=$?
    set -e
  elif has_jq; then
    set +e
    output="$(jq_json_helper "uninstall" "${target_file}" "${root_key}" "${server_name}" "{}" "${REMOVE_LEGACY}")"
    rc=$?
    set -e
  else
    printf 'ERROR: python3 or jq is required to update %s\n' "${target_file}" >&2
    return 1
  fi

  if [[ "${rc}" -eq 2 ]]; then
    printf 'Key %s not present in %s (unchanged)\n' "${server_name}" "${target_file}"
    return 0
  elif [[ "${rc}" -ne 0 ]]; then
    return "${rc}"
  fi

  atomic_write_string "${target_file}" "${output}" 1
  printf 'Removed %s from %s\n' "${server_name}" "${target_file}"
}

apply_toml_merge() {
  local target_file="$1"
  local server_name="$2"
  local output rc

  if ! has_python3; then
    printf 'ERROR: python3 is required to update TOML file %s\n' "${target_file}" >&2
    emit_manual_fallback "toml" "${server_name}" "${target_file}"
    return 1
  fi

  output="$(python_toml_helper "merge" "${target_file}" "${server_name}" "${CMD_BIN}" "${REMOVE_LEGACY}" "${CMD_ARGS[@]}")"
  rc=$?
  if [[ "${rc}" -ne 0 ]]; then
    return "${rc}"
  fi
  atomic_write_string "${target_file}" "${output}" 1
}

apply_toml_uninstall() {
  local target_file="$1"
  local server_name="$2"
  local output rc

  if [[ ! -e "${target_file}" ]] || is_file_empty_or_whitespace "${target_file}"; then
    printf 'Nothing to remove in %s\n' "${target_file}"
    return 0
  fi

  if ! has_python3; then
    printf 'ERROR: python3 is required to update TOML file %s\n' "${target_file}" >&2
    return 1
  fi

  set +e
  output="$(python_toml_helper "uninstall" "${target_file}" "${server_name}" "${CMD_BIN}" "${REMOVE_LEGACY}" "${CMD_ARGS[@]}")"
  rc=$?
  set -e

  if [[ "${rc}" -eq 2 ]]; then
    printf 'Section [mcp_servers.%s] not present in %s (unchanged)\n' "${server_name}" "${target_file}"
    return 0
  elif [[ "${rc}" -ne 0 ]]; then
    return "${rc}"
  fi

  if [[ -z "${output}" ]]; then
    cp -f "${target_file}" "${target_file}.bak"
    atomic_write_file_from_stdin "${target_file}" 0 < /dev/null
  else
    atomic_write_string "${target_file}" "${output}" 1
  fi
  printf 'Removed [mcp_servers.%s] from %s\n' "${server_name}" "${target_file}"
}

install_plugin_client() {
  local client="$1"
  local server_name="$2"
  local plugin_dir
  plugin_dir="$(client_plugin_dir "${client}")"

  if [[ "${client}" == "antigravity" ]]; then
    local p_json m_json
    p_json="$(render_antigravity_plugin_json)"
    m_json="$(render_config_snippet "mcpServers" "${server_name}")"
    atomic_write_string "${plugin_dir}/plugin.json" "${p_json}" 0 "0644"
    atomic_write_string "${plugin_dir}/mcp_config.json" "${m_json}" 0 "0644"
  else
    local p_json m_json
    p_json="$(render_claude_plugin_json)"
    m_json="$(render_config_snippet "mcpServers" "${server_name}")"
    atomic_write_string "${plugin_dir}/.claude-plugin/plugin.json" "${p_json}" 0 "0644"
    atomic_write_string "${plugin_dir}/.mcp.json" "${m_json}" 0 "0644"
  fi

  printf 'Installed %s plugin into %s\n' "${client}" "${plugin_dir}"
  if [[ "${REMOVE_LEGACY}" -eq 1 ]]; then
    printf 'NOTE: plugin mode never edits global config; run with --mode config --remove-legacy-name if you want to remove legacy %s.\n' "${LEGACY_SERVER_NAME}"
  fi
}

uninstall_plugin_client() {
  local client="$1"
  local plugin_dir
  plugin_dir="$(client_plugin_dir "${client}")"
  if [[ -d "${plugin_dir}" ]]; then
    rm -rf "${plugin_dir}"
    printf 'Removed %s plugin directory %s\n' "${client}" "${plugin_dir}"
  else
    printf 'Plugin directory %s not present (unchanged)\n' "${plugin_dir}"
  fi
  if [[ "${REMOVE_LEGACY}" -eq 1 ]]; then
    printf 'NOTE: plugin mode never edits global config; run with --mode config --remove-legacy-name if you want to remove legacy %s.\n' "${LEGACY_SERVER_NAME}"
  fi
}

parse_args() {
  local val
  while [[ $# -gt 0 ]]; do
    case "$1" in
      -h|--help)
        usage
        exit 0
        ;;
      --transport)
        [[ $# -ge 2 ]] || die "--transport requires a value"
        val="$2"
        validate_value "--transport" "${val}"
        TRANSPORT="${val}"
        shift 2
        ;;
      --transport=*)
        val="${1#*=}"
        validate_value "--transport" "${val}"
        TRANSPORT="${val}"
        shift
        ;;
      --wsl-distro)
        [[ $# -ge 2 ]] || die "--wsl-distro requires a value"
        val="$2"
        validate_value "--wsl-distro" "${val}"
        WSL_DISTRO="${val}"
        shift 2
        ;;
      --wsl-distro=*)
        val="${1#*=}"
        validate_value "--wsl-distro" "${val}"
        WSL_DISTRO="${val}"
        shift
        ;;
      --ssh)
        [[ $# -ge 2 ]] || die "--ssh requires a value"
        val="$2"
        validate_value "--ssh" "${val}"
        SSH_TARGET="${val}"
        shift 2
        ;;
      --ssh=*)
        val="${1#*=}"
        validate_value "--ssh" "${val}"
        SSH_TARGET="${val}"
        shift
        ;;
      --ssh-port)
        [[ $# -ge 2 ]] || die "--ssh-port requires a value"
        val="$2"
        validate_value "--ssh-port" "${val}"
        SSH_PORT="${val}"
        shift 2
        ;;
      --ssh-port=*)
        val="${1#*=}"
        validate_value "--ssh-port" "${val}"
        SSH_PORT="${val}"
        shift
        ;;
      --container)
        [[ $# -ge 2 ]] || die "--container requires a value"
        val="$2"
        validate_value "--container" "${val}"
        CONTAINER="${val}"
        shift 2
        ;;
      --container=*)
        val="${1#*=}"
        validate_value "--container" "${val}"
        CONTAINER="${val}"
        shift
        ;;
      --server-name)
        [[ $# -ge 2 ]] || die "--server-name requires a value"
        val="$2"
        validate_value "--server-name" "${val}"
        SERVER_NAME="${val}"
        SERVER_NAME_EXPLICIT=1
        shift 2
        ;;
      --server-name=*)
        val="${1#*=}"
        validate_value "--server-name" "${val}"
        SERVER_NAME="${val}"
        SERVER_NAME_EXPLICIT=1
        shift
        ;;
      --ro)
        READ_ONLY=1
        shift
        ;;
      --rw)
        READ_WRITE=1
        shift
        ;;
      --holder-prefix)
        [[ $# -ge 2 ]] || die "--holder-prefix requires a value"
        val="$2"
        validate_value "--holder-prefix" "${val}"
        HOLDER_PREFIX="${val}"
        shift 2
        ;;
      --holder-prefix=*)
        val="${1#*=}"
        validate_value "--holder-prefix" "${val}"
        HOLDER_PREFIX="${val}"
        shift
        ;;
      --client)
        [[ $# -ge 2 ]] || die "--client requires a value"
        val="$2"
        validate_value "--client" "${val}"
        add_client "${val}"
        shift 2
        ;;
      --client=*)
        val="${1#*=}"
        validate_value "--client" "${val}"
        add_client "${val}"
        shift
        ;;
      --mode)
        [[ $# -ge 2 ]] || die "--mode requires a value"
        val="$2"
        validate_value "--mode" "${val}"
        MODE="${val}"
        shift 2
        ;;
      --mode=*)
        val="${1#*=}"
        validate_value "--mode" "${val}"
        MODE="${val}"
        shift
        ;;
      --target)
        [[ $# -ge 2 ]] || die "--target requires a value"
        val="$2"
        validate_value "--target" "${val}"
        TARGET_PATH="${val}"
        shift 2
        ;;
      --target=*)
        val="${1#*=}"
        validate_value "--target" "${val}"
        TARGET_PATH="${val}"
        shift
        ;;
      --format)
        [[ $# -ge 2 ]] || die "--format requires a value"
        val="$2"
        validate_value "--format" "${val}"
        FORMAT="${val}"
        shift 2
        ;;
      --format=*)
        val="${1#*=}"
        validate_value "--format" "${val}"
        FORMAT="${val}"
        shift
        ;;
      --print)
        PRINT_ONLY=1
        shift
        ;;
      --dry-run)
        DRY_RUN=1
        shift
        ;;
      --yes|-y)
        ASSUME_YES=1
        shift
        ;;
      --uninstall)
        UNINSTALL=1
        shift
        ;;
      --remove-legacy-name)
        REMOVE_LEGACY=1
        shift
        ;;
      *)
        die "Unknown argument: $1"
        ;;
    esac
  done
}

validate_options() {
  local os_kind="$1"

  case "${TRANSPORT}" in
    auto|docker|wsl|ssh) ;;
    *) die "Unsupported --transport value: ${TRANSPORT}" ;;
  esac

  if [[ -n "${SSH_TARGET}" && "${SSH_TARGET}" == -* ]]; then
    die "--ssh value must not start with '-'"
  fi

  if [[ -n "${WSL_DISTRO}" && -n "${SSH_TARGET}" ]]; then
    die "--wsl-distro and --ssh cannot be used together"
  fi

  if [[ -n "${WSL_DISTRO}" && ( "${TRANSPORT}" == "docker" || "${TRANSPORT}" == "ssh" ) ]]; then
    die "--wsl-distro conflicts with --transport ${TRANSPORT}"
  fi

  if [[ -n "${SSH_TARGET}" && ( "${TRANSPORT}" == "docker" || "${TRANSPORT}" == "wsl" ) ]]; then
    die "--ssh conflicts with --transport ${TRANSPORT}"
  fi

  if [[ "${TRANSPORT}" == "ssh" && -z "${SSH_TARGET}" ]]; then
    die "--transport ssh requires --ssh <user@host>"
  fi

  RESOLVED_TRANSPORT="${TRANSPORT}"
  if [[ "${RESOLVED_TRANSPORT}" == "auto" ]]; then
    if [[ -n "${SSH_TARGET}" ]]; then
      RESOLVED_TRANSPORT="ssh"
    elif [[ -n "${WSL_DISTRO}" ]]; then
      RESOLVED_TRANSPORT="wsl"
    elif [[ "${os_kind}" == "windows" ]] && command -v wsl.exe >/dev/null 2>&1; then
      RESOLVED_TRANSPORT="wsl"
    else
      RESOLVED_TRANSPORT="docker"
    fi
  fi

  if [[ -n "${SSH_PORT}" ]]; then
    if [[ "${RESOLVED_TRANSPORT}" != "ssh" ]]; then
      die "--ssh-port is valid only with ssh transport"
    fi
    if [[ ! "${SSH_PORT}" =~ ^[0-9]+$ ]] || (( 10#${SSH_PORT} < 1 || 10#${SSH_PORT} > 65535 )); then
      die "--ssh-port must be an integer between 1 and 65535"
    fi
  fi

  if [[ "${READ_ONLY}" -eq 1 && "${READ_WRITE}" -eq 1 ]]; then
    die "--ro and --rw are mutually exclusive"
  fi

  if [[ -n "${MODE}" && "${MODE}" != "plugin" && "${MODE}" != "config" ]]; then
    die "Unsupported --mode value: ${MODE}"
  fi

  if [[ -n "${FORMAT}" ]]; then
    case "${FORMAT}" in
      mcpServers|servers|toml|json|plugin) ;;
      *) die "Unsupported --format value: ${FORMAT}" ;;
    esac
  fi

  if [[ "${PRINT_ONLY}" -eq 1 && "${UNINSTALL}" -eq 1 ]]; then
    die "--print and --uninstall are mutually exclusive"
  fi

  if [[ "${PRINT_ONLY}" -eq 1 && -n "${TARGET_PATH}" ]]; then
    die "--print and --target are mutually exclusive"
  fi

  if [[ -n "${TARGET_PATH}" && "${#CLIENTS[@]}" -gt 0 ]]; then
    die "--target and --client are mutually exclusive"
  fi

  if [[ -n "${TARGET_PATH}" && "${MODE}" == "plugin" ]]; then
    die "--target and --mode plugin are mutually exclusive"
  fi

  if [[ "${#CLIENTS[@]}" -gt 0 && -n "${FORMAT}" && "${PRINT_ONLY}" -eq 0 ]]; then
    die "--format cannot be used with --client unless --print is set"
  fi

  if [[ -z "${TARGET_PATH}" && "${PRINT_ONLY}" -eq 0 && -n "${FORMAT}" ]]; then
    die "--format requires --print or --target"
  fi

  if [[ -n "${TARGET_PATH}" ]]; then
    if [[ -z "${FORMAT}" ]]; then
      FORMAT="mcpServers"
    fi
    case "${FORMAT}" in
      mcpServers|servers|toml) ;;
      *) die "--target supports only --format mcpServers, servers, or toml" ;;
    esac
  fi

  if [[ "${PRINT_ONLY}" -eq 1 && "${#CLIENTS[@]}" -gt 1 ]]; then
    die "--print accepts at most one --client"
  fi

  if [[ "${MODE}" == "plugin" && "${#CLIENTS[@]}" -gt 0 ]]; then
    local c
    for c in "${CLIENTS[@]}"; do
      supports_plugin_mode "${c}" || die "Client ${c} does not support --mode plugin"
    done
  fi
}

handle_print() {
  local print_client=""
  local print_fmt="${FORMAT}"
  if [[ "${#CLIENTS[@]}" -eq 1 ]]; then
    print_client="${CLIENTS[0]}"
  fi

  if [[ -z "${print_fmt}" ]]; then
    case "${print_client}" in
      vscode)
        print_fmt="servers"
        ;;
      codex)
        print_fmt="toml"
        ;;
      antigravity|claude-code)
        if [[ "${MODE}" == "config" ]]; then
          print_fmt="mcpServers"
        else
          print_fmt="plugin"
        fi
        ;;
      *)
        if [[ "${MODE}" == "plugin" ]]; then
          print_fmt="plugin"
        else
          print_fmt="json"
        fi
        ;;
    esac
  fi

  if [[ "${print_fmt}" == "plugin" ]]; then
    if [[ "${MODE}" == "config" ]]; then
      die "--format plugin conflicts with --mode config"
    fi
    if [[ -n "${print_client}" ]] && ! supports_plugin_mode "${print_client}"; then
      die "Client ${print_client} does not support --format plugin"
    fi
    local target_client="${print_client:-antigravity}"
    local sname
    sname="$(resolve_server_name "${target_client}" "plugin")"
    render_plugin_bundle_print "${target_client}" "${sname}"
    return 0
  fi

  local resolved_mode="${MODE:-config}"
  local sname
  sname="$(resolve_server_name "${print_client:-custom}" "${resolved_mode}")"
  render_config_snippet "${print_fmt}" "${sname}"
}

describe_plan_for_target() {
  local path="$1"
  local fmt="$2"
  local sname="$3"
  if [[ "${UNINSTALL}" -eq 1 ]]; then
    printf '[dry-run] Would remove %s' "${sname}"
    if [[ "${REMOVE_LEGACY}" -eq 1 ]]; then
      printf ' (and legacy %s)' "${LEGACY_SERVER_NAME}"
    fi
    printf ' from %s\n' "${path}"
  else
    printf '[dry-run] Would update %s (format: %s, server: %s):\n' "${path}" "${fmt}" "${sname}"
    render_config_snippet "${fmt}" "${sname}"
  fi
}

describe_plan_for_plugin() {
  local client="$1"
  local sname="$2"
  local plugin_dir
  plugin_dir="$(client_plugin_dir "${client}")"
  if [[ "${UNINSTALL}" -eq 1 ]]; then
    printf '[dry-run] Would remove %s plugin directory: %s\n' "${client}" "${plugin_dir}"
  else
    printf '[dry-run] Would install %s plugin into %s (server: %s):\n' "${client}" "${plugin_dir}" "${sname}"
    render_plugin_bundle_print "${client}" "${sname}"
  fi
}

main() {
  parse_args "$@"
  local os_kind
  os_kind="$(detect_os)"
  validate_options "${os_kind}"
  build_command_payload "${RESOLVED_TRANSPORT}"

  if [[ "${PRINT_ONLY}" -eq 1 ]]; then
    handle_print
    exit 0
  fi

  if [[ -n "${TARGET_PATH}" ]]; then
    local sname
    sname="$(resolve_server_name "custom" "config")"
    if [[ "${DRY_RUN}" -eq 1 ]]; then
      if [[ -e "${TARGET_PATH}" ]] && ! is_file_empty_or_whitespace "${TARGET_PATH}"; then
        if [[ "${FORMAT}" == "toml" ]]; then
          validate_toml_file "${TARGET_PATH}" "${sname}"
        else
          validate_json_file "${TARGET_PATH}" "${FORMAT}" "${sname}" "${FORMAT}"
        fi
      fi
      describe_plan_for_target "${TARGET_PATH}" "${FORMAT}" "${sname}"
      exit 0
    fi

    if [[ "${UNINSTALL}" -eq 1 ]]; then
      if [[ "${FORMAT}" == "toml" ]]; then
        apply_toml_uninstall "${TARGET_PATH}" "${sname}"
      else
        apply_json_uninstall "${TARGET_PATH}" "${FORMAT}" "${sname}" "${FORMAT}"
      fi
    else
      if [[ "${FORMAT}" == "toml" ]]; then
        apply_toml_merge "${TARGET_PATH}" "${sname}"
      else
        apply_json_merge "${TARGET_PATH}" "${FORMAT}" "${sname}" "${FORMAT}"
      fi
    fi
    exit 0
  fi

  local auto_detected=0
  local -a target_clients=()
  if [[ "${#CLIENTS[@]}" -gt 0 ]]; then
    target_clients=("${CLIENTS[@]}")
  else
    auto_detected=1
    local candidate
    for candidate in antigravity claude-code cursor windsurf claude-desktop gemini-cli vscode codex; do
      if client_detected "${candidate}" "${os_kind}"; then
        if [[ "${MODE}" == "plugin" ]] && ! supports_plugin_mode "${candidate}"; then
          continue
        fi
        target_clients+=("${candidate}")
      fi
    done

    if [[ "${#target_clients[@]}" -eq 0 ]]; then
      if [[ "${UNINSTALL}" -eq 1 ]]; then
        printf 'No supported clients detected; nothing to uninstall.\n'
        exit 0
      fi
      die "No supported clients detected. Pass --client <name> or --target <path>."
    fi
  fi

  # Build resolved action lists
  local -a plan_clients=()
  local -a plan_modes=()
  local -a plan_paths=()
  local -a plan_formats=()
  local -a plan_snames=()

  local c m p fmt sn
  for c in "${target_clients[@]}"; do
    m="$(client_default_mode "${c}")"
    sn="$(resolve_server_name "${c}" "${m}")"
    if [[ "${m}" == "plugin" ]]; then
      p="$(client_plugin_dir "${c}")"
      fmt="plugin"
    else
      p="$(client_config_path "${c}" "${os_kind}")"
      fmt="$(client_config_format "${c}")"
    fi
    plan_clients+=("${c}")
    plan_modes+=("${m}")
    plan_paths+=("${p}")
    plan_formats+=("${fmt}")
    plan_snames+=("${sn}")
  done

  if [[ "${auto_detected}" -eq 1 ]]; then
    printf 'Detected clients:\n'
    local idx
    for (( idx=0; idx<${#plan_clients[@]}; idx++ )); do
      printf '  - %s (mode: %s, path: %s)\n' "${plan_clients[idx]}" "${plan_modes[idx]}" "${plan_paths[idx]}"
    done
  fi

  if [[ "${DRY_RUN}" -eq 1 ]]; then
    local idx
    for (( idx=0; idx<${#plan_clients[@]}; idx++ )); do
      if [[ "${plan_modes[idx]}" == "plugin" ]]; then
        describe_plan_for_plugin "${plan_clients[idx]}" "${plan_snames[idx]}"
      else
        if [[ -e "${plan_paths[idx]}" ]] && ! is_file_empty_or_whitespace "${plan_paths[idx]}"; then
          if [[ "${plan_formats[idx]}" == "toml" ]]; then
            validate_toml_file "${plan_paths[idx]}" "${plan_snames[idx]}"
          else
            validate_json_file "${plan_paths[idx]}" "${plan_formats[idx]}" "${plan_snames[idx]}" "${plan_formats[idx]}"
          fi
        fi
        describe_plan_for_target "${plan_paths[idx]}" "${plan_formats[idx]}" "${plan_snames[idx]}"
      fi
    done
    exit 0
  fi

  if [[ "${auto_detected}" -eq 1 && "${ASSUME_YES}" -eq 0 ]]; then
    if [[ -t 0 ]]; then
      local reply
      printf 'Proceed? [y/N] '
      IFS= read -r reply || reply=""
      case "${reply}" in
        y|Y|yes|YES|Yes) ;;
        *) die "Aborted by user" ;;
      esac
    else
      die "Non-interactive stdin without --yes; pass --yes or --client <name>"
    fi
  fi

  local idx
  for (( idx=0; idx<${#plan_clients[@]}; idx++ )); do
    if [[ "${plan_modes[idx]}" == "plugin" ]]; then
      if [[ "${UNINSTALL}" -eq 1 ]]; then
        uninstall_plugin_client "${plan_clients[idx]}"
      else
        install_plugin_client "${plan_clients[idx]}" "${plan_snames[idx]}"
      fi
    else
      if [[ "${UNINSTALL}" -eq 1 ]]; then
        if [[ "${plan_formats[idx]}" == "toml" ]]; then
          apply_toml_uninstall "${plan_paths[idx]}" "${plan_snames[idx]}"
        else
          apply_json_uninstall "${plan_paths[idx]}" "${plan_formats[idx]}" "${plan_snames[idx]}" "${plan_formats[idx]}"
        fi
      else
        if [[ "${plan_formats[idx]}" == "toml" ]]; then
          apply_toml_merge "${plan_paths[idx]}" "${plan_snames[idx]}"
        else
          apply_json_merge "${plan_paths[idx]}" "${plan_formats[idx]}" "${plan_snames[idx]}" "${plan_formats[idx]}"
        fi
      fi
    fi
  done
}

main "$@"
