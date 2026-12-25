package rescue

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultEngineImage   = "devcontainer-orchestrator:local"
	defaultGitHubAPIBase = "https://api.github.com"
	maxTarEntryBytes     = 128 * 1024 * 1024
	maxPatchInspectBytes = 2 * 1024 * 1024
)

// CommandRunner executes docker or git commands with optional dir, env, and stdin.
type CommandRunner func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (stdout, stderr string, err error)

// Config configures the Rescue Manager.
type Config struct {
	StateDir          string
	Auth              contracts.AuthProvider
	GitOps            contracts.GitOps
	Runner            CommandRunner
	HTTPClient        *http.Client
	GitHubAPIBase     string
	EngineImage       string
	WorkspaceVolumeFn func(slotID string) string
}

// Manager implements contracts.RescueManager for Fast/Slow clean archiving,
// sanitized archive restoration with atomic rollback, and JSON inspect/annotate/purge.
type Manager struct {
	stateDir          string
	auth              contracts.AuthProvider
	gitops            contracts.GitOps
	runner            CommandRunner
	httpClient        *http.Client
	githubAPIBase     string
	engineImage       string
	workspaceVolumeFn func(slotID string) string

	mu sync.Mutex
}

// New constructs a Rescue Manager implementing contracts.RescueManager.
func New(cfg Config) *Manager {
	runner := cfg.Runner
	if runner == nil {
		runner = defaultRunner
	}
	img := strings.TrimSpace(cfg.EngineImage)
	if img == "" {
		img = defaultEngineImage
	}
	volFn := cfg.WorkspaceVolumeFn
	if volFn == nil {
		volFn = func(slotID string) string {
			return "ado-ws-" + slotID
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBase), "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPIBase
	}
	return &Manager{
		stateDir:          cfg.StateDir,
		auth:              cfg.Auth,
		gitops:            cfg.GitOps,
		runner:            runner,
		httpClient:        client,
		githubAPIBase:     apiBase,
		engineImage:       img,
		workspaceVolumeFn: volFn,
	}
}

func defaultRunner(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// ArchiveSlot archives dirty/unpushed trees across main and sub-repos into STATE_DIR/rescue/<archive_id>/.
func (m *Manager) ArchiveSlot(ctx context.Context, lease *contracts.LeaseRecord) (*contracts.RescueMetadata, error) {
	if lease == nil || strings.TrimSpace(lease.SlotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "valid lease with slot_id is required")
	}
	if lease.IsDedicated() {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "dedicated slots cannot be archived")
	}
	if len(lease.Repos) == 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "lease must contain at least one repo to archive")
	}
	if strings.TrimSpace(m.stateDir) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "StateDir is required for rescue archives")
	}

	rescueRoot := filepath.Join(m.stateDir, "rescue")
	if err := os.MkdirAll(rescueRoot, 0o700); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create rescue root directory", err)
	}

	archiveID := fmt.Sprintf("%s-%s-%s", time.Now().UTC().Format("20060102T150405"), sanitizeSegment(lease.SlotID), randHex4())
	stagingDir := filepath.Join(rescueRoot, ".staging-"+archiveID)
	archiveDir := filepath.Join(rescueRoot, archiveID)
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create rescue staging directory", err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	repos := lease.Repos
	var allFiles []string
	var primaryBranch string
	bundleHasher := sha256.New()

	for i, repo := range repos {
		if repo.Mode == contracts.RepoModeRO {
			continue
		}
		if primaryBranch == "" && repo.Branch != "" {
			primaryBranch = repo.Branch
		}
		repoOutDir := stagingDir
		if i > 0 && repo.Name != lease.MainRepoName {
			repoOutDir = filepath.Join(stagingDir, "repos", sanitizeSegment(repo.Name))
			if err := os.MkdirAll(repoOutDir, 0o700); err != nil {
				return nil, contracts.WrapError(contracts.ErrInternal, "create sub-repo rescue directory", err)
			}
		}

		bundleBytes, patchBytes, tarBytes, files, branch, err := m.captureRepoFromSlot(ctx, lease.SlotID, repo.Path)
		if err != nil {
			return nil, err
		}
		if primaryBranch == "" && branch != "" {
			primaryBranch = branch
		}

		if err := writeFileSync(filepath.Join(repoOutDir, "commits.bundle"), bundleBytes, 0o600); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "write commits.bundle", err)
		}
		if err := writeFileSync(filepath.Join(repoOutDir, "changes.patch"), patchBytes, 0o600); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "write changes.patch", err)
		}
		if err := writeFileSync(filepath.Join(repoOutDir, "new-files.tar"), tarBytes, 0o600); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "write new-files.tar", err)
		}
		if repoOutDir != stagingDir {
			if err := fsyncDir(repoOutDir); err != nil {
				return nil, contracts.WrapError(contracts.ErrInternal, "fsync sub-repo rescue directory", err)
			}
		}

		bundleHasher.Write(bundleBytes)
		bundleHasher.Write(patchBytes)
		bundleHasher.Write(tarBytes)
		for _, f := range files {
			if repoOutDir == stagingDir {
				allFiles = append(allFiles, f)
			} else {
				allFiles = append(allFiles, path.Join(repo.Name, f))
			}
		}
	}

	var profCopy *contracts.ProjectProfile
	if lease.Profile != nil {
		cp := *lease.Profile
		profCopy = &cp
	}
	meta := contracts.RescueMetadata{
		ArchiveID:    archiveID,
		SlotID:       lease.SlotID,
		ProjectKey:   lease.ProjectKey,
		ProjectLabel: lease.ProjectLabel,
		RepoRoot:     lease.RepoRoot,
		MainRepoName: lease.MainRepoName,
		Holder:       lease.Holder,
		Branch:       primaryBranch,
		CreatedAt:    time.Now().UTC(),
		Repos:        append([]contracts.RepoStatus(nil), repos...),
		Files:        allFiles,
		Profile:      profCopy,
		BundleSHA256: hex.EncodeToString(bundleHasher.Sum(nil)),
		ArchiveDir:   archiveDir,
	}

	// Write meta.json last inside the staging directory with final ArchiveDir.
	if err := writeMetaAtomic(filepath.Join(stagingDir, "meta.json"), &meta); err != nil {
		return nil, err
	}
	if err := fsyncDir(stagingDir); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "fsync rescue staging directory", err)
	}
	if err := os.Rename(stagingDir, archiveDir); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "rename rescue staging directory", err)
	}
	if err := fsyncDir(rescueRoot); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "fsync rescue root directory", err)
	}

	cleanupOnErr = false
	return &meta, nil
}

