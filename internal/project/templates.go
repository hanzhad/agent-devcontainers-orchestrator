package project

import "fmt"

const gitignoreTemplate = `# Remove the "*" line below to track devcontainer.json, README.md, and AGENTS.md in Git:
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

Keep the `+"`\"2gb\"`"+` default until a measured workload requires more memory.
Run the heaviest build or test command in a slot and read `+"`/sys/fs/cgroup/memory.peak`"+`.
Set `+"`hostRequirements.memory`"+` to that measured peak plus 20-25%% headroom.
If a command triggers OOM (`+"`oom_killed: true`"+`), raise `+"`hostRequirements.memory`"+` and measure `+"`/sys/fs/cgroup/memory.peak`"+` again.

## 2. Project Identity and GitHub Authentication (`+"`profile.json`"+`)

Store project authentication settings in `+"`.devcontainer/agent-devcontainer/profile.json`"+` on the client workspace.
Warning: Never place private keys or plaintext tokens inside `+"`profile.json`"+` or `+"`devcontainer.json`"+`.

### Mode A: GitHub App (`+"`--auth app`"+`, Recommended)

1. Unlock the GitHub App RSA private key in daemon RAM over `+"`stdin`"+`:
   `+"`devcontainer-orchestrator auth-unlock --key %s-app`"+`
2. Generate and verify `+"`profile.json`"+` against GitHub API:
   `+"`devcontainer-orchestrator profile init --auth app --app-id <app-id> --secret-source ram --secret-key %s-app`"+`

For client-local file secrets (`+"`--secret-source file`"+`), store the key at `+"`.devcontainer/agent-devcontainer/secrets/github-app.pem`"+` (`+"`chmod 600`"+`) and pass `+"`--secret-file secrets/github-app.pem`"+`.
Inside the slot, run standard `+"`git commit`"+`, `+"`git push`"+`, and `+"`gh`"+` commands; `+"`git-remote-ado`"+` creates GitHub-verified commits automatically.

### Mode B: Personal Access Token and SSH Signing (`+"`--auth token`"+`)

1. Register the public SSH key on GitHub as a signing key:
   `+"`gh ssh-key add <pub-key-file> --type signing`"+`
2. Unlock both the forge token and the OpenSSH signing key in daemon RAM:
   `+"`devcontainer-orchestrator auth-unlock --key %s`"+`
   `+"`devcontainer-orchestrator auth-unlock --key %s --kind signing`"+`
3. Generate and verify `+"`profile.json`"+`:
   `+"`devcontainer-orchestrator profile init --auth token --secret-source ram --secret-key %s --signing-source ram --signing-key %s`"+`

Run `+"`devcontainer-orchestrator doctor --live`"+` to verify repository access and commit signing health.

## 3. Shared Package Cache Volumes

Declare cross-project cache volumes in `+"`devcontainer.json`"+` with `+"`type=volume`"+` mounts:

`+"```json"+`
"mounts": [
  "source=shared-pnpm-store,target=/home/vscode/.local/share/pnpm/store,type=volume"
]
`+"```"+`

## 4. Tracking Configuration in Git

Remove the `+"`*`"+` line from `+"`.devcontainer/agent-devcontainer/.gitignore`"+` to commit `+"`devcontainer.json`"+`, `+"`README.md`"+`, and `+"`AGENTS.md`"+`.
The rules for `+"`profile.json`"+`, `+"`secrets/`"+`, and key or token files keep local credentials untracked.
`, projectLabel, projectKey, projectLabel, projectLabel, projectLabel, projectLabel, projectLabel, projectLabel, projectLabel)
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
