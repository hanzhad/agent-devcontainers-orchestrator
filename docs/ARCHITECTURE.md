# Architecture: `agent-devcontainers-orchestrator`

## 1. System Overview and Package Boundaries

`agent-devcontainers-orchestrator` compiles into two static Go binaries packaged inside the `devcontainer-orchestrator` container image alongside pinned `@devcontainers/cli` and Docker/Compose CLI.
The control plane never trusts project configurations or slot workloads with host access, `docker.sock`, `PROJECTS_ROOT`, or `STATE_DIR`.

### 1.1 Module Layout

| Package / Entrypoint | Responsibility |
| :--- | :--- |
| `cmd/devcontainer-orchestrator` | PID 1 daemon on `/run/devcontainer-orchestrator/orchestrator.sock`, CLI client, `ipc` stdin/stdout bridge, and `gateway` sidecar |
| `cmd/agent-devcontainers-orchestrator-mcp` | Thin host JSON-RPC 2.0 MCP `stdio` client (`--ro`, `--rw`, `--holder-prefix`, `--transport`, `--workspace-root`) |
| `internal/contracts` | Shared DTOs, `SlotState` enum, error codes, `v1` telemetry structs, and interfaces |
| `internal/config` | JSONC parser, config discovery, `devcontainer_files` sanitization, SHA-256 hashing, build-path escape checks, deep merge, sanitized Compose writer |
| `internal/validator` | Pre-CLI static security validator (including non-JSON `.devcontainer/` files) and post-`read-configuration` validator |
| `internal/project` | Canonical `project_key`, `O_EXCL` sticky labels, `init`, `project_create`, `project_clone`, `EnsureRepo`, `project_sync`, `set_remote` |
| `internal/scheduler` | Three-layer RAM scheduler, Admission Queue, and Linux cgroups v2 adapter |
| `internal/cache` | Shared cache volume discovery and helper-container LRU + BuildKit pruner |
| `internal/gateway` | `internal: true` networks, SSRF-safe HTTP/CONNECT proxy, `127.0.0.1:0` port mapper |
| `internal/devcontainer` | Process-group isolated `@devcontainers/cli` and Docker CLI runner |
| `internal/lease` | State persistence, state machine, `config_source` + `snapshot/` builds, `holder` quotas, `--wait` queue, Caller Lifeline |
| `internal/gitops` | Multi-repo clone/status, `ro`/`rw` enforcement, Squash and Merge delivery detection |
| `internal/auth` | `STATE_DIR/profiles.json`, optional `agent.env` (`0600`) overrides, RAM `pin-vault`, App JWT, 1-exec token scoping, SSH signing |
| `internal/rescue` | Fast/Slow cleaners, bundle/patch/tar archiving, sanitized resume, inspect/annotate/purge |
| `internal/slotfs` | Helper-container `O_NOFOLLOW` file operations, `@main` auto-fetch/reads, and `git diff` |
| `internal/operator` | Versioned `v1` JSON telemetry, administrative control API, and `StdioProxyClient` (`unix`/`docker`/`wsl`/`ssh`) |

---

## 2. Daemon, Unix-Socket IPC, and Caller Lifeline

### 2.1 Single-Process Daemon Over Unix Socket and `ipc` Bridge

`devcontainer-orchestrator daemon` runs as PID 1 inside the `devcontainer-orchestrator` container and listens on `/run/devcontainer-orchestrator/orchestrator.sock` (mode `0600`).
Both `devcontainer-orchestrator` CLI commands and `agent-devcontainers-orchestrator-mcp` (`stdio`) send JSON envelopes (`IPCRequest` / `IPCResponse`) over this socket.
When `agent-devcontainers-orchestrator-mcp` runs on a host with `--transport docker|wsl|ssh`, `operator.StdioProxyClient` spawns `devcontainer-orchestrator ipc` inside the container, forwards one JSON line over stdin/stdout, and preserves Caller Lifeline by closing the socket on stdin EOF or cancellation.
Centralizing requests in the daemon ensures one shared state for RAM reservations, `--wait` channels, `holder` quotas, and background cleaners.

### 2.2 Caller Lifeline

1. The daemon binds each `acquire` and `resume` RPC to the client Unix socket connection context (`ctx`).
2. When a client disconnects or cancels, `ctx.Done()` fires immediately inside the daemon.
3. The daemon aborts any `--wait` queue entry, sends `SIGKILL` to the child `@devcontainers/cli` process group (`-pgid`), and removes the `creating` slot reservation.

---

## 3. Slot State Machine and Startup Reconciliation

### 3.1 Valid States and Atomic Transitions

