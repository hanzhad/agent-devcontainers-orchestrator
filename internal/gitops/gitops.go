package gitops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultGitHubAPIBase    = "https://api.github.com"
	defaultEngineImage      = "devcontainer-orchestrator:local"
	defaultSlotGHSourcePath = "/usr/local/bin/ado-gh"
	sshSubDir               = ".ssh"
)

var validRemoteUserRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

var tokenSanitizeRe = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|Authorization:\s*Basic\s+[A-Za-z0-9+/=]+)`)

// CommandRunner executes host git or docker CLI commands with optional dir, env, and stdin.
type CommandRunner func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (stdout, stderr string, err error)

// Config configures the GitOps Manager.
type Config struct {
	DockerExec        CommandRunner
	GitExec           CommandRunner
	HTTPClient        *http.Client
	GitHubAPIBase     string
	EngineImage       string
	SlotGHSourcePath  string
	WorkspaceVolumeFn func(slotID string) string
}

// Manager implements contracts.GitOps for slot repository cloning, inspection, warm reset, and delivery verification.
type Manager struct {
	dockerExec        CommandRunner
	gitExec           CommandRunner
	httpClient        *http.Client
	githubAPIBase     string
	engineImage       string
	slotGHSourcePath  string
	workspaceVolumeFn func(slotID string) string
}

// New constructs a GitOps Manager implementing contracts.GitOps.
func New(cfg Config) *Manager {
	dockerExec := cfg.DockerExec
	if dockerExec == nil {
		dockerExec = defaultRunner
	}
	gitExec := cfg.GitExec
	if gitExec == nil {
		gitExec = defaultRunner
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBase), "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPIBase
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
	ghSrc := strings.TrimSpace(cfg.SlotGHSourcePath)
	if ghSrc == "" {
		ghSrc = defaultSlotGHSourcePath
	}
	return &Manager{
		dockerExec:        dockerExec,
		gitExec:           gitExec,
		httpClient:        client,
		githubAPIBase:     apiBase,
		engineImage:       img,
		slotGHSourcePath:  ghSrc,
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

// SetupSlotRepos clones the main repository and customizations.codespaces.repositories into /workspaces/<name>
// inside the slot volume, marks ro vs rw repos, and configures per-project git identity and SSH signing.
func (m *Manager) SetupSlotRepos(
	ctx context.Context,
	slotID string,
	repoRoot string,
	additional []contracts.AdditionalRepoSpec,
	token string,
) ([]contracts.RepoStatus, error) {
	if strings.TrimSpace(slotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if strings.TrimSpace(repoRoot) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "repoRoot is required")
	}

	mainName := filepath.Base(filepath.Clean(repoRoot))
	if mainName == "" || mainName == "." || mainName == "/" {
		mainName = "workspace"
	}

	userName, userEmail := contracts.GitIdentityFromContext(ctx)
	envName, envEmail, err := readProjectIdentity(repoRoot)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(envName) != "" {
		userName = strings.TrimSpace(envName)
	}
	if strings.TrimSpace(envEmail) != "" {
		userEmail = strings.TrimSpace(envEmail)
	}

	hostEnv := []string{"GIT_TERMINAL_PROMPT=0"}

	if _, stderr, err := m.gitExec(ctx, repoRoot, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, contracts.WrapError(
			contracts.ErrInvalidState,
			fmt.Sprintf("host repository %s has no HEAD commit (%s)", repoRoot, strings.TrimSpace(stderr)),
			err,
		)
	}

	branchOut, _, _ := m.gitExec(ctx, repoRoot, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "symbolic-ref", "--short", "HEAD")
	mainBranch := strings.TrimSpace(branchOut)
	if mainBranch == "" {
		mainBranch = "main"
	}

	remoteOut, _, remoteErr := m.gitExec(ctx, repoRoot, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "remote", "get-url", "origin")
	originURL := ""
	if remoteErr == nil {
		originURL = stripURLCredentials(strings.TrimSpace(remoteOut))
	}

	bundleOut, stderr, err := m.gitExec(ctx, repoRoot, hostEnv, nil, "git", "-c", "safe.directory=*", "-c", "core.hooksPath=/dev/null", "bundle", "create", "-", "--all")
	if err != nil {
		return nil, contracts.WrapError(
			contracts.ErrInternal,
			fmt.Sprintf("create host git bundle (%s)", redactToken(strings.TrimSpace(stderr), token)),
			err,
		)
	}

	remoteUser := strings.TrimSpace(contracts.RemoteUserFromContext(ctx))
	if remoteUser == "" || !validRemoteUserRe.MatchString(remoteUser) {
		remoteUser = resolveProjectRemoteUser(ctx, repoRoot)
	}
	mainSlotPath := "/workspaces/" + mainName
	setupMainScript := buildMainCloneScript(slotID, mainSlotPath, mainName, mainBranch, originURL, userName, userEmail, remoteUser)
	if _, stderr, err := m.execInSlot(ctx, slotID, ephemeralTokenEnv(token), []byte(bundleOut), setupMainScript); err != nil {
		return nil, contracts.WrapError(
			contracts.ErrInternal,
			fmt.Sprintf("clone main repo into slot (%s)", redactToken(strings.TrimSpace(stderr), token)),
			err,
		)
	}

	statuses := make([]contracts.RepoStatus, 0, 1+len(additional))
	mainStatus, err := m.inspectSingleRepo(ctx, slotID, contracts.RepoStatus{
		Name:      mainName,
		Path:      mainSlotPath,
		Mode:      contracts.RepoModeRW,
		Branch:    mainBranch,
		HasRemote: originURL != "",
		RemoteURL: originURL,
	})
	if err != nil {
		return nil, err
	}
	statuses = append(statuses, mainStatus)

	for _, spec := range additional {
		repoName := strings.TrimSpace(spec.Name)
		if repoName == "" {
			parts := strings.Split(strings.TrimSuffix(spec.RepoSlug, ".git"), "/")
			repoName = parts[len(parts)-1]
		}
		repoPath := "/workspaces/" + repoName
		cloneURL := resolveRepoCloneURL(spec.RepoSlug)
		mode := spec.Mode
		if mode == "" {
			mode = contracts.RepoModeRO
		}

		subEnv := ephemeralTokenEnv(token)
		subScript := buildSubRepoCloneScript(slotID, repoPath, repoName, cloneURL, mode, userName, userEmail, remoteUser)
		if _, stderr, err := m.execInSlot(ctx, slotID, subEnv, nil, subScript); err != nil {
			return nil, contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("clone additional repo %s (%s)", spec.RepoSlug, redactToken(strings.TrimSpace(stderr), token)),
				err,
			)
		}

		subStatus, err := m.inspectSingleRepo(ctx, slotID, contracts.RepoStatus{
			Name:      repoName,
			Path:      repoPath,
			Mode:      mode,
			HasRemote: true,
			RemoteURL: stripURLCredentials(cloneURL),
		})
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, subStatus)
	}

	_ = m.InstallSlotGH(ctx, slotID)

	return statuses, nil
}

// InstallSlotGH installs the zero-secret ado-gh binary at /usr/local/bin/gh inside a running slot container.
func (m *Manager) InstallSlotGH(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" || m.slotGHSourcePath == "" {
		return nil
	}
	info, err := os.Stat(m.slotGHSourcePath)
	if err != nil || info.IsDir() {
		return nil
	}
	psOut, _, psErr := m.dockerExec(
		ctx, "", nil, nil,
		"docker", "ps",
		"--filter", "label=agent-devcontainer.slot="+slotID,
		"--format", "{{.ID}}\t{{.Label \"agent-devcontainer.role\"}}",
	)
	if psErr != nil {
		return nil
	}
	containerID := pickNonGatewayContainerID(psOut)
	if containerID == "" {
		return nil
	}
	raw, err := os.ReadFile(m.slotGHSourcePath)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "read ado-gh binary", err)
	}
	const installScript = "mkdir -p /usr/local/bin && cat > /usr/local/bin/gh.tmp && chmod 0755 /usr/local/bin/gh.tmp && mv -f /usr/local/bin/gh.tmp /usr/local/bin/gh"
	if _, stderr, err := m.dockerExec(ctx, "", nil, raw, "docker", "exec", "-u", "0", "-i", containerID, "sh", "-c", installScript); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("install /usr/local/bin/gh in slot %s (%s)", slotID, strings.TrimSpace(stderr)), err)
	}
	return nil
}

// InspectSlotRepos inspects branch, HEAD, dirty status, untracked count, stashes, ahead/behind, and remote URL.
func (m *Manager) InspectSlotRepos(ctx context.Context, slotID string, repos []contracts.RepoStatus, token string) ([]contracts.RepoStatus, error) {
	if strings.TrimSpace(slotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	remoteUser := sanitizedRemoteUser(contracts.RemoteUserFromContext(ctx))
	out := make([]contracts.RepoStatus, 0, len(repos))
	for _, repo := range repos {
		if token != "" && repo.HasRemote {
			fetchScript := fmt.Sprintf("git -c 'safe.directory=*' -C %s fetch origin --prune 2>/dev/null || true", shellQuote(repo.Path))
			fetchScript += "\n" + preserveGitDirOwnershipSnippet(repo.Path, remoteUser)
			_, _, _ = m.execInSlot(ctx, slotID, ephemeralTokenEnv(token), nil, fetchScript)
		}
		st, err := m.inspectSingleRepo(ctx, slotID, repo)
		if err != nil {
			return nil, redactErr(err, token)
		}
		out = append(out, st)
	}
	return out, nil
}

// ResetWarmSlot resets clean warm slot repositories to their default branch before reuse.
func (m *Manager) ResetWarmSlot(ctx context.Context, slotID string, repos []contracts.RepoStatus) error {
	if strings.TrimSpace(slotID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	remoteUser := sanitizedRemoteUser(contracts.RemoteUserFromContext(ctx))
	for _, repo := range repos {
		if repo.Mode == contracts.RepoModeRO {
			continue
		}
		script := fmt.Sprintf(`set -e
