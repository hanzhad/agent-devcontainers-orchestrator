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
- **Client-local `profile.json` and Verified pushes:** Verifies `.devcontainer/agent-devcontainer/profile.json` against GitHub API, holds active secrets strictly in daemon RAM, and signs GitHub App pushes via `git-remote-ado`.
- **Thin host MCP `stdio` client:** Runs `agent-devcontainers-orchestrator-mcp` on the host (`--transport unix|docker|wsl|ssh`) to scan local `.devcontainer/` edits (`config_source`: `auto|local|remote`), hold `lease_token` in session memory, and bridge IPC over `devcontainer-orchestrator ipc` with zero open TCP ports.
- **Portable project references:** Accepts `owner/repo` slugs, remote URLs, client host paths, sticky labels, or 8-hex project keys across CLI and `agent-devcontainers-orchestrator-mcp`.
- **Neutral `v1` Operator JSON API:** Exposes `devcontainer-orchestrator operator` commands (`status`, `fs`, `acquire`, `resume`, `park`, `release`, `exec`, `pool`, `logs`, `pause`, `quota`, `cache`, `rescue`) for external workspace adapters and dashboards.

## Resource Configuration (`POOL_RAM_LIMIT`, `POOL_CPU_LIMIT`, `hostRequirements`)

- `POOL_RAM_LIMIT`: Sets the pool RAM budget (defaults to `80%` of host cgroups v2 `memory.max` or `/proc/meminfo` `MemTotal`).
- `POOL_CPU_LIMIT`: Sets the pool CPU core cap (unset means unlimited). When set to a finite number `>= 0.01`, the daemon writes `<quota> 100000` to the parent cgroup `cpu.max` and rejects slots whose `hostRequirements.cpus` exceeds `POOL_CPU_LIMIT`.
- `hostRequirements.memory` / `hostRequirements.cpus`: Set per-slot RAM (default `2gb`) and CPU core limit (`> 0`) in `devcontainer.json`. The orchestrator injects `--cpus=<val>` for single-container slots and `cpus: <val>` for Compose slots.

## Five Start Scenarios

1. **One-call remote repo (`acquire(project="owner/repo", holder="...")`):** Verifies local `profile.json`, auto-clones the repository into `ado-projects`, transfers local `.devcontainer/` edits, and starts a slot.
2. **Existing repository (`init`):** Generates `.devcontainer/agent-devcontainer/` templates without modifying team files in `.devcontainer/`.
3. **Empty project (`project_create`) or pre-warm (`project_clone`):** Creates a new `git init -b main` repository or clones a mirror using `profile.json` or explicit profile flags.
4. **Skeleton import (`project_sync`):** Imports a local file map or archive, strips `.devcontainer` profiles, `secrets/`, key/token files, and `.git/`, and initializes the repository.
5. **Inline sandbox (`acquire` with `inline_json`):** Starts an ephemeral `internal: true` slot from raw `devcontainer.json` text alone or combined with `project`.

## Quick Start (3 Steps)

Deploy the daemon, configure Git and forge identity, and register the MCP client in three steps.
On Windows + WSL2, run Steps 1 and 2 inside WSL2, then run Step 3 in Windows PowerShell.

### Step 1 — Deploy `devcontainer-orchestrator`

Run these commands on Linux, macOS, a VPS, or inside WSL2 on Windows:

```bash
mkdir -p ~/devcontainer-orchestrator "$HOME/.local/state/devcontainer-orchestrator"
cd ~/devcontainer-orchestrator
curl -fsSLO https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/docker-compose.yml
curl -fsSLO https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/devcontainer-orchestrator.sh
chmod +x devcontainer-orchestrator.sh
printf 'STATE_DIR=%s/.local/state/devcontainer-orchestrator\nPOOL_RAM_LIMIT=12gb\n' "$HOME" > .env
./devcontainer-orchestrator.sh up
```

### Step 2 — Initialize Project `profile.json` and Unlock RAM Keys

Unlock your GitHub App RSA private key in daemon RAM via `stdin` (repeat after daemon or host restarts):

```bash
cat /path/to/github-app.pem | docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key demo-app
```

Run `profile init` inside your project checkout to verify the GitHub App and write `.devcontainer/agent-devcontainer/profile.json`:

```bash
./devcontainer-orchestrator.sh profile init --project /path/to/repo --auth app --app-id 123456 --secret-source ram --secret-key demo-app
```

Pass `--secret-source file --secret-file secrets/github-app.pem` (`chmod 600`) to keep the private key on the client without `auth-unlock`.
Pass `--auth token` with `--signing-source ram|file` to use a personal access token and registered OpenSSH signing key.

### Step 3 — Install the MCP Client

Run the one-command installer below on your workstation (Windows PowerShell on Windows + WSL2, or Bash on macOS and Linux).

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
By default, `install-mcp.ps1` and `install-mcp.sh` invoke `agent-devcontainers-orchestrator-mcp` inside the daemon container over `stdio` with no host binary required:

| Host Environment | Default Container-Exec MCP Command (`install-mcp.*`) |
| :--- | :--- |
| macOS / Linux / Windows + Docker | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Windows + WSL2 Docker | `wsl.exe -e docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Remote VPS over SSH | `ssh -T user@<vps-ip> docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |

Use `--ro` for read-only inspection (`8` tools), `--rw` (default, `23` tools), or `--holder-prefix <name>` to restrict slot ownership per client.

### Optional Host Thin-Client Mode (Build from Source)

Build `agent-devcontainers-orchestrator-mcp` from source (`go build ./cmd/agent-devcontainers-orchestrator-mcp`) and place it on your host `PATH` only when you need automatic scanning of uncommitted local `.devcontainer/` edits:

| Host Environment | Optional Host Thin-Client Command |
| :--- | :--- |
| Local Linux/macOS Unix socket | `agent-devcontainers-orchestrator-mcp --transport unix --socket /run/devcontainer-orchestrator/orchestrator.sock` |
| macOS / Linux / Windows + Docker | `agent-devcontainers-orchestrator-mcp --transport docker --container devcontainer-orchestrator` |
| Windows + WSL2 Docker | `agent-devcontainers-orchestrator-mcp --transport wsl --container devcontainer-orchestrator` |
| Remote VPS over SSH | `agent-devcontainers-orchestrator-mcp --transport ssh --ssh-target user@<vps-ip> --container devcontainer-orchestrator` |

Append `--workspace-root <dir>` when running the host thin client to resolve `owner/repo` paths for local `.devcontainer/` scanning.

## Documentation and Contracts

See [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for step-by-step setup, `profile.json`, `profile init`, `config_source`, pool sizing, and MCP usage.
See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for module boundaries, concurrency design, security invariants, and the `v1` JSON API.
