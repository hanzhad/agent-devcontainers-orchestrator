# How to Use `agent-devcontainers-orchestrator`

`agent-devcontainers-orchestrator` runs isolated container slots from one self-hosted daemon on macOS, Linux, Windows + WSL2, or a remote VPS.
Read [README.md](../README.md) for the feature summary and [docs/ARCHITECTURE.md](ARCHITECTURE.md) for internals and API contracts.

## 1. Deploy `devcontainer-orchestrator` (No Repo Clone)

You can deploy the daemon with two release files and no repository clone.
The container image is `ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest` (semver tags are also published).

### Steps

1. Create a deployment directory on your host or server.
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
   PROJECTS_ROOT=/home/you/Projects
   STATE_DIR=/home/you/.local/state/devcontainer-orchestrator
   POOL_RAM_LIMIT=12gb
   CACHE_MAX_GB=10
   BUILDKIT_MAX_GB=20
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

The Compose file mounts `/var/run/docker.sock`, `${PROJECTS_ROOT:-./projects}:/projects`, and `${STATE_DIR:-./state}:/state`.
It also mounts `/run/devcontainer-orchestrator` as `tmpfs` (`mode=0700,uid=0,gid=0`) for the socket and RAM tokens.
Use `DEVCONTAINER_ORCHESTRATOR_COMPOSE_FILE` or `DEVCONTAINER_ORCHESTRATOR_CONTAINER` to override the default Compose path or container name (`devcontainer-orchestrator`).

## 2. Topologies and `PROJECTS_ROOT` vs Slot Volumes

`PROJECTS_ROOT` holds clean Git checkouts and `.devcontainer/` configurations on your host or server.
The daemon reads configs, creates Git bundles, and inspects `@main` from `PROJECTS_ROOT`.
Each active slot mounts an isolated named Docker volume (`ado-ws-<slot_id>`) at `/workspaces`, with `workspaceFolder` at `/workspaces/<main_repo_name>`.
Slot containers never mount `PROJECTS_ROOT`, `STATE_DIR`, or `/var/run/docker.sock`.

| Topology | `PROJECTS_ROOT` Location | Editor / Client Checkout | MCP Transport |
| :--- | :--- | :--- | :--- |
| macOS / Linux | Local folder (for example `~/Projects`) | Same local folder | `docker exec -i` |
| Windows + WSL2 | WSL2 ext4 folder (for example `/home/<user>/Projects`) | `C:\Users\<user>\IdeaProjects\<repo>` | `wsl.exe -e docker exec -i` or `docker exec -i` |
| Remote VPS | VPS disk (for example `/srv/projects`) | Local laptop folder | `ssh -T user@<vps-ip> docker exec -i` |

- **macOS / Linux:** Point `PROJECTS_ROOT` in `.env` to your single local workspace folder.
  Your editor and `devcontainer-orchestrator` share the same directory.
- **Windows + WSL2:**
  **Warning:** Do not place `PROJECTS_ROOT` under `/mnt/c/...` on Windows + WSL2.
  The daemon runs in a Linux container and rejects `agent.env`, `*.pem`, or `*.key` files without POSIX `0600` permissions.
  Keep `PROJECTS_ROOT` on the WSL2 ext4 filesystem, such as `/home/<user>/Projects`, for fast Git bundling and real `chmod 0600`.
  Keep your Windows IDE checkouts under `C:\Users\<user>\IdeaProjects\<repo>` (or `Projects`, `Repos`, `Workspace`, `Workspaces`).
  CLI commands and `agent-devcontainers-orchestrator-mcp` accept `owner/repo`, client host paths (`C:\...`, `//wsl.localhost/...`, `/Users/...`, `/opt/...`), sticky `project_label`, 8-hex `project_key`, or relative `PROJECTS_ROOT` paths.
  The daemon automatically maps `owner/repo` and path tails after `/ideaprojects/`, `/projects/`, `/repos/`, `/workspace/`, or `/workspaces/` to `PROJECTS_ROOT`.
- **Remote VPS:** Run `docker-compose.yml` on the VPS with `PROJECTS_ROOT` and `STATE_DIR` on VPS storage.
  Connect your MCP client over `ssh -T` with zero open TCP ports.

## 3. Configure `.devcontainer/agent-devcontainer/` and Sync Changes

Run `init` (via MCP or CLI) on an existing repository to generate `.devcontainer/agent-devcontainer/`:
- `.gitignore`
- `devcontainer.json` (standalone if `.devcontainer/devcontainer.json` is absent, or overlay otherwise)
- `README.md`
- `AGENTS.md`

`init` leaves existing team files in `.devcontainer/` untouched.
The generated `.gitignore` uses this exact template:

```gitignore
# Remove the "*" line below to commit this directory's configs to Git:
*

# Secrets are ALWAYS ignored:
*.env
*.pem
*.key
```

### Mode A — Default Local Config (`*` Present in `.gitignore`)

