package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultEngineImage       = "devcontainer-orchestrator:local"
	defaultDockerBin         = "docker"
	defaultExternalNet       = "bridge"
	parkedContainersFileName = "parked_containers.json"
)

// CommandRunner executes Docker CLI commands for network, gateway, and port inspection.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout string, stderr string, err error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// Config configures the per-slot egress and port-forwarding gateway Manager.
type Config struct {
	EngineImage          string
	DockerBin            string
	ExternalNet          string
	StateDir             string
	InstanceID           string
	Runner               CommandRunner
	GitTokenProvider     GitTokenProvider
	GitRepoTokenProvider GitRepoTokenProvider
}

type dockerMount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
}

// Manager implements contracts.GatewayManager.
type Manager struct {
	cfg Config

	instanceMu sync.RWMutex
	instanceID string

	mountsMu     sync.Mutex
	cachedMounts []dockerMount
	mountsLoaded bool

	tokenProviderMu   sync.RWMutex
	tokenProvider     GitTokenProvider
	repoTokenProvider GitRepoTokenProvider

	brokersMu sync.Mutex
	brokers   map[string]*tokenBroker
}

var _ contracts.GatewayManager = (*Manager)(nil)

// New constructs a gateway Manager.
func New(cfg Config) *Manager {
	if cfg.DockerBin == "" {
		cfg.DockerBin = defaultDockerBin
	}
	if cfg.EngineImage == "" {
		cfg.EngineImage = defaultEngineImage
	}
	if cfg.ExternalNet == "" {
		cfg.ExternalNet = defaultExternalNet
	}
	if cfg.Runner == nil {
		cfg.Runner = execRunner{}
	}
	instID := contracts.ResolveInstanceID(cfg.InstanceID, cfg.StateDir)
	return &Manager{
		cfg:               cfg,
		instanceID:        instID,
		tokenProvider:     cfg.GitTokenProvider,
		repoTokenProvider: cfg.GitRepoTokenProvider,
		brokers:           make(map[string]*tokenBroker),
	}
}

// SetGitTokenProvider configures the callback used by per-slot Unix socket token brokers.
func (m *Manager) SetGitTokenProvider(fn GitTokenProvider) {
	m.tokenProviderMu.Lock()
	m.tokenProvider = fn
	m.tokenProviderMu.Unlock()
}

// SetGitRepoTokenProvider configures the per-repository callback used by Unix socket token brokers.
func (m *Manager) SetGitRepoTokenProvider(fn GitRepoTokenProvider) {
	m.tokenProviderMu.Lock()
	m.repoTokenProvider = fn
	m.tokenProviderMu.Unlock()
}

func (m *Manager) mintSlotGitToken(ctx context.Context, slotID, targetRepo string) (string, error) {
	m.tokenProviderMu.RLock()
	repoFn := m.repoTokenProvider
	fn := m.tokenProvider
	m.tokenProviderMu.RUnlock()
	if repoFn != nil {
		return repoFn(ctx, slotID, targetRepo)
	}
	if fn != nil {
		return fn(ctx, slotID)
	}
	return "", contracts.NewError(contracts.ErrAuthFailed, "git token provider is not configured")
}

// EnsureTokenBroker starts the per-slot Unix domain socket token broker if not already running.
func (m *Manager) EnsureTokenBroker(slotID string) (string, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if m.cfg.StateDir == "" {
		return "", nil
	}
	sockPath := filepath.Join(m.cfg.StateDir, "gateway", slotID, "auth", tokenSocketFileName)

	m.brokersMu.Lock()
	if existing, ok := m.brokers[slotID]; ok && existing != nil {
		if _, err := os.Stat(existing.sockPath); err == nil {
			m.brokersMu.Unlock()
			return existing.sockPath, nil
		}
		existing.Close()
		delete(m.brokers, slotID)
	}
	m.brokersMu.Unlock()

	broker, err := startRepoTokenBroker(sockPath, slotID, m.mintSlotGitToken)
	if err != nil {
		return "", err
	}

	m.brokersMu.Lock()
	if prev, ok := m.brokers[slotID]; ok && prev != nil {
		prev.Close()
	}
	m.brokers[slotID] = broker
	m.brokersMu.Unlock()
	return sockPath, nil
}

