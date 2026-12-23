package devcontainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"gopkg.in/yaml.v3"
)

const (
	defaultDevcontainerBin = "devcontainer"
	defaultDockerBin       = "docker"
	slotLabelKey           = "agent-devcontainer.slot"
	primaryLabelKey        = "agent-devcontainer.primary"
	defaultSlotMemoryBytes = int64(2) * 1024 * 1024 * 1024
)

// CommandRunner executes @devcontainers/cli and Docker CLI commands.
type CommandRunner interface {
	Run(ctx context.Context, cwd string, env map[string]string, name string, args ...string) (exitCode int, stdout string, stderr string, err error)
}

// Config configures the @devcontainers/cli and Docker CLI Runner.
type Config struct {
	DevcontainerBin string
	DockerBin       string
	CgroupParent    string
	InstanceID      string
	Runner          CommandRunner
}

// Runner implements contracts.DevcontainerRunner plus container log, stats,
// label discovery, and cleanup helpers.
type Runner struct {
	cfg Config

	instanceMu sync.RWMutex
	instanceID string
}

var _ contracts.DevcontainerRunner = (*Runner)(nil)

// CgroupParent returns the configured pool cgroup parent slice/path.
func (r *Runner) CgroupParent() string {
	return r.cfg.CgroupParent
}

// New constructs a devcontainer Runner.
func New(cfg Config) *Runner {
	if cfg.DevcontainerBin == "" {
		cfg.DevcontainerBin = defaultDevcontainerBin
	}
	if cfg.DockerBin == "" {
		cfg.DockerBin = defaultDockerBin
	}
	if cfg.Runner == nil {
		cfg.Runner = processGroupRunner{}
	}
	instID := contracts.ResolveInstanceID(cfg.InstanceID, "")
	return &Runner{
		cfg:        cfg,
		instanceID: instID,
	}
}

// SetInstanceID overrides the instance ID label when not explicitly configured.
func (r *Runner) SetInstanceID(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	r.instanceMu.Lock()
	if r.cfg.InstanceID == "" {
		r.instanceID = id
	}
	r.instanceMu.Unlock()
}

func (r *Runner) currentInstanceID() string {
	r.instanceMu.RLock()
	defer r.instanceMu.RUnlock()
	return r.instanceID
}

// ReadConfiguration invokes `devcontainer read-configuration` and decodes the resolved config.
func (r *Runner) ReadConfiguration(ctx context.Context, workspaceFolder string, configPath string) (*contracts.DevcontainerConfig, error) {
	if strings.TrimSpace(workspaceFolder) == "" && strings.TrimSpace(configPath) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "workspaceFolder or configPath is required")
	}

	args := []string{"read-configuration"}
	if workspaceFolder != "" {
		args = append(args, "--workspace-folder", workspaceFolder)
	}
	if configPath != "" {
		args = append(args, "--config", configPath)
	}

	_, stdout, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DevcontainerBin, args...)
	if err != nil {
		return nil, wrapRunnerErr("devcontainer read-configuration", stderr, err)
	}

	cfg, parseErr := parseReadConfigurationOutput(stdout)
	if parseErr != nil {
		return nil, parseErr
	}
	return cfg, nil
}

// Build invokes `devcontainer build` for a workspace configuration.
func (r *Runner) Build(ctx context.Context, workspaceFolder string, configPath string, noCache bool) error {
	if strings.TrimSpace(workspaceFolder) == "" && strings.TrimSpace(configPath) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "workspaceFolder or configPath is required")
	}

	args := []string{"build"}
	if workspaceFolder != "" {
		args = append(args, "--workspace-folder", workspaceFolder)
	}
	if configPath != "" {
		args = append(args, "--config", configPath)
	}
	if noCache {
		args = append(args, "--no-cache")
	}

	_, _, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DevcontainerBin, args...)
	if err != nil {
		return wrapRunnerErr("devcontainer build", stderr, err)
	}
	return nil
}

// Up invokes `devcontainer up` labeled with agent-devcontainer.primary=<slotID>
// and returns the primary container ID.
func (r *Runner) Up(ctx context.Context, slotID string, workspaceFolder string, configPath string) (string, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if strings.TrimSpace(workspaceFolder) == "" && strings.TrimSpace(configPath) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "workspaceFolder or configPath is required")
	}

	args := []string{"up"}
	if workspaceFolder != "" {
		args = append(args, "--workspace-folder", workspaceFolder)
	}
	if configPath != "" {
		args = append(args, "--config", configPath)
	}
	args = append(args, "--id-label", primaryLabelKey+"="+slotID)
	if instID := r.currentInstanceID(); instID != "" {
		args = append(args, "--id-label", contracts.InstanceLabelKey+"="+instID)
	}
	args = append(args, "--update-remote-user-uid-default", "off")

	_, stdout, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DevcontainerBin, args...)
	if err != nil {
		return "", wrapRunnerErr("devcontainer up", stderr, err)
	}

	cid, parseErr := parseUpOutput(stdout)
	if parseErr != nil {
		return "", parseErr
	}
	if cid == "" {
		// Fallback: query Docker directly by slot label.
		_, psOut, _, psErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
			"ps", "-q", "--filter", "label="+primaryLabelKey+"="+slotID)
		if psErr == nil {
			for _, line := range strings.Split(psOut, "\n") {
				if id := strings.TrimSpace(line); id != "" {
					cid = id
					break
				}
			}
		}
	}
	if cid == "" {
		return "", contracts.NewError(contracts.ErrInternal, fmt.Sprintf("devcontainer up did not return a containerId for slot %q", slotID))
	}
	return cid, nil
}