p=%s
git -c safe.directory=* -C "$p" reset --hard HEAD >/dev/null
git -c safe.directory=* -C "$p" clean -fd >/dev/null
if git -c safe.directory=* -C "$p" remote get-url origin >/dev/null 2>&1; then
  git -c safe.directory=* -C "$p" fetch origin --prune >/dev/null
  def=$(git -c safe.directory=* -C "$p" symbolic-ref --short refs/remotes/origin/HEAD 2>/dev/null | sed 's|^origin/||')
  if [ -z "$def" ]; then
    if git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/remotes/origin/main; then def=main; else def=master; fi
  fi
  git -c safe.directory=* -C "$p" checkout -B "$def" "origin/$def" >/dev/null
else
  if git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/heads/main; then
    git -c safe.directory=* -C "$p" checkout main >/dev/null
  elif git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/heads/master; then
    git -c safe.directory=* -C "$p" checkout master >/dev/null
  fi
  git -c safe.directory=* -C "$p" reset --hard HEAD >/dev/null
fi`, shellQuote(repo.Path))
		if ownSnippet := preserveRepoOwnershipSnippet(repo.Path, remoteUser); ownSnippet != "" {
			script += "\n" + ownSnippet
		}

		if _, stderr, err := m.execInSlot(ctx, slotID, []string{"GIT_TERMINAL_PROMPT=0"}, nil, script); err != nil {
			return contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("reset warm slot repo %s (%s)", repo.Name, strings.TrimSpace(stderr)),
				err,
			)
		}
	}
	return nil
}

// VerifyDelivered verifies every rw repository has zero uncommitted, untracked, stash, or undelivered changes.
func (m *Manager) VerifyDelivered(ctx context.Context, slotID string, repos []contracts.RepoStatus, token string) (bool, []contracts.RepoStatus, error) {
	if strings.TrimSpace(slotID) == "" {
		return false, nil, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}

	allDelivered := true
	updated := make([]contracts.RepoStatus, 0, len(repos))

	for _, repo := range repos {
		if repo.Mode == contracts.RepoModeRO {
			repo.Delivered = true
			updated = append(updated, repo)
			continue
		}

		st, err := m.inspectSingleRepo(ctx, slotID, repo)
		if err != nil {
			return false, nil, redactErr(err, token)
		}

		if st.Dirty || st.Untracked > 0 {
			st.Delivered = false
			allDelivered = false
			updated = append(updated, st)
			continue
		}

		if !st.HasRemote {
			cleanLocal, err := m.isPureLocalRepoDelivered(ctx, slotID, st)
			if err != nil {
				return false, nil, err
			}
			st.Delivered = cleanLocal
			if !st.Delivered {
				allDelivered = false
			}
			updated = append(updated, st)
			continue
		}

		delivered, err := m.checkRemoteDelivery(ctx, slotID, st, token)
		if err != nil {
			return false, nil, redactErr(err, token)
		}
		st.Delivered = delivered
		if !st.Delivered {
			allDelivered = false
		}
		updated = append(updated, st)
	}

	return allDelivered, updated, nil
}

func (m *Manager) isPureLocalRepoDelivered(ctx context.Context, slotID string, st contracts.RepoStatus) (bool, error) {
	if st.Branch != "main" && st.Branch != "master" {
		return false, nil
	}
	script := fmt.Sprintf(`p=%s
