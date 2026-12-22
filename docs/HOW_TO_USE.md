# How to Use `agent-devcontainers-orchestrator`

`agent-devcontainers-orchestrator` uses a two-part architecture: a self-hosted Core container (`devcontainer-orchestrator`) and a native cross-platform host client (`ado`).
Read [README.md](../README.md) for the overview and [docs/ARCHITECTURE.md](ARCHITECTURE.md) for module boundaries and API contracts.

## 1. Install Core and `ado` Client (Unified Installers)

Use `deploy/install.sh` on Linux, macOS, or WSL2, and `deploy/install.ps1` on Windows PowerShell.
The installers download release artifacts, verify `SHA256SUMS` for both `ado` and `docker-compose.yml`, write `client.json`, wire MCP clients, and optionally start the core Compose stack.

### Interactive Wizard (Human Setup)

Run the installer from an interactive terminal to follow guided prompts for role, transport, core directory, and MCP clients:

- **Linux, macOS, and WSL2 (`bash`):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash
  ```
- **Windows (PowerShell):**
  ```powershell
  irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.ps1 | iex
  ```

### Non-Interactive and Agent Flags

Use `--detect --json`, `--dry-run --json`, and `--yes` to inspect hosts and install declaratively without prompts:

```bash
# Detect host OS, arch, Docker, SSH, existing ado/config, and installed MCP clients
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --detect --json

# Preview planned actions without creating or modifying files
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --dry-run --yes --role both --transport docker --json

# Install both core and ado client on a Docker host
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --yes --role both --transport docker --client cursor

# Install core only on a remote VPS without starting yet
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --yes --role core --no-start --core-dir ~/ado-core