`lease.Manager` persists each slot record under `STATE_DIR/leases/<slot_id>.json` and enforces transitions under a mutex:

```text
creating ──▶ active ◀──▶ parked
   │            │           │
   ▼            ├───────────┴──▶ releasing ──▶ removed
failed ─────────┴──────────────▶ evicting  ──▶ removed
```

Allowed transitions:
- `creating -> active | failed`
- `active <-> parked`
- `active | parked -> releasing -> removed`
- `active | parked -> evicting -> removed`
- `failed -> removed`

The engine rejects `slot_exec` and `slotfs` write operations unless the slot state is `active`.
Fast clean skips slots in `creating`, `releasing`, or `evicting`.

### 3.2 Startup Reconciliation

When `devcontainer-orchestrator daemon` starts, it scans `STATE_DIR/leases/*.json` and Docker resources labeled `agent-devcontainer.slot`:
1. Delete stale `creating` and `failed` reservations and remove orphaned networks or gateway containers.
2. Re-attach `active` and `parked` leases whose primary containers still exist, and restore `forwardPorts` proxy maps.
3. Transition vanished-container `active` or `parked` leases to `evicting`, remove residual metadata, and move them to `removed`.

---

## 4. Config Discovery, Deep Merge, and Security Validator

### 4.1 Discovery, `config_source`, `snapshot/` Builds, and Sanitized Compose Output

1. **Zero fallback image:** `config.Loader` discovers standalone `.devcontainer/agent-devcontainer/devcontainer.json`, base `../devcontainer.json` plus `.devcontainer/agent-devcontainer/devcontainer.json`, or raw `inline_json`. Missing `.devcontainer/` configs fail fast with `ERR_DEVCONTAINER_MISSING`.
2. **`config_source` and `devcontainer_files`:** When `inline_json` is empty, `lease.Acquire` resolves `config_source` (`"auto"`, `"local"`, `"remote"`). `"auto"` prefers `devcontainer_files` supplied by the host client and falls back to `repoRoot/.devcontainer/`; `"remote"` ignores `devcontainer_files`. When both exist, `AcquireResponse` sets `differs_from_remote` from canonical SHA-256 hashes (excluding secret files and `.git/`).
3. **Slot-scoped `snapshot/` build:** To keep the shared `/projects` cache clean and support `build.context: ".."` safely, `lease.Acquire` streams `git -C <repoRoot> archive HEAD` into `STATE_DIR/generated/<slot_id>/snapshot/` (rejecting symlinks), unpacks validated `devcontainer_files` into `snapshot/.devcontainer/`, runs build/up, and deletes `snapshot/` immediately afterward.
4. **Warm-slot invalidation:** Parked slot reuse checks `DevcontainerSHA256` and `DevcontainerSource`, skipping reuse when local or remote `.devcontainer/` content changed.
5. **`inline_json` + `project`:** `inline_json` runs standalone (`ephemeral=true`, `project_label=inline-<key>`) or combined with `project` (auto-cloning/mounting `/workspaces/<repo>` and keeping signing active).
6. **Deep merge and sanitized Compose:** `StripJSONC` preserves line numbers while stripping comments and trailing commas. Before merging, `Loader` resolves relative `build.*` and `dockerComposeFile` paths, validates that all build/compose paths stay inside the allowed root, deep-merges overlays, and writes sanitized Compose files under `STATE_DIR/generated/<slot_id>/`.

### 4.2 Pre-CLI and Post-Read Security Validation

`validator.Validator` executes `ValidateStatic` on raw JSONC, YAML, and non-JSON `.devcontainer/` files (such as `Dockerfile` and scripts) **before** `@devcontainers/cli read-configuration` runs, and executes `ValidatePostRead` on the resolved config afterward.
Both the host MCP client and daemon validate `devcontainer_files` (`<= 256` files, `<= 1 MiB` total keys+values, zero symlinks, zero `.env`/`*.env`/`.env.*`/`*.pem`/`*.key`/`.git/` entries, zero `..`/absolute paths, zero duplicate/case-colliding paths).
`ValidateStatic` returns `ERR_CONFIG_VALIDATION` with file path, line number, key path, and remediation hint for:
- Any `initializeCommand` (would run on the `devcontainer-orchestrator` host).
- `devcontainer.json` escapes: `privileged: true`, `capAdd`, `securityOpt`, `runArgs` (`--privileged`, host namespaces, `-v`, `--volume`, `--mount`, `--cap-add`, `--security-opt`, `--device`), or `mounts` / `workspaceMount` using `type=bind`, host paths, or `docker.sock`.
- Inline JSON local references: `build.*`, `dockerComposeFile`, `env_file`, `initializeCommand`, `./`, or `../`.
- Compose escapes: host bind mounts, `driver_opts` `bind`/`type: none`, `secrets`/`configs` `file:`, `/var/run/docker.sock`, `privileged: true`, `network_mode` (`host`, `service:*`, `container:*`), `pid: host`, `ipc: host`, `userns_mode: host`, `cgroup: host`, `uts: host`, `volumes_from`, `env_file`, `extends`, `build.additional_contexts`, `devices`, `cap_add`, and `security_opt` containing `unconfined`.
- Plaintext tokens or private keys (`ghp_*`, `github_pat_*`, PEM headers, or sensitive keys with literal values `>= 20` characters).

