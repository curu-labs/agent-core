package loop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/ecosystem"
	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/profiles/coding"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/session"
)

type fakeRunner struct {
	execCount int
}

func (f *fakeRunner) WorkspaceSnapshot(ctx context.Context, runnerID string, params protocol.WorkspaceSnapshotParams) (protocol.WorkspaceSnapshotResult, error) {
	return protocol.WorkspaceSnapshotResult{WorkspaceRoot: "/mock"}, nil
}

func (f *fakeRunner) ExecuteTool(ctx context.Context, runnerID string, params protocol.ToolExecuteParams, onStream runner.StreamCallback) (protocol.ToolExecuteResult, error) {
	f.execCount++
	return protocol.ToolExecuteResult{
		ExecutionID: params.ExecutionID,
		Status:      protocol.ToolStatusOk,
		Output:      "ok",
	}, nil
}

func TestNewEngineRequiresStoreAndProfiles(t *testing.T) {
	if _, err := NewEngine(nil, &fakeRunner{}, llm.NewScriptedProvider(), Config{Profiles: codingProfiles()}); err != ErrStoreRequired {
		t.Fatalf("expected ErrStoreRequired, got %v", err)
	}
	if _, err := NewEngine(session.NewMemoryStore(), &fakeRunner{}, llm.NewScriptedProvider(), Config{}); err != ErrProfilesRequired {
		t.Fatalf("expected ErrProfilesRequired, got %v", err)
	}
}

func TestLoopBreakerAndAutoCompaction(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemoryStore()
	defer store.Close()

	sess, err := store.CreateSession(ctx, session.SessionMeta{
		RunnerID:       "r_mock",
		Model:          "test-model",
		PermissionMode: protocol.PermissionModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}

	sameCall := llm.ToolCall{
		ID:        "dup_1",
		Name:      "fs.write",
		Arguments: json.RawMessage(`{"file_path":"a.txt","content":"same"}`),
	}
	var thirdIterationSawLoopError bool

	provider := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{sameCall}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{sameCall}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			// 3rd identical consecutive call should trigger the loop detector without calling runner!
			return llm.StreamResult{ToolCalls: []llm.ToolCall{sameCall}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			last := req.Messages[len(req.Messages)-1]
			if len(last.Blocks) > 0 && strings.Contains(last.Blocks[0].Content, "Loop detected") {
				thirdIterationSawLoopError = true
			}
			// Report high input token count to trigger AutoCompaction!
			return llm.StreamResult{
				Text:  "Recovered from loop and finished.",
				Usage: llm.Usage{InputTokens: 5000, OutputTokens: 50},
			}, nil
		},
	)

	fr := &fakeRunner{}
	eng := mustNewEngine(t, store, fr, provider, Config{
		MaxIterations:       10,
		AutoCompactTokenCap: 1000, // Low threshold to verify autocompact triggers
	})

	liveCh, unsub := store.SubscribeEvents(sess.SessionID)
	defer unsub()

	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{
		SessionID: sess.SessionID,
		Prompt:    "Trigger loop then compact",
	}); err != nil {
		t.Fatal(err)
	}

	sawCompact := false
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-liveCh:
			if evt.Kind == "session_compacted" {
				sawCompact = true
			}
			if evt.Kind == "turn_completed" {
				if !thirdIterationSawLoopError {
					t.Fatalf("expected 3rd identical tool call to be intercepted by loop breaker")
				}
				if fr.execCount != 2 {
					t.Fatalf("expected runner to execute only 2 times before loop breaker, got %d", fr.execCount)
				}
				if !sawCompact {
					t.Fatalf("expected session_compacted event when InputTokens >= AutoCompactTokenCap")
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_completed")
		}
	}
}

type roundTripFn func(req *http.Request) (*http.Response, error)