count=$(git -c safe.directory=* -C "$p" rev-list --count HEAD 2>/dev/null || echo 0)
branches=$(git -c safe.directory=* -C "$p" for-each-ref --format='%%(refname:short)' refs/heads | wc -l | tr -d ' ')
echo "${count}|${branches}"`, shellQuote(st.Path))
	stdout, stderr, err := m.execInSlot(ctx, slotID, nil, nil, script)
	if err != nil {
		return false, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("inspect local repo %s (%s)", st.Name, strings.TrimSpace(stderr)), err)
	}
	parts := strings.Split(strings.TrimSpace(stdout), "|")
	if len(parts) != 2 {
		return false, nil
	}
	commits, _ := strconv.Atoi(parts[0])
	branches, _ := strconv.Atoi(parts[1])
	return commits <= 1 && branches <= 1, nil
}

func (m *Manager) checkRemoteDelivery(ctx context.Context, slotID string, st contracts.RepoStatus, token string) (bool, error) {
	env := ephemeralTokenEnv(token)
	remoteUser := sanitizedRemoteUser(contracts.RemoteUserFromContext(ctx))
	script := fmt.Sprintf(`p=%s
git -c safe.directory=* -C "$p" fetch origin --prune >/dev/null 2>&1 || true
%s
def=$(git -c safe.directory=* -C "$p" symbolic-ref --short refs/remotes/origin/HEAD 2>/dev/null | sed 's|^origin/||')
if [ -z "$def" ]; then
  if git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/remotes/origin/main; then
    def=main
  elif git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/remotes/origin/master; then
    def=master
  fi
