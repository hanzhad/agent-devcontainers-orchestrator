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
  logs                              Follow devcontainer-orchestrator daemon logs
  mcp [flags]                       Run agent-devcontainers-orchestrator-mcp stdio server inside devcontainer-orchestrator
  <devcontainer-orchestrator args>  Forward CLI subcommand to devcontainer-orchestrator container
EOF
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
