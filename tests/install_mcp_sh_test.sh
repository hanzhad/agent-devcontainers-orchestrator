#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALLER="${ROOT_DIR}/deploy/install-mcp.sh"

if [[ ! -f "${INSTALLER}" ]]; then
  echo "FAIL: installer not found at ${INSTALLER}" >&2
  exit 1
fi

PASS_COUNT=0
FAIL_COUNT=0

HAS_PYTHON3=0
if command -v python3 >/dev/null 2>&1 && python3 -c 'import json' >/dev/null 2>&1; then
  HAS_PYTHON3=1
fi

HAS_JQ=0
if command -v jq >/dev/null 2>&1; then
  HAS_JQ=1
fi

if [[ "${HAS_PYTHON3}" -eq 0 && "${HAS_JQ}" -eq 0 ]]; then
  echo "SKIP: neither working python3 nor jq is available on PATH" >&2
  exit 0
fi

HAS_TOMLLIB=0
if [[ "${HAS_PYTHON3}" -eq 1 ]] && python3 -c 'import tomllib' >/dev/null 2>&1; then
  HAS_TOMLLIB=1
fi

TEST_ROOT="$(mktemp -d)"
cleanup() {
  rm -rf "${TEST_ROOT}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  FAIL_COUNT=$((FAIL_COUNT + 1))
}

pass() {
  PASS_COUNT=$((PASS_COUNT + 1))
}

# Create a fresh isolated environment per test case.
new_env_dir() {
  local name="$1"
  local d="${TEST_ROOT}/${name}"
  rm -rf "${d}"
  mkdir -p "${d}/home" "${d}/xdg" "${d}/appdata" "${d}/localappdata"
  printf '%s' "${d}"
}

# Run installer in isolated environment without touching real HOME/USERPROFILE/APPDATA.
# Captures stdout -> RUN_OUT, stderr -> RUN_ERR, exit code -> RUN_RC.
RUN_OUT=""
RUN_ERR=""
RUN_RC=0
run_installer() {
  local env_dir="$1"
  shift
  local out_file="${env_dir}/_stdout.txt"
  local err_file="${env_dir}/_stderr.txt"
  local rc=0
  set +e
  env \
    HOME="${env_dir}/home" \
    XDG_CONFIG_HOME="${env_dir}/xdg" \
    USERPROFILE="${env_dir}/home" \
    APPDATA="${env_dir}/appdata" \
    LOCALAPPDATA="${env_dir}/localappdata" \
    bash "${INSTALLER}" "$@" >"${out_file}" 2>"${err_file}" </dev/null
  rc=$?
  set -e
  RUN_OUT="$(cat "${out_file}")"
  RUN_ERR="$(cat "${err_file}")"
  RUN_RC=${rc}
}

run_installer_with_path() {
  local env_dir="$1"
  local custom_path="$2"
  shift 2
  local out_file="${env_dir}/_stdout.txt"
  local err_file="${env_dir}/_stderr.txt"
  local rc=0
  set +e
  env \
    PATH="${custom_path}" \
    HOME="${env_dir}/home" \
    XDG_CONFIG_HOME="${env_dir}/xdg" \
    USERPROFILE="${env_dir}/home" \
    APPDATA="${env_dir}/appdata" \
    LOCALAPPDATA="${env_dir}/localappdata" \
    bash "${INSTALLER}" "$@" >"${out_file}" 2>"${err_file}" </dev/null
  rc=$?
  set -e
  RUN_OUT="$(cat "${out_file}")"
  RUN_ERR="$(cat "${err_file}")"
  RUN_RC=${rc}
}

assert_rc() {
  local expected="$1"
  local ctx="$2"
  if [[ "${RUN_RC}" -ne "${expected}" ]]; then
    fail "${ctx}: expected exit ${expected}, got ${RUN_RC}; stderr=${RUN_ERR}; stdout=${RUN_OUT}"
    return 1
  fi
}

assert_nonzero() {
  local ctx="$1"
  if [[ "${RUN_RC}" -eq 0 ]]; then
    fail "${ctx}: expected non-zero exit, got 0; stdout=${RUN_OUT}"
    return 1
  fi
}

assert_contains() {
  local haystack="$1"
  local needle="$2"
  local ctx="$3"
  if [[ "${haystack}" != *"${needle}"* ]]; then
    fail "${ctx}: expected output to contain '${needle}', got '${haystack}'"
    return 1
  fi
}

assert_file_exists() {
  local f="$1"
  local ctx="$2"
  if [[ ! -f "${f}" ]]; then
    fail "${ctx}: expected file to exist: ${f}"
    return 1
  fi
}

assert_not_exists() {
  local p="$1"
  local ctx="$2"
  if [[ -e "${p}" ]]; then
    fail "${ctx}: expected path not to exist: ${p}"
    return 1
  fi
}

assert_no_bom_and_lf() {
  local f="$1"
  local ctx="$2"
  assert_file_exists "${f}" "${ctx}" || return 1
  local first3
  first3="$(head -c 3 "${f}" | od -An -tx1 | tr -d ' \n')"
  if [[ "${first3}" == "efbbbf" ]]; then
    fail "${ctx}: ${f} contains UTF-8 BOM"
    return 1
  fi
  if LC_ALL=C grep -q $'\r' "${f}"; then
    fail "${ctx}: ${f} contains CRLF line endings"
    return 1
  fi
}

assert_files_identical() {
  local a="$1"
  local b="$2"
  local ctx="$3"
  if ! cmp -s "${a}" "${b}"; then
    fail "${ctx}: expected ${a} and ${b} to be byte-for-byte identical"
    return 1
  fi
}

# JSON assertion helpers supporting both python3 and jq.
json_eval_file() {
  local file="$1"
  local py_expr="$2"
  local jq_expr="$3"
  if [[ "${HAS_PYTHON3}" -eq 1 ]]; then
    python3 - "${file}" "${py_expr}" <<'PY'
import json, sys
with open(sys.argv[1], 'r', encoding='utf-8') as fh:
    data = json.load(fh)
expr = sys.argv[2]
res = eval(expr, {"data": data})
if res is False or res is None:
    sys.exit(1)
if isinstance(res, bool):
    sys.exit(0 if res else 1)
print(res if isinstance(res, str) else json.dumps(res))
PY
  else
    jq -e -r "${jq_expr}" "${file}"
  fi
}

