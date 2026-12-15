package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultEngineImage = "devcontainer-orchestrator:local"
	defaultDockerBin   = "docker"
	defaultExternalNet = "bridge"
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
	EngineImage string
	DockerBin   string
	ExternalNet string
	StateDir    string
	Runner      CommandRunner
}

// Manager implements contracts.GatewayManager.
type Manager struct {
	cfg Config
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
	return &Manager{cfg: cfg}
}

// NetworkName returns the deterministic internal Docker network name for a slot.
func NetworkName(slotID string) string {
	return "agent-slot-" + slotID
}

// ContainerName returns the deterministic gateway sidecar container name for a slot.
func ContainerName(slotID string) string {
	return "gateway-" + slotID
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

	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
		"network", "create",
		"--driver", "bridge",
		"--internal",
		"--label", "agent-devcontainer.slot="+slotID,
		netName,
	); err != nil {
		return "", "", nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create internal network %q (%s)", netName, strings.TrimSpace(stderr)), err)
	}

	rollbackNet := func() {
		_, _, _ = m.cfg.Runner.Run(context.Background(), m.cfg.DockerBin, "network", "rm", netName)
	}

	var gwDir string
	var allowlistPath string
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
	}

	args := []string{
		"run", "-d",
		"--name", gwName,
		"--label", "agent-devcontainer.slot=" + slotID,
		"--label", "agent-devcontainer.role=gateway",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--network", m.cfg.ExternalNet,
	}

	for _, fp := range forwardPorts {
		if fp.Port > 0 && fp.Port <= 65535 {
			args = append(args, "-p", fmt.Sprintf("127.0.0.1:0:%d", fp.Port))
		}
	}

	if gwDir != "" {
		args = append(args, "-v", fmt.Sprintf("%s:/run/gateway:ro", gwDir))
	}

	args = append(args, m.cfg.EngineImage,
		"devcontainer-orchestrator", "gateway",
		"--slot", slotID,
		"--listen", ":3128",
		"--forward-target", "slot-"+slotID,
	)
	if allowlistPath != "" {
		args = append(args, "--allowlist-file", "/run/gateway/allowed_hosts.json")
	} else {
		for _, d := range normalizeDomains(allowedDomains) {
			args = append(args, "--allow-host", d)
		}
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

// StopGateway removes the slot's gateway container, internal network, and state directory.
func (m *Manager) StopGateway(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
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
