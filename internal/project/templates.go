package project

import "fmt"

const gitignoreTemplate = `# Remove the "*" line below to commit this directory's configs to Git:
*

# Secrets are ALWAYS ignored:
*.env
*.pem
*.key
`

func standaloneDevcontainerTemplate(projectLabel string) string {
	return fmt.Sprintf(`{
  "name": %q,
  "image": "mcr.microsoft.com/devcontainers/base:ubuntu",
  "hostRequirements": {
    "memory": "2gb"
  },
  "customizations": {
    "agentDevcontainer": {
      "firewallExtraDomains": [],
      "dataVolumes": []
    }
  }
}
`, projectLabel)
}

func overlayDevcontainerTemplate(projectLabel string) string {
	return fmt.Sprintf(`{
  "name": %q,
  "hostRequirements": {
    "memory": "2gb"
  },
  "customizations": {
    "agentDevcontainer": {
      "firewallExtraDomains": [],
      "dataVolumes": []
    }
  }
}
`, projectLabel)
}

func readmeTemplate(projectKey, projectLabel string) string {
	return fmt.Sprintf(`# Project Container Configuration (%s)

Project Key: %s
Project Label: %s

## 1. Memory Budget (`+"`hostRequirements.memory`"+`)

Keep the `+"`\"2gb\"`"+` default until a real run needs more memory.
To calibrate `+"`hostRequirements.memory`"+` without guessing, run the heaviest build or test command in a slot, read `+"`/sys/fs/cgroup/memory.peak`"+`, and set `+"`hostRequirements.memory`"+` to that peak plus 20-25%% headroom.
If a command hits OOM (`+"`oom_killed: true`"+`), raise `+"`hostRequirements.memory`"+`, re-measure `+"`/sys/fs/cgroup/memory.peak`"+`, and avoid over-allocating unused headroom.

## 2. Git Identity and Auth (`+"`profiles.json`"+` and Optional `+"`agent.env`"+`)

Configure default Git identity, forge auth, and signing rules by remote pattern in `+"`STATE_DIR/profiles.json`"+` on the daemon host.
Create `+"`.devcontainer/agent-devcontainer/agent.env`"+` (mode `+"`0600`"+`) only when a repository needs per-project overrides:

`+"```env"+`
GIT_USER_NAME=Your Name
GIT_USER_EMAIL=you@example.com
FORGE_AUTH=token
FORGE_SECRET_SOURCE=ram
# FORGE_SECRET_KEY=shared-pat
`+"```"+`

Supported `+"`FORGE_AUTH`"+` modes:
- `+"`token`"+`: uses a personal access token.
- `+"`app`"+`: mints short-lived installation tokens from a GitHub App RSA private key (`+"`FORGE_APP_ID`"+`, `+"`FORGE_APP_INSTALLATION_ID`"+`, optional `+"`FORGE_APP_REPOS`"+`).

Supported `+"`FORGE_SECRET_SOURCE`"+` values (default `+"`ram`"+`):
- `+"`ram`"+`: reads the token or GitHub App PEM from daemon RAM (`+"`FORGE_SECRET_KEY`"+` defaults to `+"`%s`"+`). Zero secret files stay on disk.
- `+"`file`"+`: reads `+"`GH_TOKEN`"+` from `+"`agent.env`"+` (for `+"`token`"+`) or `+"`FORGE_APP_KEY_FILE`"+` (`+"`*.pem`"+` / `+"`*.key`"+`, mode `+"`0600`"+`, for `+"`app`"+`).

### `+"`pin-vault`"+` Receiver Setup (`+"`FORGE_SECRET_SOURCE=ram`"+`)

Configure a receiver for this project (`+"`%s`"+` or `+"`%s`"+`) or a named key (`+"`--key <name>`"+`):

- Local Docker:
  `+"`pin-vault add %s --receiver \"docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --project %s\"`"+`
- Windows WSL:
  `+"`pin-vault add %s --receiver \"wsl.exe -e docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --project %s\"`"+`
- Remote VPS:
  `+"`pin-vault add %s --receiver \"ssh -T user@<vps-ip> docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --project %s\"`"+`

Unlock after host reboot with `+"`pin-vault unlock`"+`.

## 3. Verified Commit Signing

Configure SSH commit signing in `+"`STATE_DIR/profiles.json`"+` or optional `+"`agent.env`"+` with `+"`GIT_SIGNING_SOURCE`"+` (`+"`ram`"+`, `+"`file`"+`, or `+"`auto`"+`):
- `+"`ram`"+`: reads an OpenSSH private key from daemon RAM (`+"`GIT_SIGNING_KEY`"+` defaults to `+"`%s`"+`). Unlock with `+"`devcontainer-orchestrator auth-unlock --key <name> --kind signing`"+`.
- `+"`file`"+`: reads `+"`GIT_SIGNING_KEY_FILE`"+` (mode `+"`0600`"+`).
- `+"`auto`"+` (default when neither `+"`GIT_SIGNING_KEY`"+` nor `+"`GIT_SIGNING_KEY_FILE`"+` is set): generates and reuses an ed25519 key per project.

On slot startup, the engine provisions `+"`~/.ssh/container_signing`"+`, `+"`~/.ssh/allowed_signers`"+`, `+"`gpg.format=ssh`"+`, `+"`commit.gpgsign=true`"+`, and `+"`gpg.ssh.allowedSignersFile`"+`.
Register the public key on your Git forge as a **Signing Key**:

`+"`gh ssh-key add <pub-key-file> --type signing`"+`

## 4. Shared Package Cache Volumes

Add cross-project cache volumes in `+"`devcontainer.json`"+` using standard `+"`mounts`"+` with `+"`type=volume`"+`:

`+"```json"+`
"mounts": [
  "source=shared-pnpm-store,target=/home/vscode/.local/share/pnpm/store,type=volume"
]
`+"```"+`

## 5. Committing Configuration to Git

Remove the `+"`*`"+` line from `+"`.devcontainer/agent-devcontainer/.gitignore`"+` to track `+"`devcontainer.json`"+`, `+"`README.md`"+`, and `+"`AGENTS.md`"+` in Git.
The patterns `+"`*.env`"+`, `+"`*.pem`"+`, and `+"`*.key`"+` remain ignored permanently.
`, projectLabel, projectKey, projectLabel, projectKey, projectLabel, projectKey, projectLabel, projectLabel, projectLabel, projectKey, projectLabel, projectLabel, projectKey)
}