// StopTokenBroker closes and removes the per-slot Unix domain socket token broker.
func (m *Manager) StopTokenBroker(slotID string) {
	if strings.TrimSpace(slotID) == "" {
		return
	}
	m.brokersMu.Lock()
	broker := m.brokers[slotID]
	delete(m.brokers, slotID)
	m.brokersMu.Unlock()
	if broker != nil {
		broker.Close()
	} else if m.cfg.StateDir != "" {
		_ = os.Remove(filepath.Join(m.cfg.StateDir, "gateway", slotID, "auth", tokenSocketFileName))
	}
}

// UpdateGitRepos atomically writes the slot's GitHub reverse-proxy policy file and signals SIGHUP if running.
func (m *Manager) UpdateGitRepos(ctx context.Context, slotID string, repos []GitRepoRule) error {
	return m.UpdateGitPolicy(ctx, slotID, "", repos)
}

// UpdateGitPolicy atomically writes the slot's GitHub reverse-proxy policy file with auth_mode and signals SIGHUP if running.
func (m *Manager) UpdateGitPolicy(ctx context.Context, slotID string, authMode contracts.AuthMode, repos []GitRepoRule) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if m.cfg.StateDir != "" {
		gwDir := filepath.Join(m.cfg.StateDir, "gateway", slotID)
		if err := os.MkdirAll(gwDir, 0o755); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "create gateway state dir", err)
		}
		policyPath := filepath.Join(gwDir, gitPolicyFileName)
		if err := writeGitPolicyFileWithMode(policyPath, authMode, repos); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "write gateway git policy file", err)
		}
	}
	gwName := ContainerName(slotID)
	_, _, _ = m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "kill", "-s", "HUP", gwName)
	return nil
}

// SetInstanceID overrides the instance ID label when not explicitly configured.
func (m *Manager) SetInstanceID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	m.instanceMu.Lock()
	if m.cfg.InstanceID == "" {
		m.instanceID = id
	}
	m.instanceMu.Unlock()
}

func (m *Manager) currentInstanceID() string {
	m.instanceMu.RLock()
	defer m.instanceMu.RUnlock()
	return m.instanceID
}

// NetworkName returns the deterministic internal Docker network name for a slot.
func NetworkName(slotID string) string {
	return "agent-slot-" + slotID
}

// ContainerName returns the deterministic gateway sidecar container name for a slot.
func ContainerName(slotID string) string {
	return "gateway-" + slotID
}

func (m *Manager) createInternalNetwork(ctx context.Context, slotID, netName string) error {
	netArgs := []string{
		"network", "create",
		"--driver", "bridge",
		"--internal",
		"--label", "agent-devcontainer.slot=" + slotID,
	}
	if instID := m.currentInstanceID(); instID != "" {
		netArgs = append(netArgs, "--label", contracts.InstanceLabelKey+"="+instID)
	}
	netArgs = append(netArgs, netName)

	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, netArgs...); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create internal network %q (%s)", netName, strings.TrimSpace(stderr)), err)
	}
	return nil
}

