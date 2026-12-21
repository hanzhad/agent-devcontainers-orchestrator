# How to Use `agent-devcontainers-orchestrator`

`agent-devcontainers-orchestrator` runs isolated container slots from one self-hosted daemon on macOS, Linux, Windows + WSL2, or a remote VPS.
Read [README.md](../README.md) for the feature summary and [docs/ARCHITECTURE.md](ARCHITECTURE.md) for internals and API contracts.

## 1. Deploy `devcontainer-orchestrator` (No Repo Clone)

You can deploy the daemon with two release files and no repository clone.
The container image is `ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest` (semver tags are also published).
On Windows + WSL2, run Steps 1–5 (`docker-compose.yml`, `.env`, and `./devcontainer-orchestrator.sh up`) inside WSL2, then run `install-mcp.ps1` (Section 6) in Windows PowerShell.

### Steps

1. Create a deployment directory on your Linux, macOS, VPS, or WSL2 host.
2. Download the Compose file:
   ```bash
   curl -fsSLO https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/docker-compose.yml
   ```
3. Download the launcher script and make it executable:
   ```bash
   curl -fsSLO https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/devcontainer-orchestrator.sh
   chmod +x devcontainer-orchestrator.sh
   ```
4. Create a `.env` file next to `docker-compose.yml` to set host paths and pool limits:
   ```env
   STATE_DIR=/home/you/.local/state/devcontainer-orchestrator
   POOL_RAM_LIMIT=12gb
   CACHE_MAX_GB=10
   BUILDKIT_MAX_GB=20
   # Optional bind-mount override (leave unset to use the managed ado-projects volume):
   # PROJECTS_ROOT=/home/you/Projects
   ```

**Warning:** `POOL_CPU_LIMIT` is commented out in `docker-compose.yml` without `.env` interpolation, so `.env` alone does not enable it.
To cap pool CPU cores, uncomment `POOL_CPU_LIMIT: "10"` in `docker-compose.yml` or change it to `POOL_CPU_LIMIT: ${POOL_CPU_LIMIT:-}`.

5. Start the daemon in the background:
   ```bash
   ./devcontainer-orchestrator.sh up
   ```
6. Follow logs or stop the daemon with the launcher script:
   ```bash
   ./devcontainer-orchestrator.sh logs
   ./devcontainer-orchestrator.sh down
   ```

### Graceful Restart and Update

Use `restart` or `update` to bounce or upgrade the daemon without dropping in-flight RPCs.

- **Graceful restart:**
  ```bash
  ./devcontainer-orchestrator.sh restart [--mode rpc|slots] [--timeout <sec>]
  ```
  `restart` drains the daemon (`--mode rpc` by default, `--timeout 60` seconds), runs `docker compose restart`, and polls `status --json` until ready.
  Pass `--mode slots` to wait until all active slots finish before restarting.
- **Graceful update:**
  ```bash
  ./devcontainer-orchestrator.sh update [--mode rpc|slots] [--timeout <sec>] [--build] [--force]
  ```
  `update` runs `docker compose pull` (or `docker compose build` with `--build`) before quiescing.
  If the running container already uses the target image ID and `--force` is omitted, `update` exits `0` without restarting.
  Otherwise, `update` quiesces the daemon, recreates the container with `docker compose up -d`, and polls `status --json` until ready.
- **Automatic rollback:** If `quiesce --wait` times out or fails, the script runs `quiesce --off` and exits non-zero without restarting the container.

The Compose file mounts `/var/run/docker.sock`, `${PROJECTS_ROOT:-ado-projects}:/projects`, and `${STATE_DIR:-./state}:/state`.
It also mounts `/run/devcontainer-orchestrator` as `tmpfs` (`mode=0700,uid=0,gid=0`) for the socket and RAM tokens.
Use `DEVCONTAINER_ORCHESTRATOR_COMPOSE_FILE` or `DEVCONTAINER_ORCHESTRATOR_CONTAINER` to override the default Compose path or container name (`devcontainer-orchestrator`).

## 2. Topologies, `ado-projects`, and Slot Volumes