func agentsTemplate(projectKey, projectLabel string) string {
	return fmt.Sprintf(`# Agent Environment Rules (%s / %s)

## 1. Isolation Boundaries

- Work only inside the assigned slot under `+"`/workspaces/`"+`.
- Never write inside `+"`.git/`"+` internals or outside `+"`/workspaces/`"+`.
- Do not modify repositories marked `+"`ro`"+` in `+"`customizations.codespaces.repositories`"+`.
- You may freely edit `+"`.devcontainer/`"+` and local `+"`.env`"+` files inside the isolated slot volume.

## 2. Dependencies and Tools

- Prefer standard Dev Containers `+"`features`"+`, `+"`onCreateCommand`"+`, `+"`postCreateCommand`"+`, and `+"`dockerComposeFile`"+` services instead of manual host setup.
- Use named Docker volumes (`+"`type=volume`"+`) in `+"`mounts`"+` for package caches across projects.
- Register stateful database volumes in `+"`customizations.agentDevcontainer.dataVolumes`"+` so `+"`acquire --fresh-db`"+` can reset them cleanly.
- Declare extra outbound domains in `+"`customizations.agentDevcontainer.firewallExtraDomains`"+` on the host configuration.

## 3. Memory Sizing (`+"`hostRequirements.memory`"+`)

- Keep the `+"`\"2gb\"`"+` default unless a real run hits OOM (`+"`oom_killed: true`"+`) or you calibrate from a measured run.
- Measure real usage by running the heaviest workload in a slot and reading `+"`/sys/fs/cgroup/memory.peak`"+`, then set `+"`hostRequirements.memory`"+` to peak plus 20-25%% headroom.

## 4. Security Constraints

- Never add host bind mounts, `+"`privileged: true`"+`, `+"`network_mode: host`"+`, `+"`initializeCommand`"+`, or plaintext tokens to `+"`devcontainer.json`"+` or `+"`docker-compose*.yml`"+`.
- `+"`shm_size`"+` is allowed in Compose when it stays within `+"`hostRequirements.memory`"+`.
`, projectLabel, projectKey)
}