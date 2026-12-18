package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func assertCLIErrorCode(t *testing.T, label, stdout, stderr string, exitCode int, wantCode contracts.ErrorCode) {
	t.Helper()
	if exitCode == 0 {
		t.Fatalf("%s: expected non-zero exit code with %s, got code=0 stdout=%s stderr=%s", label, wantCode, stdout, stderr)
	}
	combined := stdout + "\n" + stderr
	if !strings.Contains(combined, string(wantCode)) {
		t.Fatalf("%s: expected %s in output, got code=%d stdout=%q stderr=%q", label, wantCode, exitCode, stdout, stderr)
	}
	// When --json is passed, CLI emits structured JSON error with code, message, hint, retryable.
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		trimmed = strings.TrimSpace(stderr)
	}
	if strings.HasPrefix(trimmed, "{") {
		var errObj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &errObj); err != nil {
			t.Fatalf("%s: invalid JSON error output %q: %v", label, trimmed, err)
		}
		if errObj["code"] != string(wantCode) {
			t.Fatalf("%s: JSON error code = %v, want %s (raw=%s)", label, errObj["code"], wantCode, trimmed)
		}
		if _, ok := errObj["message"]; !ok {
			t.Fatalf("%s: JSON error missing message: %s", label, trimmed)
		}
		if _, ok := errObj["retryable"]; !ok {
			t.Fatalf("%s: JSON error missing retryable: %s", label, trimmed)
		}
	}
}

func setupShimsWithBusyMarker(t *testing.T, orchestratorBin, volsDir, busyMarkerPath string) string {
	t.Helper()
	shimDir := setupShims(t, orchestratorBin, volsDir)

	// Enhance devcontainer shim so "sleep-busy" touches busyMarkerPath and sleeps briefly
	// to deterministically test ERR_SLOT_BUSY during active exec.
	dcShim := fmt.Sprintf(`#!/usr/bin/env python3
import json, sys, time

args = sys.argv[1:]
marker = %q
if not args:
    sys.exit(0)
sub = args[0]
if sub == "read-configuration":
    print(json.dumps({"configuration": {"image": "node:24.11-alpine3.22"}}))
    sys.exit(0)
if sub == "up":
    print(json.dumps({"outcome": "success", "containerId": "ctr-shim-1"}))
    sys.exit(0)
if sub == "exec":
    if any("sleep-busy" in a for a in args):
        with open(marker, "w") as f:
            f.write("running\n")
        time.sleep(2.0)
        print("sleep-busy-done")
        sys.exit(0)
    if "--" in args:
        idx = args.index("--")
        cmd = args[idx + 1:]
        print("exec:" + " ".join(cmd))
    sys.exit(0)
sys.exit(0)
`, busyMarkerPath)

	if err := os.WriteFile(filepath.Join(shimDir, "devcontainer"), []byte(dcShim), 0o755); err != nil {
		t.Fatal(err)
	}
	return shimDir
}

