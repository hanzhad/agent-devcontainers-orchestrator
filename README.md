# agent-devcontainers-orchestrator

## What It Is

`agent-devcontainers-orchestrator` is a self-hosted container pool orchestrator and security sandbox for parallel AI-agent development.
You run one `devcontainer-orchestrator` container on your laptop, WSL host, or VPS to isolate concurrent coding tasks.
Read [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for deployment, topology setup, auth profiles, resource sizing, and day-to-day usage.

## Why the Dev Containers Standard

The orchestrator builds on the open Dev Containers specification (`devcontainer.json` and `@devcontainers/cli`).
It also supports the standard multi-repository schema under `customizations.codespaces.repositories` and official Dev Container Features.
Teams keep standard project configs without custom image builders or proprietary container formats.
When a repository lacks `.devcontainer/`, the orchestrator fails fast with `ERR_DEVCONTAINER_MISSING` instead of using a fallback image.

## Why an Orchestrator Over Stock `@devcontainers/cli`

Stock `@devcontainers/cli` starts one container per local folder and trusts the configuration with full host access.
`agent-devcontainers-orchestrator` adds production isolation and pool management on top of `@devcontainers/cli`:

- **Parallel slot pool:** Runs multiple isolated workspace volumes (`creating`, `active`, `parked`, `releasing`, `evicting`, `failed`, `removed`) from one repository.
- **Managed project cache and auto-clone:** Stores daemon-owned Git mirrors in the `ado-projects` volume (`${PROJECTS_ROOT:-ado-projects}:/projects`) and auto-clones or fetches `owner/repo` targets on `acquire`, `project_clone`, `init`, and `@main` reads.
- **Three-layer RAM scheduler and CPU caps:** Allows idle overcommit, queues heavy `slot_exec` and `build` bursts by live cgroups v2 RAM, and enforces `MemoryHigh`. Set `POOL_CPU_LIMIT` (cores) for pool-wide `cpu.max` enforcement and `hostRequirements.cpus` in `devcontainer.json` for per-slot CPU caps.
- **Shared package caches:** Mounts named `type=volume` caches across projects and prunes stale files asynchronously via helper-container LRU.
- **Zero-trust network sandbox:** Locks every slot into an `internal: true` network behind an SSRF-safe allowlist gateway and `127.0.0.1` ephemeral port proxy.
- **Pre-CLI security validator:** Blocks host bind mounts, `initializeCommand`, `privileged: true`, host namespaces, and plaintext secrets before `@devcontainers/cli` runs.
- **Pattern-matched identity profiles and scoped auth:** Resolves Git identity, forge credentials (`FORGE_AUTH=token|app`, `FORGE_SECRET_SOURCE=ram|file`), and SSH signing keys (`GIT_SIGNING_SOURCE=ram|file|auto`) from `STATE_DIR/profiles.json` with optional `agent.env` (`0600`) overrides.
- **Thin host MCP `stdio` client:** Runs `agent-devcontainers-orchestrator-mcp` on the host (`--transport unix|docker|wsl|ssh`) to scan local `.devcontainer/` edits (`config_source`: `auto|local|remote`), hold `lease_token` in session memory, and bridge IPC over `devcontainer-orchestrator ipc` with zero open TCP ports.
- **Portable project references:** Accepts `owner/repo` slugs, remote URLs, client host paths, sticky labels, or 8-hex project keys across CLI and `agent-devcontainers-orchestrator-mcp`.
- **Neutral `v1` Operator JSON API:** Exposes `devcontainer-orchestrator operator` commands (`status`, `fs`, `acquire`, `resume`, `park`, `release`, `exec`, `pool`, `logs`, `pause`, `quota`, `cache`, `rescue`) for external workspace adapters and dashboards.

## Resource Configuration (`POOL_RAM_LIMIT`, `POOL_CPU_LIMIT`, `hostRequirements`)

- `POOL_RAM_LIMIT`: Sets the pool RAM budget (defaults to `80%` of host cgroups v2 `memory.max` or `/proc/meminfo` `MemTotal`).
- `POOL_CPU_LIMIT`: Sets the pool CPU core cap (unset means unlimited). When set to a finite number `>= 0.01`, the daemon writes `<quota> 100000` to the parent cgroup `cpu.max` and rejects slots whose `hostRequirements.cpus` exceeds `POOL_CPU_LIMIT`.
- `hostRequirements.memory` / `hostRequirements.cpus`: Set per-slot RAM (default `2gb`) and CPU core limit (`> 0`) in `devcontainer.json`. The orchestrator injects `--cpus=<val>` for single-container slots and `cpus: <val>` for Compose slots.

## Five Start Scenarios

1. **One-call remote repo (`acquire(project="owner/repo", holder="...")`):** Auto-clones the repository into the `ado-projects` volume, applies `STATE_DIR/profiles.json`, transfers any local `.devcontainer/` edits, and starts a slot.
2. **Existing repository (`init`):** Generates `.devcontainer/agent-devcontainer/` templates without modifying team files in `.devcontainer/`.
3. **Empty project (`project_create`) or pre-warm (`project_clone`):** Creates a new `git init -b main` repository or refreshes an existing mirror in the daemon project root.
4. **Skeleton import (`project_sync`):** Imports a local file map or archive, strips `.env`, `*.env`, `.env.*`, `*.pem`, `*.key`, and `.git/`, and initializes the repository.
5. **Inline sandbox (`acquire` with `inline_json`):** Starts an ephemeral `internal: true` slot from raw `devcontainer.json` text alone or combined with `project`.

## One-Command MCP Client Installation

Run `install-mcp.ps1` or `install-mcp.sh` on your host to configure `agent-devcontainers-orchestrator-mcp` over `stdio`.
The installer detects supported AI clients automatically using Plugin-First Hybrid mode.
It installs plugins for `antigravity` and `claude-code`, and merges configs for `cursor`, `windsurf`, `claude-desktop`, `gemini-cli`, `vscode`, and `codex`.

- **Windows (PowerShell, interactive auto-detect, WSL2 default):**
  ```powershell
  irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1 | iex
  ```
- **Windows (PowerShell, unattended or with flags):**
  ```powershell
  & ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1))) --yes
  ```
  Pass `--transport docker` for Docker Desktop or `--wsl-distro <name>` to target a specific WSL2 distribution.
- **macOS and Linux (Bash, interactive auto-detect):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.sh | bash
  ```
- **macOS and Linux (Bash, unattended or with flags):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.sh | bash -s -- --yes
  ```
- **Remote VPS over SSH:**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.sh | bash -s -- --ssh user@<vps-ip> --yes
  ```
  ```powershell
  & ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1))) --ssh user@<vps-ip> --yes
  ```

See [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md#6-configure-agent-devcontainers-orchestrator-mcp-in-your-mcp-client) for all flags (`--mode`, `--client`, `--target`, `--format`, `--print`, `--dry-run`, `--uninstall`, `--remove-legacy-name`, `--ro`, `--rw`, `--holder-prefix`, `--container`).

## `stdio` MCP Topologies (Zero Open Ports)

Neither `devcontainer-orchestrator` nor worker slots run `sshd` or listen on public TCP ports.
Run the thin `agent-devcontainers-orchestrator-mcp` client on your host (so it can scan local `.devcontainer/` files) or inside the daemon container over `stdio`:

| Host Environment | Host Thin-Client MCP Command |
| :--- | :--- |
| Local Linux/macOS Unix socket | `agent-devcontainers-orchestrator-mcp --transport unix --socket /run/devcontainer-orchestrator/orchestrator.sock` |
| macOS / Linux / Windows + Docker | `agent-devcontainers-orchestrator-mcp --transport docker --container devcontainer-orchestrator` |
| Windows + WSL2 Docker | `agent-devcontainers-orchestrator-mcp --transport wsl --container devcontainer-orchestrator` |
| Remote VPS over SSH | `agent-devcontainers-orchestrator-mcp --transport ssh --ssh-target user@<vps-ip> --container devcontainer-orchestrator` |

Use `--ro` for read-only inspection (`6` tools), `--rw` (default, `28` tools), `--workspace-root <dir>` for local `.devcontainer/` resolution, or `--holder-prefix <name>` to restrict slot ownership per client.

## Documentation and Contracts

See [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for step-by-step setup, `profiles.json`, `config_source`, pool sizing, and MCP usage.
See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for module boundaries, concurrency design, security invariants, and the `v1` JSON API.