`shm_size` in Compose is explicitly permitted when its parsed byte value does not exceed `hostRequirements.memory` (default `2 GiB`).

---

## 5. Three-Layer RAM Scheduler

The scheduler prevents host OOM failures without dividing total RAM rigidly at `acquire` time:

1. **Layer 1 — Idle overcommit:** `acquire` creates and opens slots beyond `pool_limit / slot_peak` while live pool usage remains low.
2. **Layer 2 — Admission Queue (`slot_exec` and `build`):**
   - `pool_limit` defaults to `80%` of host cgroups v2 `memory.max` (or `/proc/meminfo` `MemTotal`), overridden by `POOL_RAM_LIMIT`.
   - Upfront check rejects `slot_peak > pool_limit` immediately with `ERR_SLOT_EXCEEDS_POOL_RAM`.
   - `admittedSlots[slotID]` tracks `peak_bytes` and `active_refs`. Concurrent `slot_exec` calls in the same admitted slot increment `active_refs` without double-counting `peak_bytes`.
   - `effective_used = max(live_pool_used, sum(admittedSlots[id].peak_bytes))` where `live_pool_used` reads cgroups v2 `memory.current - inactive_file`.
   - When `effective_used + slot_peak > pool_limit`, the caller waits on a Go channel (`select` on release wake signal, `500ms` cgroup ticker, and `ctx.Done()`).
   - `slotfs` operations (`read`, `edit`, `grep`, `glob`, `diff`) bypass the Admission Queue completely.
3. **Layer 3 — Linux cgroups v2 kernel guard:** Each slot container enforces `hostRequirements.memory` as `memory.max` and `hostRequirements.cpus` via `--cpus` or Compose `cpus:`. All slot containers share a parent cgroup with `MemoryHigh = 85% * pool_limit`, and `POOL_CPU_LIMIT` (`>= 0.01` cores) writes `<quota> 100000` to parent `cpu.max` while rejecting slots with `hostRequirements.cpus > POOL_CPU_LIMIT` (`ERR_SLOT_EXCEEDS_POOL_CPU`).

---

## 6. Shared Cache Volumes and Async LRU Pruner

1. `cache.Pruner` discovers shared cache volumes solely from named `type=volume` entries in registered/active project `mounts`, excluding `customizations.agentDevcontainer.dataVolumes` and `agent-devcontainer.slot` workspace volumes.
2. `release` and `reap` delete slot workspace volumes (and `dataVolumes` only on `acquire --fresh-db`) while keeping shared cache volumes and Docker base images intact.
3. On engine activity and periodic timers, an asynchronous background pass respects `cache_max_gb` and `buildkit_max_gb` without blocking `acquire` or `slot_exec`:
   - Launches a short-lived `--rm --network none` helper container from the `devcontainer-orchestrator` image mounting each shared cache volume at `/cache`.
   - Sorts files by `max(atime, mtime)` and deletes oldest files until usage fits under `cache_max_gb`, skipping any file touched within the last `3600` seconds.
   - Runs `docker builder prune --filter until=1h --keep-storage <limit>` and removes unused dangling images when BuildKit usage exceeds `buildkit_max_gb`.
---

## 7. Network Sandbox, Egress Gateway, and `forwardPorts`

1. Each slot receives a dedicated Docker network created with `internal: true`.
2. Before any `onCreateCommand` or `postCreateCommand` runs, `gateway.Manager` starts a hardened sidecar (`--cap-drop=ALL`, `--security-opt=no-new-privileges`) running `devcontainer-orchestrator gateway --slot <slot_id>` attached to both the `internal: true` network and an external bridge.
3. Slot services receive `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy` (`http://gateway-<slot_id>:3128`), and `NO_PROXY=localhost,127.0.0.1,::1`.
4. The HTTP/CONNECT allowlist proxy merges essential defaults, host-side `customizations.agentDevcontainer.firewallExtraDomains`, and lease `--allow-host` entries.
5. **SSRF and DNS-rebinding defense:** The proxy rejects raw IP literals, resolves target hostnames in Go, verifies every address is outside loopback, RFC1918, link-local, IPv6 ULA, unspecified, and multicast ranges, and dials the validated IP directly with a `net.Dialer.Control` address check.
6. **Port mapping:** The gateway publishes `forwardPorts` on `127.0.0.1:0:<container_port>`, queries assigned host ports, proxies TCP traffic to `<service>:<container_port>` inside `internal: true`, and records mappings in slot state.