// Exec runs a command inside an active slot via `devcontainer exec --id-label agent-devcontainer.primary=<slotID>`.
func (r *Runner) Exec(ctx context.Context, slotID string, cwd string, command []string, env map[string]string) (int, string, string, error) {
	if strings.TrimSpace(slotID) == "" {
		return -1, "", "", contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if len(command) == 0 {
		return -1, "", "", contracts.NewError(contracts.ErrInvalidArgument, "command is required")
	}

	args := []string{"exec", "--id-label", primaryLabelKey + "=" + slotID}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--remote-env", k+"="+env[k])
		}
	}
	cmdToRun := command
	if trimmedCwd := strings.TrimSpace(cwd); trimmedCwd != "" {
		shellCmd := fmt.Sprintf("cd %s && exec \"$@\"", shellQuote(trimmedCwd))
		cmdToRun = append([]string{"sh", "-c", shellCmd, "_"}, command...)
	}
	args = append(args, "--")
	args = append(args, cmdToRun...)

	exitCode, stdout, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DevcontainerBin, args...)
	if ctx.Err() != nil {
		return exitCode, stdout, stderr, wrapRunnerErr("devcontainer exec", stderr, err)
	}
	if err != nil && exitCode < 0 {
		return exitCode, stdout, stderr, wrapRunnerErr("devcontainer exec", stderr, err)
	}
	if err != nil && exitCode != 0 && isDevcontainerCLIFailure(stdout, stderr) {
		return -1, "", "", wrapDevcontainerExecCLIError(slotID, stdout, stderr, err)
	}
	return exitCode, stdout, stderr, nil
}

// Down stops and removes all containers, per-slot images, networks, and optionally slot volumes for slotID.
func (r *Runner) Down(ctx context.Context, slotID string, configPath string, removeVolumes bool) error {
	return r.CleanupSlot(ctx, slotID, configPath, "", nil, removeVolumes)
}

// Logs fetches container logs for a slot (optionally scoped to a Compose service).
func (r *Runner) Logs(ctx context.Context, slotID string, service string, tail int) (string, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}

	var cids []string
	if strings.TrimSpace(service) != "" {
		psArgs := []string{
			"ps", "-aq",
			"--filter", "label=" + slotLabelKey + "=" + slotID,
			"--filter", "label=com.docker.compose.service=" + service,
		}
		_, psOut, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, psArgs...)
		if err != nil {
			return "", wrapRunnerErr("docker ps", stderr, err)
		}
		cids = splitNonEmptyLines(psOut)
	} else {
		_, primOut, primStderr, primErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
			"ps", "-aq", "--filter", "label="+primaryLabelKey+"="+slotID)
		if primErr != nil {
			return "", wrapRunnerErr("docker ps", primStderr, primErr)
		}
		cids = splitNonEmptyLines(primOut)
		if len(cids) == 0 {
			_, fbOut, fbStderr, fbErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
				"ps", "-a", "--filter", "label="+slotLabelKey+"="+slotID, "--format", `{{.ID}}|{{.Label "agent-devcontainer.role"}}`)
			if fbErr != nil {
				return "", wrapRunnerErr("docker ps", fbStderr, fbErr)
			}
			for _, line := range splitNonEmptyLines(fbOut) {
				id, role, hasSep := strings.Cut(line, "|")
				id = strings.TrimSpace(id)
				if id == "" {
					continue
				}
				if hasSep && strings.EqualFold(strings.TrimSpace(role), "gateway") {
					continue
				}
				cids = append(cids, id)
			}
		}
	}
	if len(cids) == 0 {
		return "", contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("no containers found for slot %q", slotID))
	}

	logArgs := []string{"logs"}
	if tail > 0 {
		logArgs = append(logArgs, "--tail", strconv.Itoa(tail))
	}
	logArgs = append(logArgs, cids[0])

	_, logOut, logStderr, logErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, logArgs...)
	if logErr != nil {
		return "", wrapRunnerErr("docker logs", logStderr, logErr)
	}
	if logOut == "" {
		return logStderr, nil
	}
	if logStderr != "" {
		return logOut + "\n" + logStderr, nil
	}
	return logOut, nil
}

