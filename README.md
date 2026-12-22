# agent-devcontainers-orchestrator

## What It Is

`agent-devcontainers-orchestrator` is a self-hosted container pool orchestrator and security sandbox for parallel AI-agent development.
The system uses a two-part architecture:

1. **Core container (`devcontainer-orchestrator`):** Runs on your Linux, macOS, WSL2, or VPS host via Docker Compose and manages isolated devcontainer slots, Git mirrors, RAM secrets, and the zero-trust egress gateway.
2. **Native host client (`ado`):** Cross-platform Go binary (`linux`, `darwin`, `windows`) that serves MCP over `stdio` (`ado mcp`), manages the core stack (`ado core`), unlocks RAM secrets (`ado auth-unlock`), and bridges IPC over `docker`, `unix`, `wsl`, or `ssh` with zero open TCP ports.

Read [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for deployment, topologies, identity profiles, resource sizing, and daily usage.

## Why the Dev Containers Standard

The orchestrator builds on the open Dev Containers specification (`devcontainer.json` and `@devcontainers/cli`).
It supports multi-repository setups under `customizations.codespaces.repositories` and official Dev Container Features.
Teams keep standard project configs without custom image builders or proprietary container formats.
When a repository lacks `.devcontainer/`, the orchestrator fails fast with `ERR_DEVCONTAINER_MISSING`.

## Key Capabilities

- **Parallel slot pool:** Runs multiple isolated workspace volumes (`creating`, `active`, `parked`, `releasing`, `evicting`, `failed`, `removed`) from one repository.
- **Managed project cache and auto-clone:** Stores daemon-owned Git mirrors in the `ado-projects` volume (`${PROJECTS_ROOT:-ado-projects}:/projects`) and auto-clones or fetches `owner/repo` targets on `acquire`, `project_clone`, `init`, and `@main` reads.
- **Three-layer RAM scheduler and CPU caps:** Allows idle overcommit, queues heavy `exec` and `build` bursts by live cgroups v2 RAM, and enforces `MemoryHigh`. Set `POOL_CPU_LIMIT` for pool-wide `cpu.max` enforcement and `hostRequirements.cpus` in `devcontainer.json` for per-slot CPU caps.
- **Shared package caches:** Mounts named `type=volume` caches across projects and prunes stale files asynchronously via helper-container LRU.
- **Zero-trust network sandbox:** Locks every slot into an `internal: true` network behind an SSRF-safe allowlist gateway and `127.0.0.1` ephemeral port proxy.
- **Pre-CLI security validator:** Blocks host bind mounts, `initializeCommand`, `privileged: true`, host namespaces, and plaintext secrets before `@devcontainers/cli` runs.
- **Client-local `profile.json` and Verified pushes:** Verifies `.devcontainer/agent-devcontainer/profile.json` against GitHub API, holds active secrets strictly in daemon RAM, and signs GitHub App pushes via `git-remote-ado`.
- **Unified `ado` host client:** Runs `ado mcp` on the host using `client.json` (`transport`: `docker|unix|wsl|ssh`), scans local `.devcontainer/` edits (`config_source`: `auto|local|remote`), holds `lease_token` in session memory, and bridges IPC with zero open TCP ports.
- **Portable project references:** Accepts `owner/repo` slugs, remote URLs, client host paths, sticky labels, or 8-hex project keys across `ado` CLI and MCP tools.
- **Neutral `v1` Operator JSON API:** Exposes `devcontainer-orchestrator operator` commands (`status`, `fs`, `acquire`, `resume`, `park`, `release`, `exec`, `pool`, `logs`, `pause`, `quota`, `cache`, `rescue`) on the daemon CLI.

## Resource Configuration (`POOL_RAM_LIMIT`, `POOL_CPU_LIMIT`, `hostRequirements`)

- `POOL_RAM_LIMIT`: Sets the pool RAM budget (defaults to `80%` of host cgroups v2 `memory.max` or `/proc/meminfo` `MemTotal`).
- `POOL_CPU_LIMIT`: Sets the pool CPU core cap (unset means unlimited). When set to a finite number `>= 0.01`, the daemon writes `<quota> 100000` to the parent cgroup `cpu.max` and rejects slots whose `hostRequirements.cpus` exceeds `POOL_CPU_LIMIT`.
- `hostRequirements.memory` / `hostRequirements.cpus`: Set per-slot RAM (default `2gb`) and CPU core limit (`> 0`) in `devcontainer.json`.

## Five Start Scenarios

1. **One-call remote repo (`acquire(project="owner/repo", holder="...")`):** Verifies local `profile.json`, auto-clones the repository into `ado-projects`, transfers local `.devcontainer/` edits, and starts a slot.
2. **Existing repository (`init`):** Generates `.devcontainer/agent-devcontainer/` templates without modifying team files in `.devcontainer/`.
3. **Empty project (`project_create`) or pre-warm (`project_clone`):** Creates a new `git init -b main` repository or clones a mirror using `profile.json` or explicit profile flags.
4. **Skeleton import (`project_sync`):** Imports a local file map or archive, strips `.devcontainer` profiles, `secrets/`, key/token files, and `.git/`, and initializes the repository.
5. **Inline sandbox (`acquire` with `inline_json`):** Starts an ephemeral `internal: true` slot from raw `devcontainer.json` text alone or combined with `project`.

## Quick Start (Unified Installers)

Install the `ado` client binary, `client.json`, MCP client entries, and core Compose stack with `deploy/install.sh` (Linux, macOS, WSL2) or `deploy/install.ps1` (Windows PowerShell).
Every release verifies `SHA256SUMS` for both `ado` binaries and `docker-compose.yml`.

### Human Interactive Wizard

Run the installer with an interactive terminal to launch the guided setup wizard:

- **Linux, macOS, and WSL2 (`bash`):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash
  ```
- **Windows (PowerShell):**
  ```powershell
  irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.ps1 | iex
  ```

### Agent and Unattended Automation

Use `--detect --json`, `--dry-run --json`, and `--yes` for non-interactive setups:

```bash
# 1. Inspect host environment without modifying files
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --detect --json

# 2. Preview planned actions as JSON
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --dry-run --yes --role both --transport docker --json

# 3. Install core + ado client and wire Cursor MCP
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --yes --role both --transport docker --client cursor

# 4. Install client only for a remote VPS over SSH
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --yes --role client --transport ssh --ssh-target user@<vps-ip> --client claude-code
```

On Windows PowerShell, pass flags with a script block:

```powershell
& ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.ps1))) -Yes -Role client -Transport ssh -SshTarget user@<vps-ip> -Client cursor
```

Supported `--client` targets: `claude-code`, `cursor`, `windsurf`, `antigravity`, `codex`, `opencode`, `gemini-cli`, and `vscode`.

### Core Lifecycle, Identity, and Config Commands

Use `ado` to manage the core container, RAM secrets, client config, and MCP stdio server:

```bash
# Manage the core container stack
ado core up
ado core logs --tail 200 --follow
ado core restart
ado core update
ado core down