json_eval_str() {
  local json_text="$1"
  local py_expr="$2"
  local jq_expr="$3"
  if [[ "${HAS_PYTHON3}" -eq 1 ]]; then
    python3 -c "import json, sys; data = json.loads(sys.stdin.read()); res = eval(sys.argv[1], {'data': data}); sys.exit(0 if res else 1)" "${py_expr}" <<<"${json_text}"
  else
    jq -e "${jq_expr}" <<<"${json_text}" >/dev/null
  fi
}

expected_app_config_dir() {
  local env_dir="$1"
  local os_name
  os_name="$(uname -s)"
  case "${os_name}" in
    Darwin*)
      printf '%s/home/Library/Application Support' "${env_dir}"
      ;;
    MINGW*|MSYS*|CYGWIN*)
      if command -v cygpath >/dev/null 2>&1; then
        cygpath -u "${env_dir}/appdata"
      else
        printf '%s/home/AppData/Roaming' "${env_dir}"
      fi
      ;;
    *)
      printf '%s/xdg' "${env_dir}"
      ;;
  esac
}

# ---------------------------------------------------------------------------
# 1. Plugin Mode: Antigravity & Claude Code
# ---------------------------------------------------------------------------
test_plugin_antigravity() {
  local env_dir
  env_dir="$(new_env_dir plugin_antigravity)"
  local home_dir="${env_dir}/home"
  local global_cfg="${home_dir}/.gemini/config/mcp_config.json"
  local sentinel='{"mcpServers":{"existing":{"command":"node","args":["srv.js"]}}}'
  mkdir -p "${home_dir}/.gemini/config" "${home_dir}/.gemini/config/plugins/other-plugin"
  printf '%s\n' "${sentinel}" > "${global_cfg}"
  cp "${global_cfg}" "${env_dir}/global_orig.json"
  printf 'keep\n' > "${home_dir}/.gemini/config/plugins/other-plugin/keep.txt"

  # Fresh install
  run_installer "${env_dir}" --client antigravity --transport docker
  assert_rc 0 "antigravity plugin install"
  local pdir="${home_dir}/.gemini/config/plugins/agent-devcontainers-orchestrator"
  assert_no_bom_and_lf "${pdir}/plugin.json" "antigravity plugin.json"
  assert_no_bom_and_lf "${pdir}/mcp_config.json" "antigravity mcp_config.json"
  assert_files_identical "${global_cfg}" "${env_dir}/global_orig.json" "antigravity plugin must not touch global mcp_config.json"
  assert_not_exists "${global_cfg}.bak" "antigravity plugin must not create global .bak"

  json_eval_file "${pdir}/plugin.json" \
    'data["name"] == "agent-devcontainers-orchestrator" and data["displayName"] == "Agent Devcontainers Orchestrator" and data["version"] == "1.0.5" and data["description"] == "Isolated devcontainer slot pool orchestrator and security sandbox MCP server" and data["mcpServers"] == "./mcp_config.json"' \
    '.name == "agent-devcontainers-orchestrator" and .displayName == "Agent Devcontainers Orchestrator" and .version == "1.0.5" and .description == "Isolated devcontainer slot pool orchestrator and security sandbox MCP server" and .mcpServers == "./mcp_config.json"' >/dev/null || fail "antigravity plugin.json schema mismatch"

  json_eval_file "${pdir}/mcp_config.json" \
    'data["mcpServers"]["mcp"]["command"] == "docker" and data["mcpServers"]["mcp"]["args"] == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' \
    '.mcpServers.mcp.command == "docker" and .mcpServers.mcp.args == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' >/dev/null || fail "antigravity mcp_config.json default key mcp mismatch"

  # Idempotent re-run
  cp "${pdir}/mcp_config.json" "${env_dir}/mcp_before.json"
  run_installer "${env_dir}" --client antigravity --transport docker
  assert_rc 0 "antigravity plugin idempotent rerun"
  assert_files_identical "${pdir}/mcp_config.json" "${env_dir}/mcp_before.json" "antigravity idempotent mcp_config.json"

  # Custom --server-name override in antigravity plugin mode
  run_installer "${env_dir}" --client antigravity --transport docker --server-name custom-mcp
  assert_rc 0 "antigravity plugin custom server-name"
  json_eval_file "${pdir}/mcp_config.json" \
    '"custom-mcp" in data["mcpServers"] and "mcp" not in data["mcpServers"]' \
    '(.mcpServers | has("custom-mcp")) and (.mcpServers | has("mcp") | not)' >/dev/null || fail "antigravity custom server-name override failed"

  # --remove-legacy-name in plugin mode leaves global config untouched and prints guidance
  printf '{"mcpServers":{"agent-mcp":{"command":"old"}}}\n' > "${global_cfg}"
  cp "${global_cfg}" "${env_dir}/global_legacy.json"
  run_installer "${env_dir}" --client antigravity --transport docker --remove-legacy-name
  assert_rc 0 "antigravity plugin --remove-legacy-name"
  assert_files_identical "${global_cfg}" "${env_dir}/global_legacy.json" "plugin --remove-legacy-name must not modify global config"
  assert_contains "${RUN_OUT}${RUN_ERR}" "--mode config" "plugin --remove-legacy-name guidance"

  # Uninstall removes only plugin dir
  run_installer "${env_dir}" --client antigravity --uninstall
  assert_rc 0 "antigravity plugin uninstall"
  assert_not_exists "${pdir}" "antigravity plugin dir removed"
  assert_file_exists "${home_dir}/.gemini/config/plugins/other-plugin/keep.txt" "sibling plugin preserved"
  assert_files_identical "${global_cfg}" "${env_dir}/global_legacy.json" "global config untouched on plugin uninstall"

  # Uninstall idempotent when missing
  run_installer "${env_dir}" --client antigravity --uninstall
  assert_rc 0 "antigravity plugin uninstall idempotent"

  # Dry-run creates zero files
  local env_dry
  env_dry="$(new_env_dir plugin_antigravity_dry)"
  run_installer "${env_dry}" --client antigravity --transport docker --dry-run
  assert_rc 0 "antigravity plugin dry-run"
  assert_not_exists "${env_dry}/home/.gemini" "antigravity dry-run wrote files"
  assert_contains "${RUN_OUT}" "plugin.json" "antigravity dry-run mentions plugin.json"

  pass
}