By default, `*` ignores all files in `.devcontainer/agent-devcontainer/`.
`devcontainer.json`, `README.md`, and `AGENTS.md` stay untracked and private to that machine.
If your editor runs on Windows or a laptop and `PROJECTS_ROOT` lives on WSL2 or a VPS, Git will not sync edits.

Sync changes with one of these options:

1. Edit `.devcontainer/agent-devcontainer/devcontainer.json` directly inside `PROJECTS_ROOT` on WSL2 or the VPS (or copy via `scp`).
2. **Warning:** `project_sync` strips `.env`, `*.env`, `*.pem`, `*.key`, and `.git/` from uploaded files or archives.
   Run `project_sync` (MCP `project_sync` or CLI `devcontainer-orchestrator project sync <name>`).
   `project_sync` accepts a single directory `<name>` (no `/`) under `PROJECTS_ROOT`, initializes Git if missing, and runs `init`.

For two-level `PROJECTS_ROOT/<owner>/<repo>` directories, edit directly on WSL2 or the VPS, or switch to Mode B.

### Mode B — Tracked in Git (Remove `*` from `.gitignore`)

1. Open `.devcontainer/agent-devcontainer/.gitignore` and delete the `*` line.
2. Commit and push `devcontainer.json`, `README.md`, `AGENTS.md`, and any Compose `*.yml` files in `.devcontainer/agent-devcontainer/`.
3. Pull changes in `PROJECTS_ROOT` on WSL2 or the VPS with `git pull`.

The patterns `*.env`, `*.pem`, and `*.key` stay ignored permanently, so `agent.env` and private keys never enter Git.

### Folderless Sandbox (`acquire --inline-json` / `inline_json`)

You can start a disposable slot from raw `devcontainer.json` text without any `PROJECTS_ROOT` directory.
Run `devcontainer-orchestrator acquire --holder <id> --inline-json '<json>'` or call MCP `acquire` with `holder` and `inline_json`.
Inline mode forces `ephemeral=true` (`15m` idle limit, no `rescue` archive) and skips `PROJECTS_ROOT`, `agent.env`, and repository cloning.
It sets `project_label` to `inline-<key>` and blocks local references (`build.*`, `dockerComposeFile`, `env_file`, `initializeCommand`, `./`, `../`).

## 4. Configure Git Identity, Auth Modes, and Signing

**Warning:** The daemon runs in Linux and rejects auth or key files whose POSIX mode is not `0600`.
Set POSIX mode `0600` (`chmod 0600`) on `agent.env`, `*.pem`, and `*.key` files on Linux, WSL2, and VPS hosts.

Create `.devcontainer/agent-devcontainer/agent.env` with your Git identity, forge auth mode, and secret source:

```env
GIT_USER_NAME=Your Name
GIT_USER_EMAIL=you@example.com
FORGE_AUTH=token
FORGE_SECRET_SOURCE=ram
# FORGE_SECRET_KEY=shared-pat
```

Configure forge authentication on two independent axes:

1. **Auth mode (`FORGE_AUTH`, required):**
   - `token`: uses a personal access token.
   - `app`: signs a GitHub App JWT (`FORGE_APP_ID`, `FORGE_APP_INSTALLATION_ID`, optional `FORGE_APP_REPOS`) and mints short-lived installation tokens.
2. **Secret source (`FORGE_SECRET_SOURCE`, optional, default `ram`):**
   - `ram`: reads the PAT or GitHub App RSA private key PEM from daemon RAM (`/run/devcontainer-orchestrator/ram-tokens/<secret_key>`, `tmpfs`, mode `0600`).
     Set optional `FORGE_SECRET_KEY=<name>` to share one named secret across projects; when omitted, `<secret_key>` defaults to `<project_key>`.
     Zero secret files or `.pem` keys stay on disk.
   - `file`: reads `GH_TOKEN` from `agent.env` (for `token`) or `FORGE_APP_KEY_FILE` (`.pem` or `.key`, mode `0600`, resolved under `.devcontainer/agent-devcontainer/` then `<projectRoot>/`, for `app`).

#### Unlocking RAM Secrets (`FORGE_SECRET_SOURCE=ram` and `GIT_SIGNING_SOURCE=ram`)

- Pipe secrets via stdin with `auth-unlock`:
  - Named forge key: `devcontainer-orchestrator auth-unlock --key <name>`
  - Project forge key (resolves `FORGE_SECRET_KEY` or `<project_key>`): `devcontainer-orchestrator auth-unlock --project <key_or_label>`
  - Named signing key: `devcontainer-orchestrator auth-unlock --key <name> --kind signing`
- Register a `pin-vault` receiver for a named key (`--key <name>`) or project (`--project <label>`):
  - Local Docker: `pin-vault add <name> --receiver "docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key <name>"`
  - Windows WSL: `pin-vault add <name> --receiver "wsl.exe -e docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key <name>"`
  - Remote VPS: `pin-vault add <name> --receiver "ssh -T user@<vps-ip> docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --key <name>"`
