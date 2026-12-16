# Container Pool Orchestrator

1. Acquire a slot in one call: `acquire(project="owner/repo", holder="...")`.
2. `acquire`, `init`, and `@main` reads (`slot_read`, `slot_glob`, `slot_grep`, `slot_diff`) auto-clone and fetch missing repos.
3. Call `project_clone(repo="owner/repo")` to pre-warm or refresh a repo mirror.
4. Set `config_source` on `acquire`: `"auto"` (default: use local `.devcontainer/`, else remote), `"local"`, or `"remote"`.
5. Pass `config_source="remote"` only to ignore local `.devcontainer/` changes explicitly.
6. Pass `inline_json` alone for an ephemeral sandbox, or with `project` to mount that repo.
7. Never expect a fallback image: `ERR_DEVCONTAINER_MISSING` means add `.devcontainer/devcontainer.json`, `init`, `inline_json`, or `devcontainer_files`.
8. On `ERR_RAM_LOCKED`, instruct the user to run `devcontainer-orchestrator auth-unlock --key <key>`.
9. Use `slot_read`/`slot_edit`/`slot_write` for files, `slot_exec` for commands, and `park`/`release` when done.