// StatsCPUAndMem queries `docker stats --no-stream` for containerID and parses CPU% and memory bytes.
func (r *Runner) StatsCPUAndMem(ctx context.Context, containerID string) (float64, int64, error) {
	if strings.TrimSpace(containerID) == "" {
		return 0, 0, contracts.NewError(contracts.ErrInvalidArgument, "containerID is required")
	}

	_, stdout, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
		"stats", "--no-stream", "--format", "{{.CPUPerc}}|{{.MemUsage}}", containerID)
	if err != nil {
		return 0, 0, wrapRunnerErr("docker stats", stderr, err)
	}

	line := strings.TrimSpace(stdout)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	parts := strings.SplitN(line, "|", 2)
	if len(parts) != 2 {
		return 0, 0, contracts.NewError(contracts.ErrInternal, fmt.Sprintf("unexpected docker stats output %q", line))
	}

	cpuStr := strings.TrimSuffix(strings.TrimSpace(parts[0]), "%")
	cpuPct, err := strconv.ParseFloat(cpuStr, 64)
	if err != nil {
		return 0, 0, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("parse CPU percent %q", parts[0]), err)
	}

	memPart := strings.TrimSpace(strings.SplitN(parts[1], "/", 2)[0])
	memBytes, err := parseByteSize(memPart)
	if err != nil {
		return 0, 0, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("parse memory usage %q", parts[1]), err)
	}
	return cpuPct, memBytes, nil
}

// CleanupSlotContainersAndVolumes removes all slot containers, per-slot images, workspaceVolume,
// dataVolumes, any volumes labeled agent-devcontainer.slot=<slotID>, and slot networks.
func (r *Runner) CleanupSlotContainersAndVolumes(ctx context.Context, slotID string, workspaceVolume string, dataVolumes []string) error {
	return r.CleanupSlot(ctx, slotID, "", workspaceVolume, dataVolumes, true)
}

// CleanupSlot performs unified 4-phase teardown for a slot:
//  1. Step 0 inspect containers labeled agent-devcontainer.slot=<slotID>
//  2. Remove owned containers (`docker rm -f`), skipping foreign ado.instance
//  3. Remove per-slot images matching the strict allowlist (skipped if any foreign container was seen)
//  4. Remove explicit + labeled volumes when removeVolumes is true, then remove labeled networks.
func (r *Runner) CleanupSlot(ctx context.Context, slotID, configPath, workspaceVolume string, dataVolumes []string, removeVolumes bool) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if ctx.Err() != nil {
		return contracts.WrapError(contracts.ErrCallerCancelled, "slot cleanup cancelled", ctx.Err())
	}

	ownedIDs, composeRepos, sawForeign, inspectErr := r.inspectSlotContainers(ctx, slotID)
	var errs []error
	if inspectErr != nil {
		errs = append(errs, inspectErr)
	}

	if len(ownedIDs) > 0 {
		if ctx.Err() != nil {
			return errors.Join(append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "slot cleanup cancelled", ctx.Err()))...)
		}
		rmArgs := append([]string{"rm", "-f"}, ownedIDs...)
		_, _, rmStderr, rmErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, rmArgs...)
		if rmErr != nil && !isNotFound(rmStderr) {
			errs = append(errs, wrapRunnerErr("docker rm", rmStderr, rmErr))
		}
	}

	if inspectErr == nil && !sawForeign {
		if ctx.Err() != nil {
			return errors.Join(append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "slot cleanup cancelled", ctx.Err()))...)
		}
		for repo := range collectComposeBuildImageRepos(configPath) {
			composeRepos[repo] = struct{}{}
		}
		if err := r.removeSlotImagesWithComposeRepos(ctx, slotID, composeRepos); err != nil {
			errs = append(errs, err)
		}
	}

	if removeVolumes {
		if ctx.Err() != nil {
			return errors.Join(append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "slot cleanup cancelled", ctx.Err()))...)
		}
		extra := make([]string, 0, 1+len(dataVolumes))
		if strings.TrimSpace(workspaceVolume) != "" {
			extra = append(extra, workspaceVolume)
		}
		for _, dv := range dataVolumes {
			if strings.TrimSpace(dv) != "" {
				extra = append(extra, dv)
			}
		}
		if err := r.removeLabeledVolumes(ctx, slotID, extra); err != nil {
			errs = append(errs, err)
		}
	}

	if ctx.Err() != nil {
		return errors.Join(append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "slot cleanup cancelled", ctx.Err()))...)
	}
	if err := r.removeLabeledNetworks(ctx, slotID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// RemoveSlotImages removes per-slot Docker images matching the strict allowlist for slotID.
// Name-based image removal is skipped if Step 0 detects any container for slotID with a foreign ado.instance.
func (r *Runner) RemoveSlotImages(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if ctx.Err() != nil {
		return contracts.WrapError(contracts.ErrCallerCancelled, "remove slot images cancelled", ctx.Err())
	}

	_, composeRepos, sawForeign, err := r.inspectSlotContainers(ctx, slotID)
	if err != nil {
		return err
	}
	if sawForeign {
		return nil
	}
	return r.removeSlotImagesWithComposeRepos(ctx, slotID, composeRepos)
}

// ListLabeledSlots returns a sorted, deduplicated list of slot IDs discovered via Docker labels.
func (r *Runner) ListLabeledSlots(ctx context.Context) ([]string, error) {
	args := []string{"ps", "-a", "--filter", "label=" + slotLabelKey}
	if instID := r.currentInstanceID(); instID != "" {
		args = append(args, "--filter", "label="+contracts.InstanceLabelKey+"="+instID)
	}
	args = append(args, "--format", `{{.Label "agent-devcontainer.slot"}}`)
	_, stdout, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, args...)
	if err != nil {
		return nil, wrapRunnerErr("docker ps", stderr, err)
	}

	seen := make(map[string]struct{})
	var slots []string
	for _, line := range strings.Split(stdout, "\n") {
		id := strings.TrimSpace(line)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		slots = append(slots, id)
	}
	sort.Strings(slots)
	return slots, nil
}

