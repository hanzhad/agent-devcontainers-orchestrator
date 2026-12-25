# Container Pool Orchestrator

1. Run `profile_init(auth="app"|"token", ...)` to verify GitHub identity and write `.devcontainer/agent-devcontainer/profile.json`.
2. Acquire a slot in one call: `acquire(project="owner/repo", holder="...", session_id="...")`; pass optional `base_ref` to start from a remote branch instead of the default branch.
3. `acquire`, `init`, and `@main` reads (`read`, `glob`, `grep`, `diff`, `get`) auto-clone and fetch missing repos; pass optional `ref` on `@main` `read`, `glob`, `grep`, or `diff` to inspect a remote branch read-only.
4. Call `project_clone(repo="owner/repo", ...)` to pre-warm or cold-clone a repo mirror with explicit profile arguments.
5. Set `config_source` on `acquire`: `"auto"` (default: local `.devcontainer/`, else remote), `"local"`, or `"remote"`.
6. Pass `inline_json` alone for a repo-less sandbox, or combine `inline_json` with `project` to mount that repo.
7. On `ERR_DEVCONTAINER_MISSING`, add `.devcontainer/devcontainer.json`, run `init`, or pass `inline_json` or `devcontainer_files`.
8. On `ERR_IDENTITY_MISSING` or `ERR_IDENTITY_MISMATCH`, run `profile_init` or `doctor(live=true)` to fix `profile.json`.
9. On `ERR_RAM_LOCKED`, ask the user to run `devcontainer-orchestrator auth-unlock --key <key>`.
10. On `ERR_IDENTITY_DRIFT`, push or discard unpushed commits from the previous author before calling `resume`.
11. Use `read`/`edit`/`write`/`put`/`get` for files, `exec` for commands, and `park`/`release` when done.
12. When `--allow-dedicated` is enabled on the MCP server, pass `slot_class="dedicated"` (with optional `ttl_sec`) on `acquire` for long-lived slots and call `renew` to extend an active dedicated slot's TTL.
