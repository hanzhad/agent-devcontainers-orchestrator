package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type parsedCommitObj struct {
	tree, message string
	parents       []string
}
type refSync struct {
	branch, remoteTrackingRef, deleteTrackingRef, localRefName, localOldSHA, signedNewSHA string
	shouldSyncLocalRef                                                                    bool
}
type remoteADOSession struct {
	cli                                                           *CLI
	remoteName, gatewayBase, smartHTTPURL, apiRepoBase            string
	hasNamedRemote, optForce                                      bool
	casExpected, listedRemoteOID, uploadedBlobs, rewrittenCommits map[string]string
	remoteCommitExists                                            map[string]bool
	commitObjCache                                                map[string]parsedCommitObj
	pendingSyncs                                                  []refSync
}

func escapeGitRefPath(branch string) (string, error) {
	if branch == "" || strings.Contains(branch, "..") || strings.Contains(branch, "\\") ||
		strings.IndexFunc(branch, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", fmt.Errorf("invalid branch name %q", branch)
	}
	parts := strings.Split(branch, "/")
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.HasSuffix(seg, ".lock") {
			return "", fmt.Errorf("invalid branch segment in %q", branch)
		}
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/"), nil
}

func parseGatewayRemoteURL(raw string) (gatewayBase, owner, repo, smartHTTPURL, apiRepoBase string, err error) {
	cleaned := strings.TrimSpace(raw)
	if len(cleaned) >= 5 && strings.EqualFold(cleaned[:5], "ado::") {
		cleaned = strings.TrimSpace(cleaned[5:])
	}
	u, parseErr := url.Parse(cleaned)
	if cleaned == "" || parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", "", "", "", fmt.Errorf("invalid gateway remote URL %q", raw)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "github" {
		return "", "", "", "", "", fmt.Errorf("expected /github/<owner>/<repo> path in %q", raw)
	}
	owner, repo = strings.TrimSpace(parts[1]), strings.TrimSuffix(strings.TrimSpace(parts[2]), ".git")
	if owner == "" || repo == "" || owner == "." || owner == ".." || repo == "." || repo == ".." || strings.ContainsAny(owner+repo, `\`) {
		return "", "", "", "", "", fmt.Errorf("invalid owner/repo in %q", raw)
	}
	gatewayBase = u.Scheme + "://" + u.Host
	return gatewayBase, owner, repo, gatewayBase + "/github/" + owner + "/" + repo + ".git", gatewayBase + "/api/repos/" + owner + "/" + repo, nil
}

func (s *remoteADOSession) runGitTransport(subArgs ...string) (string, error) {
	return s.cli.runGit(append([]string{"-c", "http." + s.gatewayBase + ".proxy=", "-c", "protocol.ado.allow=never"}, subArgs...)...)
}

func (s *remoteADOSession) doRepoAPI(method, subPath string, reqBody any) (string, int, error) {
	st, respBytes, err := s.cli.doAPIRequest(method, s.apiRepoBase+subPath, reqBody, nil)
	if err == nil && st >= 400 {
		err = formatAPIError(st, respBytes)
	}
	if err != nil {
		return "", st, err
	}
	var p struct {
		SHA    string
		Object struct{ SHA string }
	}
	if len(respBytes) > 0 && json.Unmarshal(respBytes, &p) != nil {
		return "", st, fmt.Errorf("decode API response")
	}
	if p.SHA != "" {
		return strings.TrimSpace(p.SHA), st, nil
	}
	return strings.TrimSpace(p.Object.SHA), st, nil
}

func (c *CLI) runGitRemoteADO(args []string) int {
	fail := func(err error) int { fmt.Fprintf(c.Stderr, "git-remote-ado: %v\n", err); return 1 }
	if len(args) < 1 || len(args) > 2 {
		return fail(fmt.Errorf("usage: git-remote-ado <remote> [<url>]"))
	}
	remoteName := strings.TrimSpace(args[0])
	gwBase, _, _, smartURL, apiBase, err := parseGatewayRemoteURL(args[len(args)-1])
	if err != nil {
		return fail(err)
	}
	remoteHasADO := len(remoteName) >= 5 && strings.EqualFold(remoteName[:5], "ado::")
	s := &remoteADOSession{cli: c, remoteName: remoteName, gatewayBase: gwBase, smartHTTPURL: smartURL, apiRepoBase: apiBase}
	s.hasNamedRemote = remoteName != "" && !remoteHasADO && !strings.Contains(remoteName, "://") && !strings.Contains(remoteName, "/")
	s.casExpected, s.listedRemoteOID, s.uploadedBlobs, s.rewrittenCommits = map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	s.remoteCommitExists, s.commitObjCache = map[string]bool{}, map[string]parsedCommitObj{}
	sc := bufio.NewScanner(c.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	readBatch := func(firstLine, prefix string) ([]string, error) {
		items := []string{strings.TrimSpace(strings.TrimPrefix(firstLine, prefix))}
		for sc.Scan() {
			if l := strings.TrimRight(sc.Text(), "\r"); l == "" {
				return items, nil
			} else if !strings.HasPrefix(l, prefix) {
				return nil, fmt.Errorf("unexpected line %q inside %sbatch", l, prefix)
			} else {
				items = append(items, strings.TrimSpace(strings.TrimPrefix(l, prefix)))
			}
		}
		return items, sc.Err()
	}
	emit := func(line string) { _, _ = io.WriteString(c.Stdout, line+"\n") }

	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			break
		}
		switch {
		case line == "capabilities":
			emit("option\npush\nfetch\n")
		case strings.HasPrefix(line, "option "):
			switch k, v, ok := strings.Cut(strings.TrimPrefix(line, "option "), " "); {
			case !ok:
				emit("unsupported")
			case k == "verbosity" || k == "progress":
				emit("ok")
			case k == "force" && (v == "true" || v == "false"):
				s.optForce = (v == "true")
				emit("ok")
			case k == "force":
				emit("error invalid force option")
			case k == "cas":
				ref, oid, has := strings.Cut(v, ":")
				if !has {
					ref, oid = v, ""
				} else if oid = strings.TrimSpace(oid); len(oid) >= 40 && strings.Trim(oid, "0") == "" {
					oid = ""
				}
				s.casExpected[ref] = oid
				emit("ok")
			default:
				emit("unsupported")
			}
		case line == "list" || strings.HasPrefix(line, "list "):
			out, lErr := s.runGitTransport("ls-remote", "--symref", s.smartHTTPURL)
			if lErr != nil {
				return fail(lErr)
			}
			symrefSeen := map[string]bool{}
			for _, rawLine := range strings.Split(out, "\n") {
				if after, isSym := strings.CutPrefix(strings.TrimSpace(rawLine), "ref: "); isSym {
					if f := strings.Fields(after); len(f) >= 2 {
						symrefSeen[f[1]] = true
						fmt.Fprintf(c.Stdout, "@%s %s\n", f[0], f[1])
					}
				} else if f := strings.Fields(rawLine); len(f) >= 2 {
					if !strings.HasSuffix(f[1], "^{}") {
						s.listedRemoteOID[f[1]] = f[0]
					}
					if !symrefSeen[f[1]] {
						fmt.Fprintf(c.Stdout, "%s %s\n", f[0], f[1])
					}
				}
			}
			emit("")
		case strings.HasPrefix(line, "fetch "):
			batch, bErr := readBatch(line, "fetch ")
			if bErr != nil {
				return fail(bErr)
			}
			seen, unique := map[string]bool{}, []string(nil)
			for _, item := range batch {
				if f := strings.Fields(item); len(f) > 0 && !seen[f[0]] {
					seen[f[0]], unique = true, append(unique, f[0])
				}
			}
			if len(unique) > 0 {
				if _, fErr := s.runGitTransport(append([]string{"fetch", "--no-tags", "--no-write-fetch-head", s.smartHTTPURL}, unique...)...); fErr != nil {
					return fail(fErr)
				}
			}
			emit("")
		case strings.HasPrefix(line, "push "):
			batch, bErr := readBatch(line, "push ")
			if bErr != nil {
				return fail(bErr)
			}
			for _, spec := range batch {
				if dst, pErr := s.pushOneSpec(spec); pErr != nil {
					fmt.Fprintf(c.Stdout, "error %s %s\n", dst, strings.ReplaceAll(strings.TrimSpace(pErr.Error()), "\n", " "))
				} else {
					fmt.Fprintf(c.Stdout, "ok %s\n", dst)
				}
			}
			emit("")
		default:
			return fail(fmt.Errorf("unknown command %q", line))
		}
	}
	if err := sc.Err(); err != nil {
		return fail(err)
	}
	seenSpec, fArgs := map[string]bool{}, []string{"fetch", "--no-tags", "--no-write-fetch-head", s.smartHTTPURL}
	for _, item := range s.pendingSyncs {
		if item.deleteTrackingRef != "" {
			if _, dErr := c.runGitBytes("update-ref", "-d", item.deleteTrackingRef); dErr != nil {
				return fail(dErr)
			}
		} else if spec := "+refs/heads/" + item.branch + ":" + item.remoteTrackingRef; item.remoteTrackingRef != "" && !seenSpec[spec] {
			seenSpec[spec], fArgs = true, append(fArgs, spec)
		} else if rSpec := "refs/heads/" + item.branch; item.remoteTrackingRef == "" && item.shouldSyncLocalRef && item.signedNewSHA != item.localOldSHA && !seenSpec[rSpec] {
			seenSpec[rSpec], fArgs = true, append(fArgs, rSpec)
		}
	}
	if len(fArgs) > 4 {
		if _, fErr := s.runGitTransport(fArgs...); fErr != nil {
			return fail(fErr)
		}
	}
	for _, item := range s.pendingSyncs {
		if !item.shouldSyncLocalRef || item.signedNewSHA == "" || item.signedNewSHA == item.localOldSHA {
			continue
		}
		uArgs := []string{"update-ref", "-m", "ado: sync verified commit", item.localRefName, item.signedNewSHA, item.localOldSHA}
		if item.localRefName == "HEAD" {
			uArgs = []string{"update-ref", "--no-deref", "-m", "ado: sync verified commit", "HEAD", item.signedNewSHA, item.localOldSHA}
		} else if !strings.HasPrefix(item.localRefName, "refs/heads/") {
			continue
		}
		if _, uErr := c.runGitBytes(uArgs...); uErr != nil {
			return fail(uErr)
		}
	}
	return 0
}

func (s *remoteADOSession) checkRemoteCommitExists(sha string) (bool, error) {
	if exists, cached := s.remoteCommitExists[sha]; cached {
		return exists, nil
	}
	_, st, err := s.doRepoAPI(http.MethodGet, "/git/commits/"+sha, nil)
	if st == http.StatusOK || st == http.StatusNotFound || st == http.StatusUnprocessableEntity {
		s.remoteCommitExists[sha] = (st == http.StatusOK)
		return st == http.StatusOK, nil
	}
	return false, err
}

func (s *remoteADOSession) readCommitObject(sha string) (parsedCommitObj, error) {
	if c, ok := s.commitObjCache[sha]; ok {
		return c, nil
	}
	raw, err := s.cli.runGitBytes("cat-file", "commit", sha)
	hdr, msg, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		hdr, msg = bytes.TrimSuffix(raw, []byte("\n")), nil
	}
	p := parsedCommitObj{message: string(msg)}
	for _, l := range strings.Split(string(hdr), "\n") {
		if v, ok := strings.CutPrefix(l, "tree "); ok {
			p.tree = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(l, "parent "); ok {
			p.parents = append(p.parents, strings.TrimSpace(v))
		}
	}
	if err == nil && p.tree == "" {
		err = fmt.Errorf("commit %s missing tree header", sha)
	}
	if err == nil {
		s.commitObjCache[sha] = p
	}
	return p, err
}

func (s *remoteADOSession) pushOneSpec(spec string) (string, error) {
	plusPrefix := strings.HasPrefix(spec, "+")
	src, dst, hasColon := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
	if !hasColon || dst == "" {
		return spec, fmt.Errorf("invalid push refspec %q", spec)
	}
	branch, isHead := strings.CutPrefix(dst, "refs/heads/")
	escapedBranch, err := escapeGitRefPath(branch)
	if !isHead || err != nil {
		return dst, fmt.Errorf("app mode supports pushing refs/heads/* only")
	}
	headSHA := func() (string, error) {
		if sha, st, hErr := s.doRepoAPI(http.MethodGet, "/git/ref/heads/"+escapedBranch, nil); st != http.StatusNotFound {
			return sha, hErr
		}
		return "", nil
	}
	oldRemoteSHA, err := headSHA()
	if err != nil {
		return dst, err
	}
	expectedCAS, hasCAS := s.casExpected[dst]
	if hasCAS && oldRemoteSHA != expectedCAS {
		return dst, fmt.Errorf("stale info")
	}
	if src == "" {
		if oldRemoteSHA != "" {
			if _, st, delErr := s.doRepoAPI(http.MethodDelete, "/git/refs/heads/"+escapedBranch, nil); delErr != nil && st != http.StatusNotFound {
				return dst, delErr
			}
		}
		delete(s.listedRemoteOID, dst)
		if s.hasNamedRemote {
			s.pendingSyncs = append(s.pendingSyncs, refSync{deleteTrackingRef: "refs/remotes/" + s.remoteName + "/" + branch})
		}
		return dst, nil
	}
	localTipSHA, err := s.cli.runGit("rev-parse", "--verify", src+"^{commit}")
	if err != nil {
		return dst, err
	}
	localRefName, _ := s.cli.runGit("rev-parse", "--symbolic-full-name", src)
	shouldSyncLocal := localRefName == dst || (src == "HEAD" && localRefName == "HEAD")
	if !shouldSyncLocal && src == "HEAD" && strings.HasPrefix(localRefName, "refs/heads/") {
		mergeTarget, mErr := s.cli.runGit("config", "--get", "branch."+strings.TrimPrefix(localRefName, "refs/heads/")+".merge")
		shouldSyncLocal = (mErr == nil && mergeTarget == dst)
	}
	if oldRemoteSHA == localTipSHA {
		return dst, nil
	}
	isForce, isFastForward := plusPrefix || s.optForce, false
	localHas := func(oid string) bool { _, e := s.cli.runGitBytes("cat-file", "-e", oid+"^{commit}"); return e == nil }
	if oldRemoteSHA != "" {
		if !localHas(oldRemoteSHA) {
			if _, fErr := s.runGitTransport("fetch", "--no-tags", "--no-write-fetch-head", s.smartHTTPURL, oldRemoteSHA); fErr != nil {
				_, _ = s.runGitTransport("fetch", "--no-tags", "--no-write-fetch-head", s.smartHTTPURL, dst)
			}
		}
		if localHas(oldRemoteSHA) {
			_, ancErr := s.cli.runGitBytes("merge-base", "--is-ancestor", oldRemoteSHA, localTipSHA)
			isFastForward = (ancErr == nil)
		}
		if !isFastForward && !isForce && !hasCAS {
			return dst, fmt.Errorf("non-fast-forward")
		}
	}
	revArgs := []string{"rev-list", "--reverse", "--topo-order", oldRemoteSHA + ".." + localTipSHA}
	if oldRemoteSHA == "" || !isFastForward {
		if oldRemoteSHA != "" {
			s.remoteCommitExists[oldRemoteSHA] = true
		}
		candidates, knownSet, knownList := []string{oldRemoteSHA}, map[string]bool{}, []string(nil)
		for _, oid := range s.listedRemoteOID {
			candidates = append(candidates, oid)
		}
		if s.hasNamedRemote {
			if refsOut, rErr := s.cli.runGit("for-each-ref", "--format=%(objectname)", "refs/remotes/"+s.remoteName); rErr == nil {
				candidates = append(candidates, strings.Fields(refsOut)...)
			}
		}
		for _, oid := range candidates {
			if oid != "" && !knownSet[oid] && localHas(oid) {
				if ok, cErr := s.checkRemoteCommitExists(oid); cErr == nil && ok {
					knownSet[oid], knownList = true, append(knownList, oid)
				}
			}
		}
		revArgs = []string{"rev-list", "--reverse", "--topo-order", localTipSHA}
		if len(knownList) > 0 {
			revArgs = append(append(revArgs, "--not"), knownList...)
		}
	}
	revOut, err := s.cli.runGit(revArgs...)
	if err != nil {
		return dst, err
	}
	commits, finalSignedSHA := strings.Fields(revOut), localTipSHA
	if len(commits) == 0 {
		if ok, rErr := s.checkRemoteCommitExists(localTipSHA); rErr != nil || !ok {
			return dst, fmt.Errorf("commit %s missing on remote: %v", localTipSHA, rErr)
		}
	}
	for _, cSHA := range commits {
		if rw, ok := s.rewrittenCommits[cSHA]; ok {
			finalSignedSHA = rw
			continue
		}
		commitObj, rErr := s.readCommitObject(cSHA)
		if rErr != nil {
			return dst, rErr
		}
		mappedParents, parent0Tree := make([]string, len(commitObj.parents)), ""
		for i, p := range commitObj.parents {
			if rw, ok := s.rewrittenCommits[p]; ok {
				p = rw
			}
			mappedParents[i] = p
		}
		if len(commitObj.parents) > 0 {
			p0Obj, pErr := s.readCommitObject(commitObj.parents[0])
			if pErr != nil {
				return dst, pErr
			}
			parent0Tree = p0Obj.tree
		}
		remoteTreeSHA, tErr := s.buildRemoteTree(parent0Tree, commitObj.tree)
		if tErr != nil {
			return dst, tErr
		}
		signedSHA, _, cErr := s.doRepoAPI(http.MethodPost, "/git/commits", map[string]any{"message": commitObj.message, "tree": remoteTreeSHA, "parents": mappedParents})
		if cErr != nil {
			return dst, cErr
		}
		s.rewrittenCommits[cSHA], s.remoteCommitExists[signedSHA], finalSignedSHA = signedSHA, true, signedSHA
	}
	if oldRemoteSHA != "" && hasCAS {
		if liveSHA, lErr := headSHA(); lErr != nil {
			return dst, lErr
		} else if liveSHA != expectedCAS {
			return dst, fmt.Errorf("stale info")
		}
	}
	refMethod, refPath, refBody := http.MethodPost, "/git/refs", any(map[string]string{"ref": dst, "sha": finalSignedSHA})
	if oldRemoteSHA != "" {
		refMethod, refPath, refBody = http.MethodPatch, "/git/refs/heads/"+escapedBranch, map[string]any{"sha": finalSignedSHA, "force": isForce || (hasCAS && !isFastForward)}
	}
	if _, st, uErr := s.doRepoAPI(refMethod, refPath, refBody); uErr != nil {
		if oldRemoteSHA == "" && hasCAS && st == http.StatusUnprocessableEntity {
			return dst, fmt.Errorf("stale info")
		}
		return dst, uErr
	}
	s.listedRemoteOID[dst] = finalSignedSHA
	trackingRef := ""
	if s.hasNamedRemote {
		trackingRef = "refs/remotes/" + s.remoteName + "/" + branch
	}
	s.pendingSyncs = append(s.pendingSyncs, refSync{branch: branch, remoteTrackingRef: trackingRef, localRefName: localRefName, shouldSyncLocalRef: shouldSyncLocal, localOldSHA: localTipSHA, signedNewSHA: finalSignedSHA})
	return dst, nil
}

func (s *remoteADOSession) buildRemoteTree(parent0Tree, commitTree string) (string, error) {
	if parent0Tree != "" && parent0Tree == commitTree {
		return parent0Tree, nil
	}
	postTree := func(base string, entries []map[string]any) (string, int, error) {
		if base == "" {
			return s.doRepoAPI(http.MethodPost, "/git/trees", map[string]any{"tree": entries})
		}
		return s.doRepoAPI(http.MethodPost, "/git/trees", map[string]any{"base_tree": base, "tree": entries})
	}
	makeEntry := func(path, mode, blobSHA string) (map[string]any, error) {
		if mode != "100644" && mode != "100755" && mode != "120000" {
			return nil, fmt.Errorf("unsupported git tree mode %s at %q", mode, path)
		}
		if blobSHA == "" {
			return map[string]any{"path": path, "mode": mode, "type": "blob", "sha": nil}, nil
		}
		remoteSHA, ok := s.uploadedBlobs[blobSHA]
		if !ok {
			raw, err := s.cli.runGitBytes("cat-file", "blob", blobSHA)
			if err == nil {
				remoteSHA, _, err = s.doRepoAPI(http.MethodPost, "/git/blobs", map[string]string{"content": base64.StdEncoding.EncodeToString(raw), "encoding": "base64"})
			}
			if err != nil {
				return nil, err
			}
			s.uploadedBlobs[blobSHA] = remoteSHA
		}
		return map[string]any{"path": path, "mode": mode, "type": "blob", "sha": remoteSHA}, nil
	}
	buildFull := func() (string, error) {
		raw, err := s.cli.runGitBytes("ls-tree", "-r", "-z", commitTree)
		if err != nil {
			return "", err
		}
		entries := []map[string]any{}
		for _, rec := range bytes.Split(raw, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			meta, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
			f := strings.Fields(string(meta))
			if !ok || len(f) < 3 {
				return "", fmt.Errorf("malformed ls-tree record")
			}
			entry, eErr := makeEntry(string(pathBytes), f[0], f[2])
			if eErr != nil {
				return "", eErr
			}
			entries = append(entries, entry)
		}
		outSHA, _, err := postTree("", entries)
		return outSHA, err
	}
	if parent0Tree == "" {
		return buildFull()
	}
	raw, err := s.cli.runGitBytes("diff-tree", "-r", "-z", "--no-renames", parent0Tree, commitTree)
	if err != nil {
		return "", err
	}
	tokens := bytes.Split(bytes.TrimSuffix(raw, []byte{0}), []byte{0})
	var deletions, upserts []map[string]any
	var delPaths, upsPaths []string
	for i := 0; i+1 < len(tokens); i += 2 {
		f, path := strings.Fields(strings.TrimPrefix(string(tokens[i]), ":")), string(tokens[i+1])
		if len(f) < 5 {
			return "", fmt.Errorf("malformed diff-tree header")
		}
		mode, sha, isDel := f[1], f[3], strings.HasPrefix(f[4], "D")
		if isDel {
			mode, sha = f[0], ""
		}
		entry, eErr := makeEntry(path, mode, sha)
		if eErr != nil {
			return "", eErr
		}
		if isDel {
			deletions, delPaths = append(deletions, entry), append(delPaths, path)
		} else {
			upserts, upsPaths = append(upserts, entry), append(upsPaths, path)
		}
	}
	for _, dPath := range delPaths {
		for _, uPath := range upsPaths {
			if strings.HasPrefix(uPath, dPath+"/") || strings.HasPrefix(dPath, uPath+"/") {
				tree1SHA, st, cErr := postTree(parent0Tree, deletions)
				if cErr != nil && st == http.StatusUnprocessableEntity {
					return buildFull()
				} else if cErr != nil {
					return "", cErr
				}
				outSHA, _, uErr := postTree(tree1SHA, upserts)
				return outSHA, uErr
			}
		}
	}
	outSHA, _, err := postTree(parent0Tree, append(deletions, upserts...))
	return outSHA, err
}