// StopSlotContainers stops all running containers labeled with agent-devcontainer.slot=<slotID>.
func (r *Runner) StopSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	_, psOut, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
		"ps", "-q", "--filter", "label="+slotLabelKey+"="+slotID)
	if err != nil {
		return wrapRunnerErr("docker ps", stderr, err)
	}
	ids := splitNonEmptyLines(psOut)
	if len(ids) == 0 {
		return nil
	}
	stopArgs := append([]string{"stop"}, ids...)
	_, _, stopStderr, stopErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, stopArgs...)
	if stopErr != nil && !isNotFound(stopStderr) {
		return wrapRunnerErr("docker stop", stopStderr, stopErr)
	}
	return nil
}

// StartSlotContainers starts all non-gateway containers labeled with agent-devcontainer.slot=<slotID>.
func (r *Runner) StartSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	_, psOut, stderr, err := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
		"ps", "-a", "--filter", "label="+slotLabelKey+"="+slotID,
		"--format", `{{.ID}}|{{.Label "agent-devcontainer.role"}}`)
	if err != nil {
		return wrapRunnerErr("docker ps", stderr, err)
	}
	var ids []string
	for _, line := range splitNonEmptyLines(psOut) {
		id, role, hasSep := strings.Cut(line, "|")
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if hasSep && strings.EqualFold(strings.TrimSpace(role), "gateway") {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	startArgs := append([]string{"start"}, ids...)
	_, _, startStderr, startErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, startArgs...)
	if startErr != nil {
		return wrapRunnerErr("docker start", startStderr, startErr)
	}
	return nil
}

func (r *Runner) inspectSlotContainers(ctx context.Context, slotID string) (ownedIDs []string, composeRepos map[string]struct{}, sawForeign bool, err error) {
	composeRepos = make(map[string]struct{})
	args := []string{
		"ps", "-a",
		"--filter", "label=" + slotLabelKey + "=" + slotID,
		"--format", `{{.ID}}|{{.Label "ado.instance"}}|{{.Label "com.docker.compose.project"}}|{{.Label "com.docker.compose.service"}}`,
	}
	_, psOut, stderr, psErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, args...)
	if psErr != nil {
		return nil, composeRepos, false, wrapRunnerErr("docker ps", stderr, psErr)
	}
	instID := r.currentInstanceID()
	for _, line := range splitNonEmptyLines(psOut) {
		parts := strings.Split(line, "|")
		id := strings.TrimSpace(parts[0])
		if id == "" {
			continue
		}
		var instance, project, service string
		if len(parts) > 1 {
			instance = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			project = strings.TrimSpace(parts[2])
		}
		if len(parts) > 3 {
			service = strings.TrimSpace(parts[3])
		}
		if instID != "" && instance != "" && instance != instID {
			sawForeign = true
			continue
		}
		ownedIDs = append(ownedIDs, id)
		if project != "" && service != "" {
			composeRepos[project+"-"+service] = struct{}{}
		}
	}
	return ownedIDs, composeRepos, sawForeign, nil
}

func (r *Runner) removeSlotImagesWithComposeRepos(ctx context.Context, slotID string, composeRepos map[string]struct{}) error {
	_, lsOut, lsStderr, lsErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin,
		"image", "ls", "--no-trunc", "--digests",
		"--format", "{{.Repository}}|{{.Tag}}|{{.Digest}}|{{.ID}}")
	if lsErr != nil {
		return wrapRunnerErr("docker image ls", lsStderr, lsErr)
	}

	seen := make(map[string]struct{})
	var targets []string
	for _, line := range splitNonEmptyLines(lsOut) {
		parts := strings.Split(line, "|")
		if len(parts) < 3 {
			continue
		}
		repo := strings.TrimSpace(parts[0])
		tag := strings.TrimSpace(parts[1])
		digest := strings.TrimSpace(parts[2])
		if !isSlotScopedImageRef(repo, tag, digest, slotID, composeRepos) {
			continue
		}
		ref := repo + ":" + tag
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		targets = append(targets, ref)
	}

	var errs []error
	for _, ref := range targets {
		if ctx.Err() != nil {
			errs = append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "image cleanup cancelled", ctx.Err()))
			break
		}
		_, _, rmStderr, rmErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, "rmi", ref)
		if rmErr != nil && !isNotFound(rmStderr) && !isImageInUseOrConflict(rmStderr) {
			errs = append(errs, wrapRunnerErr("docker rmi", rmStderr, rmErr))
		}
	}
	return errors.Join(errs...)
}

