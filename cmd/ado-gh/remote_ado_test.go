package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var (
	smokeBinDir        string
	smokeGitRemoteADO  string
	gitHTTPBackendPath string
)

func TestMain(m *testing.M) { os.Exit(runTestMain(m)) }

func runTestMain(m *testing.M) int {
	if ep, err := exec.Command("git", "--exec-path").Output(); err == nil {
		cand := filepath.Join(strings.TrimSpace(string(ep)), "git-http-backend")
		if runtime.GOOS == "windows" {
			cand += ".exe"
		}
		if _, sErr := os.Stat(cand); sErr == nil {
			gitHTTPBackendPath = cand
		}
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	tmpDir, err := os.MkdirTemp("", "ado-gh-smoke-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpDir)
	smokeBinDir = tmpDir
	smokeGitRemoteADO = filepath.Join(tmpDir, "git-remote-ado"+ext)

	if prebuilt := strings.TrimSpace(os.Getenv("SMOKE_BIN")); prebuilt != "" {
		raw, rErr := os.ReadFile(prebuilt)
		if rErr != nil {
			panic(rErr)
		}
		if wErr := os.WriteFile(smokeGitRemoteADO, raw, 0o755); wErr != nil {
			panic(wErr)
		}
	} else if out, bErr := exec.Command("go", "build", "-buildvcs=false", "-o", smokeGitRemoteADO, ".").CombinedOutput(); bErr != nil {
		panic(fmt.Sprintf("build git-remote-ado in TestMain: %v\n%s", bErr, string(out)))
	}

	ghPath := filepath.Join(tmpDir, "gh"+ext)
	if err := os.Symlink(smokeGitRemoteADO, ghPath); err != nil {
		raw, _ := os.ReadFile(smokeGitRemoteADO)
		_ = os.WriteFile(ghPath, raw, 0o755)
	}
	return m.Run()
}

type flatTreeItem struct{ mode, sha string }

type fakeGitHubAppServer struct {
	projectsDir, bareDir, owner, repo string
	srv                               *httptest.Server
	commitSeq                         atomic.Int64
	afterInfoRefs                     atomic.Pointer[func()]
}

func newFakeGitHubAppServer(t *testing.T, owner, repo string) *fakeGitHubAppServer {
	t.Helper()
	projectsDir := t.TempDir()
	bareDir := filepath.Join(projectsDir, owner, repo+".git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGitBytes(t, bareDir, nil, "init", "--bare", "--initial-branch=main")
	mustGitBytes(t, bareDir, nil, "config", "http.receivepack", "false")
	mustGitBytes(t, bareDir, nil, "config", "uploadpack.allowReachableSHA1InWant", "true")
	mustGitBytes(t, bareDir, nil, "config", "uploadpack.allowAnySHA1InWant", "true")

	f := &fakeGitHubAppServer{projectsDir: projectsDir, bareDir: bareDir, owner: owner, repo: repo}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.srv.Close)
	return f
}

func hasEncodedPathViolation(rawPath, decodedPath string) bool {
	if rawPath != "" {
		lo := strings.ToLower(rawPath)
		if strings.Contains(lo, "%2f") || strings.Contains(lo, "%5c") || strings.Contains(lo, "%2e") || strings.Contains(rawPath, "..") {
			return true
		}
	}
	return strings.Contains(decodedPath, "..") || strings.Contains(decodedPath, "\\") || strings.ContainsRune(decodedPath, 0)
}

func (f *fakeGitHubAppServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if hasEncodedPathViolation(r.URL.RawPath, r.URL.Path) {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "encoded path separator rejected"})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/users/") || strings.HasPrefix(r.URL.Path, "/api/users/") {
		if strings.HasPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer eyJ") {
			writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "App JWT rejected on /users/*"})
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"login": "ado-app[bot]", "id": 99001})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/github/") {
		if strings.EqualFold(r.URL.Query().Get("service"), "git-receive-pack") ||
			strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/git-receive-pack") {
			http.Error(w, "direct git-receive-pack is forbidden in app mode", http.StatusForbidden)
			return
		}
		cloned := r.Clone(r.Context())
		cloned.URL.Path = strings.TrimPrefix(r.URL.Path, "/github")
		cloned.URL.RawPath = ""
		(&cgi.Handler{
			Path: gitHTTPBackendPath,
			Env:  []string{"GIT_PROJECT_ROOT=" + f.projectsDir, "GIT_HTTP_EXPORT_ALL=1"},
		}).ServeHTTP(w, cloned)
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			if fn := f.afterInfoRefs.Swap(nil); fn != nil {
				(*fn)()
			}
		}
		return
	}

	prefix := "/api/repos/" + f.owner + "/" + f.repo + "/git/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "not found"})
		return
	}
	sub := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), "/")
	switch {
	case r.Method == http.MethodPost && sub == "blobs":
		f.handleCreateBlob(w, r)
	case r.Method == http.MethodPost && sub == "trees":
		f.handleCreateTree(w, r)
	case r.Method == http.MethodPost && sub == "commits":
		f.handleCreateCommit(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(sub, "commits/"):
		f.handleGetCommit(w, strings.TrimPrefix(sub, "commits/"))
	case r.Method == http.MethodGet && strings.HasPrefix(sub, "ref/heads/"):
		f.handleGetHeadRef(w, strings.TrimPrefix(sub, "ref/heads/"))
	case r.Method == http.MethodPost && sub == "refs":
		f.handleCreateRef(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(sub, "refs/heads/"):
		f.handleUpdateHeadRef(w, r, strings.TrimPrefix(sub, "refs/heads/"))
	case r.Method == http.MethodDelete && strings.HasPrefix(sub, "refs/heads/"):
		f.handleDeleteHeadRef(w, strings.TrimPrefix(sub, "refs/heads/"))
	default:
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "unknown git data endpoint"})
	}
}

func decodeStrictBody[T any](r *http.Request) (T, error) {
	var out T
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		return out, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return out, fmt.Errorf("trailing JSON tokens")
	}
	return out, nil
}

