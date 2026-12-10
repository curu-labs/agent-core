package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/cluster"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/gorilla/websocket"
)

func dialHub(t *testing.T, hub *Hub, onCall func(method string, params json.RawMessage) (any, *protocol.RpcError)) (*protocol.Peer, context.Context) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(hub.ServeWS))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var handler protocol.RequestHandler
	if onCall != nil {
		handler = func(_ context.Context, method string, params json.RawMessage) (any, *protocol.RpcError) {
			return onCall(method, params)
		}
	}
	peer := protocol.NewPeer(conn, handler, nil)
	t.Cleanup(peer.Close)
	go peer.Serve(ctx)
	return peer, ctx
}

// waitPublished waits for the hub to publish a runner. The hub publishes it
// only after the register response is written, so the response can reach the
// test first.
func waitPublished(t *testing.T, ctx context.Context, hub *Hub, runnerID string) {
	t.Helper()
	if err := hub.WaitForRunner(ctx, runnerID); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterRejectsUnsupportedProtocolMajor(t *testing.T) {
	hub := NewHub("")
	peer, ctx := dialHub(t, hub, nil)
	var res protocol.RunnerRegisterResult
	err := peer.Call(ctx, "runner.register", protocol.RunnerRegisterParams{
		RunnerID: "future", Mode: protocol.RunnerModeCloudVM, ProtocolVersion: "2.0", Capabilities: []string{"fs.read"},
	}, &res)
	var rpcErr *protocol.RpcError
	if !errors.As(err, &rpcErr) || rpcErr.Code != protocol.CodeProtocolUnsupported || !strings.Contains(rpcErr.Message, "upgrade") {
		t.Fatalf("want protocol rejection with upgrade hint, got %v", err)
	}
	if _, ok := hub.RunnerInfo(ctx, "future"); ok {
		t.Fatal("a rejected runner must not be routable")
	}
}

func TestRegisterNegotiatesVersionAndSandbox(t *testing.T) {
	dir := cluster.NewMemoryRunnerDirectory()
	hub := NewClusterHub("", HubOptions{PodID: "pod", Directory: dir})
	peer, ctx := dialHub(t, hub, nil)
	no := false
	var res protocol.RunnerRegisterResult
	if err := peer.Call(ctx, "runner.register", protocol.RunnerRegisterParams{
		RunnerID: "new", Mode: protocol.RunnerModeCloudVM, ProtocolVersion: "1.1", RunnerVersion: "0.2.0",
		Sandboxed: &no, Capabilities: []string{"fs.read"},
	}, &res); err != nil {
		t.Fatal(err)
	}
	waitPublished(t, ctx, hub, "new")
	if res.ServerVersion != protocol.CoreVersion || res.ProtocolVersion != protocol.ProtocolVersion {
		t.Fatalf("register result: %+v", res)
	}
	info, ok := hub.RunnerInfo(ctx, "new")
	if !ok || info.Sandboxed || info.ProtocolVersion != "1.1" || !slices.Equal(info.Capabilities, []string{"fs.read"}) {
		t.Fatalf("explicit sandboxed=false must win over cloud_vm mode, capabilities taken as reported: %+v", info)
	}
	// Peer pods see the same negotiated view through the shared directory.
	route, ok, _ := dir.GetRoute(ctx, "new")
	if !ok || route.ProtocolVersion != "1.1" || route.Sandboxed || !slices.Equal(route.Capabilities, []string{"fs.read"}) {
		t.Fatalf("route: %+v", route)
	}
}

func TestLegacyRegisterGetsLegacyResponse(t *testing.T) {
	hub := NewHub("")
	peer, ctx := dialHub(t, hub, nil)
	var raw json.RawMessage
	if err := peer.Call(ctx, "runner.register", protocol.RunnerRegisterParams{
		RunnerID: "old", Mode: protocol.RunnerModeDesktopLocal, Capabilities: []string{"fs.read", "bash.exec"},
	}, &raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "protocol_version") {
		t.Fatalf("1.0 runner must not get protocol_version: %s", raw)
	}
	waitPublished(t, ctx, hub, "old")
	info, _ := hub.RunnerInfo(ctx, "old")
	if info.ProtocolVersion != protocol.LegacyProtocolVersion || info.Sandboxed {
		t.Fatalf("legacy desktop runner: %+v", info)
	}
	if !slices.Contains(info.Capabilities, "bash.background") || !slices.Contains(info.Capabilities, "worktree") {
		t.Fatalf("1.0 runners dispatched TaskOutput/EnterWorktree without advertising them: %v", info.Capabilities)
	}
}

// A runner ignores requests that arrive before its registration result (the Rust
// runner reads frames until it sees that response), so the hub must not make the
// runner routable before the response is on the wire. The race window is narrow,
// so this loop catches a regression only probabilistically (it surfaced as a hung
// bash.exec in the v0.2.0 release run under -race); the ordering itself is
// guaranteed by protocol.AfterResponse.
func TestRunnerIsRoutableOnlyAfterRegisterResponse(t *testing.T) {
	for i := 0; i < 50; i++ {
		hub := NewHub("")
		srv := httptest.NewServer(http.HandlerFunc(hub.ServeWS))
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		go func() {
			if hub.WaitForRunner(ctx, "r") == nil {
				_, _ = hub.ExecuteTool(ctx, "r", protocol.ToolExecuteParams{ToolName: "fs.read", Arguments: json.RawMessage(`{}`)}, nil)
			}
		}()
		if err := conn.WriteJSON(protocol.RawFrame{JSONRPC: "2.0", ID: json.RawMessage(`"reg"`), Method: "runner.register",
			Params: json.RawMessage(`{"runner_id":"r","mode":"cloud_vm","hostname":"h","os":"linux","arch":"x86_64","workspace_root":"/w","capabilities":["fs.read"]}`)}); err != nil {
			t.Fatal(err)
		}
		var first protocol.RawFrame
		if err := conn.ReadJSON(&first); err != nil {
			t.Fatal(err)
		}
		if !first.IsResponse() || string(first.ID) != `"reg"` {
			t.Fatalf("iteration %d: runner got %q before its registration result", i, first.Method)
		}
		cancel()
		conn.Close()
		srv.Close()
	}
}

func TestExecuteToolSendsCanonicalAndRefusesMissingCapability(t *testing.T) {
	hub := NewHub("")
	got := make(chan string, 4)
	peer, ctx := dialHub(t, hub, func(method string, params json.RawMessage) (any, *protocol.RpcError) {
		var p protocol.ToolExecuteParams
		_ = json.Unmarshal(params, &p)
		got <- p.ToolName
		return protocol.ToolExecuteResult{ExecutionID: p.ExecutionID, Status: protocol.ToolStatusOk}, nil
	})
	if err := peer.Call(ctx, "runner.register", protocol.RunnerRegisterParams{
		RunnerID: "r", Mode: protocol.RunnerModeCloudVM, ProtocolVersion: "1.1", Capabilities: []string{"fs.read", "bash.background"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	waitPublished(t, ctx, hub, "r")
	for in, want := range map[string]string{"Read": "fs.read", "TaskOutput": "bash.task_output"} {
		if _, err := hub.ExecuteTool(ctx, "r", protocol.ToolExecuteParams{ToolName: in, Arguments: json.RawMessage(`{}`)}, nil); err != nil {
			t.Fatal(err)
		}
		if name := <-got; name != want {
			t.Errorf("%s went over the wire as %q, want %q", in, name, want)
		}
	}
	res, err := hub.ExecuteTool(ctx, "r", protocol.ToolExecuteParams{ToolName: "Bash", Arguments: json.RawMessage(`{"command":"id"}`)}, nil)
	if err != nil || res.Status != protocol.ToolStatusError || !strings.Contains(res.Output, `missing capability "bash.exec"`) {
		t.Fatalf("unsupported tool must fail without reaching the runner: %+v %v", res, err)
	}
	select {
	case name := <-got:
		t.Fatalf("runner received %s despite lacking its capability", name)
	default:
	}
}