test_plugin_claude_code() {
  local env_dir
  env_dir="$(new_env_dir plugin_claude)"
  local home_dir="${env_dir}/home"
  local global_cfg="${home_dir}/.claude.json"
  printf '{"numStartups":3,"mcpServers":{"other":{"command":"echo"}}}\n' > "${global_cfg}"
  cp "${global_cfg}" "${env_dir}/claude_orig.json"
  mkdir -p "${home_dir}/.claude/plugins/other"
  printf 'keep\n' > "${home_dir}/.claude/plugins/other/keep.txt"

  run_installer "${env_dir}" --client claude-code --transport docker
  assert_rc 0 "claude-code plugin install"
  local pdir="${home_dir}/.claude/plugins/agent-devcontainers-orchestrator"
  assert_no_bom_and_lf "${pdir}/.claude-plugin/plugin.json" "claude plugin.json"
  assert_no_bom_and_lf "${pdir}/.mcp.json" "claude .mcp.json"
  assert_files_identical "${global_cfg}" "${env_dir}/claude_orig.json" "claude plugin must not touch ~/.claude.json"
  assert_not_exists "${global_cfg}.bak" "claude plugin must not create ~/.claude.json.bak"

  json_eval_file "${pdir}/.claude-plugin/plugin.json" \
    'data["name"] == "agent-devcontainers-orchestrator" and data["version"] == "1.0.5" and data["description"] == "Isolated devcontainer slot pool orchestrator and security sandbox MCP server"' \
    '.name == "agent-devcontainers-orchestrator" and .version == "1.0.5" and .description == "Isolated devcontainer slot pool orchestrator and security sandbox MCP server"' >/dev/null || fail "claude plugin.json schema mismatch"

  json_eval_file "${pdir}/.mcp.json" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "docker" and data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["args"] == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "docker" and .mcpServers["agent-devcontainers-orchestrator-mcp"].args == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' >/dev/null || fail "claude .mcp.json schema mismatch"

  # Idempotent rerun
  run_installer "${env_dir}" --client claude-code --transport docker
  assert_rc 0 "claude-code plugin rerun"

  # Dry-run on fresh env
  local env_dry
  env_dry="$(new_env_dir plugin_claude_dry)"
  run_installer "${env_dry}" --client claude-code --transport docker --dry-run
  assert_rc 0 "claude-code plugin dry-run"
  assert_not_exists "${env_dry}/home/.claude" "claude-code dry-run wrote files"

  # Uninstall removes only plugin dir
  run_installer "${env_dir}" --client claude-code --uninstall
  assert_rc 0 "claude-code plugin uninstall"
  assert_not_exists "${pdir}" "claude plugin dir removed"
  assert_file_exists "${home_dir}/.claude/plugins/other/keep.txt" "sibling claude plugin preserved"
  assert_files_identical "${global_cfg}" "${env_dir}/claude_orig.json" "~/.claude.json untouched on uninstall"

  pass
}

# ---------------------------------------------------------------------------
# 2. Config Mode (JSON & TOML)
# ---------------------------------------------------------------------------
test_config_json_lifecycle() {
  local env_dir
  env_dir="$(new_env_dir cfg_json)"
  local home_dir="${env_dir}/home"
  local cursor_cfg="${home_dir}/.cursor/mcp.json"

  # Missing file + missing parent dir
  run_installer "${env_dir}" --client cursor --transport docker
  assert_rc 0 "cursor missing file install"
  assert_no_bom_and_lf "${cursor_cfg}" "cursor mcp.json"
  json_eval_file "${cursor_cfg}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "docker"' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "docker"' >/dev/null || fail "cursor missing file payload"

  # 0-byte file & whitespace-only file
  : > "${cursor_cfg}"
  run_installer "${env_dir}" --client cursor --transport docker
  assert_rc 0 "cursor 0-byte file"
  assert_no_bom_and_lf "${cursor_cfg}" "cursor 0-byte result"
  assert_file_exists "${cursor_cfg}.bak" "0-byte existing file creates .bak"

  printf '   \n\t  \n' > "${cursor_cfg}"
  run_installer "${env_dir}" --client cursor --transport docker
  assert_rc 0 "cursor whitespace-only file"
  json_eval_file "${cursor_cfg}" \
    '"agent-devcontainers-orchestrator-mcp" in data["mcpServers"]' \
    '.mcpServers | has("agent-devcontainers-orchestrator-mcp")' >/dev/null || fail "cursor whitespace-only merge"

  # Merge preserving other servers, unrelated top-level fields, and legacy agent-mcp (without flag)
  cat > "${cursor_cfg}" <<'EOF'
{
  "theme": "dark",
  "featureFlags": {"beta": true},
  "mcpServers": {
    "other": {"command": "npx", "args": ["-y", "other"]},
    "agent-mcp": {"command": "docker", "args": ["exec", "-i", "old", "agent-mcp"]},
    "agent-mcp-v2": {"command": "docker", "args": ["exec", "-i", "v2", "agent-mcp-v2"]}
  }
}
EOF
  cp "${cursor_cfg}" "${env_dir}/cursor_before_merge.json"
  run_installer "${env_dir}" --client cursor --transport docker
  assert_rc 0 "cursor merge"
  assert_files_identical "${cursor_cfg}.bak" "${env_dir}/cursor_before_merge.json" "cursor .bak matches pre-merge file"
  json_eval_file "${cursor_cfg}" \
    'data["theme"] == "dark" and data["featureFlags"]["beta"] is True and data["mcpServers"]["other"]["command"] == "npx" and "agent-mcp" in data["mcpServers"] and "agent-mcp-v2" in data["mcpServers"] and data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "docker"' \
    '.theme == "dark" and .featureFlags.beta == true and .mcpServers.other.command == "npx" and (.mcpServers | has("agent-mcp")) and (.mcpServers | has("agent-mcp-v2")) and .mcpServers["agent-devcontainers-orchestrator-mcp"].command == "docker"' >/dev/null || fail "cursor merge preservation failed"

  # Idempotent re-run
  run_installer "${env_dir}" --client cursor --transport docker
  assert_rc 0 "cursor idempotent rerun"

  # --remove-legacy-name removes agent-mcp only, preserves agent-mcp-v2 and other
  run_installer "${env_dir}" --client cursor --transport docker --remove-legacy-name
  assert_rc 0 "cursor --remove-legacy-name"
  json_eval_file "${cursor_cfg}" \
    '"agent-mcp" not in data["mcpServers"] and "agent-mcp-v2" in data["mcpServers"] and "other" in data["mcpServers"] and "agent-devcontainers-orchestrator-mcp" in data["mcpServers"]' \
    '(.mcpServers | has("agent-mcp") | not) and (.mcpServers | has("agent-mcp-v2")) and (.mcpServers | has("other")) and (.mcpServers | has("agent-devcontainers-orchestrator-mcp"))' >/dev/null || fail "cursor --remove-legacy-name failed"

  # --uninstall removes only server-name, preserves others
  run_installer "${env_dir}" --client cursor --uninstall
  assert_rc 0 "cursor uninstall"
  json_eval_file "${cursor_cfg}" \
    '"agent-devcontainers-orchestrator-mcp" not in data["mcpServers"] and "other" in data["mcpServers"] and "agent-mcp-v2" in data["mcpServers"] and data["theme"] == "dark"' \
    '(.mcpServers | has("agent-devcontainers-orchestrator-mcp") | not) and (.mcpServers | has("other")) and (.mcpServers | has("agent-mcp-v2")) and .theme == "dark"' >/dev/null || fail "cursor uninstall preservation failed"

  # Uninstall idempotent when key already absent (must not overwrite .bak)
  rm -f "${cursor_cfg}.bak"
  run_installer "${env_dir}" --client cursor --uninstall
  assert_rc 0 "cursor uninstall idempotent"
  assert_not_exists "${cursor_cfg}.bak" "uninstall when key absent should not write .bak"

  # All remaining JSON clients paths + formats
  local app_dir
  app_dir="$(expected_app_config_dir "${env_dir}")"

  run_installer "${env_dir}" --client antigravity --mode config --transport docker
  assert_rc 0 "antigravity config mode"
  assert_no_bom_and_lf "${home_dir}/.gemini/config/mcp_config.json" "antigravity config"

  run_installer "${env_dir}" --client claude-code --mode config --transport docker
  assert_rc 0 "claude-code config mode"
  assert_no_bom_and_lf "${home_dir}/.claude.json" "claude-code config"

  run_installer "${env_dir}" --client windsurf --transport docker
  assert_rc 0 "windsurf config mode"
  assert_no_bom_and_lf "${home_dir}/.codeium/windsurf/mcp_config.json" "windsurf config"

  run_installer "${env_dir}" --client gemini-cli --transport docker
  assert_rc 0 "gemini-cli config mode"
  assert_no_bom_and_lf "${home_dir}/.gemini/settings.json" "gemini-cli config"

  run_installer "${env_dir}" --client claude-desktop --transport docker
  assert_rc 0 "claude-desktop config mode"
  assert_no_bom_and_lf "${app_dir}/Claude/claude_desktop_config.json" "claude-desktop config"

  run_installer "${env_dir}" --client vscode --transport docker
  assert_rc 0 "vscode config mode"
  assert_no_bom_and_lf "${app_dir}/Code/User/mcp.json" "vscode config"
  json_eval_file "${app_dir}/Code/User/mcp.json" \
    'data["servers"]["agent-devcontainers-orchestrator-mcp"]["type"] == "stdio" and data["servers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "docker"' \
    '.servers["agent-devcontainers-orchestrator-mcp"].type == "stdio" and .servers["agent-devcontainers-orchestrator-mcp"].command == "docker"' >/dev/null || fail "vscode servers schema mismatch"

  pass
}