By default, `/projects` uses the isolated `ado-projects` Docker named volume.
You do not need to clone repositories manually into `PROJECTS_ROOT`: `acquire`, `project_clone`, `init`, and `@main` reads auto-clone and fetch `owner/repo` repositories inside `/projects`.
Set `PROJECTS_ROOT=/host/path` in `.env` only when you want an optional host bind-mount instead of `ado-projects`.
Each active slot mounts an isolated named Docker volume (`ado-ws-<slot_id>`) at `/workspaces`, with `workspaceFolder` at `/workspaces/<main_repo_name>`.
Slot containers never mount `PROJECTS_ROOT`, `STATE_DIR`, or `/var/run/docker.sock`.

| Topology | Daemon `/projects` Storage | Editor / Client Checkout | Thin Host MCP Transport |
| :--- | :--- | :--- | :--- |
| macOS / Linux | `ado-projects` volume (or `~/Projects`) | Local folder | `agent-devcontainers-orchestrator-mcp --transport docker` (or `unix`) |
| Windows + WSL2 | `ado-projects` volume (or WSL2 ext4 folder) | `C:\Users\<user>\IdeaProjects\<repo>` | `agent-devcontainers-orchestrator-mcp --transport wsl` (or `docker`) |
| Remote VPS | `ado-projects` volume (or VPS disk) | Local laptop folder | `agent-devcontainers-orchestrator-mcp --transport ssh --ssh-target user@<vps-ip>` |

- **Default (`ado-projects` volume):** Keep `PROJECTS_ROOT` unset in `.env`.
  Run `agent-devcontainers-orchestrator-mcp` on your host so it reads local `.devcontainer/` changes and sends them to the daemon over `docker`, `wsl`, or `ssh`.
- **Optional `PROJECTS_ROOT` bind-mount:**
  **Warning:** Do not place `PROJECTS_ROOT` under `/mnt/c/...` on Windows + WSL2.
  Keep `PROJECTS_ROOT` on a native Linux filesystem (such as `/home/<user>/Projects`) for POSIX permissions and fast Git I/O.
  When using `PROJECTS_ROOT` on WSL2, keep it on ext4 (such as `/home/<user>/Projects`) while keeping Windows IDE checkouts under `C:\Users\<user>\IdeaProjects\<repo>` (or `Projects`, `Repos`, `Workspace`, `Workspaces`).
  CLI commands and `agent-devcontainers-orchestrator-mcp` accept `owner/repo`, client host paths (`C:\...`, `//wsl.localhost/...`, `/Users/...`, `/opt/...`), sticky `project_label`, 8-hex `project_key`, or relative `PROJECTS_ROOT` paths.
- **Remote VPS:** Run `docker-compose.yml` on the VPS with `STATE_DIR` on VPS storage.
  Connect your local host MCP client over `--transport ssh` (`ssh -T`) with zero open TCP ports.

## 3. Configure `.devcontainer/agent-devcontainer/` and Sync Changes

Run `init` (via MCP or CLI) on an existing repository to generate `.devcontainer/agent-devcontainer/`:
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

### Mode A — Default Local Config (`*` Present in `.gitignore`)

By default, `*` ignores all files in `.devcontainer/agent-devcontainer/`.
`devcontainer.json`, `README.md`, and `AGENTS.md` stay untracked and private to that machine.
If your editor runs on Windows or a laptop and `PROJECTS_ROOT` lives on WSL2 or a VPS, Git will not sync edits.

Sync changes with one of these options:

1. Edit `.devcontainer/agent-devcontainer/devcontainer.json` directly inside `PROJECTS_ROOT` on WSL2 or the VPS (or copy via `scp`).
2. **Warning:** `project_sync` strips `.devcontainer` `profile.json`, `secrets/`, `.env*`, `*.pem`, `*.key`, `*.token`, `*.pat`, `*.secret`, SSH private keys, and `.git/`.
   Run `project_sync` (MCP `project_sync` or CLI `devcontainer-orchestrator project sync <name>`).
   `project_sync` accepts a single directory `<name>` (no `/`) under `PROJECTS_ROOT`, initializes Git if missing, and runs `init`.