func (f roundTripFn) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPureThinkingCompletionForkAndPrematureDisconnect(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemoryStore()
	defer store.Close()

	sess, err := store.CreateSession(ctx, session.SessionMeta{
		Model:          "kimi-k3",
		PermissionMode: protocol.PermissionModeDefault,
	})
	if err != nil {
		t.Fatal(err)
	}

	cutOff := func(_ llm.StreamRequest) (llm.StreamResult, error) {
		return llm.StreamResult{
			Thinking:         "Cut off mid-stream...",
			IncompleteStream: true,
		}, nil
	}
	var secondCallMessages []session.Entry
	provider := llm.NewScriptedProvider(
		// Turn 1: Valid pure-thinking response with normal stop
		func(_ llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{
				Thinking:   "Pure thinking step without visible text.",
				StopReason: "end_turn",
			}, nil
		},
		// Turn 2 (on forked session): Verify pure-thinking entry is NOT treated as an assistant turn with thinking leaked
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			secondCallMessages = req.Messages
			return llm.StreamResult{
				Thinking: "Thinking before answer.",
				Text:     "Final answer.",
			}, nil
		},
		// Turn 3: a pure-thinking stream cut off on every attempt -> must fail!
		cutOff, cutOff, cutOff, cutOff,
	)

	eng := mustNewEngine(t, store, &fakeRunner{}, provider, Config{})
	eng.modelRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	ch, unsub := store.SubscribeEvents(sess.SessionID)
	defer unsub()

	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{SessionID: sess.SessionID, Prompt: "Think silently"}); err != nil {
		t.Fatal(err)
	}

	sawThinkingDelta := false
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-ch:
			if evt.Kind == "thinking_delta" {
				sawThinkingDelta = true
			}
			if evt.Kind == "turn_completed" {
				goto turn1Done
			}
			if evt.Kind == "turn_failed" {
				t.Fatalf("expected valid pure-thinking turn to complete, got turn_failed: %s", string(evt.Payload))
			}
		case <-deadline:
			t.Fatal("timeout waiting for pure-thinking turn_completed")
		}
	}
turn1Done:
	if !sawThinkingDelta {
		t.Fatal("expected thinking_delta event during pure-thinking turn")
	}

	// Fork session and verify pure-thinking history is preserved on disk
	forked, err := store.ForkSession(ctx, sess.SessionID, "")
	if err != nil {
		t.Fatal(err)
	}
	forkChain, err := store.ProjectActiveChain(ctx, forked.SessionID)
	if err != nil || len(forkChain) != 2 || !forkChain[1].IsDisplayOnlyThinking() {
		t.Fatalf("expected forked chain to preserve display-only pure thinking entry, got %+v (err=%v)", forkChain, err)
	}

	forkCh, unsubFork := store.SubscribeEvents(forked.SessionID)
	defer unsubFork()
	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{SessionID: forked.SessionID, Prompt: "Follow up"}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case evt := <-forkCh:
			if evt.Kind == "turn_completed" {
				goto turn2Done
			}
		case <-deadline:
			t.Fatal("timeout on forked turn")
		}
	}
turn2Done:
	if len(secondCallMessages) == 0 {
		t.Fatal("expected provider to receive forked chain")
	}

	// Turn 3: a stream cut off on every attempt is retried, then fails with the real cause.
	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{SessionID: sess.SessionID, Prompt: "Trigger cut-off"}); err != nil {
		t.Fatal(err)
	}
	retries := 0
	for {
		select {
		case evt := <-ch:
			if evt.Kind == "model_retry" {
				retries++
			}
			if evt.Kind == "turn_failed" {
				var p struct {
					Error    string `json:"error"`
					Attempts int    `json:"attempts"`
				}
				_ = json.Unmarshal(evt.Payload, &p)
				if retries != 3 || p.Attempts != 4 || !strings.Contains(p.Error, llm.ErrStreamIncomplete.Error()) {
					t.Fatalf("retries=%d turn_failed=%+v", retries, p)
				}
				return
			}
			if evt.Kind == "turn_completed" {
				t.Fatal("expected truncated pure-thinking stream to fail, but got turn_completed")
			}
		case <-deadline:
			t.Fatal("timeout waiting for turn_failed on truncated stream")
		}
	}
}