# Install client only on a laptop targeting a remote VPS over SSH
curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install.sh | bash -s -- --yes --role client --transport ssh --ssh-target user@<vps-ip> --client claude-code
```

Key flags (`deploy/install.sh` / `deploy/install.ps1`):

- `--detect [--json]` (`-Detect -Json`): inspect environment without mutating files.
- `--yes` (`-Yes`): skip prompts and apply flags or detected defaults.
- `--dry-run [--json]` (`-DryRun -Json`): print planned actions without modifying files.
- `--role both|client|core` (`-Role`): install both components, host client only, or core Compose file only.
- `--transport docker|unix|ssh` (`deploy/install.sh`) or `-Transport docker|wsl|ssh` (`deploy/install.ps1`, optional `-WslDistro <name>`): configure `client.json` transport.
- `--container <name>`, `--socket <path>`, `--ssh-target <user@host>`, `--workspace-root <dir>` (`-Container`, `-Socket`, `-SshTarget`, `-WorkspaceRoot`): set `client.json` fields.
- `--core-dir <dir>`, `--bin-dir <dir>`, `--config <path>` (`-CoreDir`, `-BinDir`, `-Config`): override install paths.
- `--client <name>` (`-Client`, repeatable): wire MCP config for `claude-code`, `cursor`, `windsurf`, `antigravity`, `codex`, `opencode`, `gemini-cli`, or `vscode`.
- `--no-start` (`-NoStart`): install `docker-compose.yml` without running `docker compose up -d`.

### Core `.env` and `ado core` Lifecycle

Create a `.env` file next to `<core-dir>/docker-compose.yml` to configure host paths and pool budgets:

```env
STATE_DIR=/home/you/.local/state/devcontainer-orchestrator
POOL_RAM_LIMIT=12gb
CACHE_MAX_GB=10
BUILDKIT_MAX_GB=20
# Optional bind-mount override (leave unset to use the managed ado-projects volume):
# PROJECTS_ROOT=/home/you/Projects
```

**Warning:** `POOL_CPU_LIMIT` is commented out in `docker-compose.yml` without `.env` interpolation, so `.env` alone does not enable it.
Uncomment `POOL_CPU_LIMIT: "10"` in `docker-compose.yml` or change it to `POOL_CPU_LIMIT: ${POOL_CPU_LIMIT:-}` to cap pool CPU cores.

Manage the core container with `ado core`:

```bash
ado core up [--compose-file <path>] [--core-dir <dir>]
ado core logs [--tail 200] [--follow]
ado core down
ado core restart
ado core update
```

- `ado core up`, `down`, `restart`, `update`, and `logs` run Docker Compose lifecycle actions against `--compose-file` (`-f`, or `ADO_COMPOSE_FILE`) or `<core-dir>/docker-compose.yml` (`ADO_CORE_DIR`).
- Use `ado quiesce --mode rpc|slots --wait --timeout 60s` before maintenance and `ado quiesce --off` to resume accepting new work.

The Compose file mounts `/var/run/docker.sock`, `${PROJECTS_ROOT:-ado-projects}:/projects`, `${STATE_DIR:-./state}:/state`, and `/run/devcontainer-orchestrator` as `tmpfs` (`mode=0700,uid=0,gid=0`).

## 2. `client.json` and `ado config`

`ado` loads client defaults from `client.json` and merges environment variables (`ADO_*`) and CLI flags.
Default locations:

- **Linux / macOS:** `${XDG_CONFIG_HOME:-~/.config}/ado/client.json`
- **Windows:** `%APPDATA%\ado\client.json`
- **Override:** set `ADO_CONFIG` or pass `--config <path>`

Supported `client.json` fields:

```json
{
  "version": 1,
  "transport": "docker",
  "container": "devcontainer-orchestrator",
  "socket_path": "/run/devcontainer-orchestrator/orchestrator.sock",
  "ssh_target": "user@vps.example",
  "workspace_root": "/home/you/Projects"
}
```

Inspect active config settings with `ado config`:

```bash
ado config path
ado config show
```

## 3. Topologies, `ado-projects`, and Slot Volumes

By default, `/projects` uses the isolated `ado-projects` Docker named volume.
`acquire`, `project_clone`, `init`, and `@main` reads auto-clone and fetch `owner/repo` repositories inside `/projects`.
Each active slot mounts an isolated named Docker volume (`ado-ws-<slot_id>`) at `/workspaces`, with `workspaceFolder` at `/workspaces/<main_repo_name>`.
Slot containers never mount `PROJECTS_ROOT`, `STATE_DIR`, or `/var/run/docker.sock`.

| Topology | Daemon `/projects` Storage | Editor / Client Checkout | `client.json` Transport |
| :--- | :--- | :--- | :--- |
| macOS / Linux | `ado-projects` volume (or `~/Projects`) | Local folder | `docker` or `unix` |
| Windows + WSL2 | `ado-projects` volume (or WSL2 ext4 folder) | `C:\Users\<user>\IdeaProjects\<repo>` | `wsl` or `docker` |
| Remote VPS | `ado-projects` volume (or VPS disk) | Local laptop folder | `ssh` (`ssh_target: "user@<vps-ip>"`) |

- **Default (`ado-projects` volume):** Keep `PROJECTS_ROOT` unset in `.env`.
  `ado mcp` reads local `.devcontainer/` changes on the host and sends them to the daemon over `docker`, `unix`, `wsl`, or `ssh`.
- **Optional `PROJECTS_ROOT` bind-mount:**
  **Warning:** Do not place `PROJECTS_ROOT` under `/mnt/c/...` on Windows + WSL2.
  Keep `PROJECTS_ROOT` on a native Linux filesystem (such as `/home/<user>/Projects`) for POSIX permissions and fast Git I/O.
  `ado` accepts `owner/repo`, client host paths (`C:\...`, `//wsl.localhost/...`, `/Users/...`, `/opt/...`), sticky `project_label`, 8-hex `project_key`, or relative `PROJECTS_ROOT` paths.
- **Remote VPS:** Run `docker-compose.yml` on the VPS with `STATE_DIR` on VPS storage, and connect `ado` from your laptop over `ssh` with zero open TCP ports.

