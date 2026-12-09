package loop

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/session"
)

// capRunner is a RunnerClient that also reports negotiated runner info, like *runner.Hub.
type capRunner struct {
	fakeRunner
	info  runner.RunnerInfo
	names []string
}

func (c *capRunner) RunnerInfo(context.Context, string) (runner.RunnerInfo, bool) {
	return c.info, true
}

func (c *capRunner) ExecuteTool(ctx context.Context, runnerID string, p protocol.ToolExecuteParams, s runner.StreamCallback) (protocol.ToolExecuteResult, error) {
	c.names = append(c.names, p.ToolName)
	return c.fakeRunner.ExecuteTool(ctx, runnerID, p, s)
}

func TestModelSeesOnlyRunnerSupportedToolsAndWireIsCanonical(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewMemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sess, err := store.CreateSession(ctx, session.SessionMeta{RunnerID: "r_ro", Model: "m", PermissionMode: protocol.PermissionModeBypass})
	if err != nil {
		t.Fatal(err)
	}
	// A read-only cloud runner: no shell, no writes, no background tasks or worktrees.
	rn := &capRunner{info: runner.RunnerInfo{Capabilities: []string{"fs.read", "search.glob", "search.grep"}, ProtocolVersion: "1.1", Sandboxed: true}}

	var offered []string
	provider := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			for _, ts := range req.Tools {
				offered = append(offered, ts.Name)
			}
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "Read", Arguments: json.RawMessage(`{"file_path":"a.txt"}`)}}}, nil
		},
		func(llm.StreamRequest) (llm.StreamResult, error) { return llm.StreamResult{Text: "done"}, nil },
	)
	eng := NewEngine(store, rn, policy.NewBroker(), provider, Config{MaxIterations: 4})
	ch, unsub := store.SubscribeEvents(sess.SessionID)
	defer unsub()
	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{SessionID: sess.SessionID, Prompt: "read"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-ch:
			if evt.Kind != "turn_completed" && evt.Kind != "turn_failed" {
				continue
			}
			for _, want := range []string{"Read", "Glob", "Grep", "TodoWrite", "Agent"} {
				if !slices.Contains(offered, want) {
					t.Errorf("model should see %s: %v", want, offered)
				}
			}
			for _, hidden := range []string{"Bash", "Write", "Edit", "TaskOutput", "TaskStop", "EnterWorktree", "ExitWorktree"} {
				if slices.Contains(offered, hidden) {
					t.Errorf("model must not see %s on a runner without its capability", hidden)
				}
			}
			if !slices.Equal(rn.names, []string{"fs.read"}) {
				t.Fatalf("wire tool names = %v, want [fs.read]", rn.names)
			}
			return
		case <-deadline:
			t.Fatal("timed out")
		}
	}
}