func isSlotScopedImageRef(repo, tag, digest, slotID string, composeRepos map[string]struct{}) bool {
	repo = strings.TrimSpace(repo)
	tag = strings.TrimSpace(tag)
	digest = strings.TrimSpace(digest)
	if repo == "" || tag == "" {
		return false
	}
	if strings.Contains(repo, "/") {
		return false
	}
	if repo == "<none>" || tag == "<none>" {
		return false
	}
	if digest != "<none>" {
		return false
	}
	normSlot := normalizeSlotImageToken(slotID)
	if normSlot == "" {
		return false
	}
	quoted := regexp.QuoteMeta(normSlot)
	patternA := regexp.MustCompile(`^vsc-` + quoted + `-[0-9a-f]{12,}(?:-(?:features|uid)){0,2}$`)
	if patternA.MatchString(repo) {
		return true
	}
	if strings.HasPrefix(repo, "0-"+normSlot+"-") && len(repo) > len("0-"+normSlot+"-") {
		return true
	}
	if _, ok := composeRepos[repo]; ok {
		return true
	}
	return false
}

func normalizeSlotImageToken(slotID string) string {
	return strings.ToLower(strings.TrimSpace(slotID))
}

func collectComposeBuildImageRepos(configPath string) map[string]struct{} {
	out := make(map[string]struct{})
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return out
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return out
	}
	var raw struct {
		DockerComposeFile any `json:"dockerComposeFile"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return out
	}
	var files []string
	switch dcf := raw.DockerComposeFile.(type) {
	case string:
		if strings.TrimSpace(dcf) != "" {
			files = []string{strings.TrimSpace(dcf)}
		}
	case []any:
		for _, item := range dcf {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				files = append(files, strings.TrimSpace(s))
			}
		}
	}
	if len(files) == 0 {
		return out
	}

	baseDir := filepath.Dir(configPath)
	project := ""
	var buildServices []string
	for _, f := range files {
		clean := filepath.Clean(f)
		if filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".." {
			continue
		}
		if filepath.Base(clean) == "docker-compose.engine-override.yml" {
			continue
		}
		fullPath := filepath.Join(baseDir, clean)
		ymlBytes, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		var doc struct {
			Name     string `yaml:"name"`
			Services map[string]struct {
				Build any `yaml:"build"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(ymlBytes, &doc); err != nil {
			continue
		}
		if project == "" && strings.TrimSpace(doc.Name) != "" {
			project = strings.TrimSpace(doc.Name)
		}
		for svcName, svc := range doc.Services {
			if svc.Build != nil && strings.TrimSpace(svcName) != "" {
				buildServices = append(buildServices, strings.TrimSpace(svcName))
			}
		}
	}
	if project == "" || len(buildServices) == 0 {
		return out
	}
	for _, svcName := range buildServices {
		out[project+"-"+svcName] = struct{}{}
	}
	return out
}

func isImageInUseOrConflict(stderr string) bool {
	lo := strings.ToLower(stderr)
	return strings.Contains(lo, "image is being used") ||
		strings.Contains(lo, "in use") ||
		strings.Contains(lo, "conflict") ||
		strings.Contains(lo, "unable to remove repository reference")
}

func (r *Runner) removeLabeledVolumes(ctx context.Context, slotID string, explicit []string) error {
	seen := make(map[string]struct{})
	var vols []string
	for _, v := range explicit {
		v = strings.TrimSpace(v)
		if v != "" {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				vols = append(vols, v)
			}
		}
	}

	var errs []error
	volArgs := []string{"volume", "ls", "-q", "--filter", "label=" + slotLabelKey + "=" + slotID}
	if instID := r.currentInstanceID(); instID != "" {
		volArgs = append(volArgs, "--filter", "label="+contracts.InstanceLabelKey+"="+instID)
	}
	_, lsOut, lsStderr, lsErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, volArgs...)
	if lsErr != nil {
		errs = append(errs, wrapRunnerErr("docker volume ls", lsStderr, lsErr))
	} else {
		for _, v := range splitNonEmptyLines(lsOut) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				vols = append(vols, v)
			}
		}
	}

	if len(vols) > 0 {
		rmArgs := append([]string{"volume", "rm", "-f"}, vols...)
		_, _, rmStderr, rmErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, rmArgs...)
		if rmErr != nil {
			if len(vols) == 1 {
				if !isNotFound(rmStderr) {
					errs = append(errs, wrapRunnerErr("docker volume rm", rmStderr, rmErr))
				}
			} else {
				for _, v := range vols {
					if ctx.Err() != nil {
						errs = append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "volume cleanup cancelled", ctx.Err()))
						break
					}
					_, _, vStderr, vErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, "volume", "rm", "-f", v)
					if vErr != nil && !isNotFound(vStderr) {
						errs = append(errs, wrapRunnerErr("docker volume rm", vStderr, vErr))
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) removeLabeledNetworks(ctx context.Context, slotID string) error {
	netArgs := []string{"network", "ls", "-q", "--filter", "label=" + slotLabelKey + "=" + slotID}
	if instID := r.currentInstanceID(); instID != "" {
		netArgs = append(netArgs, "--filter", "label="+contracts.InstanceLabelKey+"="+instID)
	}
	_, lsOut, lsStderr, lsErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, netArgs...)
	if lsErr != nil {
		return wrapRunnerErr("docker network ls", lsStderr, lsErr)
	}
	var errs []error
	for _, nid := range splitNonEmptyLines(lsOut) {
		if ctx.Err() != nil {
			errs = append(errs, contracts.WrapError(contracts.ErrCallerCancelled, "network cleanup cancelled", ctx.Err()))
			break
		}
		_, _, rmStderr, rmErr := r.cfg.Runner.Run(ctx, "", nil, r.cfg.DockerBin, "network", "rm", nid)
		if rmErr != nil && !isNotFound(rmStderr) {
			errs = append(errs, wrapRunnerErr("docker network rm", rmStderr, rmErr))
		}
	}
	return errors.Join(errs...)
}