// ValidateTarArchive inspects every entry in a tar stream and rejects path traversal,
// absolute paths, symlinks, hardlinks, device nodes, FIFOs, and .git/ internal writes.
func ValidateTarArchive(r io.Reader) ([]string, error) {
	tr := tar.NewReader(r)
	var files []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, contracts.WrapError(contracts.ErrArchiveInvalid, "read rescue tar header", err)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, err := SanitizeTarPath(hdr.Name); err != nil {
				return nil, err
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
			// allowed
		case tar.TypeSymlink, tar.TypeLink:
			return nil, contracts.NewError(
				contracts.ErrArchiveInvalid,
				fmt.Sprintf("symlink or hardlink tar entry %q (type %v) is forbidden", hdr.Name, hdr.Typeflag),
			)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, contracts.NewError(
				contracts.ErrArchiveInvalid,
				fmt.Sprintf("device or fifo tar entry %q (type %v) is forbidden", hdr.Name, hdr.Typeflag),
			)
		default:
			return nil, contracts.NewError(
				contracts.ErrArchiveInvalid,
				fmt.Sprintf("unsupported tar entry %q (type %v)", hdr.Name, hdr.Typeflag),
			)
		}

		if hdr.Size < 0 || hdr.Size > maxTarEntryBytes {
			return nil, contracts.NewError(contracts.ErrArchiveInvalid, fmt.Sprintf("tar entry %q has invalid size %d", hdr.Name, hdr.Size))
		}
		cleanPath, err := SanitizeTarPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		files = append(files, cleanPath)
	}
	return files, nil
}

// SanitizeTarPath validates a single tar header path against traversal, absolute paths, and .git/ writes.
func SanitizeTarPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", contracts.NewError(contracts.ErrPathEscape, "tar entry contains NUL byte")
	}
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if norm == "" {
		return "", contracts.NewError(contracts.ErrPathEscape, "empty tar path is forbidden")
	}
	if strings.HasPrefix(norm, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("absolute tar path %q is forbidden", raw))
	}
	if len(norm) >= 2 && norm[1] == ':' {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("drive-prefixed tar path %q is forbidden", raw))
	}
	norm = strings.TrimPrefix(norm, "./")
	norm = strings.TrimSuffix(norm, "/")
	if norm == "" || norm == "." {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("invalid tar path %q", raw))
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("path traversal %q is forbidden", raw))
		}
		if seg == ".git" {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf(".git/ internal tar path %q is forbidden", raw))
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("unsafe tar path %q", raw))
	}
	return cleaned, nil
}