func (f *fakeGitHubAppServer) handleCreateBlob(w http.ResponseWriter, r *http.Request) {
	type blobReq struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	req, err := decodeStrictBody[blobReq](r)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	content := []byte(req.Content)
	if req.Encoding == "base64" {
		if content, err = base64.StdEncoding.DecodeString(req.Content); err != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "invalid base64"})
			return
		}
	} else if req.Encoding != "" && req.Encoding != "utf-8" {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "unsupported encoding"})
		return
	}
	out, gErr := runGitCmd(f.bareDir, content, "hash-object", "-w", "--stdin")
	if gErr != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": gErr.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]string{"sha": strings.TrimSpace(string(out))})
}

func (f *fakeGitHubAppServer) handleCreateTree(w http.ResponseWriter, r *http.Request) {
	type treeItemReq struct {
		Path string  `json:"path"`
		Mode string  `json:"mode"`
		Type string  `json:"type"`
		SHA  *string `json:"sha"`
	}
	type treeReq struct {
		BaseTree string        `json:"base_tree,omitempty"`
		Tree     []treeItemReq `json:"tree"`
	}
	req, err := decodeStrictBody[treeReq](r)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	for i, item := range req.Tree {
		if item.Path == "" || strings.HasPrefix(item.Path, "/") || strings.HasSuffix(item.Path, "/") ||
			(item.Mode != "100644" && item.Mode != "100755" && item.Mode != "120000") || item.Type != "blob" {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "invalid tree item"})
			return
		}
		for j := 0; j < len(req.Tree); j++ {
			if i != j && strings.HasPrefix(req.Tree[j].Path, item.Path+"/") {
				writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "single-call prefix collision"})
				return
			}
		}
	}

	entries := make(map[string]flatTreeItem)
	if req.BaseTree != "" {
		raw, gErr := runGitCmd(f.bareDir, nil, "ls-tree", "-r", "-z", req.BaseTree)
		if gErr != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "unknown base_tree"})
			return
		}
		for _, rec := range bytes.Split(raw, []byte{0}) {
			if meta, pathBytes, ok := bytes.Cut(rec, []byte{'\t'}); ok {
				if fields := strings.Fields(string(meta)); len(fields) == 3 {
					entries[string(pathBytes)] = flatTreeItem{mode: fields[0], sha: fields[2]}
				}
			}
		}
	}
	for _, item := range req.Tree {
		if item.SHA == nil {
			delete(entries, item.Path)
			continue
		}
		if _, gErr := runGitCmd(f.bareDir, nil, "cat-file", "-e", *item.SHA+"^{blob}"); gErr != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "missing blob"})
			return
		}
		entries[item.Path] = flatTreeItem{mode: item.Mode, sha: *item.SHA}
	}

	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for i := 0; i+1 < len(paths); i++ {
		if strings.HasPrefix(paths[i+1], paths[i]+"/") {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "tree path conflict"})
			return
		}
	}
	treeSHA, wErr := writeNestedGitTree(f.bareDir, entries)
	if wErr != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": wErr.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]string{"sha": treeSHA})
}

func writeNestedGitTree(bareDir string, entries map[string]flatTreeItem) (string, error) {
	direct := make(map[string]flatTreeItem)
	subdirs := make(map[string]map[string]flatTreeItem)
	for p, item := range entries {
		if head, tail, ok := strings.Cut(p, "/"); ok {
			if subdirs[head] == nil {
				subdirs[head] = make(map[string]flatTreeItem)
			}
			subdirs[head][tail] = item
		} else {
			direct[p] = item
		}
	}
	type mktreeLine struct{ mode, typ, sha string }
	byName := make(map[string]mktreeLine, len(direct)+len(subdirs))
	var names []string
	for name, item := range direct {
		names = append(names, name)
		byName[name] = mktreeLine{mode: item.mode, typ: "blob", sha: item.sha}
	}
	for dir, sub := range subdirs {
		subSHA, err := writeNestedGitTree(bareDir, sub)
		if err != nil {
			return "", err
		}
		names = append(names, dir)
		byName[dir] = mktreeLine{mode: "040000", typ: "tree", sha: subSHA}
	}
	sort.Strings(names)
	var stdin bytes.Buffer
	for _, name := range names {
		e := byName[name]
		fmt.Fprintf(&stdin, "%s %s %s\t%s\x00", e.mode, e.typ, e.sha, name)
	}
	out, err := runGitCmd(bareDir, stdin.Bytes(), "mktree", "-z")
	return strings.TrimSpace(string(out)), err
}

func scanForbiddenDepth1CommitKeys(raw []byte) (int, string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return http.StatusBadRequest, "invalid JSON"
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return http.StatusBadRequest, "expected JSON object"
	}
	for dec.More() {
		kTok, kErr := dec.Token()
		if kErr != nil {
			return http.StatusBadRequest, "invalid key"
		}
		key, _ := kTok.(string)
		if strings.EqualFold(key, "author") || strings.EqualFold(key, "committer") || strings.EqualFold(key, "signature") {
			return http.StatusForbidden, fmt.Sprintf("field %q is forbidden in app mode", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return http.StatusBadRequest, "invalid value"
		}
	}
	return 0, ""
}

