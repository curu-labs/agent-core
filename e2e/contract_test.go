package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/gorilla/websocket"
)

type runnerProc struct {
	stderr *syncBuffer
	done   chan error
}

// startRunner launches a runner binary whose WebSocket is bridged over stdio into
// handler, so no TCP port is opened.
func startRunner(t *testing.T, bin string, handler http.Handler, args ...string) *runnerProc {
	t.Helper()
	ln := newChanListener()
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, append([]string{"--connect", "ws+stdio:///ws/runner"}, args...)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &runnerProc{stderr: &syncBuffer{}, done: make(chan error, 1)}
	cmd.Stderr = p.stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
	})
	ln.conns <- bridgeSubprocessStdio(out, in)
	return p
}

func waitRunner(t *testing.T, hub *runner.Hub, id string, p *runnerProc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := hub.WaitForRunner(ctx, id); err != nil {
		t.Fatalf("runner registration: %v %s", err, p.stderr.String())
	}
}

func summary(t *testing.T, hub *runner.Hub, id string) runner.RunnerSummary {
	t.Helper()
	for _, s := range hub.ListRunners(context.Background(), tenant.Principal{}) {
		if s.RunnerID == id {
			return s
		}
	}
	t.Fatalf("runner %s not listed", id)
	return runner.RunnerSummary{}
}

func checkExpectation(t *testing.T, name, ws string, want *protocol.ToolExpectation, got protocol.ToolExecuteResult) {
	t.Helper()
	if got.Status != want.Status {
		t.Errorf("%s: status %s want %s (%s)", name, got.Status, want.Status, got.Output)
		return
	}
	if want.OutputContains != "" && !strings.Contains(got.Output, want.OutputContains) {
		t.Errorf("%s: output %q lacks %q", name, got.Output, want.OutputContains)
	}
	if want.OutputExcludes != "" && strings.Contains(got.Output, want.OutputExcludes) {
		t.Errorf("%s: output %q contains %q", name, got.Output, want.OutputExcludes)
	}
	if want.OutputEquals != nil && got.Output != *want.OutputEquals {
		t.Errorf("%s: output %q want %q", name, got.Output, *want.OutputEquals)
	}
	if want.ExitCode != nil && (got.ExitCode == nil || *got.ExitCode != *want.ExitCode) {
		t.Errorf("%s: exit code %v want %d", name, got.ExitCode, *want.ExitCode)
	}
	if want.File != nil {
		b, err := os.ReadFile(filepath.Join(ws, want.File.Path))
		if err != nil || string(b) != want.File.Content {
			t.Errorf("%s: file %s = %q (%v) want %q", name, want.File.Path, b, err, want.File.Content)
		}
	}
}

// rebase moves an example into its own workspace subdirectory so fixtures never
// collide: path-like arguments get the prefix, and searches are scoped to it.
func rebase(t *testing.T, raw json.RawMessage, prefix string) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if fp, ok := m["file_path"].(string); ok {
		m["file_path"] = prefix + "/" + fp
	}
	if _, ok := m["pattern"]; ok {
		if _, has := m["path"]; !has {
			m["path"] = prefix
		}
	}
	out, _ := json.Marshal(m)
	return out
}