// StartGateway creates an internal: true network for the slot, starts the hardened
// gateway sidecar attached to both the internal network and external bridge,
// publishes forwardPorts on ephemeral 127.0.0.1 host ports, and returns mappings.
func (m *Manager) StartGateway(ctx context.Context, slotID string, allowedDomains []string, forwardPorts []contracts.PortSpec) (string, string, map[string]string, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", "", nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}

	netName := NetworkName(slotID)
	gwName := ContainerName(slotID)

	if err := m.createInternalNetwork(ctx, slotID, netName); err != nil {
		return "", "", nil, err
	}

	rollbackNet := func() {
		m.StopTokenBroker(slotID)
		_, _, _ = m.cfg.Runner.Run(context.Background(), m.cfg.DockerBin, "network", "rm", netName)
	}

	var gwDir string
	var authDir string
	var allowlistPath string
	var gitPolicyPath string
	var tokenSockPath string
	if m.cfg.StateDir != "" {
		gwDir = filepath.Join(m.cfg.StateDir, "gateway", slotID)
		if err := os.MkdirAll(gwDir, 0o755); err != nil {
			rollbackNet()
			return "", "", nil, contracts.WrapError(contracts.ErrInternal, "create gateway state dir", err)
		}
		allowlistPath = filepath.Join(gwDir, "allowed_hosts.json")
		if err := writeAllowlistFile(allowlistPath, allowedDomains); err != nil {
			rollbackNet()
			return "", "", nil, contracts.WrapError(contracts.ErrInternal, "write gateway allowlist file", err)
		}
		gitPolicyPath = filepath.Join(gwDir, gitPolicyFileName)
		if _, err := os.Stat(gitPolicyPath); os.IsNotExist(err) {
			if err := writeGitPolicyFile(gitPolicyPath, nil); err != nil {
				rollbackNet()
				return "", "", nil, contracts.WrapError(contracts.ErrInternal, "write gateway git policy file", err)
			}
		}
		authDir = filepath.Join(gwDir, "auth")
		var bErr error
		tokenSockPath, bErr = m.EnsureTokenBroker(slotID)
		if bErr != nil {
			rollbackNet()
			return "", "", nil, bErr
		}
	}

	args := []string{
		"run", "-d",
		"--name", gwName,
		"--label", "agent-devcontainer.slot=" + slotID,
		"--label", "agent-devcontainer.role=gateway",
	}
	if instID := m.currentInstanceID(); instID != "" {
		args = append(args, "--label", contracts.InstanceLabelKey+"="+instID)
	}
	args = append(args,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--network", m.cfg.ExternalNet,
	)

	for _, fp := range forwardPorts {
		if fp.Port > 0 && fp.Port <= 65535 {
			args = append(args, "-p", fmt.Sprintf("127.0.0.1:0:%d", fp.Port))
		}
	}

	containerAllowlistPath := "/run/gateway/allowed_hosts.json"
	containerGitPolicyPath := "/run/gateway/" + gitPolicyFileName
	containerTokenSockPath := "/run/gateway-auth/" + tokenSocketFileName
	var containerAuthDir string
	if gwDir != "" {
		mountSrc, containerDir := m.resolveGatewayMountDir(ctx, gwDir, "/run/gateway")
		containerAllowlistPath = path.Join(containerDir, "allowed_hosts.json")
		containerGitPolicyPath = path.Join(containerDir, gitPolicyFileName)
		args = append(args, "-v", fmt.Sprintf("%s:/run/gateway:ro", mountSrc))

		var authMountSrc string
		authMountSrc, containerAuthDir = m.resolveGatewayMountDir(ctx, authDir, "/run/gateway-auth")
		containerTokenSockPath = path.Join(containerAuthDir, tokenSocketFileName)
		args = append(args, "-v", fmt.Sprintf("%s:/run/gateway-auth:rw", authMountSrc))
	}

	args = append(args, m.cfg.EngineImage,
		"devcontainer-orchestrator", "gateway",
		"--slot", slotID,
		"--listen", ":3128",
		"--forward-target", "slot-"+slotID,
	)
	if allowlistPath != "" {
		args = append(args, "--allowlist-file", containerAllowlistPath)
	} else {
		for _, d := range normalizeDomains(allowedDomains) {
			args = append(args, "--allow-host", d)
		}
	}
	if gitPolicyPath != "" && tokenSockPath != "" {
		args = append(args,
			"--git-listen", defaultGitListenAddr,
			"--git-policy-file", containerGitPolicyPath,
			"--git-token-socket", containerTokenSockPath,
		)
	}
	if authDir != "" {
		args = append(args, "--activity-file", path.Join(containerAuthDir, activityFileName))
	}
	for _, fp := range forwardPorts {
		if fp.Port > 0 && fp.Port <= 65535 {
			args = append(args, "--forward-port", strconv.Itoa(fp.Port))
		}
	}

	out, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, args...)
	if err != nil {
		rollbackNet()
		return "", "", nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("start gateway container %q (%s)", gwName, strings.TrimSpace(stderr)), err)
	}
	containerID := strings.TrimSpace(out)
	if containerID == "" {
		containerID = gwName
	}

	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
		"network", "connect",
		"--alias", gwName,
		netName,
		containerID,
	); err != nil {
		_, _, _ = m.cfg.Runner.Run(context.Background(), m.cfg.DockerBin, "rm", "-f", containerID)
		rollbackNet()
		return "", "", nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("connect gateway %q to internal network %q (%s)", gwName, netName, strings.TrimSpace(stderr)), err)
	}

	mappings, err := m.InspectPorts(ctx, slotID, forwardPorts)
	if err != nil {
		_, _, _ = m.cfg.Runner.Run(context.Background(), m.cfg.DockerBin, "rm", "-f", containerID)
		rollbackNet()
		return "", "", nil, err
	}

	return containerID, netName, mappings, nil
}