// RestoreArchive validates tar entries in Go and restores commits.bundle, changes.patch,
// and new-files.tar into the target slot with atomic rollback on any failure.
func (m *Manager) RestoreArchive(ctx context.Context, archiveID string, slotID string, repoRoot string) (*contracts.RescueMetadata, error) {
	if err := validateArchiveID(archiveID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(slotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}

	archiveDir := filepath.Join(m.stateDir, "rescue", archiveID)
	meta, err := readMeta(filepath.Join(archiveDir, "meta.json"))
	if err != nil {
		return nil, err
	}

	// Validate ALL tar archives in Go BEFORE mutating anything in the slot.
	type repoRestorePlan struct {
		slotPath    string
		bundleBytes []byte
		patchBytes  []byte
		tarBytes    []byte
		tarFiles    []string
	}
	var plans []repoRestorePlan

	mainName := meta.MainRepoName
	if mainName == "" && repoRoot != "" {
		mainName = filepath.Base(filepath.Clean(repoRoot))
	}
	if mainName == "" {
		mainName = "workspace"
	}

	loadPlan := func(dir, slotPath string) (repoRestorePlan, error) {
		p := repoRestorePlan{slotPath: slotPath}
		if raw, err := os.ReadFile(filepath.Join(dir, "commits.bundle")); err == nil {
			p.bundleBytes = raw
		}
		if raw, err := os.ReadFile(filepath.Join(dir, "changes.patch")); err == nil {
			p.patchBytes = raw
		}
		if raw, err := os.ReadFile(filepath.Join(dir, "new-files.tar")); err == nil && len(raw) > 0 {
			files, err := ValidateTarArchive(bytes.NewReader(raw))
			if err != nil {
				return p, err
			}
			p.tarBytes = raw
			p.tarFiles = files
		}
		return p, nil
	}

	mainPlan, err := loadPlan(archiveDir, "/workspaces/"+mainName)
	if err != nil {
		return nil, err
	}
	plans = append(plans, mainPlan)

	subReposDir := filepath.Join(archiveDir, "repos")
	if entries, err := os.ReadDir(subReposDir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			subPlan, err := loadPlan(filepath.Join(subReposDir, ent.Name()), "/workspaces/"+ent.Name())
			if err != nil {
				return nil, err
			}
			plans = append(plans, subPlan)
		}
	}

	for _, plan := range plans {
		if err := m.restoreSingleRepoAtomic(ctx, slotID, plan.slotPath, plan.bundleBytes, plan.patchBytes, plan.tarBytes, plan.tarFiles); err != nil {
			return nil, err
		}
	}

	return meta, nil
}

func (m *Manager) restoreSingleRepoAtomic(
	ctx context.Context,
	slotID string,
	slotPath string,
	bundleBytes []byte,
	patchBytes []byte,
	tarBytes []byte,
	tarFiles []string,
) error {
	// Query current HEAD and branch before mutating so we can roll back atomically on error.
	preScript := fmt.Sprintf(`p=%s
pre_head=$(git -c safe.directory=* -C "$p" rev-parse HEAD 2>/dev/null || echo "")
pre_branch=$(git -c safe.directory=* -C "$p" symbolic-ref --short HEAD 2>/dev/null || echo "")
echo "${pre_head}|${pre_branch}"`, shellQuote(slotPath))
	preOut, stderr, err := m.execInSlot(ctx, slotID, nil, nil, preScript)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("capture pre-restore state (%s)", strings.TrimSpace(stderr)), err)
	}
	parts := strings.Split(strings.TrimSpace(preOut), "|")
	preHead := ""
	preBranch := ""
	if len(parts) >= 1 {
		preHead = strings.TrimSpace(parts[0])
	}
	if len(parts) >= 2 {
		preBranch = strings.TrimSpace(parts[1])
	}

	rollback := func() {
		var rb strings.Builder
		rb.WriteString(fmt.Sprintf("p=%s\n", shellQuote(slotPath)))
		for _, f := range tarFiles {
			rb.WriteString(fmt.Sprintf("rm -f \"$p\"/%s 2>/dev/null || true\n", shellQuote(f)))
		}
		rb.WriteString("git -c 'safe.directory=*' -C \"$p\" reset --hard HEAD >/dev/null 2>&1 || true\n")
		if preBranch != "" {
			rb.WriteString(fmt.Sprintf("git -c 'safe.directory=*' -C \"$p\" checkout %s >/dev/null 2>&1 || true\n", shellQuote(preBranch)))
		}
		if preHead != "" {
			rb.WriteString(fmt.Sprintf("git -c 'safe.directory=*' -C \"$p\" reset --hard %s >/dev/null 2>&1 || true\n", shellQuote(preHead)))
		}
		_, _, _ = m.execInSlot(ctx, slotID, nil, nil, rb.String())
	}

	if len(bundleBytes) > 0 {
		bundleScript := fmt.Sprintf(`set -e
p=%s
cat > /tmp/.ado_restore.bundle
git -c safe.directory=* -C "$p" fetch /tmp/.ado_restore.bundle "refs/heads/*:refs/remotes/rescue/*" >/dev/null
top_ref=$(git -c safe.directory=* -C "$p" for-each-ref --sort=-committerdate --format='%%(refname:short)' refs/remotes/rescue | head -n1)
if [ -n "$top_ref" ]; then
  bname=${top_ref#rescue/}
  git -c safe.directory=* -C "$p" checkout -B "$bname" "$top_ref" >/dev/null
fi
rm -f /tmp/.ado_restore.bundle`, shellQuote(slotPath))
		if _, stderr, err := m.execInSlot(ctx, slotID, nil, bundleBytes, bundleScript); err != nil {
			rollback()
			return contracts.WrapError(contracts.ErrArchiveInvalid, fmt.Sprintf("restore commits.bundle (%s)", strings.TrimSpace(stderr)), err)
		}
	}

	if len(bytes.TrimSpace(patchBytes)) > 0 {
		patchScript := fmt.Sprintf(`set -e
p=%s
cat > /tmp/.ado_restore.patch
git -c safe.directory=* -C "$p" apply /tmp/.ado_restore.patch
rm -f /tmp/.ado_restore.patch`, shellQuote(slotPath))
		if _, stderr, err := m.execInSlot(ctx, slotID, nil, patchBytes, patchScript); err != nil {
			rollback()
			return contracts.WrapError(contracts.ErrArchiveInvalid, fmt.Sprintf("apply changes.patch (%s)", strings.TrimSpace(stderr)), err)
		}
	}

	if len(tarBytes) > 0 && len(tarFiles) > 0 {
		tarScript := fmt.Sprintf(`set -e
p=%s
tar -xf - -C "$p"`, shellQuote(slotPath))
		if _, stderr, err := m.execInSlot(ctx, slotID, nil, tarBytes, tarScript); err != nil {
			rollback()
			return contracts.WrapError(contracts.ErrArchiveInvalid, fmt.Sprintf("extract new-files.tar (%s)", strings.TrimSpace(stderr)), err)
		}
	}

	return nil
}