---

## 8. Project Identity, Auto-Clone, Auth Profiles, and `Verified` Signing

### 8.1 Managed Project Cache (`ado-projects`), Auto-Clone, and Identity Mapping

By default, `deploy/docker-compose.yml` mounts the isolated Docker named volume `ado-projects:/projects` (`${PROJECTS_ROOT:-ado-projects}:/projects`).
Setting `PROJECTS_ROOT=/host/path` in `.env` switches `/projects` to an optional host bind-mount.
`project.Manager` canonicalizes each repository path (`EvalSymlinks` + `Abs`), computes an 8-hex SHA-256 `project_key`, and claims a sticky label (`<name>` or `<name>_<key>` on collision) atomically via `O_EXCL` in `STATE_DIR/labels/`.
`ProjectCloner.EnsureRepo` and `Clone` (`project_clone`) normalize `owner/repo` slugs and HTTPS/SSH remote URLs, serialize per-repo git operations, inject RAM forge tokens transiently via `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_0`/`GIT_CONFIG_VALUE_0` (`GIT_TERMINAL_PROMPT=0`), mark daemon-owned mirrors with `.git/ado-mirror`, and fast-forward or update mirrors automatically on `acquire`, `init`, and `@main` reads.
If a matching RAM forge key is locked, `EnsureRepo` and `acquire` fail fast with `ERR_RAM_LOCKED` (`auth-unlock --key <key>` hint).
Both CLI commands and `agent-devcontainers-orchestrator-mcp` resolve `--project` / `project` inputs against `PROJECTS_ROOT`:
- Exact path on `devcontainer-orchestrator`, 8-hex `project_key`, or sticky `project_label`.
- `owner/repo` slugs matched origin-first against `PROJECTS_ROOT/<owner>/<repo>`, registered `.git/config` `origin` remotes, or a non-conflicting `PROJECTS_ROOT/<repo>`.
- Client host paths (Windows drive paths, UNC shares, macOS `/Users/...`, Linux `/opt/...`) mapped by workspace marker tail or unique repository basename after rejecting `..` traversal.

`project.Manager` also powers `init`, `project_create` (`git init -b main` + initial commit), `project_sync` (`files` or `archive_base64`, stripping `.env`, `*.env`, `*.pem`, `*.key`, and `.git/`), and `set_remote`.

### 8.2 Identity Profiles (`STATE_DIR/profiles.json`), Optional `agent.env`, and Token Scoping

- **`STATE_DIR/profiles.json` (primary):** Maps case-insensitive `path.Match` remote patterns (such as `github.com/org/*` or shorthand `org/*`) to `git_user_name`, `git_user_email`, `forge_auth` (`token|app`), `forge_secret_source` (`ram|file`), `forge_secret_key`, `git_signing_source` (`ram|file|auto`), and `git_signing_key`. Plaintext tokens (`ghp_*`, `github_pat_*`), `gh_token` fields, and PEM headers are strictly rejected on load.
- **`.devcontainer/agent-devcontainer/agent.env` (optional per-repo override, mode `0600`):** Non-empty keys in `agent.env` override matched profile fields per key, or act standalone when no profile matches. Missing Git identity blocks container start and commits (`ERR_IDENTITY_MISSING`).
- **`FORGE_SECRET_SOURCE=ram` (default):** `devcontainer-orchestrator auth-unlock (--key <name> | --project <id>) [--kind forge|signing]` reads secrets from stdin and stores them only in daemon RAM and `tmpfs` (`/run/devcontainer-orchestrator/ram-tokens/<secret_key>` or `ram-signing/<signing_key>`, mode `0600`). Both PATs (`FORGE_AUTH=token`) and GitHub App RSA PEMs (`FORGE_AUTH=app`) work with zero secret files on disk.
- **`FORGE_SECRET_SOURCE=file`:** Reads `GH_TOKEN` from `agent.env` (`0600`) for `FORGE_AUTH=token`, or `FORGE_APP_KEY_FILE` (`*.pem`/`*.key`, mode `0600`) for `FORGE_AUTH=app`.
- Forge tokens are injected strictly into explicit engine-mediated Git/forge operations for a single command and redacted from all logs. Tokens never enter untrusted `slot_exec` environments.
- Per-project SSH commit signing (`ram`, `file`, or `auto` in `STATE_DIR/signing/<key>/container_signing`) derives the public key, streams `container_signing` (`0600`), `container_signing.pub` (`0644`), and `allowed_signers` (`<GIT_USER_EMAIL> <pubkey>`) via `docker exec -i`, and sets `gpg.format=ssh`, `commit.gpgsign=true`, and `gpg.ssh.allowedSignersFile`.