// UpdateAllowedHosts atomically updates the slot's allowlist file and signals SIGHUP
// to the running gateway sidecar container.
func (m *Manager) UpdateAllowedHosts(ctx context.Context, slotID string, allowedDomains []string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if m.cfg.StateDir != "" {
		gwDir := filepath.Join(m.cfg.StateDir, "gateway", slotID)
		if err := os.MkdirAll(gwDir, 0o755); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "create gateway state dir", err)
		}
		allowlistPath := filepath.Join(gwDir, "allowed_hosts.json")
		if err := writeAllowlistFile(allowlistPath, allowedDomains); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "update gateway allowlist file", err)
		}
	}

	gwName := ContainerName(slotID)
	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "kill", "-s", "HUP", gwName); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("signal SIGHUP to %q (%s)", gwName, strings.TrimSpace(stderr)), err)
	}
	return nil
}

// PauseGateway stops the slot's gateway container and releases its internal bridge network
// so parked slots do not consume Docker subnet pools, while preserving the gateway container
// and state directory for fast resume.
func (m *Manager) PauseGateway(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	m.StopTokenBroker(slotID)
	if m.cfg.StateDir != "" {
		_ = os.Remove(filepath.Join(m.cfg.StateDir, "gateway", slotID, "auth", activityFileName))
	}
	gwName := ContainerName(slotID)
	netName := NetworkName(slotID)
	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "stop", gwName); err != nil {
		if !isDockerNotFound(stderr) {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stop gateway container %q (%s)", gwName, strings.TrimSpace(stderr)), err)
		}
	}

	// Detach stopped slot containers and gateway from the internal network, then remove it
	// to free the Docker bridge subnet while the slot is parked.
	var nonGatewayIDs []string
	if psOut, _, psErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "ps", "-a", "--filter", "network="+netName, "--format", "{{.ID}} {{.Names}}"); psErr == nil {
		for _, line := range strings.Split(psOut, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			cid := fields[0]
			cname := ""
			if len(fields) > 1 {
				cname = strings.TrimPrefix(fields[1], "/")
			}
			if cname != gwName {
				nonGatewayIDs = append(nonGatewayIDs, cid)
			}
		}
	}
	if m.cfg.StateDir != "" && len(nonGatewayIDs) > 0 {
		gwDir := filepath.Join(m.cfg.StateDir, "gateway", slotID)
		if err := os.MkdirAll(gwDir, 0o755); err == nil {
			if encoded, err := json.Marshal(nonGatewayIDs); err == nil {
				_ = os.WriteFile(filepath.Join(gwDir, parkedContainersFileName), encoded, 0o600)
			}
		}
	}
	for _, cid := range nonGatewayIDs {
		_, _, _ = m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "disconnect", "-f", netName, cid)
	}
	_, _, _ = m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "disconnect", "-f", netName, gwName)

	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "rm", netName); err != nil {
		if !isDockerNotFound(stderr) {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("remove slot network %q (%s)", netName, strings.TrimSpace(stderr)), err)
		}
	}
	return nil
}

