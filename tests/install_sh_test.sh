#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALLER="${ROOT_DIR}/deploy/install.sh"

if [[ ! -f "${INSTALLER}" ]]; then
  echo "FAIL: installer not found at ${INSTALLER}" >&2
  exit 1
fi

if ! command -v python3 >/dev/null 2>&1 || ! python3 -c 'import json' >/dev/null 2>&1; then
  echo "FAIL: working python3 with json module is required" >&2
  exit 1
fi

PASS_COUNT=0
FAIL_COUNT=0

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

detect_os() {
  case "$(uname -s)" in
    Linux*) printf 'linux' ;;
    Darwin*) printf 'darwin' ;;
    *)
      echo "FAIL: unsupported test OS: $(uname -s)" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64) printf 'amd64' ;;
    aarch64|arm64) printf 'arm64' ;;
    *)
      echo "FAIL: unsupported test arch: $(uname -m)" >&2
      exit 1
      ;;
  esac
}

sha256_file() {
  local target="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${target}" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "${target}" | awk '{print $1}'
  else
    python3 -c 'import hashlib, sys; print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "${target}"
  fi
}

new_env_dir() {
  local name="$1"
  local d="${TEST_ROOT}/${name}"
  rm -rf "${d}"
  mkdir -p "${d}/home" "${d}/xdg" "${d}/work"
  printf '%s' "${d}"
}

create_fixture_dir() {
  local dir="$1"
  local corrupt_checksum="${2:-0}"
  local os_name arch_name bin_name ado_hash compose_hash
  os_name="$(detect_os)"
  arch_name="$(detect_arch)"
  bin_name="ado-${os_name}-${arch_name}"

  mkdir -p "${dir}"
  cat > "${dir}/${bin_name}" <<'EOF'
#!/usr/bin/env sh
echo "ado mock 1.0.0"
EOF
  chmod +x "${dir}/${bin_name}"

  cat > "${dir}/docker-compose.yml" <<'EOF'
services:
  orchestrator:
    image: ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest
EOF

  ado_hash="$(sha256_file "${dir}/${bin_name}")"
  compose_hash="$(sha256_file "${dir}/docker-compose.yml")"
  if [[ "${corrupt_checksum}" -eq 1 ]]; then
    ado_hash="0000000000000000000000000000000000000000000000000000000000000000"
  fi

  cat > "${dir}/SHA256SUMS" <<EOF
${ado_hash}  ${bin_name}
${compose_hash}  docker-compose.yml
EOF
}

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

assert_file_exists() {
  local f="$1"
  local ctx="$2"
  if [[ ! -f "${f}" ]]; then
    fail "${ctx}: expected file to exist: ${f}"
    return 1
  fi
}

