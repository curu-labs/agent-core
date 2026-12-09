package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/session"
)

func TestOldSessionCannotWriteNewDesktopWorkspace(t *testing.T) {
	bin := requireRunnerBin(t)
	workspaceA, workspaceB := t.TempDir(), t.TempDir()
	identity := func(root string) string { return fmt.Sprintf("desktop::workspace::%x", sha256.Sum256([]byte(root))) }
	idA, idB := identity(workspaceA), identity(workspaceB)
	store, err := session.NewMemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hub := runner.NewHub("")
	ln := newChanListener()
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(hub.ServeWS)}
	go srv.Serve(ln)
	defer srv.Close()
	start := func(id, workspace string) func() {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, bin, "--connect", "ws+stdio:///ws/runner", "--runner-id", id, "--workspace", workspace, "--mode", "desktop", "--once")
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr syncBuffer
		cmd.Stderr = &stderr
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		stop := func() { once.Do(func() { cancel(); _ = cmd.Wait() }) }
		t.Cleanup(stop)
		ln.conns <- bridgeSubprocessStdio(out, in)
		// Generous bound: the first exec of a freshly built runner (macOS signature
		// check, cold CI runners under -race) can take several seconds.
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer waitCancel()
		if err = hub.WaitForRunner(waitCtx, id); err != nil {
			t.Fatalf("runner registration: %v %s", err, stderr.String())
		}
		return stop
	}
	stopA := start(idA, workspaceA)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	meta, err := store.CreateSession(ctx, session.SessionMeta{RunnerID: idA})
	if err != nil {
		t.Fatal(err)
	}
	stopA()
	_ = start(idB, workspaceB)
	// Reload the persisted session just as a later cloud request does. Switching
	// the desktop must not rewrite its binding to the currently connected runner.
	meta, err = store.GetSession(ctx, meta.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	params := protocol.ToolExecuteParams{ExecutionID: "old-session-write", IdempotencyKey: "old-session-write", SessionID: meta.SessionID, TurnID: "turn-old", ToolName: "fs.write", Arguments: json.RawMessage(`{"file_path":"old-session.txt","content":"must not reach B"}`), TimeoutMs: 1000}
	for {
		_, err = hub.ExecuteTool(ctx, meta.RunnerID, params, nil)
		if errors.Is(err, runner.ErrRunnerOffline) {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("old runner did not go offline: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	for _, root := range []string{workspaceA, workspaceB} {
		if _, err = os.Stat(filepath.Join(root, "old-session.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old session wrote to %s: %v", root, err)
		}
	}
	// Prove B really is connected, rather than passing only because both runners
	// are offline after the transition.
	if _, err = hub.WorkspaceSnapshot(ctx, idB, protocol.WorkspaceSnapshotParams{}); err != nil {
		t.Fatalf("new workspace unavailable: %v", err)
	}
}
