#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE_FILE="${DEV_ENGINE_COMPOSE_FILE:-${SCRIPT_DIR}/docker-compose.yml}"
CONTAINER_NAME="${DEV_ENGINE_CONTAINER:-dev-engine}"

usage() {
  cat <<'EOF'
Usage: dev-engine.sh <command> [args...]

Commands:
  up                 Start dev-engine daemon in the background
  down               Stop dev-engine daemon
  logs               Follow dev-engine daemon logs
  mcp [flags]        Run agent-mcp stdio server inside dev-engine
  <dev-engine args>  Forward CLI subcommand to dev-engine container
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
    exec docker exec -i "${CONTAINER_NAME}" agent-mcp "$@"
    ;;
  -h|--help|help)
    usage
    ;;
  *)
    exec docker exec -i "${CONTAINER_NAME}" dev-engine "$@"
    ;;
esac