For two-level `PROJECTS_ROOT/<owner>/<repo>` directories, edit directly on WSL2 or the VPS, or switch to Mode B.

### Mode B — Tracked in Git (Remove `*` from `.gitignore`)

1. Open `.devcontainer/agent-devcontainer/.gitignore` and delete the `*` line.
2. Commit and push `devcontainer.json`, `README.md`, `AGENTS.md`, and any Compose `*.yml` files in `.devcontainer/agent-devcontainer/`.
3. Pull changes in `PROJECTS_ROOT` on WSL2 or the VPS with `git pull`.

The rules for `profile.json`, `secrets/`, and key or token files stay active, keeping per-developer credentials untracked.

### Local `.devcontainer/` Transfer and `config_source`

When `agent-devcontainers-orchestrator-mcp` runs on the host, `acquire` scans local `.devcontainer/` files (stripping symlinks, `profile.json`, `secrets/`, keys, tokens, and `.git/`) into `devcontainer_files`.
The daemon builds from a temporary slot-scoped `snapshot/` directory without mutating `/projects`.
Control config selection with `config_source`:

- `"auto"` (default): uses local `devcontainer_files` if present, else falls back to the remote repository `.devcontainer/`.
- `"local"`: requires local `devcontainer_files` and fails with `ERR_DEVCONTAINER_MISSING` when absent.
- `"remote"`: ignores local `.devcontainer/` edits and reads strictly from the remote repository `.devcontainer/`.

When both local and remote `.devcontainer/` configs exist, `acquire` reports `differs_from_remote` and skips stale parked-slot reuse if `.devcontainer/` hashes change.
If neither local nor remote `.devcontainer/` exists, `acquire` fails immediately with `ERR_DEVCONTAINER_MISSING` instead of using a fallback image.

### Inline Sandbox (`acquire --inline-json` / `inline_json`)

You can start a slot from raw `devcontainer.json` text alone or combined with `project`:
Run `devcontainer-orchestrator acquire --holder <id> --inline-json '<json>'` or call MCP `acquire` with `holder` and `inline_json`.
Without `project`, inline mode forces `ephemeral=true` (`15m` idle limit, no `rescue` archive) and sets `project_label` to `inline-<key>`.
With `project` (such as `owner/repo`), the daemon mounts the repository at `/workspaces/<repo>` and keeps commit signing active.
Inline mode blocks local references (`build.*`, `dockerComposeFile`, `env_file`, `initializeCommand`, `./`, `../`).

## 4. Configure Project Identity (`profile.json`), Auth Modes, and Verified Pushes

Each project stores non-secret identity settings on the client workspace at `.devcontainer/agent-devcontainer/profile.json` (`"version": 1`).
The daemon stores zero private keys, tokens, or global identity files on persistent disk (`STATE_DIR` or `ado-projects`).
**Warning:** Never put private keys (`-----BEGIN`), plaintext tokens (`ghp_*`, `github_pat_*`), unknown fields, or `"auto"` values in `profile.json`.

### Mode A — GitHub App (`--auth app`, Recommended)

GitHub App mode mints short-lived installation tokens per repository and produces GitHub-verified `<slug>[bot]` commits without SSH keys in slots.
`installation_id` is omitted from `profile.json` and resolved dynamically via GitHub API for the primary repository and `customizations.codespaces.repositories`.

1. Unlock the GitHub App RSA private key in daemon RAM over `stdin` (`--secret-source ram`):
   ```bash
   cat /path/to/github-app.pem | docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key demo-app
   ```