fi
cur=$(git -c safe.directory=* -C "$p" rev-parse --abbrev-ref HEAD 2>/dev/null || echo "")

if [ -n "$def" ] && git -c safe.directory=* -C "$p" merge-base --is-ancestor HEAD "origin/$def" 2>/dev/null; then
  echo "DELIVERED:ancestor_default"
  exit 0
fi
if [ -n "$cur" ] && [ "$cur" != "HEAD" ] && git -c safe.directory=* -C "$p" show-ref --verify --quiet "refs/remotes/origin/$cur"; then
  if git -c safe.directory=* -C "$p" merge-base --is-ancestor HEAD "origin/$cur" 2>/dev/null; then
    echo "DELIVERED:ancestor_branch"
    exit 0
  fi
fi

if [ -n "$def" ] && git -c safe.directory=* -C "$p" show-ref --verify --quiet "refs/remotes/origin/$def"; then
  cherry_out=$(git -c safe.directory=* -C "$p" cherry "origin/$def" HEAD 2>/dev/null || echo "+")
  if [ -z "$cherry_out" ] || ! echo "$cherry_out" | grep -q '^+'; then
    echo "DELIVERED:cherry"
    exit 0
  fi

  def_tree=$(git -c safe.directory=* -C "$p" rev-parse "origin/$def^{tree}" 2>/dev/null || echo "")
  merge_tree=$(git -c safe.directory=* -C "$p" merge-tree --write-tree "origin/$def" HEAD 2>/dev/null | head -n1 || echo "")
  if [ -n "$def_tree" ] && [ "$merge_tree" = "$def_tree" ]; then
    echo "DELIVERED:merge_tree"
    exit 0
  fi