// TestCatalogExamplesAgainstRealRunner drives every runner example in
// specs/agent-rpc/tools through the hub into the runner built from this commit,
// by canonical name, after checking registration negotiated protocol 1.1.
func TestCatalogExamplesAgainstRealRunner(t *testing.T) {
	bin := requireRunnerBin(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	hub := runner.NewHub("")
	p := startRunner(t, bin, http.HandlerFunc(hub.ServeWS), "--runner-id", "contract", "--workspace", root, "--mode", "vm", "--once")
	waitRunner(t, hub, "contract", p)

	info, ok := hub.RunnerInfo(context.Background(), "contract")
	if !ok || info.ProtocolVersion != protocol.ProtocolVersion || !info.Sandboxed {
		t.Fatalf("negotiated runner info: %+v %v", info, ok)
	}
	if s := summary(t, hub, "contract"); s.RunnerVersion != protocol.CoreVersion {
		t.Fatalf("runner_version %q, want %q", s.RunnerVersion, protocol.CoreVersion)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ran := 0
	for _, tool := range protocol.Tools().All() {
		if tool.Executor != protocol.ExecutorRunner {
			continue
		}
		if !slices.Contains(info.Capabilities, tool.Capability) {
			t.Errorf("runner does not advertise %s required by %s", tool.Capability, tool.Name)
			continue
		}
		for _, ex := range tool.Examples {
			ran++
			name := tool.Name + "/" + ex.Name
			prefix := fmt.Sprintf("ex%02d", ran)
			for rel, content := range ex.SetupFiles {
				full := filepath.Join(root, prefix, rel)
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			args := rebase(t, ex.Arguments, prefix)
			session := "contract-" + prefix
			call := func(toolName string, a json.RawMessage, id string) protocol.ToolExecuteResult {
				t.Helper()
				res, err := hub.ExecuteTool(ctx, "contract", protocol.ToolExecuteParams{
					ExecutionID: id, SessionID: session, TurnID: "t1", ToolName: toolName, Arguments: a, TimeoutMs: 10_000,
				}, nil)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				return res
			}
			if ex.ReadFirst {
				var fp struct {
					FilePath string `json:"file_path"`
				}
				_ = json.Unmarshal(args, &fp)
				pre, _ := json.Marshal(fp)
				if r := call("fs.read", pre, session+"-pre"); r.Status != protocol.ToolStatusOk {
					t.Fatalf("%s: pre-read: %s", name, r.Output)
				}
			}
			checkExpectation(t, name, filepath.Join(root, prefix), ex.Expect, call(tool.Name, args, session))
		}
	}
	if ran == 0 {
		t.Fatal("no runner examples executed")
	}
}

// TestLegacyRunnerAgainstNewServer connects a released agent-core v0.1.x runner
// (protocol 1.0: no version fields, model-facing names only for background and
// worktree tools) to this server. CI downloads it into VCODER_LEGACY_RUNNER_BIN.
func TestLegacyRunnerAgainstNewServer(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("VCODER_LEGACY_RUNNER_BIN"))
	if bin == "" {
		t.Skip("VCODER_LEGACY_RUNNER_BIN not set; skipping old-runner compatibility test")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "legacy.txt"), []byte("from the old days\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hub := runner.NewHub("")
	p := startRunner(t, bin, http.HandlerFunc(hub.ServeWS), "--runner-id", "legacy", "--workspace", root, "--mode", "desktop", "--once")
	waitRunner(t, hub, "legacy", p)

	info, _ := hub.RunnerInfo(context.Background(), "legacy")
	if info.ProtocolVersion != protocol.LegacyProtocolVersion || info.Sandboxed {
		t.Fatalf("legacy runner info: %+v", info)
	}
	for _, c := range []string{"fs.read", "bash.exec", "bash.background", "worktree"} {
		if !slices.Contains(info.Capabilities, c) {
			t.Errorf("legacy runner should have capability %s: %v", c, info.Capabilities)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exec := func(tool, args string) protocol.ToolExecuteResult {
		t.Helper()
		res, err := hub.ExecuteTool(ctx, "legacy", protocol.ToolExecuteParams{
			ExecutionID: "legacy-" + tool, SessionID: "legacy", TurnID: "t1", ToolName: tool, Arguments: json.RawMessage(args), TimeoutMs: 10_000,
		}, nil)
		if err != nil {
			t.Fatalf("%s: %v %s", tool, err, p.stderr.String())
		}
		return res
	}
	// Canonical names the old runner already knew.
	if r := exec("fs.read", `{"file_path":"legacy.txt"}`); r.Status != protocol.ToolStatusOk || !strings.Contains(r.Output, "from the old days") {
		t.Fatalf("fs.read on legacy runner: %+v", r)
	}
	if r := exec("bash.exec", `{"command":"echo legacy-ok"}`); r.Status != protocol.ToolStatusOk || !strings.Contains(r.Output, "legacy-ok") {
		t.Fatalf("bash.exec on legacy runner: %+v", r)
	}
	// New canonical names must be downgraded to the names the 1.0 runner dispatches.
	if r := exec("bash.task_output", `{"task_id":"task_missing"}`); !strings.Contains(r.Output, "not found") {
		t.Fatalf("bash.task_output was not downgraded to TaskOutput: %+v", r)
	}
	if r := exec("worktree.exit", `{}`); r.Status != protocol.ToolStatusOk {
		t.Fatalf("worktree.exit was not downgraded to ExitWorktree: %+v", r)
	}
	// The model-facing name an engine might still pass resolves too.
	if r := exec("Read", `{"file_path":"legacy.txt"}`); r.Status != protocol.ToolStatusOk {
		t.Fatalf("Read on legacy runner: %+v", r)
	}
}

// TestRunnerStopsOnProtocolRejection checks the runner gives up with the server's
// upgrade hint instead of reconnecting forever when its protocol is not spoken.
func TestRunnerStopsOnProtocolRejection(t *testing.T) {
	bin := requireRunnerBin(t)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	rejecting := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var req protocol.RawFrame
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		rej := protocol.RpcError{Code: protocol.CodeProtocolUnsupported, Message: "upgrade vcoder-runner to the agent-core 9.0.0 release"}
		_ = conn.WriteJSON(protocol.RawFrame{JSONRPC: protocol.JSONRPCVersion, ID: req.ID, Error: &rej})
		_, _, _ = conn.ReadMessage()
	})
	// No --once: a transient failure would be retried, a protocol rejection must not.
	p := startRunner(t, bin, rejecting, "--runner-id", "too-new", "--workspace", t.TempDir())
	select {
	case err := <-p.done:
		if err == nil {
			t.Fatal("runner exited successfully after a protocol rejection")
		}
		if out := p.stderr.String(); !strings.Contains(out, "upgrade vcoder-runner") || !strings.Contains(out, protocol.ProtocolVersion) {
			t.Fatalf("runner did not surface the upgrade hint: %s", out)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("runner kept retrying after a protocol rejection: %s", p.stderr.String())
	}
}