test_config_json_corrupt() {
  local env_dir
  env_dir="$(new_env_dir cfg_json_corrupt)"
  local target="${env_dir}/corrupt.json"

  local bad_payloads=(
    '{bad json'
    '[]'
    'null'
    '"string"'
    '123'
    '{"mcpServers": []}'
  )

  local idx=0
  for payload in "${bad_payloads[@]}"; do
    idx=$((idx + 1))
    printf '%s' "${payload}" > "${target}"
    cp "${target}" "${env_dir}/orig_${idx}.json"
    rm -f "${target}.bak"

    run_installer "${env_dir}" --target "${target}" --transport docker
    assert_nonzero "corrupt JSON #${idx}"
    assert_contains "${RUN_ERR}" "${target}" "corrupt JSON #${idx} stderr has path"
    assert_not_exists "${target}.bak" "corrupt JSON #${idx} must not create .bak"
    assert_files_identical "${target}" "${env_dir}/orig_${idx}.json" "corrupt JSON #${idx} must remain untouched"

    run_installer "${env_dir}" --target "${target}" --transport docker --dry-run
    assert_nonzero "corrupt JSON #${idx} under --dry-run"
    assert_contains "${RUN_ERR}" "${target}" "corrupt JSON #${idx} --dry-run stderr has path"
    assert_not_exists "${target}.bak" "corrupt JSON #${idx} --dry-run must not create .bak"
    assert_files_identical "${target}" "${env_dir}/orig_${idx}.json" "corrupt JSON #${idx} --dry-run untouched"

    run_installer "${env_dir}" --target "${target}" --uninstall
    assert_nonzero "corrupt JSON #${idx} under --uninstall"
    assert_files_identical "${target}" "${env_dir}/orig_${idx}.json" "corrupt JSON #${idx} --uninstall untouched"
  done

  # Non-object servers root for vscode format
  printf '{"servers": "invalid"}' > "${target}"
  cp "${target}" "${env_dir}/orig_servers.json"
  run_installer "${env_dir}" --target "${target}" --format servers --transport docker
  assert_nonzero "non-object servers"
  assert_contains "${RUN_ERR}" "${target}" "non-object servers stderr has path"
  assert_files_identical "${target}" "${env_dir}/orig_servers.json" "non-object servers untouched"

  pass
}