2. Generate and verify `.devcontainer/agent-devcontainer/profile.json` against GitHub API (`GET /app`, installation check, and bot account lookup):
   ```bash
   devcontainer-orchestrator profile init --project . --auth app --app-id 123456 --secret-source ram --secret-key demo-app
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
`git-remote-ado` translates `git push` into server-signed GitHub Git Data API commits (`Verified`) and updates local refs on disconnect.
In `app` mode, the slot `gateway` sidecar blocks direct `git-receive-pack` pushes (`403`) and rejects custom commit `author`, `committer`, or `signature` fields (`403`).

### Mode B — Personal Access Token and SSH Signing (`--auth token`)

Token mode authenticates with a GitHub PAT and signs commits inside the slot with a registered OpenSSH signing key.

1. Register the public SSH key on GitHub as a Signing Key:
   ```bash
   gh ssh-key add <pub-key-file> --type signing
   ```
2. Unlock both the PAT and the OpenSSH private key in daemon RAM (`ram` source):
   ```bash
   printf '%s' "$GH_TOKEN" | docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key demo-pat
   cat ~/.ssh/id_ed25519 | docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key demo-sign --kind signing
   ```
3. Run `profile init` (or MCP `profile_init`) to verify `GET /user` and `GET /users/{login}/ssh_signing_keys`:
   ```bash
   devcontainer-orchestrator profile init --project . --auth token --secret-source ram --secret-key demo-pat --signing-source ram --signing-key demo-sign
   ```
   For client-local files (`--secret-source file` / `--signing-source file`), store `0600` regular non-symlink files under `.devcontainer/agent-devcontainer/secrets/`.

### Secret Sources (`ram` vs `file`), Verification Cache, and Drift Guard

- **`ram` source:** Secrets reside in daemon `tmpfs` (`/run/devcontainer-orchestrator/`, mode `0600`).
  Run `devcontainer-orchestrator auth-unlock --key <name> [--kind forge|signing]` (or `--project <dir>` on a client checkout with `profile.json`) after daemon restarts.
- **`file` source:** The host client reads the `0600` file under `.devcontainer/agent-devcontainer/` and sends it in memory over IPC.
  The daemon never writes `file` secrets to Engine disk or `/workspaces/`.
  The daemon wipes bound slot secrets from RAM on `park`, `release`, eviction, and daemon shutdown.
- **Cold `project_clone`:** Pass explicit profile flags (`--auth`, `--app-id`, `--git-user-name`, `--git-user-email`, `--secret-source`, `--secret-key` or `--secret-file`) or `--profile-json`.
  Missing identity fails fast with `ERR_IDENTITY_MISSING`.
- **Verification cache:** `acquire`, `resume`, and `doctor` verify `profile.json` against GitHub API with a 15-minute SHA-256 RAM cache (`ERR_IDENTITY_MISMATCH` on mismatch).
  Run `doctor --live` to bypass the 15-minute cache.
- **Drift checks:** On `resume` or warm reuse, unpushed commits from a different `author.email` fail with `ERR_IDENTITY_DRIFT`.
  Clean slots reconcile `.git/config` and delete `~/.ssh/container_signing*` when switching to `app`.

## 5. Size the Shared Resource Pool Alongside CI/CD

Set `POOL_RAM_LIMIT` and `POOL_CPU_LIMIT` so worker slots cannot starve host builds or external CI/CD runners.
`POOL_RAM_LIMIT` sets the total pool RAM budget (for example `"12gb"`).
When `POOL_RAM_LIMIT` is unset, the daemon defaults to `80%` of cgroups v2 `memory.max` or `/proc/meminfo` `MemTotal`.

**Warning:** Uncomment `POOL_CPU_LIMIT` in `docker-compose.yml` or add `${POOL_CPU_LIMIT:-}` interpolation before setting it in `.env`.
`POOL_CPU_LIMIT` sets total pool CPU cores (`>= 0.01`, such as `"10"` or `"8.5"`).
When set, the daemon writes `<round(cores*100000)> 100000` to `/sys/fs/cgroup/agent-devcontainer/cpu.max`.
Leave `POOL_CPU_LIMIT` unset to allow unlimited CPU across slots.

The scheduler enforces pool budgets in three layers:

1. **Layer 1 — Idle overcommit:** `acquire` creates idle slots past `POOL_RAM_LIMIT / slot_peak` while active pool usage stays low.
2. **Layer 2 — Admission Queue:** Heavy `slot_exec` and `build`/`up` calls check `effective_used = max(live_pool_used, sum(admittedSlots[id].peak_bytes))` and queue FIFO when full.
   Concurrent `slot_exec` calls in one admitted slot share one reservation, while `slotfs` tools bypass the queue.
3. **Layer 3 — Linux cgroups v2:** Parent cgroup `/sys/fs/cgroup/agent-devcontainer` enforces `memory.high = 85% * pool_limit` and optional `cpu.max`.
   Each slot applies `hostRequirements.memory` (default `"2gb"`) and `hostRequirements.cpus` from `devcontainer.json`.

### Heavy Single-Slot Workloads

One heavy slot (for a local LLM or large build) can set `hostRequirements.memory` up to `POOL_RAM_LIMIT` and `hostRequirements.cpus` up to `POOL_CPU_LIMIT`.
That slot uses the full pool budget when no other heavy `slot_exec` runs.
Requests above pool limits fail immediately with `ERR_SLOT_EXCEEDS_POOL_RAM` or `ERR_SLOT_EXCEEDS_POOL_CPU`.

## 6. Configure `agent-devcontainers-orchestrator-mcp` in Your MCP Client

Neither `devcontainer-orchestrator` nor worker slots open public TCP ports.
Use the one-command installer to register `agent-devcontainers-orchestrator-mcp` over `stdio`, or run the thin binary directly on your host.

### One-Command MCP Installer (`install-mcp.sh` and `install-mcp.ps1`)

The installer auto-detects your host OS and supported AI clients, then prompts before writing files.
Pass `--yes` to skip confirmation in scripts or automation.

- **Windows (PowerShell 5.1+ / 7+, interactive auto-detect, WSL2 default):**
  ```powershell
  irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1 | iex
  ```
- **Windows (PowerShell, unattended or with flags):**
  ```powershell
  & ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1))) --yes
  ```
- **Windows + Docker Desktop (`--transport docker`):**
  ```powershell
  & ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1))) --transport docker --yes
  ```
- **Windows + specific WSL2 distribution (`--wsl-distro`):**
  ```powershell
  & ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1))) --wsl-distro Ubuntu --yes
  ```
- **macOS and Linux (`bash`, interactive auto-detect):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.sh | bash
  ```