// ResumeGateway restarts a stopped gateway container or recreates it if vanished.
// If the slot's internal network was released on park, ResumeGateway recreates it
// and reconnects the gateway and parked slot containers before starting them.
// It returns (containerID, networkName, mappings, recreated, err).
func (m *Manager) ResumeGateway(ctx context.Context, slotID string, allowedDomains []string, forwardPorts []contracts.PortSpec) (string, string, map[string]string, bool, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", "", nil, false, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if m.cfg.StateDir != "" {
		gwDir := filepath.Join(m.cfg.StateDir, "gateway", slotID)
		if err := os.MkdirAll(gwDir, 0o755); err != nil {
			return "", "", nil, false, contracts.WrapError(contracts.ErrInternal, "create gateway state dir", err)
		}
		allowlistPath := filepath.Join(gwDir, "allowed_hosts.json")
		if err := writeAllowlistFile(allowlistPath, allowedDomains); err != nil {
			return "", "", nil, false, contracts.WrapError(contracts.ErrInternal, "write gateway allowlist file", err)
		}
		gitPolicyPath := filepath.Join(gwDir, gitPolicyFileName)
		if _, err := os.Stat(gitPolicyPath); os.IsNotExist(err) {
			if err := writeGitPolicyFile(gitPolicyPath, nil); err != nil {
				return "", "", nil, false, contracts.WrapError(contracts.ErrInternal, "write gateway git policy file", err)
			}
		}
		if _, err := m.EnsureTokenBroker(slotID); err != nil {
			return "", "", nil, false, err
		}
	}

	gwName := ContainerName(slotID)
	netName := NetworkName(slotID)

	// Recreate the internal bridge network if it was released during PauseGateway (or pruned).
	if _, _, inspectErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "inspect", netName); inspectErr != nil {
		if err := m.createInternalNetwork(ctx, slotID, netName); err != nil {
			return "", "", nil, false, err
		}
		_, _, _ = m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "connect", "--alias", gwName, netName, gwName)
		if m.cfg.StateDir != "" {
			parkedFile := filepath.Join(m.cfg.StateDir, "gateway", slotID, parkedContainersFileName)
			if raw, rErr := os.ReadFile(parkedFile); rErr == nil {
				var cids []string
				if json.Unmarshal(raw, &cids) == nil {
					for _, cid := range cids {
						if strings.TrimSpace(cid) != "" {
							_, _, _ = m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "connect", netName, cid)
						}
					}
				}
				_ = os.Remove(parkedFile)
			}
		}
	}

	if _, _, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "start", gwName); err == nil {
		// Signal SIGHUP in case the container was already running with an older allowlist.
		_, _, _ = m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "kill", "-s", "HUP", gwName)
		cid := gwName
		if idOut, _, idErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "inspect", "--format", "{{.Id}}", gwName); idErr == nil {
			if trimmed := strings.TrimSpace(idOut); trimmed != "" {
				cid = trimmed
			}
		}
		mappings, pErr := m.InspectPorts(ctx, slotID, forwardPorts)
		if pErr != nil {
			return "", "", nil, false, pErr
		}
		return cid, netName, mappings, false, nil
	}

	// Gateway container vanished or failed to start; recreate network and gateway cleanly.
	_ = m.StopGateway(ctx, slotID)
	cid, newNet, mappings, err := m.StartGateway(ctx, slotID, allowedDomains, forwardPorts)
	if err != nil {
		return "", "", nil, false, err
	}
	return cid, newNet, mappings, true, nil
}

// StopGateway removes the slot's gateway container, internal network, token broker, and state directory.
func (m *Manager) StopGateway(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	m.StopTokenBroker(slotID)
	gwName := ContainerName(slotID)
	netName := NetworkName(slotID)

	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "rm", "-f", gwName); err != nil {
		if !isDockerNotFound(stderr) {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("remove gateway container %q (%s)", gwName, strings.TrimSpace(stderr)), err)
		}
	}
	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "network", "rm", netName); err != nil {
		if !isDockerNotFound(stderr) {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("remove slot network %q (%s)", netName, strings.TrimSpace(stderr)), err)
		}
	}
	if m.cfg.StateDir != "" {
		_ = os.RemoveAll(filepath.Join(m.cfg.StateDir, "gateway", slotID))
	}
	return nil
}

// LastGatewayActivity returns the last allowed gateway traffic timestamp for slotID.
func (m *Manager) LastGatewayActivity(slotID string) (time.Time, bool) {
	if strings.TrimSpace(slotID) == "" || m.cfg.StateDir == "" {
		return time.Time{}, false
	}
	actPath := filepath.Join(m.cfg.StateDir, "gateway", slotID, "auth", activityFileName)
	raw, err := os.ReadFile(actPath)
	if err != nil {
		return time.Time{}, false
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return time.Time{}, false
	}
	ns, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ns <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, ns).UTC(), true
}

