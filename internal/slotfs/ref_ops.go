package slotfs

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func validateRefInspectionRequest(req *contracts.SlotFSRequest) error {
	if strings.TrimSpace(req.Ref) == "" {
		req.Ref = ""
		return nil
	}
	switch req.Op {
	case contracts.FSOpRead, contracts.FSOpGlob, contracts.FSOpGrep, contracts.FSOpDiff:
	default:
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("ref is not supported for %s", req.Op))
	}
	if strings.TrimSpace(req.SlotID) != "@main" {
		return contracts.NewError(contracts.ErrInvalidArgument, "ref is only supported when slot_id is '@main'")
	}
	ref, err := contracts.ValidateGitBranchRef("ref", req.Ref)
	if err != nil {
		return err
	}
	req.Ref = ref
	return nil
}

func runRefInspectionOp(ctx context.Context, canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	switch req.Op {
	case contracts.FSOpRead:
		return opReadRef(ctx, canonRoot, req)
	case contracts.FSOpGlob:
		return opGlobRef(ctx, canonRoot, req)
	case contracts.FSOpGrep:
		return opGrepRef(ctx, canonRoot, req)
	case contracts.FSOpDiff:
		return opDiffRef(ctx, canonRoot, req)
	default:
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("ref is not supported for %s", req.Op))
	}
}

func runReadOnlyGit(ctx context.Context, dir string, args ...string) ([]byte, string, error) {
	fullArgs := append([]string{
		"-c", "safe.directory=*",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-C", dir,
	}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), strings.TrimSpace(errBuf.String()), err
}

func resolveRemoteBranchRef(ctx context.Context, canonRoot, ref string) (string, error) {
	fullRef := "refs/remotes/origin/" + ref
	if _, _, err := runReadOnlyGit(ctx, canonRoot, "rev-parse", "--verify", "--quiet", fullRef+"^{commit}"); err != nil {
		return "", contracts.NewError(contracts.ErrRefNotFound, fmt.Sprintf("remote branch %q not found on origin", ref))
	}
	return fullRef, nil
}

func normalizeOptionalRefSubpath(canonRoot, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	_, rel, err := resolveSafePath(canonRoot, trimmed)
	if err != nil {
		return "", err
	}
	return rel, nil
}

func opReadRef(ctx context.Context, canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required for read")
	}
	_, rel, err := resolveSafePath(canonRoot, req.Path)
	if err != nil {
		return nil, err
	}
	remoteRef, err := resolveRemoteBranchRef(ctx, canonRoot, req.Ref)
	if err != nil {
		return nil, err
	}
	data, _, err := runReadOnlyGit(ctx, canonRoot, "cat-file", "blob", remoteRef+":"+rel)
	if err != nil {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("file %q does not exist in ref %q", rel, req.Ref))
	}

	fullHash := sha256Hex(data)
	outText := string(data)
	if req.StartLine > 0 || req.EndLine > 0 {
		outText = sliceLines(outText, req.StartLine, req.EndLine)
	}
	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxBytes
	}
	truncated := false
	if int64(len(outText)) > maxB {
		outText = outText[:maxB]
		truncated = true
	}
	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      rel,
		Content:   outText,
		SHA256:    fullHash,
		SizeBytes: int64(len(data)),
		Truncated: truncated,
	}, nil
}

