# agent-devcontainers-orchestrator

## What It Is

`agent-devcontainers-orchestrator` is a self-hosted container pool orchestrator and security sandbox for parallel AI-agent development.
You run one `devcontainer-orchestrator` container on your laptop, WSL host, or VPS to isolate concurrent coding tasks.
Read [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for deployment, topology setup, auth modes, resource sizing, and day-to-day usage.

## Why the Dev Containers Standard

The orchestrator builds on the open Dev Containers specification (`devcontainer.json` and `@devcontainers/cli`).
It also supports the standard multi-repository schema under `customizations.codespaces.repositories` and official Dev Container Features.
Teams keep standard project configs without custom image builders or proprietary container formats.

## Why an Orchestrator Over Stock `@devcontainers/cli`

Stock `@devcontainers/cli` starts one container per local folder and trusts the configuration with full host access.
`agent-devcontainers-orchestrator` adds production isolation and pool management on top of `@devcontainers/cli`:

- **Parallel slot pool:** Runs multiple isolated workspace volumes (`creating`, `active`, `parked`, `releasing`, `evicting`, `failed`, `removed`) from one repository.
- **Three-layer RAM scheduler and CPU caps:** Allows idle overcommit, queues heavy `slot_exec` and `build` bursts by live cgroups v2 RAM, and enforces `MemoryHigh`. Set `POOL_CPU_LIMIT` (cores) for pool-wide `cpu.max` enforcement and `hostRequirements.cpus` in `devcontainer.json` for per-slot CPU caps.
- **Shared package caches:** Mounts named `type=volume` caches across projects and prunes stale files asynchronously via helper-container LRU.
- **Zero-trust network sandbox:** Locks every slot into an `internal: true` network behind an SSRF-safe allowlist gateway and `127.0.0.1` ephemeral port proxy.
- **Pre-CLI security validator:** Blocks host bind mounts, `initializeCommand`, `privileged: true`, host namespaces, and plaintext secrets before `@devcontainers/cli` runs.
- **Scoped Git auth and signing:** Isolates RAM or file-backed forge credentials (`FORGE_AUTH=token|app`, `FORGE_SECRET_SOURCE=ram|file`) from `slot_exec` and provisions per-project SSH signing keys (`GIT_SIGNING_SOURCE=ram|file|auto`) with `allowed_signers`.
- **Built-in `stdio` MCP server:** Exposes self-documenting `--ro` and `--rw` tools (`agent-devcontainers-orchestrator-mcp`) over `docker exec -i` or `ssh -T` with zero open TCP ports, keeping `lease_token` inside `stdio` session memory rather than LLM schemas.
- **Portable project references:** Accepts `owner/repo` identifiers, client host paths, sticky labels, 8-hex project keys, or `PROJECTS_ROOT` paths across CLI and `agent-devcontainers-orchestrator-mcp`.
- **Neutral `v1` Operator JSON API:** Exposes `devcontainer-orchestrator operator` commands (`status`, `fs`, `acquire`, `resume`, `park`, `release`, `exec`, `pool`, `logs`, `pause`, `quota`, `cache`, `rescue`) for external workspace adapters and dashboards.

## Resource Configuration (`POOL_RAM_LIMIT`, `POOL_CPU_LIMIT`, `hostRequirements`)

- `POOL_RAM_LIMIT`: Sets the pool RAM budget (defaults to `80%` of host cgroups v2 `memory.max` or `/proc/meminfo` `MemTotal`).
- `POOL_CPU_LIMIT`: Sets the pool CPU core cap (unset means unlimited). When set to a finite number `>= 0.01`, the daemon writes `<quota> 100000` to the parent cgroup `cpu.max` and rejects slots whose `hostRequirements.cpus` exceeds `POOL_CPU_LIMIT`.
- `hostRequirements.memory` / `hostRequirements.cpus`: Set per-slot RAM (default `2gb`) and CPU core limit (`> 0`) in `devcontainer.json`. The orchestrator injects `--cpus=<val>` for single-container slots and `cpus: <val>` for Compose slots.

## Four Start Scenarios

1. **Existing repository (`init`):** Generates `.devcontainer/agent-devcontainer/` templates without modifying team files in `.devcontainer/`.
2. **Empty project (`project_create`):** Creates a new `git init -b main` repository under `PROJECTS_ROOT` and acquires a live slot immediately.
3. **Skeleton import (`project_sync`):** Imports a local file map or archive, strips `.env`, `*.pem`, `*.key`, and `.git/`, and initializes the repository.
4. **Folderless sandbox (inline `acquire`):** Starts an ephemeral `internal: true` slot from raw `devcontainer.json` text without touching `PROJECTS_ROOT`.

## `stdio` MCP Topologies (Zero Open Ports)

Neither `devcontainer-orchestrator` nor worker slots run `sshd` or listen on public TCP ports.
Configure your MCP client to spawn `agent-devcontainers-orchestrator-mcp` over `stdio`:

| Host Environment | MCP Command |
| :--- | :--- |
| macOS + Docker | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Linux + Docker | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Windows + Docker Desktop | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Windows + WSL Docker | `wsl.exe -e docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Remote VPS | `ssh -T user@<vps-ip> docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |

Use `--ro` for read-only inspection or `--holder-prefix <name>` to restrict slot ownership per client.

## Documentation and Contracts

See [docs/HOW_TO_USE.md](docs/HOW_TO_USE.md) for step-by-step setup, `.gitignore` sync modes, auth, pool sizing, and MCP usage.
See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for module boundaries, concurrency design, security invariants, and the `v1` JSON API.