## 4. Configure `.devcontainer/agent-devcontainer/` and Sync Changes

Run `init` (via MCP or `ado init`) on an existing repository to generate `.devcontainer/agent-devcontainer/`:

- `.gitignore`
- `devcontainer.json` (standalone if `.devcontainer/devcontainer.json` is absent, or overlay otherwise)
- `README.md`
- `AGENTS.md`

`init` leaves existing team files in `.devcontainer/` untouched.
The generated `.gitignore` uses this exact template:

```gitignore
# Remove the "*" line below to track devcontainer.json, README.md, and AGENTS.md in Git:
*

# Keep local identity profiles and secret files untracked:
profile.json
secrets/
.env
*.env
.env.*
*.pem
*.key
*.token
*.pat
*.secret
id_rsa*
id_ed25519*
id_ecdsa*
container_signing*
```

### Local `.devcontainer/` Transfer and `config_source`

When `ado mcp` runs on the host, `acquire` scans local `.devcontainer/` files (stripping symlinks, `profile.json`, `secrets/`, keys, tokens, and `.git/`) into `devcontainer_files`.
The daemon builds from a temporary slot-scoped `snapshot/` directory without mutating `/projects`.
Control config selection with `config_source`:

- `"auto"` (default): uses local `devcontainer_files` if present, else falls back to the remote repository `.devcontainer/`.
- `"local"`: requires local `devcontainer_files` and fails with `ERR_DEVCONTAINER_MISSING` when absent.
- `"remote"`: ignores local `.devcontainer/` edits and reads strictly from the remote repository `.devcontainer/`.

### Inline Sandbox (`inline_json`)

Start a slot from raw `devcontainer.json` text alone or combined with `project`:
Run `ado acquire --holder <id> --inline-json '<json>'` or call MCP `acquire` with `holder` and `inline_json`.
Without `project`, inline mode forces `ephemeral=true` (`15m` idle limit, no `rescue` archive) and sets `project_label` to `inline-<key>`.
Inline mode blocks local references (`build.*`, `dockerComposeFile`, `env_file`, `initializeCommand`, `./`, `../`).

## 5. Configure Project Identity (`profile.json`), Auth Modes, and Verified Pushes

Each project stores non-secret identity settings on the client workspace at `.devcontainer/agent-devcontainer/profile.json` (`"version": 1`).
The daemon stores zero private keys, tokens, or global identity files on persistent disk (`STATE_DIR` or `ado-projects`).
**Warning:** Never put private keys (`-----BEGIN`), plaintext tokens (`ghp_*`, `github_pat_*`), unknown fields, or `"auto"` values in `profile.json`.

### Mode A — GitHub App (`--auth app`, Recommended)

GitHub App mode mints short-lived installation tokens per repository and produces GitHub-verified `<slug>[bot]` commits without SSH keys in slots.

1. Unlock the GitHub App RSA private key in daemon RAM over `stdin` (`--secret-source ram`):
   ```bash
   cat /path/to/github-app.pem | ado auth-unlock --key demo-app
   ```
2. Generate and verify `.devcontainer/agent-devcontainer/profile.json` against GitHub API:
   ```bash
   ado profile_init --project . --auth app --app-id 123456 --secret-source ram --secret-key demo-app
   ```
   Or call MCP `profile_init(auth="app", app_id="123456", secret_source="ram", secret_key="demo-app")`.
3. To keep the key on the client instead (`--secret-source file`), save `.devcontainer/agent-devcontainer/secrets/github-app.pem` (`chmod 600`) and pass `--secret-file secrets/github-app.pem`.

Generated `profile.json` (`app` + `ram`):

```json
{
  "version": 1,
  "auth": "app",
  "app_id": "123456",
  "git_user_name": "demo-app[bot]",
  "git_user_email": "4242+demo-app[bot]@users.noreply.github.com",
  "secret_source": "ram",
  "secret_key": "demo-app"
}
```