func TestAcceptance_SessionIsolationCoordinatorAndTakeover(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket daemon tests run inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)

	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	busyMarker := filepath.Join(base, "exec-busy.marker")
	for _, d := range []string{projectsRoot, stateDir, volsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	shimDir := setupShimsWithBusyMarker(t, orchestratorBin, volsDir, busyMarker)
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
	})

	sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}

	// Seed a project for @main read verification.
	syncReqBytes, _ := json.Marshal(contracts.ProjectSyncRequest{
		Name:  "iso-demo",
		Files: map[string]string{"main.txt": "hello-from-main\n"},
	})
	if out, stderr, code := runCLIWithEnv(t, orchestratorBin, sockEnv, string(syncReqBytes), "project_sync", "--stdin-json", "--json"); code != 0 {
		t.Fatalf("project_sync failed (code=%d): stdout=%s stderr=%s", code, out, stderr)
	}

	// 1. Worker A acquires slot with session_id=sess-a and root_session_id=coord-1.
	acqOut, acqErr, acqCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"acquire", "--holder", "worker-a", "--session", "sess-a", "--root-session", "coord-1",
		"--inline-json", `{"image":"node:24.11-alpine3.22"}`, "--json",
	)
	if acqCode != 0 {
		t.Fatalf("worker-a acquire failed (code=%d): stdout=%s stderr=%s", acqCode, acqOut, acqErr)
	}
	if strings.Contains(acqOut, "lease_token") {
		t.Fatalf("CLI acquire leaked lease_token: %s", acqOut)
	}
	var acq contracts.AcquireResponse
	if err := json.Unmarshal([]byte(acqOut), &acq); err != nil || acq.SlotID == "" {
		t.Fatalf("decode acquire: %v (%s)", err, acqOut)
	}
	// Stateless CLI must never create .current-slot.
	if _, err := os.Stat(filepath.Join(root, ".current-slot")); !os.IsNotExist(err) {
		t.Fatalf(".current-slot must not be created in workspace")
	}

	// Worker A writes a file and runs exec.
	wOut, wErr, wCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"write", "--slot", acq.SlotID, "--session", "sess-a", "--path", "work.txt", "--content", "owner-v1\n", "--json",
	)
	if wCode != 0 {
		t.Fatalf("worker-a write failed: stdout=%s stderr=%s", wOut, wErr)
	}
	var wResp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(wOut), &wResp)

	exOut, exErr, exCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"exec", "--slot", acq.SlotID, "--session", "sess-a", "--json", "--", "echo", "owner-exec-ok",
	)
	if exCode != 0 || !strings.Contains(exOut, "owner-exec-ok") {
		t.Fatalf("worker-a exec failed (code=%d): stdout=%s stderr=%s", exCode, exOut, exErr)
	}

	// 2. Foreign worker B (sess-b) CAN read/glob/grep/diff/get/status on Worker A's slot and @main.
	for _, tc := range []struct {
		label string
		args  []string
		want  string
	}{
		{"foreign read slot", []string{"read", "--slot", acq.SlotID, "--path", "work.txt", "--json"}, "owner-v1"},
		{"foreign read @main", []string{"read", "--slot", "@main", "--project", "iso-demo", "--path", "main.txt", "--json"}, "hello-from-main"},
		{"foreign glob", []string{"glob", "--slot", acq.SlotID, "--pattern", "*.txt", "--json"}, "work.txt"},
		{"foreign grep", []string{"grep", "--slot", acq.SlotID, "--pattern", "owner-v1", "--json"}, "owner-v1"},
		{"foreign diff @main", []string{"diff", "--slot", "@main", "--project", "iso-demo", "--json"}, "{"},
		{"foreign get", []string{"get", "--slot", acq.SlotID, "--path", "work.txt", "--json"}, base64.StdEncoding.EncodeToString([]byte("owner-v1\n"))},
		{"foreign status", []string{"status", "--json"}, acq.SlotID},
	} {
		out, errOut, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "", tc.args...)
		if code != 0 || !strings.Contains(out, tc.want) {
			t.Fatalf("%s failed (code=%d): stdout=%s stderr=%s", tc.label, code, out, errOut)
		}
	}

	// 3. Foreign worker B (sess-b) gets ERR_FOREIGN_SESSION on write, edit, put, exec, park, release, resume.
	patchB64 := base64.StdEncoding.EncodeToString([]byte(`{"target":"owner-v1","replacement":"pwned"}`))
	for _, tc := range []struct {
		label string
		args  []string
	}{
		{"foreign write", []string{"write", "--slot", acq.SlotID, "--session", "sess-b", "--path", "work.txt", "--content", "hack", "--json"}},
		{"foreign edit", []string{"edit", "--slot", acq.SlotID, "--session", "sess-b", "--path", "work.txt", "--expected-sha256", wResp.SHA256, "--patch-b64", patchB64, "--json"}},
		{"foreign put", []string{"put", "--slot", acq.SlotID, "--session", "sess-b", "--path", "bin.dat", "--data-b64", "YWI=", "--json"}},
		{"foreign exec", []string{"exec", "--slot", acq.SlotID, "--session", "sess-b", "--json", "--", "echo", "nope"}},
		{"foreign park", []string{"park", "--slot", acq.SlotID, "--holder", "worker-b", "--session", "sess-b", "--json"}},
		{"foreign release", []string{"release", "--slot", acq.SlotID, "--holder", "worker-b", "--session", "sess-b", "--discard", "--json"}},
		{"foreign resume", []string{"resume", "--slot", acq.SlotID, "--holder", "worker-b", "--session", "sess-b", "--json"}},
	} {
		out, errOut, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "", tc.args...)
		assertCLIErrorCode(t, tc.label, out, errOut, code, contracts.ErrForeignSession)
	}

	// 4. Coordinator (coord-1, matching root_session_sha256):
	//    - Cannot mutate/exec (ERR_FOREIGN_SESSION)
	//    - CAN park and resume without --takeover
	out, errOut, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"write", "--slot", acq.SlotID, "--session", "coord-1", "--path", "work.txt", "--content", "coord-write", "--json",
	)
	assertCLIErrorCode(t, "coordinator write", out, errOut, code, contracts.ErrForeignSession)

	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"exec", "--slot", acq.SlotID, "--session", "coord-1", "--json", "--", "echo", "coord-exec",
	)
	assertCLIErrorCode(t, "coordinator exec", out, errOut, code, contracts.ErrForeignSession)

	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"park", "--slot", acq.SlotID, "--session", "coord-1", "--json",
	)
	if code != 0 {
		t.Fatalf("coordinator park without --takeover failed (code=%d): stdout=%s stderr=%s", code, out, errOut)
	}

	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"resume", "--slot", acq.SlotID, "--holder", "worker-a2", "--session", "sess-a2", "--root-session", "coord-1", "--json",
	)
	if code != 0 {
		t.Fatalf("coordinator resume without --takeover failed (code=%d): stdout=%s stderr=%s", code, out, errOut)
	}
	if strings.Contains(out, "lease_token") {
		t.Fatalf("CLI resume leaked lease_token: %s", out)
	}

	// 5. New coordinator (coord-2) takes over seamlessly with --takeover; workspace files preserved.
	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"resume", "--slot", acq.SlotID, "--holder", "coord-2", "--session", "coord-2", "--root-session", "coord-2", "--takeover", "--json",
	)
	if code != 0 {
		t.Fatalf("new coordinator resume --takeover failed (code=%d): stdout=%s stderr=%s", code, out, errOut)
	}
	if strings.Contains(out, "lease_token") {
		t.Fatalf("takeover resume leaked lease_token: %s", out)
	}
	// Verify file from worker-a is preserved intact.
	rOut, rErr, rCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"read", "--slot", acq.SlotID, "--path", "work.txt", "--json",
	)
	if rCode != 0 || !strings.Contains(rOut, "owner-v1") {
		t.Fatalf("workspace file lost after takeover (code=%d): stdout=%s stderr=%s", rCode, rOut, rErr)
	}
	// New coordinator can now exec.
	exOut, exErr, exCode = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"exec", "--slot", acq.SlotID, "--session", "coord-2", "--json", "--", "echo", "coord2-ok",
	)
	if exCode != 0 || !strings.Contains(exOut, "coord2-ok") {
		t.Fatalf("coord-2 exec after takeover failed (code=%d): stdout=%s stderr=%s", exCode, exOut, exErr)
	}

	// 6. Active exec blocks --takeover with ERR_SLOT_BUSY.
	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		_, _, _ = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
			"exec", "--slot", acq.SlotID, "--session", "coord-2", "--json", "--", "sleep-busy",
		)
	}()

	// Wait for busy marker file so we know exec is actively in-flight in the daemon.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(busyMarker); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(busyMarker); err != nil {
		t.Fatalf("timed out waiting for sleep-busy exec to start")
	}

	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"resume", "--slot", acq.SlotID, "--holder", "coord-3", "--session", "coord-3", "--takeover", "--json",
	)
	assertCLIErrorCode(t, "takeover resume during active exec", out, errOut, code, contracts.ErrSlotBusy)

	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"release", "--slot", acq.SlotID, "--session", "coord-3", "--takeover", "--discard", "--json",
	)
	assertCLIErrorCode(t, "takeover release during active exec", out, errOut, code, contracts.ErrSlotBusy)

	<-execDone

	// Once exec completes, takeover release succeeds cleanly.
	out, errOut, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"release", "--slot", acq.SlotID, "--session", "coord-3", "--takeover", "--discard", "--json",
	)
	if code != 0 {
		t.Fatalf("takeover release after exec completed failed (code=%d): stdout=%s stderr=%s", code, out, errOut)
	}
}