test_config_toml_lifecycle() {
  if [[ "${HAS_PYTHON3}" -eq 0 ]]; then
    return 0
  fi
  local env_dir
  env_dir="$(new_env_dir cfg_toml)"
  local codex_cfg="${env_dir}/home/.codex/config.toml"

  # Missing file + missing parent dir
  run_installer "${env_dir}" --client codex --transport docker
  assert_rc 0 "codex missing file"
  assert_no_bom_and_lf "${codex_cfg}" "codex config.toml"
  assert_contains "$(cat "${codex_cfg}")" "[mcp_servers.agent-devcontainers-orchestrator-mcp]" "codex table header"

  # 0-byte & whitespace-only
  : > "${codex_cfg}"
  run_installer "${env_dir}" --client codex --transport docker
  assert_rc 0 "codex 0-byte"
  assert_file_exists "${codex_cfg}.bak" "codex 0-byte .bak"

  printf '   \n\t\n' > "${codex_cfg}"
  run_installer "${env_dir}" --client codex --transport docker
  assert_rc 0 "codex whitespace-only"

  # Merge preserving comments, top-level keys, other servers, multiline strings/arrays,
  # quoted/bare key normalization, subtables, and prefix-collision safety (agent-mcp-v2)
  cat > "${codex_cfg}" <<'EOF'
# User header comment
model = "o3"

[notes]
banner = """
[mcp_servers.agent-devcontainers-orchestrator-mcp]
not a section header
"""
tags = [
  "[mcp_servers.agent-mcp]",
  "ok"
]

[mcp_servers.other]
command = "npx"
args = ["-y", "other"]

[mcp_servers.other.env]
FOO = "bar"

[mcp_servers."agent-devcontainers-orchestrator-mcp"]
command = "stale"
args = ["old"]

[mcp_servers."agent-devcontainers-orchestrator-mcp".env]
OLD_VAR = "1"

[mcp_servers.agent-mcp]
command = "old"

[mcp_servers.'agent-mcp'.env]
LEGACY = "1"

[mcp_servers.agent-mcp-v2]
command = "keep-v2"

[features]
shell = true
EOF
  cp "${codex_cfg}" "${env_dir}/codex_before.toml"

  # Run WITHOUT --remove-legacy-name first
  run_installer "${env_dir}" --client codex --transport docker
  assert_rc 0 "codex merge without --remove-legacy-name"
  assert_no_bom_and_lf "${codex_cfg}" "codex merged toml"
  assert_files_identical "${codex_cfg}.bak" "${env_dir}/codex_before.toml" "codex .bak matches original"

  local body
  body="$(cat "${codex_cfg}")"
  assert_contains "${body}" "# User header comment" "codex preserves comment"
  assert_contains "${body}" 'model = "o3"' "codex preserves top-level key"
  assert_contains "${body}" "[mcp_servers.other]" "codex preserves other server"
  assert_contains "${body}" "[mcp_servers.other.env]" "codex preserves other subtable"
  assert_contains "${body}" "[mcp_servers.agent-mcp-v2]" "codex preserves agent-mcp-v2"
  assert_contains "${body}" "[features]" "codex preserves features"
  assert_contains "${body}" "not a section header" "codex preserves multiline string content"
  assert_contains "${body}" 'LEGACY = "1"' "codex preserves legacy agent-mcp without flag"
  if grep -q 'command = "stale"' "${codex_cfg}"; then
    fail "codex quoted key update left stale entry behind"
  fi
  if grep -q 'OLD_VAR = "1"' "${codex_cfg}"; then
    fail "codex quoted key update left stale subtable behind"
  fi

  if [[ "${HAS_TOMLLIB}" -eq 1 ]]; then
    python3 - "${codex_cfg}" <<'PY' || fail "codex merged TOML failed tomllib parse/assertion"
import sys, tomllib
with open(sys.argv[1], 'rb') as fh:
    doc = tomllib.load(fh)
assert doc["model"] == "o3"
assert doc["mcp_servers"]["other"]["command"] == "npx"
assert doc["mcp_servers"]["agent-mcp-v2"]["command"] == "keep-v2"
srv = doc["mcp_servers"]["agent-devcontainers-orchestrator-mcp"]
assert srv["command"] == "docker"
assert srv["args"] == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]
PY
  fi

  # Now run WITH --remove-legacy-name
  run_installer "${env_dir}" --client codex --transport docker --remove-legacy-name
  assert_rc 0 "codex --remove-legacy-name"
  if grep -qE '(LEGACY|command = "old")' "${codex_cfg}"; then
    fail "codex --remove-legacy-name did not remove agent-mcp entries"
  fi
  assert_contains "$(cat "${codex_cfg}")" "[mcp_servers.agent-mcp-v2]" "codex --remove-legacy-name preserved agent-mcp-v2"

  # Idempotent rerun
  run_installer "${env_dir}" --client codex --transport docker
  assert_rc 0 "codex idempotent rerun"

  # Uninstall removes only server-name, preserves others and multiline string literal
  run_installer "${env_dir}" --client codex --uninstall
  assert_rc 0 "codex uninstall"
  if grep -q 'args = \["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"\]' "${codex_cfg}"; then
    fail "codex uninstall left server args behind"
  fi
  assert_contains "$(cat "${codex_cfg}")" "[mcp_servers.other]" "codex uninstall kept other"
  assert_contains "$(cat "${codex_cfg}")" "[mcp_servers.agent-mcp-v2]" "codex uninstall kept agent-mcp-v2"
  assert_contains "$(cat "${codex_cfg}")" "not a section header" "codex uninstall kept multiline literal"
  if [[ "${HAS_TOMLLIB}" -eq 1 ]]; then
    python3 - "${codex_cfg}" <<'PY' || fail "codex uninstall tomllib check failed"
import sys, tomllib
with open(sys.argv[1], 'rb') as fh:
    doc = tomllib.load(fh)
assert "agent-devcontainers-orchestrator-mcp" not in doc["mcp_servers"]
assert "other" in doc["mcp_servers"]
assert "agent-mcp-v2" in doc["mcp_servers"]
assert "[mcp_servers.agent-devcontainers-orchestrator-mcp]" in doc["notes"]["banner"]
PY
  fi

  # Inline / dotted legacy key under [mcp_servers] without prefix collision
  cat > "${codex_cfg}" <<'EOF'