func TestCloudWebSearchApprovalAndExecution(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemoryStore()
	defer store.Close()

	sess, err := store.CreateSession(ctx, session.SessionMeta{
		Model:          "kimi-k3",
		PermissionMode: protocol.PermissionModeBypass, // WebSearch still requires per-call approval!
	})
	if err != nil {
		t.Fatal(err)
	}

	wsHits := 0
	wsMgr := ecosystem.NewWebSearchManager(ecosystem.WebSearchConfig{
		Enabled:        true,
		Backend:        ecosystem.WebSearchAnthropic,
		BaseURL:        "https://search-gateway.example.com",
		Model:          "claude-sonnet-4-6",
		APIKey:         "search-tok",
		CredentialKind: "authToken",
		MaxResults:     8,
		HTTPClient: &http.Client{
			Transport: roundTripFn(func(_ *http.Request) (*http.Response, error) {
				wsHits++
				body := `{"content":[{"type":"web_search_tool_result","content":[{"title":"VBot Cloud Spec","url":"https://docs.example.com/spec"}]},{"type":"text","text":"Spec overview."}]}`
				h := make(http.Header)
				h.Set("Content-Type", "application/json")
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			}),
		},
	})

	var sawLinksInModel bool
	provider := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			hasWS := false
			for _, ts := range req.Tools {
				if ts.Name == "WebSearch" {
					hasWS = true
				}
			}
			if !hasWS {
				t.Fatal("expected WebSearch tool to be advertised when WebSearchManager is enabled")
			}
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:        "ws_call_1",
					Name:      "WebSearch",
					Arguments: json.RawMessage(`{"query":"vbot cloud architecture","allowed_domains":["docs.example.com"]}`),
				}},
			}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			last := req.Messages[len(req.Messages)-1]
			if len(last.Blocks) > 0 && strings.Contains(last.Blocks[0].Content, "https://docs.example.com/spec") {
				sawLinksInModel = true
			}
			return llm.StreamResult{Text: "Answered with sources."}, nil
		},
	)

	prof := coding.Profile(coding.Options{HasPrimary: true, WebSearch: wsMgr.Tool(time.Time{})})
	eng := mustNewEngine(t, store, &fakeRunner{}, provider, Config{Profiles: staticProfiles(prof)})
	ch, unsub := store.SubscribeEvents(sess.SessionID)
	defer unsub()

	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{SessionID: sess.SessionID, Prompt: "Search docs"}); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-ch:
			if evt.Kind == "approval_requested" {
				if wsHits != 0 {
					t.Fatal("WebSearch touched network BEFORE user approved!")
				}
				var p struct {
					ApprovalID      string                          `json:"approval_id"`
					OutboundRequest ecosystem.OutboundSearchPreview `json:"outbound_request"`
				}
				_ = json.Unmarshal(evt.Payload, &p)
				if p.OutboundRequest.Destination != "https://search-gateway.example.com/v1/messages" || p.OutboundRequest.Query != "vbot cloud architecture" {
					t.Fatalf("missing or invalid outbound_request preview: %+v", p.OutboundRequest)
				}
				if err := eng.RespondApproval(ctx, protocol.ApprovalRespondParams{
					SessionID:  sess.SessionID,
					ApprovalID: p.ApprovalID,
					Decision:   protocol.ApprovalAllowOnce,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if evt.Kind == "turn_completed" {
				if wsHits != 1 || !sawLinksInModel {
					t.Fatalf("expected 1 approved WebSearch call with links returned to model, hits=%d sawLinks=%v", wsHits, sawLinksInModel)
				}
				return
			}
		case <-deadline:
			t.Fatal("timeout waiting for WebSearch turn completion")
		}
	}
}
