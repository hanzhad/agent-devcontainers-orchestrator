# syntax=docker/dockerfile:1.7

FROM golang:1.25-bookworm AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/devcontainer-orchestrator ./cmd/devcontainer-orchestrator \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-devcontainers-orchestrator-mcp ./cmd/agent-devcontainers-orchestrator-mcp \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ado ./cmd/ado \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ado-gh ./cmd/ado-gh

FROM node:24-bookworm-slim AS runtime

ARG DEVCONTAINERS_CLI_VERSION=0.92.0

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      gnupg \
      openssh-client \
      tini \
 && install -m 0755 -d /etc/apt/keyrings \
 && curl -fsSL https://download.docker.com/linux/debian/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg \
 && chmod a+r /etc/apt/keyrings/docker.gpg \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/debian bookworm stable" \
      > /etc/apt/sources.list.d/docker.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      docker-buildx-plugin \
      docker-ce-cli \
      docker-compose-plugin \
 && rm -rf /var/lib/apt/lists/*

RUN npm install -g "@devcontainers/cli@${DEVCONTAINERS_CLI_VERSION}" --ignore-scripts \
 && npm cache clean --force

RUN git config --system --add safe.directory '*'

COPY --from=builder /out/devcontainer-orchestrator /usr/local/bin/devcontainer-orchestrator
COPY --from=builder /out/agent-devcontainers-orchestrator-mcp /usr/local/bin/agent-devcontainers-orchestrator-mcp
COPY --from=builder /out/ado /usr/local/bin/ado
COPY --from=builder /out/ado-gh /usr/local/bin/ado-gh

RUN ln -sf /usr/local/bin/ado-gh /usr/local/bin/git-remote-ado \
 && mkdir -p /projects /state /run/devcontainer-orchestrator \
 && chmod 0700 /run/devcontainer-orchestrator

ENV PROJECTS_ROOT=/projects \
    STATE_DIR=/state \
    DEVCONTAINER_ORCHESTRATOR_SOCKET=/run/devcontainer-orchestrator/orchestrator.sock \
    DOCKER_BUILDKIT=1

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/devcontainer-orchestrator"]
CMD ["daemon"]