func parseReadConfigurationOutput(stdout string) (*contracts.DevcontainerConfig, error) {
	jsonStr := extractJSONObject(stdout)
	if jsonStr == "" {
		return nil, contracts.NewError(contracts.ErrInternal, "devcontainer read-configuration produced no JSON output")
	}

	var envelope map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &envelope); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "parse read-configuration JSON", err)
	}

	cfgRaw := envelope
	if inner, ok := envelope["configuration"].(map[string]any); ok {
		cfgRaw = inner
	}

	b, err := json.Marshal(cfgRaw)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "re-marshal configuration block", err)
	}

	var cfg contracts.DevcontainerConfig
	// Handle flexible fields (mounts/forwardPorts/dockerComposeFile) safely.
	type rawOverlay struct {
		DockerComposeFile any   `json:"dockerComposeFile,omitempty"`
		Mounts            []any `json:"mounts,omitempty"`
		ForwardPorts      []any `json:"forwardPorts,omitempty"`
	}
	var flex rawOverlay
	_ = json.Unmarshal(b, &flex)

	// Clear flexible fields before strict struct unmarshal so string/object mounts don't fail.
	cleanMap := make(map[string]any, len(cfgRaw))
	for k, v := range cfgRaw {
		if k == "mounts" || k == "forwardPorts" || k == "dockerComposeFile" {
			continue
		}
		cleanMap[k] = v
	}
	cleanBytes, _ := json.Marshal(cleanMap)
	if err := json.Unmarshal(cleanBytes, &cfg); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "decode DevcontainerConfig", err)
	}
	cfg.Raw = cfgRaw

	switch dcf := flex.DockerComposeFile.(type) {
	case string:
		if dcf != "" {
			cfg.DockerComposeFile = []string{dcf}
		}
	case []any:
		for _, item := range dcf {
			if s, ok := item.(string); ok && s != "" {
				cfg.DockerComposeFile = append(cfg.DockerComposeFile, s)
			}
		}
	}

	for _, m := range flex.Mounts {
		cfg.Mounts = append(cfg.Mounts, parseMountSpec(m))
	}
	for _, p := range flex.ForwardPorts {
		if ps, ok := parsePortSpec(p); ok {
			cfg.ForwardPorts = append(cfg.ForwardPorts, ps)
		}
	}

	if cfg.HostRequirements == nil {
		cfg.HostRequirements = &contracts.HostRequirements{MemoryBytes: defaultSlotMemoryBytes}
	} else if cfg.HostRequirements.MemoryBytes <= 0 {
		if cfg.HostRequirements.Memory != "" {
			if bytesVal, err := parseByteSize(cfg.HostRequirements.Memory); err == nil {
				cfg.HostRequirements.MemoryBytes = bytesVal
			}
		}
		if cfg.HostRequirements.MemoryBytes <= 0 {
			cfg.HostRequirements.MemoryBytes = defaultSlotMemoryBytes
		}
	}

	return &cfg, nil
}