func (f *fakeGitHubAppServer) handleCreateCommit(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+2))
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	if len(raw) > (1 << 20) {
		writeJSONResp(w, http.StatusRequestEntityTooLarge, map[string]string{"message": "commit payload exceeds 1 MiB"})
		return
	}
	if code, msg := scanForbiddenDepth1CommitKeys(raw); code != 0 {
		writeJSONResp(w, code, map[string]string{"message": msg})
		return
	}
	type commitReq struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req commitReq
	if err := dec.Decode(&req); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	if req.Parents == nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "parents array is required"})
		return
	}
	if _, gErr := runGitCmd(f.bareDir, nil, "cat-file", "-e", req.Tree+"^{tree}"); gErr != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "unknown tree"})
		return
	}
	for _, p := range req.Parents {
		if _, gErr := runGitCmd(f.bareDir, nil, "cat-file", "-e", p+"^{commit}"); gErr != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "unknown parent"})
			return
		}
	}

	ts := 1700000100 + f.commitSeq.Add(1)
	var rawCommit bytes.Buffer
	fmt.Fprintf(&rawCommit, "tree %s\n", req.Tree)
	for _, p := range req.Parents {
		fmt.Fprintf(&rawCommit, "parent %s\n", p)
	}
	fmt.Fprintf(&rawCommit, "author ado-app[bot] <99001+ado-app[bot]@users.noreply.github.com> %d +0000\n", ts)
	fmt.Fprintf(&rawCommit, "committer GitHub <noreply@github.com> %d +0000\n", ts)
	rawCommit.WriteString("gpgsig -----BEGIN PGP SIGNATURE-----\n \n iQIzBAABCAAdFiEEADOSignedCommitServerSignature==\n -----END PGP SIGNATURE-----\n\n")
	rawCommit.WriteString(req.Message)

	out, gErr := runGitCmd(f.bareDir, rawCommit.Bytes(), "hash-object", "-t", "commit", "-w", "--stdin")
	if gErr != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": gErr.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]any{
		"sha":          strings.TrimSpace(string(out)),
		"verification": map[string]any{"verified": true, "reason": "valid"},
	})
}

func (f *fakeGitHubAppServer) handleGetCommit(w http.ResponseWriter, sha string) {
	if out, err := runGitCmd(f.bareDir, nil, "cat-file", "-t", sha); err != nil || strings.TrimSpace(string(out)) != "commit" {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]string{"sha": sha})
}

func (f *fakeGitHubAppServer) branchSHA(branch string) (string, bool) {
	out, err := runGitCmd(f.bareDir, nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	sha := strings.TrimSpace(string(out))
	return sha, err == nil && sha != ""
}

func (f *fakeGitHubAppServer) handleGetHeadRef(w http.ResponseWriter, branch string) {
	sha, ok := f.branchSHA(branch)
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"type": "commit", "sha": sha}})
}

func (f *fakeGitHubAppServer) handleCreateRef(w http.ResponseWriter, r *http.Request) {
	type createRefReq struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	req, err := decodeStrictBody[createRefReq](r)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	if !strings.HasPrefix(req.Ref, "refs/heads/") {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "invalid ref"})
		return
	}
	if _, exists := f.branchSHA(strings.TrimPrefix(req.Ref, "refs/heads/")); exists {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "Reference already exists"})
		return
	}
	if _, gErr := runGitCmd(f.bareDir, nil, "update-ref", req.Ref, req.SHA, ""); gErr != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": gErr.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]any{"ref": req.Ref, "object": map[string]string{"type": "commit", "sha": req.SHA}})
}

func (f *fakeGitHubAppServer) handleUpdateHeadRef(w http.ResponseWriter, r *http.Request, branch string) {
	type patchRefReq struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	req, err := decodeStrictBody[patchRefReq](r)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	oldSHA, exists := f.branchSHA(branch)
	if !exists {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Reference does not exist"})
		return
	}
	if !req.Force && oldSHA != req.SHA {
		if _, ancErr := runGitCmd(f.bareDir, nil, "merge-base", "--is-ancestor", oldSHA, req.SHA); ancErr != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "Update is not a fast forward"})
			return
		}
	}
	if _, gErr := runGitCmd(f.bareDir, nil, "update-ref", "refs/heads/"+branch, req.SHA, oldSHA); gErr != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": gErr.Error()})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"type": "commit", "sha": req.SHA}})
}

func (f *fakeGitHubAppServer) handleDeleteHeadRef(w http.ResponseWriter, branch string) {
	if _, exists := f.branchSHA(branch); !exists {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "Reference does not exist"})
		return
	}
	if _, gErr := runGitCmd(f.bareDir, nil, "update-ref", "-d", "refs/heads/"+branch); gErr != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": gErr.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSONResp(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func runGitCmd(dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