func opGlobRef(ctx context.Context, canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Pattern) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "pattern is required for glob")
	}
	baseRel, err := normalizeOptionalRefSubpath(canonRoot, req.Subdir)
	if err != nil {
		return nil, err
	}
	if hasHiddenMetadataSegment(baseRel) {
		return &contracts.SlotFSResponse{Target: req.SlotID}, nil
	}
	remoteRef, err := resolveRemoteBranchRef(ctx, canonRoot, req.Ref)
	if err != nil {
		return nil, err
	}
	args := []string{"ls-tree", "-r", "-z", "--name-only", remoteRef}
	if baseRel != "" {
		args = append(args, "--", baseRel)
	}
	out, stderr, err := runReadOnlyGit(ctx, canonRoot, args...)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git ls-tree failed: %s", stderr), err)
	}

	pattern := strings.TrimPrefix(path.Clean(strings.ReplaceAll(req.Pattern, "\\", "/")), "./")
	var matches []string
	truncated := false
	for _, rawEntry := range bytes.Split(out, []byte{0}) {
		fullRel := string(rawEntry)
		if fullRel == "" || hasHiddenMetadataSegment(fullRel) {
			continue
		}
		relFromWalk := fullRel
		if baseRel != "" {
			if fullRel == baseRel {
				relFromWalk = path.Base(fullRel)
			} else if strings.HasPrefix(fullRel, baseRel+"/") {
				relFromWalk = strings.TrimPrefix(fullRel, baseRel+"/")
			} else {
				continue
			}
		}
		if globMatch(pattern, relFromWalk) {
			matches = append(matches, fullRel)
			if len(matches) >= defaultMaxMatches {
				truncated = true
				break
			}
		}
	}
	sort.Strings(matches)
	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func opGrepRef(ctx context.Context, canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if req.Pattern == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "pattern is required for grep")
	}
	re, err := regexp.Compile(req.Pattern)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, "invalid grep regex pattern", err)
	}
	sub := req.Subdir
	if sub == "" {
		sub = req.Path
	}
	baseRel, err := normalizeOptionalRefSubpath(canonRoot, sub)
	if err != nil {
		return nil, err
	}
	if hasHiddenMetadataSegment(baseRel) {
		return &contracts.SlotFSResponse{Target: req.SlotID}, nil
	}
	remoteRef, err := resolveRemoteBranchRef(ctx, canonRoot, req.Ref)
	if err != nil {
		return nil, err
	}
	args := []string{"ls-tree", "-r", "-l", "-z", remoteRef}
	if baseRel != "" {
		args = append(args, "--", baseRel)
	}
	out, stderr, err := runReadOnlyGit(ctx, canonRoot, args...)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git ls-tree failed: %s", stderr), err)
	}

	type treeBlob struct {
		path string
		size int64
	}
	var blobs []treeBlob
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		fields := strings.Fields(string(rec[:tab]))
		if len(fields) < 4 || fields[1] != "blob" {
			continue
		}
		sz, parseErr := strconv.ParseInt(fields[3], 10, 64)
		if parseErr != nil || sz > defaultGrepMaxBytes {
			continue
		}
		rel := string(rec[tab+1:])
		if rel == "" || hasHiddenMetadataSegment(rel) {
			continue
		}
		blobs = append(blobs, treeBlob{path: rel, size: sz})
	}
	sort.Slice(blobs, func(i, j int) bool { return blobs[i].path < blobs[j].path })

	var matches []string
	truncated := false
	for _, blob := range blobs {
		data, _, readErr := runReadOnlyGit(ctx, canonRoot, "cat-file", "blob", remoteRef+":"+blob.path)
		if readErr != nil {
			continue
		}
		headLen := min(len(data), 512)
		if bytes.IndexByte(data[:headLen], 0) >= 0 {
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				matches = append(matches, fmt.Sprintf("%s:%d:%s", blob.path, lineNo, line))
				if len(matches) >= defaultMaxMatches {
					truncated = true
					break
				}
			}
		}
		if truncated {
			break
		}
	}
	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func opDiffRef(ctx context.Context, canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	baseRel, err := normalizeOptionalRefSubpath(canonRoot, req.Subdir)
	if err != nil {
		return nil, err
	}
	remoteRef, err := resolveRemoteBranchRef(ctx, canonRoot, req.Ref)
	if err != nil {
		return nil, err
	}
	args := []string{"diff", "--no-color", "--no-ext-diff", "HEAD..." + remoteRef}
	if baseRel != "" {
		args = append(args, "--", baseRel)
	}
	out, stderr, err := runReadOnlyGit(ctx, canonRoot, args...)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git diff failed in %s: %s", canonRoot, stderr), err)
	}

	diffText := string(out)
	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxBytes
	}
	truncated := false
	if int64(len(diffText)) > maxB {
		diffText = diffText[:maxB]
		truncated = true
	}
	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      req.Subdir,
		Diff:      diffText,
		Truncated: truncated,
	}, nil
}