[mcp_servers]
"agent-mcp" = { command = "old-inline" }
agent-mcp-v2 = { command = "keep-inline-v2" }
EOF
  run_installer "${env_dir}" --client codex --transport docker --remove-legacy-name
  assert_rc 0 "codex --remove-legacy-name inline key"
  if grep -q 'old-inline' "${codex_cfg}"; then
    fail "codex --remove-legacy-name did not remove inline agent-mcp"
  fi
  assert_contains "$(cat "${codex_cfg}")" 'keep-inline-v2' "codex --remove-legacy-name preserved inline agent-mcp-v2"

  # Corrupt TOML aborts non-zero with offending path, no .bak, file untouched
  printf '[mcp_servers.broken\ncommand = "x"\n' > "${codex_cfg}"
  cp "${codex_cfg}" "${env_dir}/corrupt.toml"
  rm -f "${codex_cfg}.bak"
  run_installer "${env_dir}" --client codex --transport docker
  assert_nonzero "corrupt TOML"
  assert_contains "${RUN_ERR}" "${codex_cfg}" "corrupt TOML stderr has path"
  assert_not_exists "${codex_cfg}.bak" "corrupt TOML no .bak"
  assert_files_identical "${codex_cfg}" "${env_dir}/corrupt.toml" "corrupt TOML untouched"

  run_installer "${env_dir}" --client codex --transport docker --dry-run
  assert_nonzero "corrupt TOML --dry-run"
  assert_files_identical "${codex_cfg}" "${env_dir}/corrupt.toml" "corrupt TOML --dry-run untouched"

  # Gate 2 F4: non-table mcp_servers must fail non-zero under --uninstall without .bak or edits
  local bad_toml="${env_dir}/bad_type.toml"
  printf 'mcp_servers = "bad"\n' > "${bad_toml}"
  cp "${bad_toml}" "${env_dir}/bad_type_orig.toml"
  rm -f "${bad_toml}.bak"
  run_installer "${env_dir}" --target "${bad_toml}" --format toml --uninstall
  assert_nonzero "non-table mcp_servers --target --uninstall"
  assert_contains "${RUN_ERR}" "${bad_toml}" "non-table mcp_servers stderr has path"
  assert_not_exists "${bad_toml}.bak" "non-table mcp_servers --uninstall must not create .bak"
  assert_files_identical "${bad_toml}" "${env_dir}/bad_type_orig.toml" "non-table mcp_servers --uninstall untouched"

  printf 'mcp_servers = "bad"\n' > "${codex_cfg}"
  cp "${codex_cfg}" "${env_dir}/codex_bad_type_orig.toml"
  rm -f "${codex_cfg}.bak"
  run_installer "${env_dir}" --client codex --uninstall
  assert_nonzero "non-table mcp_servers --client codex --uninstall"
  assert_contains "${RUN_ERR}" "${codex_cfg}" "non-table mcp_servers codex stderr has path"
  assert_not_exists "${codex_cfg}.bak" "non-table mcp_servers codex must not create .bak"
  assert_files_identical "${codex_cfg}" "${env_dir}/codex_bad_type_orig.toml" "non-table mcp_servers codex untouched"

  pass
}