// InspectPorts queries Docker for ephemeral host ports bound to the slot gateway.
func (m *Manager) InspectPorts(ctx context.Context, slotID string, forwardPorts []contracts.PortSpec) (map[string]string, error) {
	if strings.TrimSpace(slotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	mappings := make(map[string]string)
	if len(forwardPorts) == 0 {
		return mappings, nil
	}

	gwName := ContainerName(slotID)
	out, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "port", gwName)
	if err != nil {
		inspectOut, inspectErrStr, inspectErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
			"inspect", "--format", "{{json .NetworkSettings.Ports}}", gwName)
		if inspectErr != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("inspect ports for %q (%s / %s)", gwName, strings.TrimSpace(stderr), strings.TrimSpace(inspectErrStr)), err)
		}
		parsed, pErr := ParseDockerInspectPorts(inspectOut, forwardPorts)
		if pErr != nil {
			return nil, pErr
		}
		return parsed, nil
	}

	parsed := ParseDockerPortOutput(out)
	for _, fp := range forwardPorts {
		key := strconv.Itoa(fp.Port)
		if addr, ok := parsed[key]; ok {
			mappings[key] = addr
			continue
		}
		pOut, _, pErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "port", gwName, fmt.Sprintf("%d/tcp", fp.Port))
		if pErr == nil {
			if addr := parseSinglePortBinding(pOut); addr != "" {
				mappings[key] = addr
			}
		}
	}
	return mappings, nil
}

var dockerPortLineRe = regexp.MustCompile(`^(\d+)/(?:tcp|udp)\s*->\s*(.+)$`)

// ParseDockerPortOutput parses `docker port <container>` output into
// containerPort -> "127.0.0.1:hostPort".
func ParseDockerPortOutput(out string) map[string]string {
	result := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := dockerPortLineRe.FindStringSubmatch(line)
		if len(m) != 3 {
			continue
		}
		containerPort := m[1]
		if addr := parseSinglePortBinding(m[2]); addr != "" {
			if _, exists := result[containerPort]; !exists {
				result[containerPort] = addr
			}
		}
	}
	return result
}

// ParseDockerInspectPorts parses `docker inspect --format '{{json .NetworkSettings.Ports}}'` JSON.
func ParseDockerInspectPorts(rawJSON string, forwardPorts []contracts.PortSpec) (map[string]string, error) {
	type binding struct {
		HostIP   string `json:"HostIp"`
		HostPort string `json:"HostPort"`
	}
	var portsMap map[string][]binding
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawJSON)), &portsMap); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "parse docker inspect ports JSON", err)
	}
	wanted := make(map[string]struct{}, len(forwardPorts))
	for _, fp := range forwardPorts {
		wanted[strconv.Itoa(fp.Port)] = struct{}{}
	}
	out := make(map[string]string)
	for key, bindings := range portsMap {
		portNum := strings.SplitN(key, "/", 2)[0]
		if len(wanted) > 0 {
			if _, ok := wanted[portNum]; !ok {
				continue
			}
		}
		for _, b := range bindings {
			if strings.TrimSpace(b.HostPort) != "" {
				out[portNum] = "127.0.0.1:" + strings.TrimSpace(b.HostPort)
				break
			}
		}
	}
	return out, nil
}

func parseSinglePortBinding(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		_, port, err := net.SplitHostPort(s)
		if err != nil || port == "" {
			continue
		}
		return "127.0.0.1:" + port
	}
	return ""
}

type allowlistFilePayload struct {
	AllowedDomains []string `json:"allowed_domains"`
}

