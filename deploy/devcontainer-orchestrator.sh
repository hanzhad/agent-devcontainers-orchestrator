#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE_FILE="${DEVCONTAINER_ORCHESTRATOR_COMPOSE_FILE:-${SCRIPT_DIR}/docker-compose.yml}"
CONTAINER_NAME="${DEVCONTAINER_ORCHESTRATOR_CONTAINER:-devcontainer-orchestrator}"

usage() {
  cat <<'EOF'
Usage: devcontainer-orchestrator.sh <command> [args...]

Commands:
  up                                Start devcontainer-orchestrator daemon in the background
  down                              Stop devcontainer-orchestrator daemon
  restart [--mode rpc|slots] [--timeout <sec>]
                                    Quiesce, restart the daemon container, and wait for readiness
  update [--mode rpc|slots] [--timeout <sec>] [--build] [--force]
                                    Pull or build the image, then quiesce and recreate if changed
  logs                              Follow devcontainer-orchestrator daemon logs
  mcp [flags]                       Run agent-devcontainers-orchestrator-mcp stdio server inside devcontainer-orchestrator
  <devcontainer-orchestrator args>  Forward CLI subcommand to devcontainer-orchestrator container
EOF
}

validate_mode() {
  case "$1" in
    rpc|slots)
      return 0
      ;;
    *)
      echo "Error: invalid --mode '$1' (expected rpc or slots)." >&2
      return 1
      ;;
  esac
}

validate_timeout() {
  if [[ "$1" =~ ^[0-9]+s?$ ]] && [[ "${1%s}" -gt 0 ]]; then
    return 0
  fi
  echo "Error: invalid --timeout '$1' (expected positive integer seconds)." >&2
  return 1
}

run_graceful_restart() {
  local action="$1"
  local mode="$2"
  local timeout="$3"
  local timeout_arg="${timeout}"
  if [[ "${timeout_arg}" =~ ^[0-9]+$ ]]; then
    timeout_arg="${timeout_arg}s"
  fi

  local ready_interval="${DEVCONTAINER_ORCHESTRATOR_READY_INTERVAL:-0.2}"
  local ready_attempts="${DEVCONTAINER_ORCHESTRATOR_READY_ATTEMPTS:-150}"

  if ! docker exec -i "${CONTAINER_NAME}" devcontainer-orchestrator quiesce --mode "${mode}" --wait --timeout "${timeout_arg}"; then
    echo "Error: quiesce --wait failed; disabling quiesce mode." >&2
    docker exec -i "${CONTAINER_NAME}" devcontainer-orchestrator quiesce --off || true
    return 1
  fi

  case "${action}" in
    restart)
      docker compose -f "${COMPOSE_FILE}" restart
      ;;
    update)
      docker compose -f "${COMPOSE_FILE}" up -d
      ;;
    *)
      echo "Error: unsupported graceful restart action '${action}'." >&2
      return 1
      ;;
  esac

  local attempt=1
  while [[ "${attempt}" -le "${ready_attempts}" ]]; do
    if docker exec -i "${CONTAINER_NAME}" devcontainer-orchestrator status --json >/dev/null 2>&1; then
      return 0
    fi
    sleep "${ready_interval}"
    attempt=$((attempt + 1))
  done

  echo "Error: daemon did not become ready after ${action}." >&2
  return 1
}

cmd_restart() {
  local mode="rpc"
  local timeout="60"

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --mode)
        if [[ $# -lt 2 ]]; then
          echo "Error: --mode requires a value." >&2
          exit 1
        fi
        mode="$2"
        shift 2
        ;;
      --mode=*)
        mode="${1#--mode=}"
        shift
        ;;
      --timeout)
        if [[ $# -lt 2 ]]; then
          echo "Error: --timeout requires a value." >&2
          exit 1
        fi
        timeout="$2"
        shift 2
        ;;
      --timeout=*)
        timeout="${1#--timeout=}"
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        echo "Error: unknown restart option '$1'." >&2
        usage >&2
        exit 1
        ;;
    esac
  done

  validate_mode "${mode}"
  validate_timeout "${timeout}"
  run_graceful_restart restart "${mode}" "${timeout}"
}

cmd_update() {
  local mode="rpc"
  local timeout="60"
  local do_build=0
  local force=0

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --mode)
        if [[ $# -lt 2 ]]; then
          echo "Error: --mode requires a value." >&2
          exit 1
        fi
        mode="$2"
        shift 2
        ;;
      --mode=*)
        mode="${1#--mode=}"
        shift
        ;;
      --timeout)
        if [[ $# -lt 2 ]]; then
          echo "Error: --timeout requires a value." >&2
          exit 1
        fi
        timeout="$2"
        shift 2
        ;;
      --timeout=*)
        timeout="${1#--timeout=}"
        shift
        ;;
      --build)
        do_build=1
        shift
        ;;
      --force)
        force=1
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        echo "Error: unknown update option '$1'." >&2
        usage >&2
        exit 1
        ;;
    esac
  done

  validate_mode "${mode}"
  validate_timeout "${timeout}"

  if [[ "${do_build}" -eq 1 ]]; then
    docker compose -f "${COMPOSE_FILE}" build
  else
    docker compose -f "${COMPOSE_FILE}" pull
  fi

  if [[ "${force}" -eq 0 ]]; then
    local compose_images="" image_ref="" running_id="" target_id=""
    compose_images="$(docker compose -f "${COMPOSE_FILE}" config --images 2>/dev/null || true)"
    image_ref="${compose_images%%$'\n'*}"
    if [[ -z "${image_ref}" ]]; then
      image_ref="${DEVCONTAINER_ORCHESTRATOR_IMAGE:-ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest}"
    fi
    running_id="$(docker inspect --format '{{.Image}}' "${CONTAINER_NAME}" 2>/dev/null || true)"
    target_id="$(docker image inspect --format '{{.Id}}' "${image_ref}" 2>/dev/null || true)"
    if [[ -n "${running_id}" && -n "${target_id}" && "${running_id}" == "${target_id}" ]]; then
      echo "Daemon image is already up to date (${running_id})."
      return 0
    fi
  fi

  run_graceful_restart update "${mode}" "${timeout}"
}

if [[ $# -eq 0 ]]; then
  usage
  exit 1
fi

case "$1" in
  up)
    shift
    exec docker compose -f "${COMPOSE_FILE}" up -d "$@"
    ;;
  down)
    shift
    exec docker compose -f "${COMPOSE_FILE}" down "$@"
    ;;
  restart)
    shift
    cmd_restart "$@"
    ;;
  update)
    shift
    cmd_update "$@"
    ;;
  logs)
    shift
    exec docker compose -f "${COMPOSE_FILE}" logs -f "$@"
    ;;
  mcp)
    shift
    exec docker exec -i "${CONTAINER_NAME}" agent-devcontainers-orchestrator-mcp "$@"
    ;;
  -h|--help|help)
    usage
    ;;
  *)
    if [[ -t 0 && ( -t 1 || -t 2 ) ]]; then
      exec docker exec -it "${CONTAINER_NAME}" devcontainer-orchestrator "$@"
    else
      exec docker exec -i "${CONTAINER_NAME}" devcontainer-orchestrator "$@"
    fi
    ;;
esac