assert_executable() {
  local f="$1"
  local ctx="$2"
  if [[ ! -x "${f}" ]]; then
    fail "${ctx}: expected file to be executable: ${f}"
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

assert_json_str() {
  local json_text="$1"
  local py_check="$2"
  local ctx="$3"
  if ! python3 -c 'import json, sys; data = json.loads(sys.stdin.read()); ok = eval(sys.argv[1], {"data": data, "isinstance": isinstance, "str": str, "bool": bool, "list": list, "dict": dict, "int": int}); sys.exit(0 if ok else 1)' "${py_check}" <<<"${json_text}"
  then
    fail "${ctx}: JSON check failed (${py_check}); got=${json_text}"
    return 1
  fi
}

assert_json_file() {
  local file="$1"
  local py_check="$2"
  local ctx="$3"
  assert_file_exists "${file}" "${ctx}" || return 1
  if ! python3 - "${file}" "${py_check}" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as fh:
    data = json.load(fh)
ok = eval(sys.argv[2], {"data": data, "isinstance": isinstance, "str": str, "bool": bool, "list": list, "dict": dict, "int": int})
sys.exit(0 if ok else 1)
PY
  then
    fail "${ctx}: JSON file check failed (${py_check}) on ${file}"
    return 1
  fi
}

# 1. --detect --json
test_detect_json() {
  local env_dir
  env_dir="$(new_env_dir detect_json)"
  run_installer "${env_dir}" --detect --json
  assert_rc 0 "detect --json" || return
  assert_json_str "${RUN_OUT}" \
    'isinstance(data, dict) and isinstance(data.get("os"), str) and bool(data["os"]) and isinstance(data.get("arch"), str) and bool(data["arch"]) and isinstance(data.get("is_wsl"), bool) and isinstance(data.get("has_docker"), bool) and isinstance(data.get("recommended_role"), str) and bool(data["recommended_role"]) and isinstance(data.get("recommended_transport"), str) and bool(data["recommended_transport"]) and isinstance(data.get("detected_clients"), list)' \
    "detect --json schema" || return
  pass
}

# 2. --dry-run --yes --role both --transport docker --json
test_dry_run_json() {
  local env_dir work
  env_dir="$(new_env_dir dry_run)"
  work="${env_dir}/work"
  run_installer "${env_dir}" \
    --dry-run --yes --role both --transport docker \
    --bin-dir "${work}/bin" --config "${work}/client.json" --core-dir "${work}/core" \
    --json
  assert_rc 0 "dry-run --json" || return
  assert_json_str "${RUN_OUT}" 'isinstance(data, dict)' "dry-run --json valid JSON" || return
  if [[ -n "$(find "${work}" -mindepth 1 -print -quit)" ]]; then
    fail "dry-run created unexpected files in ${work}"
    return
  fi
  pass
}

# 3. Client SSH install with SHA256SUMS verification
test_client_ssh_install() {
  local env_dir work fixture
  env_dir="$(new_env_dir client_ssh)"
  work="${env_dir}/work"
  fixture="${env_dir}/fixture"
  create_fixture_dir "${fixture}" 0

  run_installer "${env_dir}" \
    --yes --role client --transport ssh --ssh-target ops@vps.example \
    --bin-dir "${work}/bin" --config "${work}/client.json" \
    --download-base-url "file://${fixture}"
  assert_rc 0 "client ssh install" || return
  assert_file_exists "${work}/bin/ado" "installed ado binary" || return
  assert_executable "${work}/bin/ado" "installed ado executable" || return
  if [[ "$("${work}/bin/ado")" != "ado mock 1.0.0" ]]; then
    fail "installed ado binary output mismatch"
    return
  fi
  assert_json_file "${work}/client.json" \
    'data.get("version") == 1 and data.get("transport") == "ssh" and data.get("ssh_target") == "ops@vps.example"' \
    "client.json ssh config" || return
  pass
}

# 4. Checksum mismatch rejected without installing ado
test_checksum_mismatch_rejected() {
  local env_dir work fixture
  env_dir="$(new_env_dir checksum_mismatch)"
  work="${env_dir}/work"
  fixture="${env_dir}/fixture"
  create_fixture_dir "${fixture}" 1

  run_installer "${env_dir}" \
    --yes --role client --transport ssh --ssh-target ops@vps.example \
    --bin-dir "${work}/bin" --config "${work}/client.json" \
    --download-base-url "file://${fixture}"
  assert_nonzero "checksum mismatch exit status" || return
  assert_not_exists "${work}/bin/ado" "checksum mismatch must not install ado" || return
  pass
}

# 5. --client cursor merges MCP entry and preserves existing-server
test_cursor_mcp_merge() {
  local env_dir work fixture cursor_cfg
  env_dir="$(new_env_dir cursor_merge)"
  work="${env_dir}/work"
  fixture="${env_dir}/fixture"
  create_fixture_dir "${fixture}" 0

  cursor_cfg="${env_dir}/home/.cursor/mcp.json"
  mkdir -p "$(dirname "${cursor_cfg}")"
  cat > "${cursor_cfg}" <<'EOF'
{
  "mcpServers": {
    "existing-server": {
      "command": "node",
      "args": ["existing.js"]
    }
  }
}
EOF

  run_installer "${env_dir}" \
    --yes --role client --transport docker --client cursor \
    --bin-dir "${work}/bin" --config "${work}/client.json" \
    --download-base-url "file://${fixture}"
  assert_rc 0 "cursor MCP merge install" || return
  assert_json_file "${cursor_cfg}" \
    'data["mcpServers"]["existing-server"]["command"] == "node" and data["mcpServers"]["existing-server"]["args"] == ["existing.js"] and data["mcpServers"]["agent-devcontainers-orchestrator"]["command"] == "'"${work}"'/bin/ado" and data["mcpServers"]["agent-devcontainers-orchestrator"]["args"] == ["mcp"]' \
    "cursor mcp.json merged entry" || return
  pass
}

# 6. --role core --no-start installs docker-compose.yml only
test_core_no_start() {
  local env_dir work fixture
  env_dir="$(new_env_dir core_no_start)"
  work="${env_dir}/work"
  fixture="${env_dir}/fixture"
  create_fixture_dir "${fixture}" 0

  run_installer "${env_dir}" \
    --yes --role core --no-start \
    --core-dir "${work}/core" --bin-dir "${work}/bin" --config "${work}/client.json" \
    --download-base-url "file://${fixture}"
  assert_rc 0 "core --no-start install" || return
  assert_file_exists "${work}/core/docker-compose.yml" "installed docker-compose.yml" || return
  if ! cmp -s "${fixture}/docker-compose.yml" "${work}/core/docker-compose.yml"; then
    fail "installed docker-compose.yml differs from fixture"
    return
  fi
  assert_not_exists "${work}/bin/ado" "core-only must not install ado" || return
  assert_not_exists "${work}/client.json" "core-only must not write client.json" || return
  assert_not_exists "${env_dir}/home/.local/bin/ado" "core-only must not install default ado" || return
  assert_not_exists "${env_dir}/xdg/ado/client.json" "core-only must not write default client.json" || return
  pass
}

# 7. --role core --no-start fails when SHA256SUMS is missing
test_core_missing_checksums_file() {
  local env_dir work fixture
  env_dir="$(new_env_dir core_missing_sums)"
  work="${env_dir}/work"
  fixture="${env_dir}/fixture"
  create_fixture_dir "${fixture}" 0
  rm -f "${fixture}/SHA256SUMS"

  run_installer "${env_dir}" \
    --yes --role core --no-start \
    --core-dir "${work}/core" \
    --download-base-url "file://${fixture}"
  assert_nonzero "core missing SHA256SUMS exit status" || return
  assert_not_exists "${work}/core/docker-compose.yml" "missing SHA256SUMS must not install docker-compose.yml" || return
  pass
}

# 8. --role core --no-start fails when SHA256SUMS lacks docker-compose.yml entry
test_core_missing_compose_checksum_entry() {
  local env_dir work fixture
  env_dir="$(new_env_dir core_missing_compose_entry)"
  work="${env_dir}/work"
  fixture="${env_dir}/fixture"
  create_fixture_dir "${fixture}" 0
  grep -v 'docker-compose.yml' "${fixture}/SHA256SUMS" > "${fixture}/SHA256SUMS.tmp"
  mv "${fixture}/SHA256SUMS.tmp" "${fixture}/SHA256SUMS"

  run_installer "${env_dir}" \
    --yes --role core --no-start \
    --core-dir "${work}/core" \
    --download-base-url "file://${fixture}"
  assert_nonzero "core missing docker-compose.yml checksum entry exit status" || return
  assert_not_exists "${work}/core/docker-compose.yml" "missing compose checksum entry must not install docker-compose.yml" || return
  pass
}

test_detect_json
test_dry_run_json
test_client_ssh_install
test_checksum_mismatch_rejected
test_cursor_mcp_merge
test_core_no_start
test_core_missing_checksums_file
test_core_missing_compose_checksum_entry

echo "install_sh_test.sh: ${PASS_COUNT} passed, ${FAIL_COUNT} failed"
if [[ "${FAIL_COUNT}" -ne 0 ]]; then
  exit 1
fi