Inside the slot, run standard `git commit`, `git push`, and `gh` commands.
`git-remote-ado` translates `git push` into server-signed GitHub Git Data API commits (`Verified`).

### Mode B — Personal Access Token and SSH Signing (`--auth token`)

Token mode authenticates with a GitHub PAT and signs commits inside the slot with a registered OpenSSH signing key.

1. Register the public SSH key on GitHub as a Signing Key:
   ```bash
   gh ssh-key add <pub-key-file> --type signing
   ```
2. Unlock both the PAT and OpenSSH private key in daemon RAM (`ram` source):
   ```bash
   printf '%s' "$GH_TOKEN" | ado auth-unlock --key demo-pat
   cat ~/.ssh/id_ed25519 | ado auth-unlock --key demo-sign --kind signing
   ```
3. Run `ado profile_init` (or MCP `profile_init`) to verify `GET /user` and `GET /users/{login}/ssh_signing_keys`:
   ```bash
   ado profile_init --project . --auth token --secret-source ram --secret-key demo-pat --signing-source ram --signing-key demo-sign
   ```

### Secret Sources (`ram` vs `file`), Verification Cache, and Drift Guard

- **`ram` source:** Secrets reside in daemon `tmpfs` (`/run/devcontainer-orchestrator/`, mode `0600`).
  Re-run `ado auth-unlock --key <name> [--kind forge|signing]` (or `--project <dir>`) after daemon restarts.
- **`file` source:** `ado` reads the `0600` file under `.devcontainer/agent-devcontainer/` and sends it in memory over IPC.
  The daemon wipes bound slot secrets from RAM on `park`, `release`, eviction, and shutdown.
- **Verification cache:** `acquire`, `resume`, and `doctor` verify `profile.json` against GitHub API with a 15-minute SHA-256 RAM cache (`doctor --live` bypasses the cache).
- **Drift checks:** On `resume` or warm reuse, unpushed commits from a different `author.email` fail with `ERR_IDENTITY_DRIFT`.

## 6. Size the Shared Resource Pool Alongside CI/CD

Set `POOL_RAM_LIMIT` and `POOL_CPU_LIMIT` so worker slots cannot starve host builds or external CI/CD runners.
When `POOL_RAM_LIMIT` is unset, the daemon defaults to `80%` of cgroups v2 `memory.max` or `/proc/meminfo` `MemTotal`.

The scheduler enforces pool budgets in three layers:

1. **Layer 1 — Idle overcommit:** `acquire` creates idle slots past `POOL_RAM_LIMIT / slot_peak` while active pool usage stays low.
2. **Layer 2 — Admission Queue:** Heavy `exec` and `build`/`up` calls check `effective_used = max(live_pool_used, sum(admittedSlots[id].peak_bytes))` and queue FIFO when full.
3. **Layer 3 — Linux cgroups v2:** Parent cgroup `/sys/fs/cgroup/agent-devcontainer` enforces `memory.high = 85% * pool_limit` and optional `cpu.max`.
   Each slot applies `hostRequirements.memory` (default `"2gb"`) and `hostRequirements.cpus` from `devcontainer.json`.

Requests above pool limits fail immediately with `ERR_SLOT_EXCEEDS_POOL_RAM` or `ERR_SLOT_EXCEEDS_POOL_CPU`.

## 7. Configure MCP Clients (`ado mcp`)