fi

echo "UNDELIVERED"`, shellQuote(st.Path), preserveGitDirOwnershipSnippet(st.Path, remoteUser))

	stdout, stderr, err := m.execInSlot(ctx, slotID, env, nil, script)
	if err != nil {
		return false, contracts.WrapError(
			contracts.ErrInternal,
			fmt.Sprintf("check remote delivery for %s (%s)", st.Name, redactToken(strings.TrimSpace(stderr), token)),
			err,
		)
	}
	if strings.HasPrefix(strings.TrimSpace(stdout), "DELIVERED:") {
		return true, nil
	}

	if st.HeadSHA != "" && st.RemoteURL != "" {
		if owner, repo, ok := parseGitHubOwnerRepo(st.RemoteURL); ok {
			merged, apiErr := m.checkGitHubMergedPR(ctx, owner, repo, st.HeadSHA, st.Branch, token)
			if apiErr == nil && merged {
				return true, nil
			}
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

func (m *Manager) inspectSingleRepo(ctx context.Context, slotID string, repo contracts.RepoStatus) (contracts.RepoStatus, error) {
	script := fmt.Sprintf(`p=%s
branch=$(git -c safe.directory=* -C "$p" rev-parse --abbrev-ref HEAD 2>/dev/null || echo "")
head=$(git -c safe.directory=* -C "$p" rev-parse HEAD 2>/dev/null || echo "")
remote=$(git -c safe.directory=* -C "$p" config --get remote.origin.url 2>/dev/null || git -c safe.directory=* -C "$p" remote get-url origin 2>/dev/null || echo "")
stash_cnt=$(git -c safe.directory=* -C "$p" stash list 2>/dev/null | wc -l | tr -d ' ')
ab="0 0"
if [ -n "$remote" ]; then
  ref="origin/$branch"
  if ! git -c safe.directory=* -C "$p" show-ref --verify --quiet "refs/remotes/$ref"; then
    def=$(git -c safe.directory=* -C "$p" symbolic-ref --short refs/remotes/origin/HEAD 2>/dev/null | sed 's|^origin/||')
    if [ -z "$def" ]; then
      if git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/remotes/origin/main; then
        def=main
      elif git -c safe.directory=* -C "$p" show-ref --verify --quiet refs/remotes/origin/master; then
        def=master
      fi
    fi
    if [ -n "$def" ]; then ref="origin/$def"; fi
  fi
  if git -c safe.directory=* -C "$p" show-ref --verify --quiet "refs/remotes/$ref"; then
    ab=$(git -c safe.directory=* -C "$p" rev-list --left-right --count "HEAD...$ref" 2>/dev/null || echo "0 0")
  fi