// List returns rescue archives filtered optionally by projectKey (or project label), newest first.
func (m *Manager) List(_ context.Context, projectKey string) ([]contracts.RescueMetadata, error) {
	rescueRoot := filepath.Join(m.stateDir, "rescue")
	entries, err := os.ReadDir(rescueRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return []contracts.RescueMetadata{}, nil
		}
		return nil, contracts.WrapError(contracts.ErrInternal, "read rescue directory", err)
	}

	filter := strings.TrimSpace(projectKey)
	out := make([]contracts.RescueMetadata, 0, len(entries))
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".staging-") {
			continue
		}
		meta, err := readMeta(filepath.Join(rescueRoot, ent.Name(), "meta.json"))
		if err != nil {
			continue
		}
		if filter != "" && meta.ProjectKey != filter && meta.ProjectLabel != filter {
			continue
		}
		out = append(out, *meta)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// Inspect loads metadata, patch diff, and validated new-files list for external inspection.
func (m *Manager) Inspect(_ context.Context, archiveID string) (*contracts.RescueInspectResponse, error) {
	if err := validateArchiveID(archiveID); err != nil {
		return nil, err
	}
	archiveDir := filepath.Join(m.stateDir, "rescue", archiveID)
	meta, err := readMeta(filepath.Join(archiveDir, "meta.json"))
	if err != nil {
		return nil, err
	}

	var patchStr string
	if rawPatch, err := os.ReadFile(filepath.Join(archiveDir, "changes.patch")); err == nil {
		if len(rawPatch) > maxPatchInspectBytes {
			patchStr = string(rawPatch[:maxPatchInspectBytes])
		} else {
			patchStr = string(rawPatch)
		}
	}

	var newFiles []string
	if rawTar, err := os.ReadFile(filepath.Join(archiveDir, "new-files.tar")); err == nil && len(rawTar) > 0 {
		files, err := ValidateTarArchive(bytes.NewReader(rawTar))
		if err != nil {
			return nil, err
		}
		newFiles = append(newFiles, files...)
	}

	return &contracts.RescueInspectResponse{
		Metadata: *meta,
		Patch:    patchStr,
		NewFiles: newFiles,
	}, nil
}

// Annotate attaches an external annotation to a rescue archive without invoking any LLM.
func (m *Manager) Annotate(_ context.Context, req contracts.RescueAnnotateRequest) (*contracts.RescueMetadata, error) {
	if err := validateArchiveID(req.ArchiveID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Note) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "annotation note is required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	metaPath := filepath.Join(m.stateDir, "rescue", req.ArchiveID, "meta.json")
	meta, err := readMeta(metaPath)
	if err != nil {
		return nil, err
	}
	meta.Annotations = append(meta.Annotations, contracts.RescueAnnotation{
		Author:    strings.TrimSpace(req.Author),
		Note:      req.Note,
		CreatedAt: time.Now().UTC(),
	})
	if err := writeMetaAtomic(metaPath, meta); err != nil {
		return nil, err
	}
	return meta, nil
}