func parseUpOutput(stdout string) (string, error) {
	jsonStr := extractJSONObject(stdout)
	if jsonStr == "" {
		return "", nil
	}
	var res struct {
		Outcome     string `json:"outcome"`
		ContainerID string `json:"containerId"`
		Message     string `json:"message"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &res); err != nil {
		return "", nil
	}
	if strings.EqualFold(res.Outcome, "error") {
		msg := res.Message
		if msg == "" {
			msg = res.Description
		}
		if msg == "" {
			msg = "devcontainer up reported error outcome"
		}
		return "", contracts.NewError(contracts.ErrInternal, msg)
	}
	return strings.TrimSpace(res.ContainerID), nil
}

func extractJSONObject(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") && json.Valid([]byte(line)) {
			return line
		}
	}
	return ""
}

func parseMountSpec(v any) contracts.MountSpec {
	switch tv := v.(type) {
	case string:
		ms := contracts.MountSpec{Raw: tv}
		for _, part := range strings.Split(tv, ",") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) == 1 {
				if kv[0] == "readonly" || kv[0] == "ro" {
					ms.ReadOnly = true
				}
				continue
			}
			k := strings.ToLower(strings.TrimSpace(kv[0]))
			val := strings.TrimSpace(kv[1])
			switch k {
			case "type":
				ms.Type = strings.ToLower(val)
			case "source", "src":
				ms.Source = val
			case "target", "dst", "destination":
				ms.Target = val
			case "readonly", "ro":
				ms.ReadOnly = val == "true" || val == "1"
			}
		}
		return ms
	case map[string]any:
		ms := contracts.MountSpec{IsObject: true}
		if t, ok := tv["type"].(string); ok {
			ms.Type = strings.ToLower(t)
		}
		if s, ok := tv["source"].(string); ok {
			ms.Source = s
		}
		if t, ok := tv["target"].(string); ok {
			ms.Target = t
		}
		if ro, ok := tv["readOnly"].(bool); ok {
			ms.ReadOnly = ro
		}
		return ms
	default:
		return contracts.MountSpec{}
	}
}

func parsePortSpec(v any) (contracts.PortSpec, bool) {
	switch tv := v.(type) {
	case float64:
		if tv > 0 && tv <= 65535 {
			return contracts.PortSpec{Port: int(tv), Raw: v}, true
		}
	case int:
		if tv > 0 && tv <= 65535 {
			return contracts.PortSpec{Port: tv, Raw: v}, true
		}
	case string:
		s := strings.TrimSpace(tv)
		if idx := strings.LastIndex(s, ":"); idx >= 0 {
			s = s[idx+1:]
		}
		if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= 65535 {
			return contracts.PortSpec{Port: n, Raw: v}, true
		}
	}
	return contracts.PortSpec{}, false
}

func parseByteSize(spec string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(spec))
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	units := []struct {
		suffix string
		mult   float64
	}{
		{"tib", 1024 * 1024 * 1024 * 1024},
		{"gib", 1024 * 1024 * 1024},
		{"mib", 1024 * 1024},
		{"kib", 1024},
		{"tb", 1024 * 1024 * 1024 * 1024},
		{"gb", 1024 * 1024 * 1024},
		{"mb", 1024 * 1024},
		{"kb", 1024},
		{"t", 1024 * 1024 * 1024 * 1024},
		{"g", 1024 * 1024 * 1024},
		{"m", 1024 * 1024},
		{"k", 1024},
		{"b", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			val, err := strconv.ParseFloat(numStr, 64)
			if err != nil || val < 0 {
				return 0, fmt.Errorf("invalid byte size %q", spec)
			}
			return int64(val * u.mult), nil
		}
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("invalid byte size %q", spec)
	}
	return val, nil
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, overridden := overrides[k]; !overridden {
			out = append(out, kv)
		}
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func splitNonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func isNotFound(stderr string) bool {
	lo := strings.ToLower(stderr)
	return strings.Contains(lo, "no such container") ||
		strings.Contains(lo, "no such image") ||
		strings.Contains(lo, "no such volume") ||
		strings.Contains(lo, "no such network") ||
		strings.Contains(lo, "not found")
}

const (
	maxCLIErrorLen        = 1200
	maxCLICmdFailedHeader = 200
)

var (
	nodeStackFrameRe    = regexp.MustCompile(`^\s*at\s+`)
	nodeVersionRe       = regexp.MustCompile(`^Node\.js\s+v\d+`)
	dcBannerLineRe      = regexp.MustCompile(`^\[[^\]]+\]\s*@devcontainers/cli\b`)
	dcTimestampPrefixRe = regexp.MustCompile(`^\[[0-9T:.\-Z]+\]\s*`)
	dcProgressLineRe    = regexp.MustCompile(`^(?:Start:|Stop\s*\()`)
	cliSecretPatternRe  = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|(?i:Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,})`)
)

func isDevcontainerCLIFailure(stdout, stderr string) bool {
	combined := stderr + "\n" + stdout
	lo := strings.ToLower(combined)
	if strings.Contains(lo, "@devcontainers/cli") || strings.Contains(lo, "devcontainersspeccli") {
		return true
	}
	if strings.Contains(lo, "dev container not found") ||
		strings.Contains(lo, "no running container found") ||
		strings.Contains(lo, "container is not running") ||
		(strings.Contains(lo, "error response from daemon") && strings.Contains(lo, "is not running")) ||
		(strings.Contains(lo, "error response from daemon") && strings.Contains(lo, "no such container")) {
		return true
	}
	if jsonStr := extractJSONObject(combined); jsonStr != "" {
		var res struct {
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal([]byte(jsonStr), &res) == nil && strings.EqualFold(res.Outcome, "error") {
			return true
		}
	}
	return false
}

func wrapDevcontainerExecCLIError(slotID, stdout, stderr string, cause error) error {
	summary := sanitizeCLIErrorMessage(stdout, stderr)
	lo := strings.ToLower(summary + " " + stderr + " " + stdout)
	if strings.Contains(lo, "dev container not found") ||
		strings.Contains(lo, "no running container found") ||
		strings.Contains(lo, "no such container") ||
		strings.Contains(lo, "is not running") {
		msg := fmt.Sprintf("slot %q container is not running", slotID)
		if summary != "" {
			msg = fmt.Sprintf("slot %q container is not running: %s", slotID, summary)
		}
		return contracts.WrapError(contracts.ErrSlotNotFound, msg, cause).
			WithHint("Run resume or acquire to start or recreate the slot container.")
	}
	if summary == "" {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("devcontainer exec failed for slot %q", slotID), cause)
	}
	return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("devcontainer exec failed: %s", summary), cause)
}