---

## 9. `slotfs`, `agent-devcontainers-orchestrator-mcp`, Leases, and `rescue` Cleaners

### 9.1 `slotfs` and `agent-devcontainers-orchestrator-mcp`

- `slotfs` runs all file operations (`read`, `grep`, `glob`, `write`, `edit` with `expected_sha256` CAS, `put`, `get`) and safe `git diff` inside a short-lived `--rm --network none` helper container running the `devcontainer-orchestrator` image, requiring zero scripting runtimes inside user slot images. On `@main`, `slotfs` invokes `EnsureRepo` so remote commits are fetched before reading.
- `O_NOFOLLOW` path checks block symlink escapes outside `/workspaces/`. Writes are blocked on `@main`, `.git/` internals, and `ro` sub-repositories, while `.devcontainer/` and local `.env` remain editable inside the slot volume.
- `agent-devcontainers-orchestrator-mcp` embeds `instructions.md` (`<= 15` lines) in `initialize`, exposes `6` `--ro` and `28` `--rw` tools (including `project_clone`) over JSON-RPC 2.0 `stdio`, runs as a thin host client (`--transport unix|docker|wsl|ssh`) that scans local `.devcontainer/` (stripping secrets and rejecting symlinks via `os.Lstat`) and extracts sanitized `ProjectRemoteHint`, and enforces `--holder-prefix <name>` ownership on `acquire`, `release`, `park`, `resume`, and `slot_exec`.
- `agent-devcontainers-orchestrator-mcp` stores `lease_token` strictly inside its `stdio` session memory, injects it automatically on `slot_exec`, and omits `lease_token` from LLM tool schemas and tool responses.

### 9.2 Quotas, Activity Leases, Delivery, and `rescue`

- `paused: true | false` pauses new `acquire` requests during maintenance.
- Hierarchical `holder` quotas (`a`, `a/b`, `a/b/c`) check every ancestor prefix (`0` pauses a subtree); `acquire --wait --timeout` blocks on a Go notification channel.
- Leases expire only on inactivity (`idle_limit` default `2h`, reset by `exec`, `fs`, or container `CPU > 5%`). `--ephemeral` sets `idle_limit` to `15m` and skips `rescue` archiving.
- `release` verifies clean working trees and commit delivery across main and `rw` sub-repositories, detecting GitHub Squash and Merge via `git merge-tree --write-tree` and merged PR `headRefOid`.
- *Fast clean* archives idle non-ephemeral slots into `commits.bundle`, `changes.patch`, `new-files.tar`, and `meta.json`.
- *Slow clean* runs hourly using strictly the archive project's own credentials (skipping locked `pin-vault` projects without deletion).
- `resume` validates tar headers in Go (rejecting `..`, absolute paths, symlinks, hardlinks, device nodes, and `.git/` writes) before restoring with atomic rollback.
- `rescue inspect`, `rescue annotate`, and `rescue purge` expose archive data to external LLMs without calling any LLM inside `devcontainer-orchestrator`.

---

## 10. Neutral Operator and Telemetry `v1` JSON API

`devcontainer-orchestrator operator` and `agent-devcontainers-orchestrator-mcp` expose the versioned `v1` JSON contract for external workspace adapters and dashboards:
- **Workspace adapter verbs:** `status`, `fs` (`read`, `diff`, `grep`, `glob`), `acquire`, `resume`, `park`, `release`, and `exec`.
- **Pool telemetry (`pool`):** returns `version: "v1"`, `paused`, `idle_limit_sec`, `ephemeral_idle_limit_sec`, `pool_cpu_limit`, `ram` (`pool_limit_bytes`, `pool_used_bytes`, `memory_high_bytes`, `admitted_peak_bytes`), `exec_queue_depth`, `caches`, `cleaners` (`fast`, `slow`), `holder_quotas`, `slots[]` (including `forward_ports`, `allowed_hosts`, and per-repo `repos[]` status), and `projects[]`.
- **Administrative verbs:** `logs`, `pause`, `quota get/set`, `cache prune`, and `rescue list/inspect/annotate/purge`.