// CleanupStagingDirs removes orphaned .staging-* directories under STATE_DIR/rescue/.
// Intended to be called once at daemon startup before IPC/cleaners start.
func (m *Manager) CleanupStagingDirs() error {
	if strings.TrimSpace(m.stateDir) == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	rescueRoot := filepath.Join(m.stateDir, "rescue")
	entries, err := os.ReadDir(rescueRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return contracts.WrapError(contracts.ErrInternal, "read rescue directory for staging cleanup", err)
	}
	var errs []error
	for _, ent := range entries {
		if !ent.IsDir() || !strings.HasPrefix(ent.Name(), ".staging-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(rescueRoot, ent.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return contracts.WrapError(contracts.ErrInternal, "remove orphaned staging directories", errors.Join(errs...))
	}
	return nil
}

// Purge deletes a rescue archive after review or delivery verification.
func (m *Manager) Purge(_ context.Context, req contracts.RescuePurgeRequest) error {
	if err := validateArchiveID(req.ArchiveID); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	archiveDir := filepath.Join(m.stateDir, "rescue", req.ArchiveID)
	if _, err := os.Stat(archiveDir); err != nil {
		if os.IsNotExist(err) {
			return contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("rescue archive %q not found", req.ArchiveID))
		}
		return contracts.WrapError(contracts.ErrInternal, "stat rescue archive", err)
	}
	if err := os.RemoveAll(archiveDir); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "remove rescue archive", err)
	}
	return nil
}

// RunSlowClean verifies rescue archive delivery using each archive's non-secret RAM profile metadata.
// It skips archives without a profile, file-mode archives, and locked RAM keys without deleting data.
func (m *Manager) RunSlowClean(ctx context.Context) (int, error) {
	archives, err := m.List(ctx, "")
	if err != nil {
		return 0, err
	}

	cleaned := 0
	for _, meta := range archives {
		if ctx.Err() != nil {
			return cleaned, ctx.Err()
		}
		if m.auth == nil || meta.Profile == nil || meta.Profile.SecretSource != contracts.SecretSourceRAM {
			continue
		}
		secretKey := strings.TrimSpace(meta.Profile.SecretKey)
		if secretKey == "" || !m.auth.IsRAMUnlocked(contracts.SecretKindForge, secretKey) {
			continue
		}
		targetRepo := ""
		if meta.Profile.Auth == contracts.AuthModeApp {
			targetRepo = m.resolveArchivePrimaryTarget(ctx, &meta)
			if targetRepo == "" {
				continue
			}
		}
		token, _, tokErr := m.auth.MintTokenForProfile(ctx, meta.Profile, nil, targetRepo)
		if tokErr != nil {
			continue
		}

		delivered, checkErr := m.verifyArchiveDelivered(ctx, &meta, token)
		if checkErr != nil {
			continue
		}

		now := time.Now().UTC()
		m.mu.Lock()
		archiveDir := filepath.Join(m.stateDir, "rescue", meta.ArchiveID)
		if _, statErr := os.Stat(archiveDir); os.IsNotExist(statErr) {
			m.mu.Unlock()
			continue
		}
		if delivered {
			if err := os.RemoveAll(archiveDir); err == nil {
				cleaned++
			}
		} else {
			metaPath := filepath.Join(archiveDir, "meta.json")
			if diskMeta, readErr := readMeta(metaPath); readErr == nil {
				diskMeta.VerifiedDelivered = false
				diskMeta.LastVerifiedAt = &now
				_ = writeMetaAtomic(metaPath, diskMeta)
			}
		}
		m.mu.Unlock()
	}
	return cleaned, nil
}

func (m *Manager) resolveArchivePrimaryTarget(ctx context.Context, meta *contracts.RescueMetadata) string {
	for _, repo := range meta.Repos {
		if repo.Mode == contracts.RepoModeRO {
			continue
		}
		if owner, name, ok := parseGitHubOwnerRepo(repo.RemoteURL); ok {
			return owner + "/" + name
		}
	}
	if strings.TrimSpace(meta.RepoRoot) != "" {
		if out, _, err := m.runner(ctx, meta.RepoRoot, []string{"GIT_TERMINAL_PROMPT=0"}, nil,
			"git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "remote", "get-url", "origin"); err == nil {
			if owner, name, ok := parseGitHubOwnerRepo(strings.TrimSpace(out)); ok {
				return owner + "/" + name
			}
		}
	}
	return ""
}

