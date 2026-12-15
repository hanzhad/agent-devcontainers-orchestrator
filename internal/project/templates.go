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

Set `+"`hostRequirements.memory`"+` to the peak of one heaviest concurrent tool chain in one slot plus 20-25%% headroom.
Do not sum memory requirements of every tool in the repository.

Example: if integration tests run a database, a dev server, and a browser runner concurrently at 3.2 GiB total, set `+"`\"4gb\"`"+`.

## 2. Project Git Identity and Auth (`+"`agent.env`"+`)

Create `+"`.devcontainer/agent-devcontainer/agent.env`"+` with mode `+"`0600`"+`:

`+"```env"+`
GIT_USER_NAME=Your Name
GIT_USER_EMAIL=you@example.com
FORGE_AUTH=ram
`+"```"+`

Supported `+"`FORGE_AUTH`"+` modes:
- `+"`ram`"+`: unlocks token in daemon RAM via `+"`pin-vault`"+` (recommended).
- `+"`token`"+`: reads `+"`GH_TOKEN`"+` from `+"`agent.env`"+` (`+"`chmod 0600`"+`).
- `+"`app`"+`: reads `+"`FORGE_APP_ID`"+`, `+"`FORGE_APP_INSTALLATION_ID`"+`, `+"`FORGE_APP_REPOS`"+`, and `+"`FORGE_APP_KEY_FILE`"+` (`+"`*.pem`"+` / `+"`*.key`"+` with `+"`chmod 0600`"+`).

### `+"`pin-vault`"+` Receiver Setup (`+"`FORGE_AUTH=ram`"+`)

Configure a receiver for this project (`+"`%s`"+` or `+"`%s`"+`):

- Local Docker:
  `+"`pin-vault add %s --receiver \"docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --project %s\"`"+`
- Windows WSL:
  `+"`pin-vault add %s --receiver \"wsl.exe -e docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --project %s\"`"+`
- Remote VPS:
  `+"`pin-vault add %s --receiver \"ssh -T user@<vps-ip> docker exec -i devcontainer-orchestrator devcontainer-orchestrator auth-unlock --project %s\"`"+`

Unlock after host reboot by running `+"`pin-vault unlock`"+`.

## 3. Verified Commit Signing

On the first slot startup, the engine provisions an ed25519 SSH signing key at `+"`~/.ssh/container_signing`"+` and sets `+"`gpg.format=ssh`"+` and `+"`commit.gpgsign=true`"+`.
Register the printed public key on your Git forge as a **Signing Key**:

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
`, projectLabel, projectKey, projectLabel, projectLabel, projectKey, projectLabel, projectLabel, projectLabel, projectKey, projectLabel, projectLabel)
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

- Set `+"`hostRequirements.memory`"+` to the peak RAM of one heaviest concurrent toolchain in a single slot plus 20-25%% headroom.
- Do not add up every tool in the repository if they do not run at the same time.

## 4. Security Constraints

- Never add host bind mounts, `+"`privileged: true`"+`, `+"`network_mode: host`"+`, `+"`initializeCommand`"+`, or plaintext tokens to `+"`devcontainer.json`"+` or `+"`docker-compose*.yml`"+`.
- `+"`shm_size`"+` is allowed in Compose when it stays within `+"`hostRequirements.memory`"+`.
`, projectLabel, projectKey)
}