- Run `pin-vault unlock` after container or host restarts.

### Secret Isolation and Commit Signing

- `slot_exec` strips `GH_TOKEN`, `GITHUB_TOKEN`, and `FORGE_APP_KEY_FILE` from slot processes.
- The daemon injects tokens only into engine-mediated Git or forge operations and redacts secrets from logs and errors.
- Configure per-project SSH commit signing in `agent.env` with `GIT_SIGNING_SOURCE=ram|file|auto` (when omitted, defaults to `ram` if `GIT_SIGNING_KEY` is set, `file` if `GIT_SIGNING_KEY_FILE` is set, otherwise `auto`):
  - `ram`: reads an OpenSSH private key from `/run/devcontainer-orchestrator/ram-signing/<signing_key>` (`0600`). Unlock with `devcontainer-orchestrator auth-unlock --key <name> --kind signing`.
  - `file`: reads `GIT_SIGNING_KEY_FILE` (regular file, POSIX `0600`, resolved under `.devcontainer/agent-devcontainer/` then `<projectRoot>/`).
  - `auto`: generates and reuses an ed25519 keypair in `STATE_DIR/signing/<project_key>/container_signing` (`0600`) and `.pub` (`0644`).
- On slot startup, the daemon streams `~/.ssh/container_signing`, derives `~/.ssh/container_signing.pub`, writes `~/.ssh/allowed_signers` (`<GIT_USER_EMAIL> <pubkey>`), and sets `gpg.format=ssh`, `commit.gpgsign=true`, `user.signingkey`, and `gpg.ssh.allowedSignersFile`.
- Register the public key on GitHub as a Signing Key:
  ```bash
  gh ssh-key add <pub-key-file> --type signing
  ```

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
Configure your MCP client to spawn `agent-devcontainers-orchestrator-mcp` over `stdio`:

| Host Environment | MCP `stdio` Command |
| :--- | :--- |
| macOS + Docker | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Linux + Docker | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Windows + Docker Desktop | `docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Windows + WSL Docker | `wsl.exe -e docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |
| Remote VPS | `ssh -T user@<vps-ip> docker exec -i devcontainer-orchestrator agent-devcontainers-orchestrator-mcp` |

Append these flags after `agent-devcontainers-orchestrator-mcp` as needed:

- `--rw` (default `true`): exposes all 27 orchestration and inspection tools.
- `--ro`: exposes only 6 read-only tools (`slot_read`, `slot_grep`, `slot_glob`, `slot_diff`, `slot_status`, `doctor`).
- `--holder-prefix <name>`: restricts `acquire`, `release`, `park`, `resume`, `slot_exec`, and mutating `slotfs` ops to `<name>` or `<name>/*`.
- `--socket <path>`: overrides `DEVCONTAINER_ORCHESTRATOR_SOCKET` (default `/run/devcontainer-orchestrator/orchestrator.sock`).

`agent-devcontainers-orchestrator-mcp` keeps `lease_token` inside `stdio` session memory and omits `auth-unlock` from MCP tools.

## 7. Day-to-Day Agent Workflow

Follow this sequence for daily tasks via `agent-devcontainers-orchestrator-mcp` (or the equivalent `devcontainer-orchestrator` CLI subcommands):

1. Run `doctor` (`--project <id>` and optional `--live`) to verify Docker, cgroups v2, `0600` auth files, and config safety.
2. Prepare a project with `init`, `project_create`, or `project_sync`, and bind a remote with `set_remote` if needed.
3. Call `acquire` with `holder` and `project` (or `inline_json`) to start or reuse an active slot.
4. Inspect and edit `/workspaces` with `slot_read`, `slot_edit`, `slot_write`, `slot_grep`, `slot_glob`, `slot_diff`, `slot_put`, and `slot_get`.
   `slot_edit` uses `expected_sha256` from `slot_read` for compare-and-swap safety.
5. Run commands inside the slot with `slot_exec` (defaulting to `/workspaces/<main_repo_name>`).
6. Call `park` to pause a slot and `resume` to restore a slot, rescue archive, or branch.
7. **Warning:** `release` with `discard: true` (CLI `--discard`) permanently drops uncommitted slot changes and skips saving a rescue archive.
   Call `release` when your changes are clean or delivered.

### CLI Differences and Operator Tools

- CLI `exec <slot_id> --lease-token <tok> -- <cmd...>` requires `--lease-token` explicitly, unlike `agent-devcontainers-orchestrator-mcp`.
- CLI `fs <op> <slot_id|@main> --stdin-json` maps to the `slot_*` file tools, and `status` maps to `slot_status`.
- Operators can also run `operator_pool`, `operator_logs`, `operator_pause`, `operator_quota`, `operator_cache_prune`, `rescue_inspect`, `rescue_annotate`, and `rescue_purge` (CLI `operator ...` and `rescue ...`).