func (m *Manager) verifyArchiveDelivered(ctx context.Context, meta *contracts.RescueMetadata, token string) (bool, error) {
	// Fast clean already removed the slot container and volume; verify strictly on host / via API
	// without ever invoking slot-scoped docker commands that could create empty volumes.
	archiveDir := filepath.Join(m.stateDir, "rescue", meta.ArchiveID)
	if len(meta.Repos) == 0 {
		return false, nil
	}

	for i, repo := range meta.Repos {
		if repo.Mode == contracts.RepoModeRO {
			continue
		}
		repoArchiveDir := archiveDir
		if i != 0 && repo.Name != meta.MainRepoName {
			repoArchiveDir = filepath.Join(archiveDir, "repos", sanitizeSegment(repo.Name))
		}
		if rawPatch, err := os.ReadFile(filepath.Join(repoArchiveDir, "changes.patch")); err == nil && len(bytes.TrimSpace(rawPatch)) > 0 {
			return false, nil
		}
		if rawTar, err := os.ReadFile(filepath.Join(repoArchiveDir, "new-files.tar")); err == nil && len(rawTar) > 0 {
			files, err := ValidateTarArchive(bytes.NewReader(rawTar))
			if err != nil || len(files) > 0 {
				return false, nil
			}
		}

		if !repo.HasRemote || repo.HeadSHA == "" {
			return false, nil
		}

		delivered, err := m.verifyRepoDeliveredHost(ctx, meta, repo, repoArchiveDir, token)
		if err != nil || !delivered {
			return false, err
		}
	}
	return true, nil
}

func (m *Manager) verifyRepoDeliveredHost(
	ctx context.Context,
	meta *contracts.RescueMetadata,
	repo contracts.RepoStatus,
	repoArchiveDir string,
	token string,
) (bool, error) {
	remoteURL := strings.TrimSpace(repo.RemoteURL)
	if remoteURL == "" && meta.RepoRoot != "" {
		if out, _, err := m.runner(ctx, meta.RepoRoot, []string{"GIT_TERMINAL_PROMPT=0"}, nil,
			"git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "remote", "get-url", "origin"); err == nil {
			remoteURL = strings.TrimSpace(out)
		}
	}
	if remoteURL == "" {
		return false, nil
	}

	tmpBare, err := os.MkdirTemp("", "ado-slowclean-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmpBare)

	hostEnv := ephemeralTokenEnv(token)
	if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "init", "--bare"); err != nil {
		return false, err
	}
	if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "remote", "add", "origin", remoteURL); err != nil {
		return false, err
	}
	if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "fetch", "origin", "+refs/heads/*:refs/remotes/origin/*", "--prune"); err == nil {
		bundlePath := filepath.Join(repoArchiveDir, "commits.bundle")
		if info, bErr := os.Stat(bundlePath); bErr == nil && info.Size() != 0 {
			_, _, _ = m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "fetch", bundlePath, "refs/heads/*:refs/rescue/*")
		}

		defBranch := ""
		if lsOut, _, lsErr := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "ls-remote", "--symref", "origin", "HEAD"); lsErr == nil {
			for _, ln := range strings.Split(lsOut, "\n") {
				if strings.HasPrefix(ln, "ref: refs/heads/") {
					rest := strings.TrimPrefix(ln, "ref: refs/heads/")
					if idx := strings.IndexAny(rest, " \t"); idx != -1 {
						defBranch = strings.TrimSpace(rest[:idx])
					}
					break
				}
			}
		}
		if defBranch == "" {
			if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "show-ref", "--verify", "--quiet", "refs/remotes/origin/main"); err == nil {
				defBranch = "main"
			} else if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "show-ref", "--verify", "--quiet", "refs/remotes/origin/master"); err == nil {
				defBranch = "master"
			}
		}

		// (a) Ancestor check against origin/<default> or origin/<branch>.
		if defBranch != "" {
			if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "merge-base", "--is-ancestor", repo.HeadSHA, "origin/"+defBranch); err == nil {
				return true, nil
			}
		}
		if repo.Branch != "" && repo.Branch != "HEAD" {
			if _, _, err := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "merge-base", "--is-ancestor", repo.HeadSHA, "origin/"+repo.Branch); err == nil {
				return true, nil
			}
		}

		// (b) git cherry and (c) git merge-tree --write-tree Squash & Merge check.
		if defBranch != "" {
			if chOut, _, chErr := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "cherry", "origin/"+defBranch, repo.HeadSHA); chErr == nil {
				hasUnmerged := false
				for _, ln := range strings.Split(strings.TrimSpace(chOut), "\n") {
					if strings.HasPrefix(strings.TrimSpace(ln), "+") {
						hasUnmerged = true
						break
					}
				}
				if !hasUnmerged {
					return true, nil
				}
			}

			defTree, _, dtErr := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "rev-parse", "origin/"+defBranch+"^{tree}")
			mtOut, _, mtErr := m.runner(ctx, tmpBare, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "merge-tree", "--write-tree", "origin/"+defBranch, repo.HeadSHA)
			if dtErr == nil && mtErr == nil {
				firstLine := strings.TrimSpace(strings.Split(mtOut, "\n")[0])
				if firstLine != "" && firstLine == strings.TrimSpace(defTree) {
					return true, nil
				}
			}
		}
	}

	// GitHub API merged PR headRefOid fallback.
	if owner, repoName, ok := parseGitHubOwnerRepo(remoteURL); ok {
		merged, apiErr := m.checkGitHubMergedPR(ctx, owner, repoName, repo.HeadSHA, repo.Branch, token)
		if apiErr == nil && merged {
			return true, nil
		}
	}

	return false, nil
}