func writeAllowlistFile(path string, domains []string) error {
	payload := allowlistFilePayload{
		AllowedDomains: normalizeDomains(domains),
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func normalizeDomains(domains []string) []string {
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, d := range domains {
		norm := normalizeDomainPattern(d)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

func isDockerNotFound(stderr string) bool {
	lo := strings.ToLower(stderr)
	return strings.Contains(lo, "no such container") ||
		strings.Contains(lo, "not found") ||
		strings.Contains(lo, "no such network")
}

var (
	mountinfoContainerIDRe = regexp.MustCompile(`/containers/([0-9a-f]{12,64})/`)
	cgroupContainerIDRe    = regexp.MustCompile(`(?:docker[-/]|containers/|cri-containerd[-/])([0-9a-f]{12,64})(?:\.scope|/|$)`)
)

func (m *Manager) resolveGatewayMountDir(ctx context.Context, hostDir, containerMountPoint string) (mountSrc string, containerDir string) {
	mounts := m.selfMounts(ctx)
	if len(mounts) == 0 {
		return hostDir, containerMountPoint
	}
	return translateGatewayMountDir(hostDir, containerMountPoint, mounts)
}

func translateGatewayMount(gwDir string, mounts []dockerMount) (mountSrc string, containerAllowlistPath string) {
	src, dir := translateGatewayMountDir(gwDir, "/run/gateway", mounts)
	return src, path.Join(dir, "allowed_hosts.json")
}

func (m *Manager) selfMounts(ctx context.Context) []dockerMount {
	if m.cfg.Runner == nil {
		return nil
	}
	m.mountsMu.Lock()
	if m.mountsLoaded {
		mounts := append([]dockerMount(nil), m.cachedMounts...)
		m.mountsMu.Unlock()
		return mounts
	}
	m.mountsMu.Unlock()

	for _, cand := range selfContainerCandidates() {
		stdout, _, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "inspect", "--format", "{{json .Mounts}}", cand)
		if err != nil {
			continue
		}
		trimmed := strings.TrimSpace(stdout)
		if trimmed == "" {
			continue
		}
		var parsed []dockerMount
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			continue
		}
		m.mountsMu.Lock()
		m.cachedMounts = append([]dockerMount(nil), parsed...)
		m.mountsLoaded = true
		m.mountsMu.Unlock()
		return parsed
	}
	return nil
}

func selfContainerCandidates() []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	if h, err := os.Hostname(); err == nil {
		add(h)
	}
	add(os.Getenv("DEVCONTAINER_ORCHESTRATOR_CONTAINER"))

	if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, match := range mountinfoContainerIDRe.FindAllStringSubmatch(string(data), -1) {
			if len(match) > 1 {
				add(match[1])
			}
		}
	}
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, match := range cgroupContainerIDRe.FindAllStringSubmatch(string(data), -1) {
			if len(match) > 1 {
				add(match[1])
			}
		}
	}
	return out
}

func translateGatewayMountDir(gwDir, containerMountPoint string, mounts []dockerMount) (mountSrc string, containerDir string) {
	normDir := path.Clean(strings.ReplaceAll(strings.TrimSpace(gwDir), "\\", "/"))
	bestLen := -1
	var bestMount dockerMount
	var bestRel string

	for _, mt := range mounts {
		dest := strings.TrimSpace(mt.Destination)
		if dest == "" {
			continue
		}
		if (mt.Type != "bind" || strings.TrimSpace(mt.Source) == "") &&
			(mt.Type != "volume" || strings.TrimSpace(mt.Name) == "") {
			continue
		}
		normDest := path.Clean(strings.ReplaceAll(dest, "\\", "/"))
		var rel string
		switch {
		case normDest == "/":
			if normDir == "/" {
				rel = "."
			} else if strings.HasPrefix(normDir, "/") {
				rel = strings.TrimPrefix(normDir, "/")
			} else {
				continue
			}
		case normDir == normDest:
			rel = "."
		case strings.HasPrefix(normDir, normDest+"/"):
			rel = strings.TrimPrefix(normDir, normDest+"/")
		default:
			continue
		}
		if len(normDest) > bestLen {
			bestLen = len(normDest)
			bestMount = mt
			bestRel = rel
		}
	}

	if bestLen < 0 {
		return gwDir, containerMountPoint
	}

	switch bestMount.Type {
	case "bind":
		src := strings.TrimSpace(bestMount.Source)
		if bestRel == "." || bestRel == "" {
			return src, containerMountPoint
		}
		if strings.HasPrefix(src, "/") {
			return path.Join(src, bestRel), containerMountPoint
		}
		return filepath.Join(src, filepath.FromSlash(bestRel)), containerMountPoint
	case "volume":
		name := strings.TrimSpace(bestMount.Name)
		if bestRel == "." || bestRel == "" {
			return name, containerMountPoint
		}
		return name, path.Join(containerMountPoint, bestRel)
	default:
		return gwDir, containerMountPoint
	}
}