func TestAcceptance_SafeContentTransferAndAtomicEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket daemon tests run inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)

	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{projectsRoot, stateDir, volsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	shimDir := setupShims(t, orchestratorBin, volsDir)
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
	})
	sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}

	acqOut, acqErr, acqCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"acquire", "--holder", "transfer-worker", "--session", "sess-tr",
		"--inline-json", `{"image":"node:24.11-alpine3.22"}`, "--json",
	)
	if acqCode != 0 {
		t.Fatalf("acquire failed: stdout=%s stderr=%s", acqOut, acqErr)
	}
	var acq contracts.AcquireResponse
	_ = json.Unmarshal([]byte(acqOut), &acq)
	defer func() {
		_, _, _ = runCLIWithEnv(t, orchestratorBin, sockEnv, "",
			"release", "--slot", acq.SlotID, "--session", "sess-tr", "--discard", "--json",
		)
	}()

	// 1. write --content-b64 with quotes, $VARS, redirects >, <, backticks, newlines
	specialContent := "line1: \"double\" and 'single'\nline2: $HOME > /tmp/out < /dev/null\nline3: `backtick` && || \\slash\\\n"
	contentB64 := base64.StdEncoding.EncodeToString([]byte(specialContent))
	wOut, wErr, wCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"write", "--slot", acq.SlotID, "--session", "sess-tr", "--path", "special.txt", "--content-b64", contentB64, "--json",
	)
	if wCode != 0 {
		t.Fatalf("write --content-b64 failed (code=%d): stdout=%s stderr=%s", wCode, wOut, wErr)
	}
	var wResp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(wOut), &wResp)

	rOut, rErr, rCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"read", "--slot", acq.SlotID, "--path", "special.txt", "--json",
	)
	if rCode != 0 {
		t.Fatalf("read special.txt failed: stdout=%s stderr=%s", rOut, rErr)
	}
	var rResp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(rOut), &rResp)
	if rResp.Content != specialContent {
		t.Fatalf("write --content-b64 round-trip mismatch:\ngot:  %q\nwant: %q", rResp.Content, specialContent)
	}

	// 2. write --stdin with special characters
	stdinContent := "alpha=\"$1\" > out\nbeta='two'\n"
	w2Out, w2Err, w2Code := runCLIWithEnv(t, orchestratorBin, sockEnv, stdinContent,
		"write", "--slot", acq.SlotID, "--session", "sess-tr", "--path", "stdin.txt", "--stdin", "--json",
	)
	if w2Code != 0 {
		t.Fatalf("write --stdin failed (code=%d): stdout=%s stderr=%s", w2Code, w2Out, w2Err)
	}
	r2Out, _, r2Code := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"read", "--slot", acq.SlotID, "--path", "stdin.txt", "--json",
	)
	var r2Resp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(r2Out), &r2Resp)
	if r2Code != 0 || r2Resp.Content != stdinContent {
		t.Fatalf("write --stdin round-trip mismatch: got %q want %q", r2Resp.Content, stdinContent)
	}

	// 3. edit --patch-b64 single {target, replacement} with CAS
	singlePatch, _ := json.Marshal(map[string]any{
		"target":      `line1: "double" and 'single'`,
		"replacement": `line1: "$REPLACED" > 'ok'`,
	})
	e1Out, e1Err, e1Code := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"edit", "--slot", acq.SlotID, "--session", "sess-tr", "--path", "special.txt",
		"--expected-sha256", rResp.SHA256, "--patch-b64", base64.StdEncoding.EncodeToString(singlePatch), "--json",
	)
	if e1Code != 0 {
		t.Fatalf("edit --patch-b64 single failed (code=%d): stdout=%s stderr=%s", e1Code, e1Out, e1Err)
	}
	var e1Resp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(e1Out), &e1Resp)

	// 4. Atomic rollback on batch edit where 2nd edit fails
	failingBatch, _ := json.Marshal(map[string]any{
		"edits": []map[string]string{
			{"target": `$HOME > /tmp/out`, "replacement": `$SHOULD_ROLLBACK`},
			{"target": `NON_EXISTENT_NEEDLE`, "replacement": `nope`},
		},
	})
	fbOut, fbErr, fbCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"edit", "--slot", acq.SlotID, "--session", "sess-tr", "--path", "special.txt",
		"--expected-sha256", e1Resp.SHA256, "--patch-b64", base64.StdEncoding.EncodeToString(failingBatch), "--json",
	)
	if fbCode == 0 {
		t.Fatalf("expected failing batch edit to return non-zero, got stdout=%s stderr=%s", fbOut, fbErr)
	}
	afterFailOut, _, _ := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"read", "--slot", acq.SlotID, "--path", "special.txt", "--json",
	)
	var afterFail contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(afterFailOut), &afterFail)
	if afterFail.SHA256 != e1Resp.SHA256 || strings.Contains(afterFail.Content, "$SHOULD_ROLLBACK") {
		t.Fatalf("batch edit was not atomic! sha=%s want=%s content=%q", afterFail.SHA256, e1Resp.SHA256, afterFail.Content)
	}

	// 5. edit --patch-b64 batch {edits: [...]} succeeds atomically
	okBatch, _ := json.Marshal(map[string]any{
		"edits": []map[string]string{
			{"target": `$HOME > /tmp/out`, "replacement": `$NEW_HOME >> /tmp/log`},
			{"target": "`backtick`", "replacement": "'quoted'"},
		},
	})
	e2Out, e2Err, e2Code := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"edit", "--slot", acq.SlotID, "--session", "sess-tr", "--path", "special.txt",
		"--expected-sha256", e1Resp.SHA256, "--patch-b64", base64.StdEncoding.EncodeToString(okBatch), "--json",
	)
	if e2Code != 0 {
		t.Fatalf("edit --patch-b64 batch failed (code=%d): stdout=%s stderr=%s", e2Code, e2Out, e2Err)
	}
	var e2Resp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(e2Out), &e2Resp)

	// 6. edit --stdin-json with CAS
	stdinEditJSON, _ := json.Marshal(map[string]any{
		"slot_id":         acq.SlotID,
		"session_id":      "sess-tr",
		"path":            "special.txt",
		"expected_sha256": e2Resp.SHA256,
		"target":          `\slash\`,
		"replacement":     `\\escaped\\`,
	})
	e3Out, e3Err, e3Code := runCLIWithEnv(t, orchestratorBin, sockEnv, string(stdinEditJSON),
		"edit", "--stdin-json", "--json",
	)
	if e3Code != 0 {
		t.Fatalf("edit --stdin-json failed (code=%d): stdout=%s stderr=%s", e3Code, e3Out, e3Err)
	}

	finalOut, _, _ := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"read", "--slot", acq.SlotID, "--path", "special.txt", "--json",
	)
	var finalRead contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(finalOut), &finalRead)
	for _, wantSub := range []string{`"$REPLACED" > 'ok'`, `$NEW_HOME >> /tmp/log`, `'quoted'`, `\\escaped\\`} {
		if !strings.Contains(finalRead.Content, wantSub) {
			t.Fatalf("final edited content missing %q:\n%s", wantSub, finalRead.Content)
		}
	}

	// 7. Reject legacy old_text/new_text via --stdin-json
	legacyJSON, _ := json.Marshal(map[string]any{
		"slot_id":         acq.SlotID,
		"session_id":      "sess-tr",
		"path":            "special.txt",
		"expected_sha256": finalRead.SHA256,
		"old_text":        "quoted",
		"new_text":        "legacy",
	})
	legOut, legErr, legCode := runCLIWithEnv(t, orchestratorBin, sockEnv, string(legacyJSON),
		"edit", "--stdin-json", "--json",
	)
	assertCLIErrorCode(t, "legacy old_text/new_text edit", legOut, legErr, legCode, contracts.ErrInvalidArgument)

	// 8. put --data-b64 and get round-trip
	binPayload := []byte{0x00, 0x01, 0xfe, 0xff, 'A', 'Z'}
	putOut, putErr, putCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"put", "--slot", acq.SlotID, "--session", "sess-tr", "--path", "blob.bin",
		"--data-b64", base64.StdEncoding.EncodeToString(binPayload), "--json",
	)
	if putCode != 0 {
		t.Fatalf("put --data-b64 failed (code=%d): stdout=%s stderr=%s", putCode, putOut, putErr)
	}
	getOut, getErr, getCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "",
		"get", "--slot", acq.SlotID, "--path", "blob.bin", "--json",
	)
	if getCode != 0 {
		t.Fatalf("get blob.bin failed (code=%d): stdout=%s stderr=%s", getCode, getOut, getErr)
	}
	var getResp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(getOut), &getResp)
	decoded, err := base64.StdEncoding.DecodeString(getResp.DataBase64)
	if err != nil || string(decoded) != string(binPayload) {
		t.Fatalf("get blob.bin payload mismatch: got %x want %x (err=%v)", decoded, binPayload, err)
	}
}

func TestAcceptance_OperatorTTYBarrierAndZeroLeaks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket daemon tests run inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)

	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{projectsRoot, stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, nil)
	sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}

	// 1. Without owner TTY (non-interactive pipes): operator and rescue purge MUST fail with ERR_HOLDER_FORBIDDEN.
	for _, tc := range []struct {
		label string
		stdin string
		args  []string
	}{
		{"operator pool without TTY", "", []string{"operator", "pool", "--socket", sockPath, "--json"}},
		{"operator pause without TTY", "", []string{"operator", "pause", "--socket", sockPath, "--on", "--json"}},
		{"rescue purge without TTY", "", []string{"rescue", "purge", "--socket", sockPath, "--archive-id", "arch-1", "--json"}},
		{"rescue_purge without TTY", "", []string{"rescue_purge", "--json"}},
	} {
		out, errOut, code := runCLIWithEnv(t, orchestratorBin, sockEnv, tc.stdin, tc.args...)
		assertCLIErrorCode(t, tc.label, out, errOut, code, contracts.ErrHolderForbidden)
	}

	// 1b. Without owner TTY (non-interactive pipe, e.g. pin-vault / docker exec -i): auth-unlock with piped stdin succeeds.
	noTTYOut, noTTYErr, noTTYCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "secret-token\n",
		"auth-unlock", "--socket", sockPath, "--key", "k1", "--json",
	)
	if noTTYCode != 0 || !strings.Contains(noTTYOut, `"key": "k1"`) {
		t.Fatalf("auth-unlock without TTY + piped stdin failed (code=%d): stdout=%s stderr=%s", noTTYCode, noTTYOut, noTTYErr)
	}

	// 2. With owner PTY on stderr and secret piped via stdin: auth-unlock and operator pool succeed!
	uOut, uErr, uCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "ghp_PipedSecretWithPTY\n",
		"auth-unlock", "--socket", sockPath, "--key", "tty-key", "--json",
	)
	if uCode != 0 || !strings.Contains(uOut, `"key": "tty-key"`) {
		t.Fatalf("auth-unlock with owner PTY + stdin pipe failed (code=%d): stdout=%s stderr=%s", uCode, uOut, uErr)
	}

	pOut, pErr, pCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "",
		"operator", "pool", "--socket", sockPath, "--json",
	)
	if pCode != 0 || !strings.Contains(pOut, `"version": "v1"`) {
		t.Fatalf("operator pool with owner PTY failed (code=%d): stdout=%s stderr=%s", pCode, pOut, pErr)
	}

	// 3. Agent commands reject --socket and --lease-token, and require explicit --slot.
	for _, tc := range []struct {
		label string
		args  []string
	}{
		{"agent status --socket", []string{"status", "--socket", sockPath, "--json"}},
		{"agent exec --lease-token", []string{"exec", "--slot", "slot-1", "--lease-token", "tok", "--json", "--", "echo", "hi"}},
		{"agent read missing --slot", []string{"read", "--path", "a.txt", "--json"}},
	} {
		out, errOut, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "", tc.args...)
		assertCLIErrorCode(t, tc.label, out, errOut, code, contracts.ErrInvalidArgument)
	}
}