# ---------------------------------------------------------------------------
# 3. Universal Flags, Topology Matrix, Auto-Detect, Validation
# ---------------------------------------------------------------------------
test_universal_and_topologies() {
  local env_dir
  env_dir="$(new_env_dir universal)"

  # --print + --format matrix (writes zero files)
  run_installer "${env_dir}" --print --transport docker
  assert_rc 0 "--print default"
  json_eval_str "${RUN_OUT}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "docker"' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "docker"' || fail "--print default JSON"

  run_installer "${env_dir}" --print --client vscode --transport docker
  assert_rc 0 "--print --client vscode default format"
  json_eval_str "${RUN_OUT}" \
    'data["servers"]["agent-devcontainers-orchestrator-mcp"]["type"] == "stdio"' \
    '.servers["agent-devcontainers-orchestrator-mcp"].type == "stdio"' || fail "--print --client vscode"

  run_installer "${env_dir}" --print --client codex --transport docker
  assert_rc 0 "--print --client codex default format"
  assert_contains "${RUN_OUT}" "[mcp_servers.agent-devcontainers-orchestrator-mcp]" "--print --client codex toml"

  run_installer "${env_dir}" --print --client antigravity --transport docker
  assert_rc 0 "--print --client antigravity default plugin format"
  json_eval_str "${RUN_OUT}" \
    '"plugin.json" in data and "mcp_config.json" in data and "mcp" in data["mcp_config.json"]["mcpServers"]' \
    'has("plugin.json") and has("mcp_config.json") and (.["mcp_config.json"].mcpServers | has("mcp"))' || fail "--print --client antigravity plugin"

  run_installer "${env_dir}" --print --client antigravity --mode config --transport docker
  assert_rc 0 "--print --client antigravity --mode config"
  json_eval_str "${RUN_OUT}" \
    '"agent-devcontainers-orchestrator-mcp" in data["mcpServers"]' \
    '.mcpServers | has("agent-devcontainers-orchestrator-mcp")' || fail "--print --client antigravity --mode config"

  run_installer "${env_dir}" --print --client claude-code --transport docker
  assert_rc 0 "--print --client claude-code default plugin format"
  json_eval_str "${RUN_OUT}" \
    '".claude-plugin/plugin.json" in data and ".mcp.json" in data and "agent-devcontainers-orchestrator-mcp" in data[".mcp.json"]["mcpServers"]' \
    'has(".claude-plugin/plugin.json") and has(".mcp.json") and (.[".mcp.json"].mcpServers | has("agent-devcontainers-orchestrator-mcp"))' || fail "--print --client claude-code plugin"

  run_installer "${env_dir}" --print --format servers --transport docker
  assert_rc 0 "--print --format servers"
  json_eval_str "${RUN_OUT}" \
    'data["servers"]["agent-devcontainers-orchestrator-mcp"]["type"] == "stdio"' \
    '.servers["agent-devcontainers-orchestrator-mcp"].type == "stdio"' || fail "--print --format servers"

  run_installer "${env_dir}" --print --format toml --transport docker
  assert_rc 0 "--print --format toml"
  assert_contains "${RUN_OUT}" "[mcp_servers.agent-devcontainers-orchestrator-mcp]" "--print --format toml"

  # Gate 2 F1: --print --mode plugin (without --client) prints Antigravity plugin bundle
  run_installer "${env_dir}" --print --transport docker --mode plugin
  assert_rc 0 "--print --mode plugin without --client"
  json_eval_str "${RUN_OUT}" \
    '"plugin.json" in data and "mcp_config.json" in data and "mcp" in data["mcp_config.json"]["mcpServers"]' \
    'has("plugin.json") and has("mcp_config.json") and (.["mcp_config.json"].mcpServers | has("mcp"))' || fail "F1: --print --mode plugin schema mismatch"

  # Gate 2 F2: --print --client antigravity --mode plugin --format json emits key "mcp"
  run_installer "${env_dir}" --print --transport docker --client antigravity --mode plugin --format json
  assert_rc 0 "--print --client antigravity --mode plugin --format json"
  json_eval_str "${RUN_OUT}" \
    '"mcp" in data["mcpServers"] and "agent-devcontainers-orchestrator-mcp" not in data["mcpServers"]' \
    '(.mcpServers | has("mcp")) and (.mcpServers | has("agent-devcontainers-orchestrator-mcp") | not)' || fail "F2: antigravity plugin --format json must emit mcp key"

  # Ensure --print wrote zero files into home/xdg
  if [[ -n "$(ls -A "${env_dir}/home")" || -n "$(ls -A "${env_dir}/xdg")" ]]; then
    fail "--print must write zero files"
  fi

  # Topology payloads via --print
  run_installer "${env_dir}" --print --transport wsl
  assert_rc 0 "--transport wsl"
  json_eval_str "${RUN_OUT}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "wsl.exe" and data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["args"] == ["-e", "docker", "exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "wsl.exe" and .mcpServers["agent-devcontainers-orchestrator-mcp"].args == ["-e", "docker", "exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' || fail "--transport wsl args"

  run_installer "${env_dir}" --print --wsl-distro Ubuntu-24.04
  assert_rc 0 "--wsl-distro"
  json_eval_str "${RUN_OUT}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "wsl.exe" and data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["args"] == ["-d", "Ubuntu-24.04", "-e", "docker", "exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "wsl.exe" and .mcpServers["agent-devcontainers-orchestrator-mcp"].args == ["-d", "Ubuntu-24.04", "-e", "docker", "exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' || fail "--wsl-distro args"

  run_installer "${env_dir}" --print --ssh ops@vps.example.com
  assert_rc 0 "--ssh without port"
  json_eval_str "${RUN_OUT}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "ssh" and data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["args"] == ["-T", "ops@vps.example.com", "docker", "exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "ssh" and .mcpServers["agent-devcontainers-orchestrator-mcp"].args == ["-T", "ops@vps.example.com", "docker", "exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp"]' || fail "--ssh args"

  run_installer "${env_dir}" --print --ssh ops@vps.example.com --ssh-port 2222 --container my-orch --ro --holder-prefix team/a
  assert_rc 0 "--ssh with port + ro + holder-prefix"
  json_eval_str "${RUN_OUT}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["command"] == "ssh" and data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["args"] == ["-T", "-p", "2222", "ops@vps.example.com", "docker", "exec", "-i", "my-orch", "agent-devcontainers-orchestrator-mcp", "--ro", "--holder-prefix", "team/a"]' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "ssh" and .mcpServers["agent-devcontainers-orchestrator-mcp"].args == ["-T", "-p", "2222", "ops@vps.example.com", "docker", "exec", "-i", "my-orch", "agent-devcontainers-orchestrator-mcp", "--ro", "--holder-prefix", "team/a"]' || fail "--ssh + port + ro + holder-prefix args"

  run_installer "${env_dir}" --print --transport docker --rw
  assert_rc 0 "--transport docker --rw"
  json_eval_str "${RUN_OUT}" \
    'data["mcpServers"]["agent-devcontainers-orchestrator-mcp"]["args"] == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp", "--rw"]' \
    '.mcpServers["agent-devcontainers-orchestrator-mcp"].args == ["exec", "-i", "devcontainer-orchestrator", "agent-devcontainers-orchestrator-mcp", "--rw"]' || fail "--rw args"

  # --target with mcpServers, servers, and toml
  local t_json="${env_dir}/custom/mcp.json"
  run_installer "${env_dir}" --target "${t_json}" --format servers --transport docker
  assert_rc 0 "--target --format servers"
  assert_no_bom_and_lf "${t_json}" "--target servers"
  json_eval_file "${t_json}" \
    'data["servers"]["agent-devcontainers-orchestrator-mcp"]["type"] == "stdio"' \
    '.servers["agent-devcontainers-orchestrator-mcp"].type == "stdio"' || fail "--target servers payload"

  if [[ "${HAS_PYTHON3}" -eq 1 ]]; then
    local t_toml="${env_dir}/custom/config.toml"
    run_installer "${env_dir}" --target "${t_toml}" --format toml --transport docker
    assert_rc 0 "--target --format toml"
    assert_no_bom_and_lf "${t_toml}" "--target toml"
    assert_contains "$(cat "${t_toml}")" "[mcp_servers.agent-devcontainers-orchestrator-mcp]" "--target toml content"
  fi

  # Auto-detect + --yes + non-TTY failure + duplicate --client deduplication
  local env_auto
  env_auto="$(new_env_dir auto_detect)"
  # Empty home -> auto-detect fails non-zero on install, exits 0 on --uninstall
  run_installer "${env_auto}" --transport docker --yes
  assert_nonzero "auto-detect with no clients"
  run_installer "${env_auto}" --uninstall
  assert_rc 0 "auto-detect --uninstall with no clients"

  # Create antigravity & cursor dirs (and ensure gemini-cli is NOT falsely detected from .gemini/config)
  mkdir -p "${env_auto}/home/.gemini/config" "${env_auto}/home/.cursor"
  run_installer "${env_auto}" --transport docker
  assert_nonzero "auto-detect non-TTY without --yes must fail"
  assert_not_exists "${env_auto}/home/.cursor/mcp.json" "non-TTY abort must not write files"

  run_installer "${env_auto}" --transport docker --dry-run
  assert_rc 0 "auto-detect --dry-run without --yes succeeds"
  assert_not_exists "${env_auto}/home/.cursor/mcp.json" "auto-detect --dry-run must not write"

  run_installer "${env_auto}" --transport docker --yes
  assert_rc 0 "auto-detect --yes succeeds"
  assert_file_exists "${env_auto}/home/.gemini/config/plugins/agent-devcontainers-orchestrator/plugin.json" "auto-detect installed antigravity plugin"
  assert_file_exists "${env_auto}/home/.cursor/mcp.json" "auto-detect installed cursor config"
  assert_not_exists "${env_auto}/home/.gemini/settings.json" "gemini-cli must not false-positive from .gemini/config"

  # Duplicate --client deduplication preserves original .bak
  local env_dup
  env_dup="$(new_env_dir dup_client)"
  mkdir -p "${env_dup}/home/.cursor"
  printf '{"mcpServers":{"sentinel":{"command":"keep"}}}\n' > "${env_dup}/home/.cursor/mcp.json"
  cp "${env_dup}/home/.cursor/mcp.json" "${env_dup}/orig.json"
  run_installer "${env_dup}" --client cursor --client cursor --transport docker
  assert_rc 0 "duplicate --client cursor"
  assert_files_identical "${env_dup}/home/.cursor/mcp.json.bak" "${env_dup}/orig.json" "duplicate --client must not overwrite .bak"

  # Help exits 0
  run_installer "${env_dir}" --help
  assert_rc 0 "--help"

  # Validation failures
  local -a invalid_cmds=(
    "--transport ssh"
    "--ssh -oProxyCommand=calc"
    "--ro --rw"
    "--print --target ${env_dir}/x.json"
    "--print --uninstall"
    "--format servers --client cursor"
    "--wsl-distro Ubuntu --transport docker"
    "--ssh ops@host --transport wsl"
    "--ssh-port 2222"
    "--ssh ops@host --ssh-port 0"
    "--ssh ops@host --ssh-port 70000"
    "--mode plugin --client cursor"
    "--target ${env_dir}/x.json --mode plugin"
    "--target ${env_dir}/x.json --client cursor"
    "--print --mode config --format plugin"
    "--client unknown-ide"
  )
  local c
  for c in "${invalid_cmds[@]}"; do
    # shellcheck disable=SC2086
    run_installer "${env_dir}" ${c}
    assert_nonzero "invalid CLI: ${c}"
  done

  # Empty string flag value rejection
  run_installer "${env_dir}" --container ""
  assert_nonzero "empty --container rejected"
  run_installer "${env_dir}" --server-name ""
  assert_nonzero "empty --server-name rejected"

  pass
}

# ---------------------------------------------------------------------------
# 4. Parser Fallback Tests (jq-only & no-parser)
# ---------------------------------------------------------------------------
test_parser_fallbacks() {
  local env_dir
  env_dir="$(new_env_dir fallbacks)"

  # Build minimal utility dir without python3 or jq
  local base_bin="${env_dir}/base_bin"
  mkdir -p "${base_bin}"
  local tools=(bash sh cat cp mv rm mkdir dirname basename uname grep sed awk tr od head wc env mktemp cmp ls printf touch chmod readlink realpath date stat cut sort uniq tee)
  local t
  for t in "${tools[@]}"; do
    local p
    p="$(command -v "${t}" 2>/dev/null || true)"
    if [[ -n "${p}" ]]; then
      ln -sf "${p}" "${base_bin}/${t}"
    fi
  done
  if command -v cygpath >/dev/null 2>&1; then
    ln -sf "$(command -v cygpath)" "${base_bin}/cygpath"
  fi
  # Failing python3 stub (simulates Windows Store python3.exe stub or missing python)
  cat > "${base_bin}/python3" <<'EOF'
#!/usr/bin/env bash
exit 9009
EOF
  chmod +x "${base_bin}/python3"

  # 4a. jq-only fallback (when jq exists and python3 fails)
  if [[ "${HAS_JQ}" -eq 1 ]]; then
    local jq_bin="${env_dir}/jq_bin"
    cp -R "${base_bin}" "${jq_bin}"
    ln -sf "$(command -v jq)" "${jq_bin}/jq"

    local env_jq
    env_jq="$(new_env_dir fallback_jq)"
    mkdir -p "${env_jq}/home/.cursor"
    printf '{"keep":1,"mcpServers":{"other":{"command":"echo"}}}\n' > "${env_jq}/home/.cursor/mcp.json"

    run_installer_with_path "${env_jq}" "${jq_bin}" --client cursor --transport docker
    assert_rc 0 "jq-only fallback JSON merge"
    assert_no_bom_and_lf "${env_jq}/home/.cursor/mcp.json" "jq-only output"
    jq -e '.keep == 1 and .mcpServers.other.command == "echo" and .mcpServers["agent-devcontainers-orchestrator-mcp"].command == "docker"' "${env_jq}/home/.cursor/mcp.json" >/dev/null || fail "jq-only merge verification failed"

    # jq-only with 0-byte file
    : > "${env_jq}/home/.cursor/mcp.json"
    run_installer_with_path "${env_jq}" "${jq_bin}" --client cursor --transport docker
    assert_rc 0 "jq-only 0-byte file"
    jq -e '.mcpServers["agent-devcontainers-orchestrator-mcp"].command == "docker"' "${env_jq}/home/.cursor/mcp.json" >/dev/null || fail "jq-only 0-byte verification failed"

    # jq-only plugin install
    run_installer_with_path "${env_jq}" "${jq_bin}" --client antigravity --transport docker
    assert_rc 0 "jq-only antigravity plugin"
    assert_file_exists "${env_jq}/home/.gemini/config/plugins/agent-devcontainers-orchestrator/plugin.json" "jq-only antigravity plugin.json"

    # jq-only codex TOML mutation must fail cleanly and print manual snippet
    run_installer_with_path "${env_jq}" "${jq_bin}" --client codex --transport docker
    assert_nonzero "jq-only codex config mutation must fail without python3"
    assert_contains "${RUN_OUT}${RUN_ERR}" "[mcp_servers.agent-devcontainers-orchestrator-mcp]" "jq-only codex prints manual TOML snippet"
  fi

  # 4b. No-parser fallback (neither python3 nor jq works)
  local env_noparser
  env_noparser="$(new_env_dir fallback_noparser)"

  # --print still succeeds via pure bash escaping
  run_installer_with_path "${env_noparser}" "${base_bin}" --print --transport docker --holder-prefix 'team/"quoted"\path'
  assert_rc 0 "no-parser --print still succeeds"
  assert_contains "${RUN_OUT}" "agent-devcontainers-orchestrator-mcp" "no-parser --print output"

  # Config mutation exits non-zero with error + manual snippet
  run_installer_with_path "${env_noparser}" "${base_bin}" --client cursor --transport docker
  assert_nonzero "no-parser config mutation exits non-zero"
  assert_contains "${RUN_OUT}${RUN_ERR}" "mcpServers" "no-parser prints manual JSON snippet"

  pass
}

test_plugin_antigravity
test_plugin_claude_code
test_config_json_lifecycle
test_config_json_corrupt
test_config_toml_lifecycle
test_universal_and_topologies
test_parser_fallbacks

echo "install_mcp_sh_test.sh: ${PASS_COUNT} test groups passed, ${FAIL_COUNT} failures"
if [[ "${FAIL_COUNT}" -ne 0 ]]; then
  exit 1
fi