# Unlock a GitHub App private key in daemon RAM via stdin
cat /path/to/github-app.pem | ado auth-unlock --key demo-app

# Initialize and verify .devcontainer/agent-devcontainer/profile.json
ado profile_init --project /path/to/repo --auth app --app-id 123456 --secret-source ram --secret-key demo-app

# Inspect resolved client.json path and settings
ado config path
ado config show
```

### `client.json` Configuration

`ado` reads `${XDG_CONFIG_HOME:-~/.config}/ado/client.json` on POSIX hosts and `%APPDATA%\ado\client.json` on Windows (override with `ADO_CONFIG` or `--config`).

```json
{
  "version": 1,
  "transport": "docker",
  "container": "devcontainer-orchestrator",
  "socket_path": "/run/devcontainer-orchestrator/orchestrator.sock",
  "ssh_target": "",
  "workspace_root": "/home/you/Projects"
}
```

## `stdio` MCP Topologies (Zero Open Ports)

Neither `devcontainer-orchestrator` nor worker slots run `sshd` or listen on public TCP ports.
MCP clients launch `ado mcp`, which reads `client.json` and bridges IPC over the configured transport:

| Host Topology | `client.json` `transport` | MCP Client Command |
| :--- | :--- | :--- |
| Local Linux/macOS Unix socket | `unix` | `ado mcp` |
| macOS / Linux / Windows + Docker | `docker` | `ado mcp` |
| Windows + WSL2 Docker | `wsl` | `ado mcp` |
| Remote VPS over SSH | `ssh` (`ssh_target: "user@<vps-ip>"`) | `ado mcp` |

Pass `--ro` for read-only inspection (`8` tools), `--rw` (default, `23` tools), or `--holder-prefix <name>` to restrict slot ownership per client.

## Documentation and Contracts

See [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for step-by-step setup, unified installer options, `ado` commands, `client.json`, `profile.json`, and pool sizing.
See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for module boundaries, concurrency design, security invariants, and the `v1` JSON API.