- **macOS and Linux (`bash`, unattended or with flags):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.sh | bash -s -- --yes
  ```
- **Remote VPS over SSH (`--ssh`, optional `--ssh-port`):**
  ```bash
  curl -fsSL https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.sh | bash -s -- --ssh user@<vps-ip> --yes
  ```
  ```powershell
  & ([scriptblock]::Create((irm https://github.com/hanzhad/agent-devcontainers-orchestrator/releases/latest/download/install-mcp.ps1))) --ssh user@<vps-ip> --yes
  ```

### Plugin-First Hybrid Mode and Client Registry

The installer uses Plugin-First Hybrid mode by default.
In `plugin` mode (`antigravity` and `claude-code`), it creates an isolated plugin directory and leaves global `mcp_config.json` and `~/.claude.json` untouched.
In `config` mode, it merges only the target server entry into the client configuration file.

| Client | Default Mode | Plugin or Config Path | Format / Root Key |
| :--- | :--- | :--- | :--- |
| `antigravity` | `plugin` | Plugin: `~/.gemini/config/plugins/agent-devcontainers-orchestrator/`<br>Config (`--mode config`): `~/.gemini/config/mcp_config.json` | Plugin (`plugin.json`, `mcp_config.json`, key `mcp`) / JSON (`mcpServers`) |
| `claude-code` | `plugin` | Plugin: `~/.claude/plugins/agent-devcontainers-orchestrator/`<br>Config (`--mode config`): `~/.claude.json` | Plugin (`.claude-plugin/plugin.json`, `.mcp.json`) / JSON (`mcpServers`) |
| `cursor` | `config` | `~/.cursor/mcp.json` | JSON (`mcpServers`) |
| `windsurf` | `config` | `~/.codeium/windsurf/mcp_config.json` | JSON (`mcpServers`) |
| `claude-desktop` | `config` | Windows: `%APPDATA%\Claude\claude_desktop_config.json`<br>macOS: `~/Library/Application Support/Claude/claude_desktop_config.json`<br>Linux: `${XDG_CONFIG_HOME:-~/.config}/Claude/claude_desktop_config.json` | JSON (`mcpServers`) |
| `gemini-cli` | `config` | `~/.gemini/settings.json` | JSON (`mcpServers`) |
| `vscode` | `config` | Windows: `%APPDATA%\Code\User\mcp.json`<br>macOS: `~/Library/Application Support/Code/User/mcp.json`<br>Linux: `${XDG_CONFIG_HOME:-~/.config}/Code/User/mcp.json` | JSON (`servers`, `"type": "stdio"`) |
| `codex` | `config` | `~/.codex/config.toml` | TOML (`[mcp_servers.<name>]`) |

### Installer CLI Flags and Safety Rules

Use these flags to customize transport, target clients, output format, or cleanup:

- `--transport <auto|docker|wsl|ssh>`: overrides automatic OS transport detection (`auto` defaults to `wsl` on Windows when `wsl.exe` exists, else `docker`).
- `--wsl-distro <name>`: targets a specific WSL2 distribution with `wsl.exe -d <name>` and implies `wsl` transport.
- `--ssh <user@host>` and `--ssh-port <port>`: configures `ssh -T` transport (`--ssh-port` applies only with `ssh` transport).
- `--container <name>`: sets the daemon container name (default `devcontainer-orchestrator`).
- `--server-name <name>`: sets the MCP server key (defaults to `mcp` in `antigravity` plugin mode, else `agent-devcontainers-orchestrator-mcp`).
- `--ro` / `--rw`: appends `--ro` (`8` read-only tools) or `--rw` (`23` tools) to the MCP command.
- `--holder-prefix <name>`: appends `--holder-prefix <name>` to restrict slot ownership.
- `--client <name>` (repeatable): targets specific clients instead of auto-detecting all installed clients.
- `--mode <plugin|config>`: switches between plugin isolation and config-file merge (`plugin` applies only to `antigravity` and `claude-code`).
- `--target <path>`: writes directly to a custom file such as `.vscode/mcp.json` (disallowed with `--client`, `--print`, or `--mode plugin`).
- `--format <mcpServers|servers|toml|json|plugin>`: selects the schema for `--target` (`mcpServers`, `servers`, `toml`) or `--print` (`json`, `mcpServers`, `servers`, `toml`, `plugin`).
- `--print`: prints the generated configuration snippet to `stdout` without writing files.
- `--dry-run`: validates existing target files and prints planned writes or removals without modifying files.
- `--yes` / `-y`: skips the confirmation prompt in auto-detect mode.
- `--uninstall`: removes only the plugin directory in `plugin` mode, or only the `<server-name>` key in `config` and `--target` mode.
- `--remove-legacy-name`: removes the legacy `agent-mcp` key explicitly in `config` or `--target` mode.
  In `plugin` mode, global config files stay untouched; run `--mode config --remove-legacy-name` if legacy cleanup is needed.

**Warning:** Existing corrupted JSON or TOML files cause the installer to exit non-zero without overwriting the file.
Before overwriting an existing config, the installer creates `<file>.bak` and writes UTF-8 without BOM atomically via a temporary file.
The installer never writes `lease_token`, PATs, or SSH private keys into generated configurations.

### Thin Host Binary Option (Build from Source, Local `.devcontainer/` Scanning)

By default, `install-mcp.sh` and `install-mcp.ps1` invoke `agent-devcontainers-orchestrator-mcp` inside the daemon container (`docker exec -i ...`) with no host binary required.
Build the thin binary from source (`go build ./cmd/agent-devcontainers-orchestrator-mcp`) and place it on your host `PATH` only when you want automatic scanning of uncommitted local `.devcontainer/` edits:

| Host Environment | Host Thin-Client MCP `stdio` Command |
| :--- | :--- |
| Local Linux/macOS Unix socket | `agent-devcontainers-orchestrator-mcp --transport unix --socket /run/devcontainer-orchestrator/orchestrator.sock` |
| macOS / Linux / Windows + Docker | `agent-devcontainers-orchestrator-mcp --transport docker --container devcontainer-orchestrator` |
| Windows + WSL2 Docker | `agent-devcontainers-orchestrator-mcp --transport wsl --container devcontainer-orchestrator` |
| Remote VPS over SSH | `agent-devcontainers-orchestrator-mcp --transport ssh --ssh-target user@<vps-ip> --container devcontainer-orchestrator` |

Append these flags after `agent-devcontainers-orchestrator-mcp` as needed:

- `--rw` (default `true`): exposes all `23` lifecycle, mutation, and read-only tools (including `profile_init` and `project_clone`).
- `--ro`: exposes only `8` read-only tools (`doctor`, `status`, `read`, `glob`, `grep`, `diff`, `get`, `rescue_inspect`).
- `--transport <mode>`: selects `unix` (default), `docker`, `wsl`, or `ssh`.
- `--container <name>`: daemon container name for `docker`, `wsl`, or `ssh` (default `DEVCONTAINER_ORCHESTRATOR_CONTAINER` or `devcontainer-orchestrator`).
- `--ssh-target <user@host>` and `--ssh-opt <opt>` (repeatable): SSH destination and options for `--transport ssh`.
- `--remote-socket <path>` / `--socket <path>`: overrides the daemon Unix socket path.
- `--workspace-root <dir>`: host directory root used to resolve `owner/repo` or bare repo names when scanning local `.devcontainer/` (defaults to current working directory).
- `--holder-prefix <name>`: restricts `acquire`, `release`, `park`, `resume`, `slot_exec`, and mutating `slotfs` ops to `<name>` or `<name>/*`.

`agent-devcontainers-orchestrator-mcp` embeds `instructions.md` in `initialize`, keeps `lease_token` inside `stdio` session memory, and omits `auth-unlock` from MCP tools.

## 7. Day-to-Day Agent Workflow

Follow this sequence for daily tasks via `agent-devcontainers-orchestrator-mcp` (or the equivalent `devcontainer-orchestrator` CLI subcommands):

1. Run `profile_init` once per checkout.
   Run `doctor` (with `live=true` when needed) to verify Docker, cgroups v2, `profile.json`, and config safety.
2. Call `acquire(project="owner/repo", holder="<id>")` to verify `profile.json`, auto-clone the repository, transfer local `.devcontainer/` edits (`config_source="auto"`), and start an active slot.
   Use `config_source="remote"` to ignore local `.devcontainer/` edits, or pass `inline_json` for an inline sandbox.
   On `ERR_RAM_LOCKED`, unlock the named key with `devcontainer-orchestrator auth-unlock --key <key>`.
3. Pre-warm or cold-clone a mirror with `project_clone`, or manage projects with `init`, `project_create`, `project_sync`, and `set_remote`.
4. Inspect and edit `/workspaces` (or read `@main`) with `read`, `edit`, `write`, `grep`, `glob`, `diff`, `put`, and `get`.
   `edit` uses `expected_sha256` from `read` for compare-and-swap safety.
5. Run commands inside the slot with `exec` (defaulting to `/workspaces/<main_repo_name>`).
6. Call `park` to stop containers and wipe slot RAM secrets, and `resume` to reconcile `.git/config` (`ERR_IDENTITY_DRIFT` blocks unpushed author changes).
7. **Warning:** `release` with `discard: true` (CLI `--discard`) permanently drops uncommitted slot changes and skips saving a rescue archive.
   Call `release` when your changes are clean or delivered.

### CLI Differences and Operator Tools

- CLI `exec <slot_id> --lease-token <tok> -- <cmd...>` requires `--lease-token` explicitly, unlike `agent-devcontainers-orchestrator-mcp`.
- CLI `project clone <owner/repo|url>` mirrors MCP `project_clone`, and `acquire --config-source auto|local|remote` selects config precedence.
- CLI `profile init` maps to MCP `profile_init`, and CLI `fs <op> <slot_id|@main>` maps to `read`, `edit`, `write`, `grep`, `glob`, `diff`, `put`, and `get`.
- Operators can run CLI `auth-unlock`, `operator` (`pool`, `logs`, `pause`, `quota`, `cache`, `quiesce`), and `rescue` (`list`, `inspect`, `annotate`, `purge`).