func (m *Manager) checkGitHubMergedPR(ctx context.Context, owner, repo, headSHA, branch, token string) (bool, error) {
	q := url.Values{}
	q.Set("state", "closed")
	q.Set("per_page", "30")
	if branch != "" && branch != "HEAD" {
		q.Set("head", owner+":"+branch)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s", m.githubAPIBase, owner, repo, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("github pulls returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return false, err
	}
	var prs []struct {
		MergedAt *string `json:"merged_at"`
		Head     struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(body, &prs); err != nil {
		return false, err
	}
	for _, pr := range prs {
		if pr.MergedAt != nil && strings.EqualFold(strings.TrimSpace(pr.Head.SHA), strings.TrimSpace(headSHA)) {
			return true, nil
		}
	}
	return false, nil
}

func ephemeralTokenEnv(token string) []string {
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if strings.TrimSpace(token) != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+basic,
		)
	}
	return env
}

func parseGitHubOwnerRepo(remoteURL string) (owner, repo string, ok bool) {
	s := strings.TrimSpace(remoteURL)
	s = strings.TrimSuffix(s, ".git")
	if strings.HasPrefix(s, "git@github.com:") {
		pathPart := strings.TrimPrefix(s, "git@github.com:")
		parts := strings.Split(pathPart, "/")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], parts[1], true
		}
		return "", "", false
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return parts[0], parts[1], true
	}
	return "", "", false
}

func (m *Manager) captureRepoFromSlot(ctx context.Context, slotID, repoPath string) (bundleBytes, patchBytes, tarBytes []byte, files []string, branch string, err error) {
	probeScript := fmt.Sprintf(`set -eu
p=%s
if ! git -c safe.directory=* -C "$p" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  echo "not a git worktree: $p" >&2
  exit 1
fi
if git -c safe.directory=* -C "$p" rev-parse --verify HEAD >/dev/null 2>&1; then
  echo "HAS_HEAD=1"
  git -c safe.directory=* -C "$p" rev-parse --abbrev-ref HEAD 2>/dev/null || true
else
  echo "HAS_HEAD=0"
  git -c safe.directory=* -C "$p" symbolic-ref --short HEAD 2>/dev/null || true
fi`, shellQuote(repoPath))
	probeOut, probeStderr, pErr := m.execInSlot(ctx, slotID, nil, nil, probeScript)
	if pErr != nil {
		return nil, nil, nil, nil, "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("probe git worktree %s (%s)", repoPath, strings.TrimSpace(probeStderr)), pErr)
	}

	var hasHEAD bool
	sawSentinel := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(probeOut, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if !sawSentinel {
			switch line {
			case "HAS_HEAD=1":
				hasHEAD = true
				sawSentinel = true
			case "HAS_HEAD=0":
				hasHEAD = false
				sawSentinel = true
			default:
				return nil, nil, nil, nil, "", contracts.NewError(contracts.ErrInternal, fmt.Sprintf("missing HAS_HEAD sentinel probing %s: %q", repoPath, line))
			}
			continue
		}
		if branch == "" {
			branch = line
		}
	}
	if !sawSentinel {
		return nil, nil, nil, nil, "", contracts.NewError(contracts.ErrInternal, fmt.Sprintf("missing HAS_HEAD sentinel probing %s", repoPath))
	}

	if hasHEAD {
		bundleOut, bundleStderr, bErr := m.execInSlot(ctx, slotID, nil, nil,
			fmt.Sprintf("set -e; p=%s; git -c safe.directory=* -C \"$p\" bundle create - --all", shellQuote(repoPath)))
		if bErr != nil {
			return nil, nil, nil, nil, "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create git bundle for %s (%s)", repoPath, strings.TrimSpace(bundleStderr)), bErr)
		}
		if len(bundleOut) == 0 {
			return nil, nil, nil, nil, "", contracts.NewError(contracts.ErrInternal, fmt.Sprintf("empty git bundle for %s with HEAD present", repoPath))
		}
		bundleBytes = []byte(bundleOut)
	}

	var patchScript string
	if hasHEAD {
		patchScript = fmt.Sprintf("set -e; p=%s; git -c safe.directory=* -C \"$p\" diff --binary HEAD", shellQuote(repoPath))
	} else {
		patchScript = fmt.Sprintf("set -e; p=%s; et=$(git -c safe.directory=* -C \"$p\" hash-object -t tree /dev/null); git -c safe.directory=* -C \"$p\" diff --binary \"$et\"", shellQuote(repoPath))
	}
	patchOut, patchStderr, dErr := m.execInSlot(ctx, slotID, nil, nil, patchScript)
	if dErr != nil {
		return nil, nil, nil, nil, "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("capture git diff for %s (%s)", repoPath, strings.TrimSpace(patchStderr)), dErr)
	}
	patchBytes = []byte(patchOut)

	lsOut, lsStderr, lsErr := m.execInSlot(ctx, slotID, nil, nil,
		fmt.Sprintf("set -e; p=%s; git -c safe.directory=* -C \"$p\" ls-files --others --exclude-standard -z", shellQuote(repoPath)))
	if lsErr != nil {
		return nil, nil, nil, nil, "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("list untracked files for %s (%s)", repoPath, strings.TrimSpace(lsStderr)), lsErr)
	}
	rawLS := []byte(lsOut)
	if len(rawLS) > 0 {
		for _, entry := range bytes.Split(rawLS, []byte{0}) {
			if len(entry) > 0 {
				files = append(files, string(entry))
			}
		}
		if len(files) > 0 {
			tarOut, tarStderr, tErr := m.execInSlot(ctx, slotID, nil, rawLS,
				fmt.Sprintf("set -e; p=%s; tar -C \"$p\" --null -T - -cf -", shellQuote(repoPath)))
			if tErr != nil {
				return nil, nil, nil, nil, "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("archive untracked files for %s (%s)", repoPath, strings.TrimSpace(tarStderr)), tErr)
			}
			tarBytes = []byte(tarOut)
		}
	}

	return bundleBytes, patchBytes, tarBytes, files, branch, nil
}