func sanitizeCLIErrorMessage(stdout, stderr string) string {
	combined := strings.TrimSpace(stderr)
	if combined == "" {
		combined = strings.TrimSpace(stdout)
	}
	if combined == "" {
		return ""
	}

	var jsonErrMsg string
	if jsonStr := extractJSONObject(combined); jsonStr != "" {
		var res struct {
			Outcome     string `json:"outcome"`
			Message     string `json:"message"`
			Description string `json:"description"`
		}
		if json.Unmarshal([]byte(jsonStr), &res) == nil && strings.EqualFold(res.Outcome, "error") {
			jsonErrMsg = strings.TrimSpace(res.Message)
			if jsonErrMsg == "" {
				jsonErrMsg = strings.TrimSpace(res.Description)
			}
		}
	}

	var meaningful []string
	for _, rawLine := range strings.Split(combined, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || dcBannerLineRe.MatchString(line) {
			continue
		}
		if strings.HasPrefix(line, "{") && json.Valid([]byte(line)) {
			continue
		}
		stripped := strings.TrimSpace(dcTimestampPrefixRe.ReplaceAllString(line, ""))
		if stripped == "" || nodeStackFrameRe.MatchString(rawLine) || nodeStackFrameRe.MatchString(stripped) || nodeVersionRe.MatchString(stripped) || isSeparatorLine(stripped) {
			continue
		}
		meaningful = append(meaningful, redactCLISecrets(stripped))
	}

	// Pass 1: if "Error: Command failed:" is present, preserve the preceding
	// docker build / docker run failure lines alongside a capped command header.
	cmdFailedIdx := -1
	for i, line := range meaningful {
		if isCommandFailedLine(line) {
			cmdFailedIdx = i
		}
	}
	if cmdFailedIdx >= 0 {
		header := collapseSingleLine(meaningful[cmdFailedIdx], maxCLICmdFailedHeader)
		preceding := filterPrecedingDetailLines(meaningful[:cmdFailedIdx])
		detailBudget := maxCLIErrorLen - len(header) - len(" | ")
		if detail := collectTailLines(preceding, detailBudget); detail != "" {
			return header + " | " + detail
		}
		return collapseSingleLine(meaningful[cmdFailedIdx], 240)
	}

	if jsonErrMsg != "" {
		redactedJSON := redactCLISecrets(jsonErrMsg)
		if isCommandFailedLine(redactedJSON) {
			header := collapseSingleLine(redactedJSON, maxCLICmdFailedHeader)
			preceding := filterPrecedingDetailLines(meaningful)
			detailBudget := maxCLIErrorLen - len(header) - len(" | ")
			if detail := collectTailLines(preceding, detailBudget); detail != "" {
				return header + " | " + detail
			}
		}
		return collapseSingleLine(redactedJSON, 240)
	}

	// Pass 2: look for an explicit Error: / Dev container / container state line.
	for _, line := range meaningful {
		lo := strings.ToLower(line)
		if strings.HasPrefix(lo, "error:") || strings.Contains(lo, "dev container not found") || strings.Contains(lo, "no running container") || strings.Contains(lo, "not running") || strings.Contains(lo, "no such container") {
			return collapseSingleLine(line, 240)
		}
	}
	if len(meaningful) > 0 {
		return collapseSingleLine(meaningful[0], 240)
	}
	return ""
}

func isCommandFailedLine(line string) bool {
	lo := strings.ToLower(strings.TrimSpace(line))
	return strings.HasPrefix(lo, "error: command failed:") || strings.HasPrefix(lo, "command failed:")
}

func isSeparatorLine(line string) bool {
	if len(line) < 3 {
		return false
	}
	for _, r := range line {
		if r != '-' && r != '=' && r != ' ' {
			return false
		}
	}
	return true
}

func filterPrecedingDetailLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if dcProgressLineRe.MatchString(line) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func collectTailLines(lines []string, maxLen int) string {
	if len(lines) == 0 || maxLen <= 0 {
		return ""
	}
	const sep = " | "
	var selected []string
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.Join(strings.Fields(lines[i]), " ")
		if line == "" {
			continue
		}
		if len(selected) > 0 && selected[len(selected)-1] == line {
			continue
		}
		addLen := len(line)
		if len(selected) > 0 {
			addLen += len(sep)
		}
		if used+addLen > maxLen {
			if len(selected) == 0 {
				selected = append(selected, collapseSingleLine(line, maxLen))
			}
			break
		}
		selected = append(selected, line)
		used += addLen
	}
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	return strings.Join(selected, sep)
}

func redactCLISecrets(s string) string {
	return cliSecretPatternRe.ReplaceAllString(s, "[REDACTED]")
}

func collapseSingleLine(s string, maxLen int) string {
	cleaned := strings.Join(strings.Fields(s), " ")
	if maxLen > 0 && len(cleaned) > maxLen {
		return cleaned[:maxLen-3] + "..."
	}
	return cleaned
}

func wrapRunnerErr(op, stderr string, err error) error {
	if _, ok := contracts.AsEngineError(err); ok {
		return err
	}
	msg := sanitizeCLIErrorMessage("", stderr)
	if msg == "" {
		return contracts.WrapError(contracts.ErrInternal, op+" failed", err)
	}
	return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("%s failed: %s", op, msg), err)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