fi
echo "BRANCH:$branch"
echo "HEAD:$head"
echo "REMOTE:$remote"
echo "STASH:$stash_cnt"
echo "AB:$ab"
echo "STATUS_START"
git -c safe.directory=* -C "$p" status --porcelain 2>/dev/null || true`, shellQuote(repo.Path))

	stdout, stderr, err := m.execInSlot(ctx, slotID, []string{"GIT_TERMINAL_PROMPT=0"}, nil, script)
	if err != nil {
		return repo, contracts.WrapError(
			contracts.ErrInternal,
			fmt.Sprintf("inspect slot repo %s (%s)", repo.Path, strings.TrimSpace(stderr)),
			err,
		)
	}

	out := repo
	out.Dirty = false
	out.Untracked = 0
	out.Ahead = 0
	out.Behind = 0

	inStatus := false
	scanner := bufio.NewScanner(strings.NewReader(stdout))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "STATUS_START" {
			inStatus = true
			continue
		}
		if inStatus {
			if strings.TrimSpace(line) == "" {
				continue
			}
			out.Dirty = true
			if strings.HasPrefix(line, "??") {
				out.Untracked++
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "BRANCH:"):
			out.Branch = strings.TrimSpace(strings.TrimPrefix(line, "BRANCH:"))
		case strings.HasPrefix(line, "HEAD:"):
			out.HeadSHA = strings.TrimSpace(strings.TrimPrefix(line, "HEAD:"))
		case strings.HasPrefix(line, "REMOTE:"):
			rem := strings.TrimSpace(strings.TrimPrefix(line, "REMOTE:"))
			out.HasRemote = rem != ""
			out.RemoteURL = stripURLCredentials(rem)
		case strings.HasPrefix(line, "STASH:"):
			cnt, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "STASH:")))
			if cnt > 0 {
				out.Dirty = true
			}
		case strings.HasPrefix(line, "AB:"):
			fields := strings.Fields(strings.TrimPrefix(line, "AB:"))
			if len(fields) == 2 {
				out.Ahead, _ = strconv.Atoi(fields[0])
				out.Behind, _ = strconv.Atoi(fields[1])
			}
		}
	}
	return out, nil
}

func (m *Manager) execInSlot(ctx context.Context, slotID string, env []string, stdin []byte, script string) (string, string, error) {
	psOut, _, psErr := m.dockerExec(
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
		args := []string{"exec", "-w", "/"}
		if stdin != nil {
			args = append(args, "-i")
		}
		for _, kv := range env {
			args = append(args, "-e", kv)
		}
		args = append(args, containerID, "sh", "-c", script)
		return m.dockerExec(ctx, "", nil, stdin, "docker", args...)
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
	return m.dockerExec(ctx, "", nil, stdin, "docker", args...)
}

func readProjectIdentity(repoRoot string) (string, string, error) {
	agentEnvPath := filepath.Join(repoRoot, ".devcontainer", "agent-devcontainer", "agent.env")
	info, err := os.Stat(agentEnvPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", nil
		}
		return "", "", contracts.WrapError(contracts.ErrAuthFailed, "stat agent.env", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return "", "", contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("agent.env permissions %#o are too permissive; 0600 required", info.Mode().Perm()),
		).WithLocation(agentEnvPath, 0, "permissions")
	}
	raw, err := os.ReadFile(agentEnvPath)
	if err != nil {
		return "", "", contracts.WrapError(contracts.ErrAuthFailed, "read agent.env", err)
	}
	var name, email string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "GIT_USER_NAME":
			name = v
		case "GIT_USER_EMAIL":
			email = v
		}
	}
	return name, email, nil
}

func resolveProjectRemoteUser(ctx context.Context, repoRoot string) string {
	disc, err := config.NewLoader().Discover(ctx, repoRoot, "")
	if err != nil || disc == nil || disc.Merged == nil {
		return ""
	}
	u := strings.TrimSpace(disc.Merged.RemoteUser)
	if u == "" {
		u = strings.TrimSpace(disc.Merged.ContainerUser)
	}
	if u != "" && validRemoteUserRe.MatchString(u) {
		return u
	}
	return ""
}

func buildMainCloneScript(slotID, slotPath, repoName, branch, originURL, userName, userEmail, remoteUser string) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString("cd /\n")
	b.WriteString("mkdir -p /workspaces /workspaces/.ado-repos\n")
	b.WriteString("cat > /tmp/.ado_main.bundle\n")
	b.WriteString(fmt.Sprintf("rm -rf %s\n", shellQuote(slotPath)))
	b.WriteString(fmt.Sprintf("git clone /tmp/.ado_main.bundle %s >/dev/null\n", shellQuote(slotPath)))
	b.WriteString("rm -f /tmp/.ado_main.bundle\n")
	b.WriteString(fmt.Sprintf("git -C %s checkout %s >/dev/null 2>&1 || true\n", shellQuote(slotPath), shellQuote(branch)))
	if originURL != "" {
		b.WriteString(fmt.Sprintf("git -C %s remote set-url origin %s\n", shellQuote(slotPath), shellQuote(originURL)))
		// Best-effort freshness sync from origin without modifying the host checkout.
		b.WriteString(fmt.Sprintf(
			"if git -c safe.directory=* -C %s fetch origin --prune >/dev/null 2>&1; then\n"+
				"  if git -c safe.directory=* -C %s show-ref --verify --quiet %s; then\n"+
				"    if git -c safe.directory=* -C %s merge-base --is-ancestor HEAD %s 2>/dev/null; then\n"+
				"      git -c safe.directory=* -C %s merge --ff-only %s >/dev/null 2>&1 || true\n"+
				"    fi\n"+
				"  fi\n"+
				"fi\n",
			shellQuote(slotPath),
			shellQuote(slotPath),
			shellQuote("refs/remotes/origin/"+branch),
			shellQuote(slotPath),
			shellQuote("origin/"+branch),
			shellQuote(slotPath),
			shellQuote("origin/"+branch),
		))
		writeGitHubGatewayConfig(&b, slotID, slotPath, originURL)
	} else {
		b.WriteString(fmt.Sprintf("git -C %s remote remove origin 2>/dev/null || true\n", shellQuote(slotPath)))
	}
	writeGitIdentityAndSigning(&b, slotPath, userName, userEmail, remoteUser)
	b.WriteString(fmt.Sprintf("printf 'rw\\n' > /workspaces/.ado-repos/%s\n", shellQuote(repoName)))
	return b.String()
}

func buildSubRepoCloneScript(slotID, slotPath, repoName, cloneURL string, mode contracts.RepoMode, userName, userEmail, remoteUser string) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString("cd /\n")
	b.WriteString("mkdir -p /workspaces /workspaces/.ado-repos\n")
	b.WriteString(fmt.Sprintf("rm -rf %s\n", shellQuote(slotPath)))
	b.WriteString(fmt.Sprintf("git clone %s %s >/dev/null\n", shellQuote(cloneURL), shellQuote(slotPath)))
	writeGitHubGatewayConfig(&b, slotID, slotPath, cloneURL)
	if mode == contracts.RepoModeRO {
		b.WriteString(fmt.Sprintf("git -C %s config remote.origin.pushurl no_push\n", shellQuote(slotPath)))
		b.WriteString(fmt.Sprintf("find %s -maxdepth 1 -mindepth 1 -not -name .git -exec chmod -R a-w {} +\n", shellQuote(slotPath)))
		writeSlotOwnership(&b, slotPath, remoteUser)
		b.WriteString(fmt.Sprintf("printf 'ro\\n' > /workspaces/.ado-repos/%s\n", shellQuote(repoName)))
	} else {
		writeGitIdentityAndSigning(&b, slotPath, userName, userEmail, remoteUser)
		b.WriteString(fmt.Sprintf("printf 'rw\\n' > /workspaces/.ado-repos/%s\n", shellQuote(repoName)))
	}
	return b.String()
}

func writeGitHubGatewayConfig(b *strings.Builder, slotID, slotPath, remoteURL string) {
	if strings.TrimSpace(slotID) == "" || !isGitHubHTTPSURL(remoteURL) {
		return
	}
	gwBase := "http://gateway-" + strings.TrimSpace(slotID) + ":3129"
	b.WriteString(fmt.Sprintf("git -C %s config %s %s\n",
		shellQuote(slotPath),
		shellQuote("url."+gwBase+"/github/.insteadOf"),
		shellQuote("https://github.com/"),
	))
	b.WriteString(fmt.Sprintf("git -C %s config %s ''\n",
		shellQuote(slotPath),
		shellQuote("http."+gwBase+".proxy"),
	))
}

func writeSlotOwnership(b *strings.Builder, slotPath, remoteUser string) {
	if remoteUser != "" && remoteUser != "root" {
		b.WriteString(fmt.Sprintf(`if [ "$(id -u)" = "0" ]; then chown -R %s %s 2>/dev/null || true; fi`+"\n", shellQuote(remoteUser), shellQuote(slotPath)))
	}
}

func sanitizedRemoteUser(raw string) string {
	u := strings.TrimSpace(raw)
	if u != "" && validRemoteUserRe.MatchString(u) {
		return u
	}
	return ""
}

func preserveGitDirOwnershipSnippet(repoPath, remoteUser string) string {
	gitDir := repoPath + "/.git"
	if remoteUser != "" && remoteUser != "root" {
		return fmt.Sprintf(`if [ "$(id -u)" = "0" ]; then chown -R %s %s 2>/dev/null || true; fi`, shellQuote(remoteUser), shellQuote(gitDir))
	}
	return fmt.Sprintf(`if [ "$(id -u)" = "0" ]; then owner=$(stat -c '%%u:%%g' %s 2>/dev/null || true); if [ -n "$owner" ] && [ "$owner" != "0:0" ]; then chown -R "$owner" %s 2>/dev/null || true; fi; fi`, shellQuote(repoPath), shellQuote(gitDir))
}

func preserveRepoOwnershipSnippet(repoPath, remoteUser string) string {
	if remoteUser != "" && remoteUser != "root" {
		return fmt.Sprintf(`if [ "$(id -u)" = "0" ]; then chown -R %s %s 2>/dev/null || true; fi`, shellQuote(remoteUser), shellQuote(repoPath))
	}
	return fmt.Sprintf(`if [ "$(id -u)" = "0" ]; then owner=$(stat -c '%%u:%%g' %s 2>/dev/null || true); if [ -n "$owner" ] && [ "$owner" != "0:0" ]; then chown -R "$owner" %s 2>/dev/null || true; fi; fi`, shellQuote(repoPath), shellQuote(repoPath))
}

func isGitHubHTTPSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Hostname(), "github.com")
}

// ParseGitHubOwnerRepo extracts (owner, repo) from a GitHub HTTPS or SSH remote URL.
func ParseGitHubOwnerRepo(remoteURL string) (owner, repo string, ok bool) {
	return parseGitHubOwnerRepo(remoteURL)
}

func writeGitIdentityAndSigning(b *strings.Builder, slotPath, userName, userEmail, remoteUser string) {
	if userName != "" {
		b.WriteString(fmt.Sprintf("git -C %s config user.name %s\n", shellQuote(slotPath), shellQuote(userName)))
	}
	if userEmail != "" {
		b.WriteString(fmt.Sprintf("git -C %s config user.email %s\n", shellQuote(slotPath), shellQuote(userEmail)))
	}
	b.WriteString(fmt.Sprintf("git -C %s config gpg.format ssh\n", shellQuote(slotPath)))
	b.WriteString(fmt.Sprintf("git -C %s config commit.gpgsign true\n", shellQuote(slotPath)))
	signingKey := fmt.Sprintf(`"$HOME/%s/container_signing"`, sshSubDir)
	if remoteUser == "root" {
		signingKey = shellQuote("/root/" + sshSubDir + "/container_signing")
	} else if remoteUser != "" {
		signingKey = shellQuote("/home/" + remoteUser + "/" + sshSubDir + "/container_signing")
	}
	b.WriteString(fmt.Sprintf("git -C %s config user.signingkey %s\n", shellQuote(slotPath), signingKey))
	if remoteUser != "" && remoteUser != "root" {
		b.WriteString(fmt.Sprintf(`if [ "$(id -u)" = "0" ]; then chown -R %s %s 2>/dev/null || true; fi`+"\n", shellQuote(remoteUser), shellQuote(slotPath)))
	}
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

func resolveRepoCloneURL(slug string) string {
	trimmed := strings.TrimSpace(slug)
	if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "ssh://") || strings.HasPrefix(trimmed, "file://") || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "git@") {
		return trimmed
	}
	trimmed = strings.TrimSuffix(trimmed, ".git")
	return "https://github.com/" + trimmed + ".git"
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

func stripURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

func redactToken(text, token string) string {
	out := text
	if len(token) >= 4 {
		out = strings.ReplaceAll(out, token, "[REDACTED]")
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		out = strings.ReplaceAll(out, basic, "[REDACTED]")
	}
	return tokenSanitizeRe.ReplaceAllString(out, "[REDACTED]")
}

func redactErr(err error, token string) error {
	if err == nil {
		return nil
	}
	if ee, ok := contracts.AsEngineError(err); ok {
		return contracts.NewError(ee.Code, redactToken(ee.Message, token)).WithHint(ee.Hint)
	}
	return contracts.NewError(contracts.ErrInternal, redactToken(err.Error(), token))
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