`deploy/install.sh` and `deploy/install.ps1` wire supported MCP clients to invoke `<bin-dir>/ado` with `["mcp"]` (or OpenCode's `{"type": "local", "command": ["<bin-dir>/ado", "mcp"]}` schema):

| Client | Config Path | Format / Root Key |
| :--- | :--- | :--- |
| `claude-code` | `~/.claude.json` | JSON (`mcpServers`) |
| `cursor` | `~/.cursor/mcp.json` | JSON (`mcpServers`) |
| `windsurf` | `~/.codeium/windsurf/mcp_config.json` | JSON (`mcpServers`) |
| `antigravity` | `~/.gemini/config/mcp_config.json` | JSON (`mcpServers`) |
| `gemini-cli` | `~/.gemini/settings.json` | JSON (`mcpServers`) |
| `opencode` | `${XDG_CONFIG_HOME:-~/.config}/opencode/opencode.json` | JSON (`mcp`, `"type": "local"`) |
| `vscode` | Windows: `%APPDATA%\Code\User\mcp.json`<br>macOS: `~/Library/Application Support/Code/User/mcp.json`<br>Linux: `${XDG_CONFIG_HOME:-~/.config}/Code/User/mcp.json` | JSON (`servers`) |
| `codex` | `~/.codex/config.toml` | TOML (`[mcp_servers.agent-devcontainers-orchestrator]`) |

`ado mcp` flags:

- `--rw` (default `true`): exposes all `23` lifecycle, mutation, and read-only tools.
- `--ro`: exposes only `8` read-only tools (`doctor`, `status`, `read`, `glob`, `grep`, `diff`, `get`, `rescue_inspect`).
- `--holder-prefix <name>`: restricts mutating slot operations to `<name>` or `<name>/*`.
- `--config <path>`: loads a specific `client.json` file.

`ado mcp` embeds `instructions.md` in `initialize`, keeps `lease_token` inside `stdio` session memory, and omits `auth-unlock` from MCP tools.

## 8. Day-to-Day Agent Workflow

Follow this sequence for daily tasks via `ado mcp` (or equivalent `ado` CLI subcommands):

1. Run `profile_init` once per checkout and run `doctor` (with `live=true` when needed) to verify Docker, cgroups v2, `profile.json`, and config safety.
2. Call `acquire(project="owner/repo", holder="<id>")` to verify `profile.json`, auto-clone the repository, transfer local `.devcontainer/` edits (`config_source="auto"`), and start an active slot.
   On `ERR_RAM_LOCKED`, unlock the named key with `ado auth-unlock --key <key>`.
3. Pre-warm or cold-clone a mirror with `project_clone`, or manage projects with `init`, `project_create`, `project_sync`, and `set_remote`.
4. Inspect and edit `/workspaces` (or read `@main`) with `read`, `edit`, `write`, `grep`, `glob`, `diff`, `put`, and `get`.
   `edit` uses `expected_sha256` from `read` for compare-and-swap safety.
5. Run commands inside the slot with `exec` (defaulting to `/workspaces/<main_repo_name>`).
6. Call `park` to stop containers and wipe slot RAM secrets, and `resume` to reconcile `.git/config` (`ERR_IDENTITY_DRIFT` blocks unpushed author changes).
7. **Warning:** `release` with `discard: true` (CLI `--discard`) permanently drops uncommitted slot changes and skips saving a rescue archive.
   Call `release` when your changes are clean or delivered.

### CLI and Operator Commands

- Run slot commands with `ado exec --slot <slot_id> --session <session_id> -- <cmd...>`.
- `ado` exposes the flat snake_case agent actions matching MCP (`ado acquire`, `ado resume`, `ado park`, `ado release`, `ado status`, `ado doctor`, `ado init`, `ado profile_init`, `ado project_clone`, `ado project_create`, `ado project_sync`, `ado set_remote`, `ado read`, `ado edit`, `ado write`, `ado put`, `ado get`, `ado glob`, `ado grep`, `ado diff`, `ado rescue_inspect`, `ado rescue_annotate`).
- Host operational commands on `ado` include `ado auth-unlock`, `ado core`, `ado config`, `ado quiesce`, and `ado lease-check`; daemon-side `operator` (`pool`, `logs`, `pause`, `quota`, `cache`, `quiesce`) and `rescue` commands run on `devcontainer-orchestrator`.