func mustGitBytes(t *testing.T, dir string, stdin []byte, args ...string) []byte {
	t.Helper()
	out, err := runGitCmd(dir, stdin, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustGitStr(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(string(mustGitBytes(t, dir, nil, args...)))
}

// TestFakeGitHubRESTContract verifies all §6.1 shared fake conformance invariants.
func TestFakeGitHubRESTContract(t *testing.T) {
	fake := newFakeGitHubAppServer(t, "acme", "demo-app")
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}

	reqJWT, _ := http.NewRequest(http.MethodGet, fake.srv.URL+"/users/ado-app%5Bbot%5D", nil)
	reqJWT.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiIxIn0.sig")
	respJWT, err := client.Do(reqJWT)
	if err != nil {
		t.Fatal(err)
	}
	respJWT.Body.Close()
	if respJWT.StatusCode != http.StatusUnauthorized {
		t.Fatalf("App JWT on /users/* status = %d, want 401", respJWT.StatusCode)
	}

	for _, blockedPath := range []string{
		"/api/repos/acme/demo-app/git/ref/heads/feat%2Fauth-v3",
		"/github/acme/demo-app.git/info/refs?service=git-receive-pack",
	} {
		resp, gErr := client.Get(fake.srv.URL + blockedPath)
		if gErr != nil {
			t.Fatal(gErr)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s status = %d, want 403", blockedPath, resp.StatusCode)
		}
	}

	postJSON := func(path, raw string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, fake.srv.URL+path, strings.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		resp, dErr := client.Do(req)
		if dErr != nil {
			t.Fatal(dErr)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	stBlob, blobObj := postJSON("/api/repos/acme/demo-app/git/blobs", `{"content":"aGVsbG8=","encoding":"base64"}`)
	if stBlob != http.StatusCreated {
		t.Fatalf("create blob status = %d", stBlob)
	}
	blobSHA, _ := blobObj["sha"].(string)

	if st, _ := postJSON("/api/repos/acme/demo-app/git/trees", `{"tree":[{"path":"a.txt","mode":"000000","type":"blob","sha":null}]}`); st != http.StatusUnprocessableEntity {
		t.Fatalf("000000 mode tree status = %d, want 422", st)
	}
	if st, _ := postJSON("/api/repos/acme/demo-app/git/trees", fmt.Sprintf(
		`{"tree":[{"path":"foo","mode":"100644","type":"blob","sha":null},{"path":"foo/bar","mode":"100644","type":"blob","sha":%q}]}`, blobSHA)); st != http.StatusUnprocessableEntity {
		t.Fatalf("single-call foo vs foo/bar collision status = %d, want 422", st)
	}

	stTree, treeObj := postJSON("/api/repos/acme/demo-app/git/trees", fmt.Sprintf(`{"tree":[{"path":"a.txt","mode":"100644","type":"blob","sha":%q}]}`, blobSHA))
	if stTree != http.StatusCreated {
		t.Fatalf("valid tree status = %d", stTree)
	}
	treeSHA, _ := treeObj["sha"].(string)

	if st, _ := postJSON("/api/repos/acme/demo-app/git/commits", fmt.Sprintf(`{"message":"bad","tree":%q,"parents":[],"Author":{"name":"spoof"}}`, treeSHA)); st != http.StatusForbidden {
		t.Fatalf("spoofed Author commit status = %d, want 403", st)
	}
	st1, c1Obj := postJSON("/api/repos/acme/demo-app/git/commits", fmt.Sprintf(`{"message":"mention author and committer","tree":%q,"parents":[]}`, treeSHA))
	st2, c2Obj := postJSON("/api/repos/acme/demo-app/git/commits", fmt.Sprintf(`{"message":"divergent root","tree":%q,"parents":[]}`, treeSHA))
	c1SHA, _ := c1Obj["sha"].(string)
	c2SHA, _ := c2Obj["sha"].(string)
	if st1 != http.StatusCreated || st2 != http.StatusCreated || c1SHA == "" || c1SHA == c2SHA {
		t.Fatalf("expected distinct 201 signed SHAs, got (%d,%q) and (%d,%q)", st1, c1SHA, st2, c2SHA)
	}
	if st, _ := postJSON("/api/repos/acme/demo-app/git/refs", fmt.Sprintf(`{"ref":"refs/heads/main","sha":%q}`, c1SHA)); st != http.StatusCreated {
		t.Fatalf("create ref status = %d, want 201", st)
	}
	patchReq, _ := http.NewRequest(http.MethodPatch, fake.srv.URL+"/api/repos/acme/demo-app/git/refs/heads/main", strings.NewReader(fmt.Sprintf(`{"sha":%q,"force":false}`, c2SHA)))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := client.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("non-FF PATCH with force=false status = %d, want 422", patchResp.StatusCode)
	}
}

func TestEscapeGitRefPath_AndParseGatewayRemoteURL_BVA(t *testing.T) {
	for _, tc := range []struct {
		branch, want string
		wantErr      bool
	}{
		{branch: "main", want: "main"},
		{branch: "feat/auth-v3", want: "feat/auth-v3"},
		{branch: "release/2026.12/rc-1", want: "release/2026.12/rc-1"},
		{branch: "fix/plus+hash#1", want: "fix/plus+hash%231"},
		{branch: "", wantErr: true},
		{branch: "/leading", wantErr: true},
		{branch: "trailing/", wantErr: true},
		{branch: "double//slash", wantErr: true},
		{branch: ".", wantErr: true},
		{branch: "..", wantErr: true},
		{branch: "feat/./x", wantErr: true},
		{branch: "feat/../x", wantErr: true},
		{branch: "a..b", wantErr: true},
		{branch: "back\\slash", wantErr: true},
		{branch: "ctrl\nchar", wantErr: true},
		{branch: "nul\x00byte", wantErr: true},
	} {
		got, err := escapeGitRefPath(tc.branch)
		if tc.wantErr && err == nil {
			t.Fatalf("escapeGitRefPath(%q) = %q, want error", tc.branch, got)
		}
		if !tc.wantErr && (err != nil || got != tc.want) {
			t.Fatalf("escapeGitRefPath(%q) = (%q, %v), want (%q, nil)", tc.branch, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		raw, wantGW, wantOwner, wantRepo, wantHTTP, wantAPI string
		wantErr                                             bool
	}{
		{
			raw: "http://gateway-slot-1:3129/github/acme/demo-app.git", wantGW: "http://gateway-slot-1:3129",
			wantOwner: "acme", wantRepo: "demo-app",
			wantHTTP: "http://gateway-slot-1:3129/github/acme/demo-app.git", wantAPI: "http://gateway-slot-1:3129/api/repos/acme/demo-app",
		},
		{
			raw: "ado::http://127.0.0.1:43129/github/acme/demo-app/", wantGW: "http://127.0.0.1:43129",
			wantOwner: "acme", wantRepo: "demo-app",
			wantHTTP: "http://127.0.0.1:43129/github/acme/demo-app.git", wantAPI: "http://127.0.0.1:43129/api/repos/acme/demo-app",
		},
		{raw: "", wantErr: true},
		{raw: "ftp://gateway:3129/github/acme/demo-app.git", wantErr: true},
		{raw: "http://gateway:3129/notgithub/acme/demo-app.git", wantErr: true},
		{raw: "http://gateway:3129/github/acme", wantErr: true},
		{raw: "http://gateway:3129/github/acme/demo-app/extra", wantErr: true},
	} {
		gw, owner, repo, smartURL, apiBase, err := parseGatewayRemoteURL(tc.raw)
		if tc.wantErr && err == nil {
			t.Fatalf("parseGatewayRemoteURL(%q) unexpectedly succeeded", tc.raw)
		}
		if !tc.wantErr && (err != nil || gw != tc.wantGW || owner != tc.wantOwner || repo != tc.wantRepo || smartURL != tc.wantHTTP || apiBase != tc.wantAPI) {
			t.Fatalf("parseGatewayRemoteURL(%q) = (%q,%q,%q,%q,%q,%v)", tc.raw, gw, owner, repo, smartURL, apiBase, err)
		}
	}
}

func TestGitRemoteADO_WireProtocolAndDisconnectPhaseAtomicity(t *testing.T) {
	const (
		localC1  = "1111111111111111111111111111111111111111"
		treeC1   = "2222222222222222222222222222222222222222"
		blobA    = "3333333333333333333333333333333333333333"
		signedC1 = "9999999999999999999999999999999999999999"
	)
	var apiMu, gitMu sync.Mutex
	var apiMutations, gitCalls []string
	submoduleMode := true

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			apiMu.Lock()
			apiMutations = append(apiMutations, r.Method+" "+r.URL.Path)
			apiMu.Unlock()
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/repos/acme/demo-app/git/ref/heads/main":
			writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/demo-app/git/blobs":
			writeJSONResp(w, http.StatusCreated, map[string]string{"sha": blobA})
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/demo-app/git/trees":
			writeJSONResp(w, http.StatusCreated, map[string]string{"sha": treeC1})
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/demo-app/git/commits":
			writeJSONResp(w, http.StatusCreated, map[string]string{"sha": signedC1})
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/demo-app/git/refs":
			writeJSONResp(w, http.StatusCreated, map[string]string{"ref": "refs/heads/main"})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "not found"})
		}
	}))
	defer apiSrv.Close()

	gitFn := func(args ...string) (string, error) {
		joined := strings.Join(args, " ")
		gitMu.Lock()
		gitCalls = append(gitCalls, joined)
		isSubmod := submoduleMode
		gitMu.Unlock()
		switch {
		case strings.Contains(joined, "ls-remote --symref"):
			return "ref: refs/heads/main\tHEAD\n" + localC1 + "\tHEAD\n" + localC1 + "\trefs/heads/main\n", nil
		case strings.Contains(joined, "fetch --no-tags --no-write-fetch-head"):
			return "", nil
		case joined == "rev-parse --verify refs/heads/main^{commit}":
			return localC1, nil
		case joined == "rev-parse --symbolic-full-name refs/heads/main":
			return "refs/heads/main", nil
		case strings.HasPrefix(joined, "for-each-ref"):
			return "", nil
		case strings.HasPrefix(joined, "rev-list --reverse --topo-order"):
			return localC1, nil
		case joined == "cat-file commit "+localC1:
			return "tree " + treeC1 + "\nauthor Dev <dev@example.com> 1700000000 +0000\n\ninitial commit\n", nil
		case joined == "ls-tree -r -z "+treeC1:
			if isSubmod {
				return "160000 commit " + blobA + "\tvendor/sub\x00", nil
			}
			return "100644 blob " + blobA + "\thello.txt\x00", nil
		case joined == "cat-file blob "+blobA:
			return "hello\n", nil
		case strings.HasPrefix(joined, "update-ref "):
			return "", nil
		default:
			return "", fmt.Errorf("unexpected mock git call: %s", joined)
		}
	}

	var errOut, errStderr bytes.Buffer
	errCLI := &CLI{
		Stdin: strings.NewReader(strings.Join([]string{
			"capabilities", "option verbosity 1", "option progress false", "option dry-run true",
			"list", "fetch " + localC1 + " refs/heads/main", "fetch " + localC1 + " refs/heads/dup", "",
			"push HEAD:refs/tags/v1.0.0", "push refs/heads/main:refs/heads/main", "", "",
		}, "\n")),
		Stdout: &errOut, Stderr: &errStderr, GitRunner: gitFn,
	}
	if code := errCLI.runGitRemoteADO([]string{"origin", apiSrv.URL + "/github/acme/demo-app.git"}); code != 0 {
		t.Fatalf("runGitRemoteADO returned %d, stderr=%q", code, errStderr.String())
	}
	outStr := errOut.String()
	if !strings.HasPrefix(outStr, "option\npush\nfetch\n\nok\nok\nunsupported\n@refs/heads/main HEAD\n"+localC1+" refs/heads/main\n\n\n") ||
		!strings.Contains(outStr, "error refs/tags/v1.0.0 app mode supports pushing refs/heads/* only\n") ||
		!strings.Contains(outStr, "error refs/heads/main ") {
		t.Fatalf("unexpected wire output:\n%q", outStr)
	}
	apiMu.Lock()
	if len(apiMutations) != 0 {
		t.Fatalf("expected 0 API mutations on rejected tag/submodule push, got %v", apiMutations)
	}
	apiMu.Unlock()

	gitMu.Lock()
	var fetchCalls []string
	for _, c := range gitCalls {
		if strings.Contains(c, "fetch --no-tags --no-write-fetch-head") {
			fetchCalls = append(fetchCalls, c)
		}
	}
	gitCalls, submoduleMode = nil, false
	gitMu.Unlock()
	if len(fetchCalls) != 1 || strings.Count(fetchCalls[0], localC1) != 1 {
		t.Fatalf("expected 1 deduplicated fetch call, got %v", fetchCalls)
	}

	// Kill Mutant 4: Verify disconnect-phase fetch & update-ref NEVER execute before stdin disconnect.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	pipeCLI := &CLI{Stdin: inR, Stdout: outW, Stderr: &errStderr, GitRunner: gitFn}
	doneCh := make(chan int, 1)
	go func() {
		code := pipeCLI.runGitRemoteADO([]string{"origin", apiSrv.URL + "/github/acme/demo-app.git"})
		_ = outW.Close()
		doneCh <- code
	}()

	_, _ = io.WriteString(inW, "push refs/heads/main:refs/heads/main\n\n")
	expectedPushResp := "ok refs/heads/main\n\n"
	respBuf := make([]byte, len(expectedPushResp))
	if _, err := io.ReadFull(outR, respBuf); err != nil || string(respBuf) != expectedPushResp {
		t.Fatalf("push response = (%q, %v), want %q", string(respBuf), err, expectedPushResp)
	}

	gitMu.Lock()
	for _, c := range gitCalls {
		if strings.Contains(c, "fetch ") || strings.HasPrefix(c, "update-ref ") {
			gitMu.Unlock()
			t.Fatalf("premature ref sync before disconnect: %q", c)
		}
	}
	gitMu.Unlock()

	_, _ = io.WriteString(inW, "\n")
	_ = inW.Close()
	if code := <-doneCh; code != 0 {
		t.Fatalf("disconnect exit code = %d, stderr = %q", code, errStderr.String())
	}

	gitMu.Lock()
	var sawDisconnectFetch, sawUpdateRef bool
	for _, c := range gitCalls {
		if strings.Contains(c, "fetch --no-tags --no-write-fetch-head") && strings.Contains(c, "+refs/heads/main:refs/remotes/origin/main") {
			sawDisconnectFetch = true
		}
		if c == "update-ref -m ado: sync verified commit refs/heads/main "+signedC1+" "+localC1 {
			sawUpdateRef = true
		}
	}
	gitMu.Unlock()
	if !sawDisconnectFetch || !sawUpdateRef {
		t.Fatalf("missing disconnect sync calls (fetch=%v update-ref=%v): %v", sawDisconnectFetch, sawUpdateRef, gitCalls)
	}
}