func (m *Manager) execInSlot(ctx context.Context, slotID string, env []string, stdin []byte, script string) (string, string, error) {
	psOut, _, psErr := m.runner(
		ctx, "", nil, nil,
		"docker", "ps",
		"--filter", "label=agent-devcontainer.slot="+slotID,
		"--format", "{{.ID}}\t{{.Label \"agent-devcontainer.role\"}}",
	)
	containerID := ""
	if psErr == nil {
		containerID = pickNonGatewayContainerID(psOut)
	}

	if containerID != "" {
		args := []string{"exec"}
		if stdin != nil {
			args = append(args, "-i")
		}
		for _, kv := range env {
			args = append(args, "-e", kv)
		}
		args = append(args, containerID, "sh", "-c", script)
		return m.runner(ctx, "", nil, stdin, "docker", args...)
	}

	vol := m.workspaceVolumeFn(slotID)
	args := []string{"run", "--rm", "--network", "none"}
	if stdin != nil {
		args = append(args, "-i")
	}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	args = append(args, "-v", vol+":/workspaces", "--entrypoint", "/bin/sh", m.engineImage, "-c", script)
	return m.runner(ctx, "", nil, stdin, "docker", args...)
}

func readMeta(metaPath string) (*contracts.RescueMetadata, error) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("rescue metadata not found: %s", metaPath))
		}
		return nil, contracts.WrapError(contracts.ErrInternal, "read rescue metadata", err)
	}
	var meta contracts.RescueMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, contracts.WrapError(contracts.ErrArchiveInvalid, "parse rescue metadata", err)
	}
	return &meta, nil
}

func writeFileSync(filePath string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func writeMetaAtomic(metaPath string, meta *contracts.RescueMetadata) error {
	payload, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "marshal rescue metadata", err)
	}
	payload = append(payload, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(metaPath), ".meta-*")
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create temp rescue metadata", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return contracts.WrapError(contracts.ErrInternal, "chmod rescue metadata", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return contracts.WrapError(contracts.ErrInternal, "write rescue metadata", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return contracts.WrapError(contracts.ErrInternal, "sync rescue metadata", err)
	}
	if err := tmp.Close(); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "close rescue metadata", err)
	}
	if err := os.Rename(tmpPath, metaPath); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "rename rescue metadata", err)
	}
	if err := fsyncDir(filepath.Dir(metaPath)); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "fsync rescue metadata directory", err)
	}
	cleanup = false
	return nil
}

func validateArchiveID(id string) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid archive_id %q", id))
	}
	return nil
}

func sanitizeSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "slot"
	}
	return b.String()
}

func randHex4() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func pickNonGatewayContainerID(psOut string) string {
	for _, line := range strings.Split(strings.TrimSpace(psOut), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		parts := strings.SplitN(trimmed, "\t", 2)
		id := strings.TrimSpace(parts[0])
		role := ""
		if len(parts) == 2 {
			role = strings.TrimSpace(parts[1])
		}
		if id == "" || strings.EqualFold(role, "gateway") {
			continue
		}
		return id
	}
	return ""
}