func TestGitRemoteADO_RealGitPushMatrix(t *testing.T) {
	if gitHTTPBackendPath == "" {
		t.Fatal("git-http-backend is required for real git push transport tests")
	}
	var proxyHits atomic.Int64
	blackholeProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "ERR_SSRF_BLOCKED", http.StatusForbidden)
	}))
	defer blackholeProxy.Close()

	fake := newFakeGitHubAppServer(t, "acme", "demo-app")
	workDir := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runClientGit := func(cwd string, args ...string) (string, string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		pathEnv := smokeBinDir + string(os.PathListSeparator) + os.Getenv("PATH")
		env := make([]string, 0, len(os.Environ())+3)
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			if !strings.EqualFold(k, "PATH") && !strings.EqualFold(k, "HTTP_PROXY") && !strings.EqualFold(k, "HTTPS_PROXY") && !strings.EqualFold(k, "NO_PROXY") {
				env = append(env, kv)
			}
		}
		cmd.Env = append(env, "PATH="+pathEnv, "HTTP_PROXY="+blackholeProxy.URL, "HTTPS_PROXY="+blackholeProxy.URL)
		var out, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errBuf
		err := cmd.Run()
		return out.String(), errBuf.String(), err
	}
	mustClientGit := func(cwd string, args ...string) string {
		t.Helper()
		out, errStr, err := runClientGit(cwd, args...)
		if err != nil {
			t.Fatalf("git %s failed: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, out, errStr)
		}
		return strings.TrimSpace(out)
	}
	writeWorkFile := func(rel string, data []byte, perm os.FileMode) string {
		t.Helper()
		full := filepath.Join(workDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, perm); err != nil {
			t.Fatal(err)
		}
		return full
	}

	mustClientGit(workDir, "init", "-b", "main")
	mustClientGit(workDir, "config", "user.name", "ado-app[bot]")
	mustClientGit(workDir, "config", "user.email", "99001+ado-app[bot]@users.noreply.github.com")
	mustClientGit(workDir, "config", "commit.gpgsign", "false")
	mustClientGit(workDir, "remote", "add", "origin", "https://github.com/acme/demo-app.git")
	mustClientGit(workDir, "config", "--add", "url.ado::"+fake.srv.URL+"/github/.insteadOf", "https://github.com/")

	// Case 1: Bootstrap main & slashed branch feat/auth-v3 with 100644 (binary), 100755, 120000, HTTP_PROXY bypass, and dirty tree preservation.
	writeWorkFile("README.md", []byte("# Demo App\n"), 0o644)
	mustClientGit(workDir, "add", "README.md")
	mustClientGit(workDir, "commit", "-m", "chore: bootstrap main\n\nRefs #20.")
	unsignedMain0 := mustClientGit(workDir, "rev-parse", "HEAD")
	mustClientGit(workDir, "push", "-u", "origin", "main")

	signedMain0, ok := fake.branchSHA("main")
	if !ok || signedMain0 == "" || signedMain0 == unsignedMain0 || mustClientGit(workDir, "rev-parse", "HEAD") != signedMain0 {
		t.Fatalf("main bootstrap sync failed: unsigned=%q remote=%q local=%q", unsignedMain0, signedMain0, mustClientGit(workDir, "rev-parse", "HEAD"))
	}

	mustClientGit(workDir, "checkout", "-b", "feat/auth-v3")
	binPayload := []byte{0x00, 0x01, 0xfe, 0xff, 'A', 'D', 'O', '\n'}
	writeWorkFile("data.bin", binPayload, 0o644)
	writeWorkFile("scripts/run.sh", []byte("#!/usr/bin/env bash\necho ok\n"), 0o755)
	mustClientGit(workDir, "add", "data.bin", "scripts/run.sh")
	mustClientGit(workDir, "update-index", "--chmod=+x", "scripts/run.sh")
	if runtime.GOOS != "windows" {
		if err := os.Symlink("../README.md", filepath.Join(workDir, "scripts", "readme-link")); err != nil {
			t.Fatal(err)
		}
		mustClientGit(workDir, "add", "scripts/readme-link")
	} else {
		linkBlob := strings.TrimSpace(string(mustGitBytes(t, workDir, []byte("../README.md"), "hash-object", "-w", "--stdin")))
		mustClientGit(workDir, "update-index", "--add", "--cacheinfo", "120000,"+linkBlob+",scripts/readme-link")
	}
	mustClientGit(workDir, "commit", "-m", "feat: add binary, executable, and symlink\n\nRefs #20.")
	unsignedFeat1 := mustClientGit(workDir, "rev-parse", "HEAD")

	writeWorkFile("README.md", []byte("# Dirty Uncommitted Edit\n"), 0o644)
	writeWorkFile("untracked.tmp", []byte("keep-me"), 0o644)

	mustClientGit(workDir, "push", "-u", "origin", "feat/auth-v3")
	signedFeat1, ok := fake.branchSHA("feat/auth-v3")
	if !ok || signedFeat1 == unsignedFeat1 ||
		mustClientGit(workDir, "rev-parse", "HEAD") != signedFeat1 ||
		mustClientGit(workDir, "rev-parse", "refs/remotes/origin/feat/auth-v3") != signedFeat1 {
		t.Fatalf("slashed branch sync mismatch: unsigned=%q remote=%q", unsignedFeat1, signedFeat1)
	}
	if !strings.Contains(string(mustGitBytes(t, workDir, nil, "cat-file", "commit", "HEAD")), "gpgsig -----BEGIN PGP SIGNATURE-----") {
		t.Fatal("synced local HEAD missing server gpgsig")
	}
	remoteLsTree := mustGitStr(t, fake.bareDir, "ls-tree", "-r", signedFeat1)
	for _, wantEntry := range []string{"100644 blob ", "\tdata.bin", "100755 blob ", "\tscripts/run.sh", "120000 blob ", "\tscripts/readme-link"} {
		if !strings.Contains(remoteLsTree, wantEntry) {
			t.Fatalf("remote ls-tree missing %q:\n%s", wantEntry, remoteLsTree)
		}
	}
	if !bytes.Equal(mustGitBytes(t, fake.bareDir, nil, "cat-file", "blob", signedFeat1+":data.bin"), binPayload) {
		t.Fatal("remote binary blob mismatch")
	}
	if string(mustGitBytes(t, fake.bareDir, nil, "cat-file", "blob", signedFeat1+":scripts/readme-link")) != "../README.md" {
		t.Fatal("remote symlink target mismatch")
	}
	if b, _ := os.ReadFile(filepath.Join(workDir, "README.md")); string(b) != "# Dirty Uncommitted Edit\n" {
		t.Fatalf("dirty tracked README.md lost: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(workDir, "untracked.tmp")); string(b) != "keep-me" {
		t.Fatalf("untracked file lost: %q", string(b))
	}
	if staged := mustClientGit(workDir, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("expected clean index after push sync, got %q", staged)
	}
	mustClientGit(workDir, "checkout", "--", "README.md")
	_ = os.Remove(filepath.Join(workDir, "untracked.tmp"))

	// Case 2: 3-commit topological chain with foo -> foo/bar collision, pushed from a nested subdirectory.
	writeWorkFile("collide", []byte("as-file\n"), 0o644)
	mustClientGit(workDir, "add", "collide")
	mustClientGit(workDir, "commit", "-m", "chain 1: file collide")
	_ = os.Remove(filepath.Join(workDir, "collide"))
	writeWorkFile("collide/deep/nested.txt", []byte("as-dir\n"), 0o644)
	mustClientGit(workDir, "add", "-A")
	mustClientGit(workDir, "commit", "-m", "chain 2: file to dir collide/deep/nested.txt")
	writeWorkFile("collide/deep/extra.txt", []byte("chain-3\n"), 0o644)
	mustClientGit(workDir, "add", "collide/deep/extra.txt")
	mustClientGit(workDir, "commit", "-m", "chain 3: add extra inside subdir")

	subPushDir := filepath.Join(workDir, "collide", "deep")
	mustClientGit(subPushDir, "push", "origin", "feat/auth-v3")
	signedFeatChain := mustClientGit(workDir, "rev-parse", "HEAD")
	if remSHA, _ := fake.branchSHA("feat/auth-v3"); remSHA != signedFeatChain {
		t.Fatalf("after 3-commit subdir push: local=%q remote=%q", signedFeatChain, remSHA)
	}
	wantSubjects := "chain 3: add extra inside subdir\nchain 2: file to dir collide/deep/nested.txt\nchain 1: file collide"
	if got := mustGitStr(t, fake.bareDir, "log", "-n", "3", "--pretty=%s", signedFeatChain); got != wantSubjects {
		t.Fatalf("remote chain subjects =\n%s\nwant:\n%s", got, wantSubjects)
	}

	// Case 3: Cross-branch push HEAD:refs/heads/other while checked out on main leaves local main untouched.
	mustClientGit(workDir, "checkout", "main")
	writeWorkFile("local-main-only.txt", []byte("unpushed-on-main\n"), 0o644)
	mustClientGit(workDir, "add", "local-main-only.txt")
	mustClientGit(workDir, "commit", "-m", "feat: local commit pushed only to other")
	mainBeforeCrossPush := mustClientGit(workDir, "rev-parse", "refs/heads/main")

	mustClientGit(workDir, "push", "origin", "HEAD:refs/heads/other")
	remoteOtherSHA, ok := fake.branchSHA("other")
	if !ok || remoteOtherSHA == "" || remoteOtherSHA == mainBeforeCrossPush {
		t.Fatalf("expected distinct signed SHA on remote refs/heads/other, got %q", remoteOtherSHA)
	}
	if got := mustClientGit(workDir, "rev-parse", "refs/heads/main"); got != mainBeforeCrossPush {
		t.Fatalf("cross-branch push corrupted refs/heads/main: got %q, want %q", got, mainBeforeCrossPush)
	}
	if remMain, _ := fake.branchSHA("main"); remMain != signedMain0 {
		t.Fatalf("remote main changed to %q, want %q", remMain, signedMain0)
	}
	mustClientGit(workDir, "reset", "--hard", signedMain0)

	// Case 4: 2-parent merge commit push.
	mustClientGit(workDir, "checkout", "-b", "side-merge", signedMain0)
	writeWorkFile("side.txt", []byte("from-side\n"), 0o644)
	mustClientGit(workDir, "add", "side.txt")
	mustClientGit(workDir, "commit", "-m", "feat: side branch change")

	mustClientGit(workDir, "checkout", "main")
	writeWorkFile("main-only.txt", []byte("from-main\n"), 0o644)
	mustClientGit(workDir, "add", "main-only.txt")
	mustClientGit(workDir, "commit", "-m", "feat: main branch change")
	mustClientGit(workDir, "merge", "--no-ff", "side-merge", "-m", "Merge branch 'side-merge'")

	mustClientGit(workDir, "push", "origin", "main")
	signedMergeSHA, _ := fake.branchSHA("main")
	if mustClientGit(workDir, "rev-parse", "HEAD") != signedMergeSHA {
		t.Fatalf("merge push HEAD sync mismatch: remote=%q", signedMergeSHA)
	}
	mergeDAG := strings.Fields(mustGitStr(t, fake.bareDir, "rev-list", "--parents", "-n", "1", signedMergeSHA))
	if len(mergeDAG) != 3 {
		t.Fatalf("expected merge commit + 2 signed parents, got %v", mergeDAG)
	}
	for _, sha := range mergeDAG {
		if !strings.Contains(string(mustGitBytes(t, fake.bareDir, nil, "cat-file", "commit", sha)), "gpgsig -----BEGIN PGP SIGNATURE-----") {
			t.Fatalf("commit %s in merge DAG missing server gpgsig", sha)
		}
	}

	// Case 5: Non-fast-forward rejection (zero mid-push local fetch) & --force-with-lease (option cas) stale refusal vs valid rewrite.
	mergeTreeSHA := mustGitStr(t, fake.bareDir, "rev-parse", signedMergeSHA+"^{tree}")
	unseenRemoteSHA := strings.TrimSpace(string(mustGitBytes(t, fake.bareDir, []byte("remote-only advance\n"),
		"-c", "user.name=remote-peer", "-c", "user.email=peer@example.com",
		"commit-tree", mergeTreeSHA, "-p", signedMergeSHA)))
	if _, _, preCatErr := runClientGit(workDir, "cat-file", "-e", unseenRemoteSHA); preCatErr == nil {
		t.Fatalf("expected %s to be absent from local object store before push", unseenRemoteSHA)
	}
	writeWorkFile("ff-race.txt", []byte("concurrent-local\n"), 0o644)
	mustClientGit(workDir, "add", "ff-race.txt")
	mustClientGit(workDir, "commit", "-m", "feat: local commit racing unseen remote tip")
	advanceHook := func() {
		mustGitBytes(t, fake.bareDir, nil, "update-ref", "refs/heads/main", unseenRemoteSHA, signedMergeSHA)
	}
	fake.afterInfoRefs.Store(&advanceHook)
	if _, ffStderr, ffErr := runClientGit(workDir, "push", "origin", "main"); ffErr == nil || !strings.Contains(ffStderr, "non-fast-forward") {
		t.Fatalf("expected plain non-fast-forward push failure, err=%v stderr=%s", ffErr, ffStderr)
	}
	if _, _, postCatErr := runClientGit(workDir, "cat-file", "-e", unseenRemoteSHA); postCatErr == nil {
		t.Fatalf("rejected non-fast-forward push fetched unseen remote commit %s into local object store", unseenRemoteSHA)
	}

	mustClientGit(workDir, "reset", "--hard", signedMain0)
	writeWorkFile("rewritten.txt", []byte("cas-rewrite\n"), 0o644)
	mustClientGit(workDir, "add", "rewritten.txt")
	mustClientGit(workDir, "commit", "-m", "feat: rewritten history via force-with-lease")

	if _, _, casErr := runClientGit(workDir, "push", "--force-with-lease=refs/heads/main:"+signedMergeSHA, "origin", "main"); casErr == nil {
		t.Fatal("expected stale --force-with-lease git push to fail")
	}
	if _, _, casCatErr := runClientGit(workDir, "cat-file", "-e", unseenRemoteSHA); casCatErr == nil {
		t.Fatalf("rejected stale CAS push fetched unseen remote commit %s into local object store", unseenRemoteSHA)
	}
	if cur, _ := fake.branchSHA("main"); cur != unseenRemoteSHA {
		t.Fatalf("remote main mutated after rejected pushes: %q", cur)
	}

	mustClientGit(workDir, "push", "--force-with-lease=refs/heads/main:"+unseenRemoteSHA, "origin", "main")
	signedCAS, _ := fake.branchSHA("main")
	if signedCAS == unseenRemoteSHA || mustClientGit(workDir, "rev-parse", "HEAD") != signedCAS {
		t.Fatalf("valid --force-with-lease failed to sync: remote=%q", signedCAS)
	}

	// Case 6: Detached HEAD push & remote branch deletion (:feat/auth-v3).
	mustClientGit(workDir, "checkout", "--detach", signedCAS)
	writeWorkFile("detached.txt", []byte("detached\n"), 0o644)
	mustClientGit(workDir, "add", "detached.txt")
	mustClientGit(workDir, "commit", "-m", "feat: push from detached HEAD")
	mustClientGit(workDir, "push", "origin", "HEAD:refs/heads/detached-target")

	signedDetached, ok := fake.branchSHA("detached-target")
	if !ok || mustClientGit(workDir, "rev-parse", "HEAD") != signedDetached {
		t.Fatalf("detached HEAD did not sync to %q", signedDetached)
	}
	if sym, _, symErr := runClientGit(workDir, "symbolic-ref", "-q", "HEAD"); symErr == nil {
		t.Fatalf("expected HEAD to remain detached, got %q", sym)
	}

	mustClientGit(workDir, "push", "origin", ":feat/auth-v3")
	if _, stillExists := fake.branchSHA("feat/auth-v3"); stillExists {
		t.Fatal("expected remote refs/heads/feat/auth-v3 to be deleted")
	}
	if _, _, trErr := runClientGit(workDir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/feat/auth-v3"); trErr == nil {
		t.Fatal("expected local tracking ref refs/remotes/origin/feat/auth-v3 to be deleted")
	}
	if hits := proxyHits.Load(); hits != 0 {
		t.Fatalf("blackhole HTTP_PROXY received %d requests, want 0", hits)
	}
}
