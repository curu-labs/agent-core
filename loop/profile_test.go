package loop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/profiles/coding"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
)

// recordingRunner records which runner each operation was sent to.
type recordingRunner struct {
	mu    sync.Mutex
	calls []protocol.ToolExecuteParams
	ids   []string
}

func (r *recordingRunner) WorkspaceSnapshot(context.Context, string, protocol.WorkspaceSnapshotParams) (protocol.WorkspaceSnapshotResult, error) {
	return protocol.WorkspaceSnapshotResult{WorkspaceRoot: "/mock"}, nil
}

func (r *recordingRunner) ExecuteTool(_ context.Context, runnerID string, p protocol.ToolExecuteParams, _ runner.StreamCallback) (protocol.ToolExecuteResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, p)
	r.ids = append(r.ids, runnerID)
	return protocol.ToolExecuteResult{ExecutionID: p.ExecutionID, Status: protocol.ToolStatusOk, Output: "ok"}, nil
}

// lifecycleRecorder records every Lifecycle callback.
type lifecycleRecorder struct {
	mu        sync.Mutex
	before    []scenario.TurnInfo
	usage     []scenario.UsageInfo
	gates     []scenario.GateInfo
	ends      []scenario.TurnEnd
	beforeErr error
}

func (l *lifecycleRecorder) BeforeTurn(_ context.Context, t scenario.TurnInfo) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.before = append(l.before, t)
	return l.beforeErr
}

func (l *lifecycleRecorder) OnUsage(_ context.Context, u scenario.UsageInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usage = append(l.usage, u)
}

func (l *lifecycleRecorder) OnGate(_ context.Context, g scenario.GateInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gates = append(l.gates, g)
}

func (l *lifecycleRecorder) OnTurnEnd(_ context.Context, t scenario.TurnEnd) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ends = append(l.ends, t)
}

// lifecycleCalls is a copy of what a lifecycleRecorder saw.
type lifecycleCalls struct {
	before []scenario.TurnInfo
	usage  []scenario.UsageInfo
	gates  []scenario.GateInfo
	ends   []scenario.TurnEnd
}

func (l *lifecycleRecorder) snapshot() lifecycleCalls {
	l.mu.Lock()
	defer l.mu.Unlock()
	return lifecycleCalls{
		before: append([]scenario.TurnInfo(nil), l.before...),
		usage:  append([]scenario.UsageInfo(nil), l.usage...),
		gates:  append([]scenario.GateInfo(nil), l.gates...),
		ends:   append([]scenario.TurnEnd(nil), l.ends...),
	}
}

// waitEnds waits until OnTurnEnd has been called n times; the engine reports the
// end of a turn after its final event.
func (l *lifecycleRecorder) waitEnds(t *testing.T, n int) lifecycleCalls {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := l.snapshot()
		if len(got.ends) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func testProfile(lc scenario.Lifecycle, tools ...scenario.Tool) *scenario.Profile {
	return &scenario.Profile{
		Name:         "test",
		SystemPrompt: func(scenario.PromptContext) string { return "TEST PROFILE PROMPT" },
		Tools:        tools,
		Lifecycle:    lc,
	}
}

func staticProfiles(p *scenario.Profile) scenario.ProfileResolver {
	return scenario.ProfileResolverFunc(func(context.Context, scenario.SessionRef) (*scenario.Profile, error) {
		return p, nil
	})
}

type profileHarness struct {
	t     *testing.T
	store session.Store
	sid   string
	eng   *Engine
	live  <-chan protocol.SessionEventParams
	unsub func()
}

func codingProfiles() scenario.ProfileResolver {
	return scenario.ProfileResolverFunc(func(_ context.Context, s scenario.SessionRef) (*scenario.Profile, error) {
		return coding.Profile(coding.Options{HasPrimary: s.PrimaryRunnerID != ""}), nil
	})
}

func mustNewEngine(t *testing.T, store session.Store, runners RunnerClient, prov llm.Provider, cfg Config) *Engine {
	t.Helper()
	if cfg.Profiles == nil {
		cfg.Profiles = codingProfiles()
	}
	eng, err := NewEngine(store, runners, prov, cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func newProfileHarness(t *testing.T, mode protocol.PermissionMode, runners RunnerClient, prov llm.Provider, prof *scenario.Profile) *profileHarness {
	t.Helper()
	ctx := context.Background()
	store := session.NewMemoryStore()
	t.Cleanup(func() { store.Close() })
	sess, err := store.CreateSession(ctx, session.SessionMeta{RunnerID: "r_primary", Model: "test-model", PermissionMode: mode})
	if err != nil {
		t.Fatal(err)
	}
	eng := mustNewEngine(t, store, runners, prov, Config{MaxIterations: 5, Profiles: staticProfiles(prof)})
	live, unsub := store.SubscribeEvents(sess.SessionID)
	t.Cleanup(unsub)
	return &profileHarness{t: t, store: store, sid: sess.SessionID, eng: eng, live: live, unsub: unsub}
}

func (h *profileHarness) submit(prompt string) {
	h.t.Helper()
	if _, err := h.eng.Submit(context.Background(), protocol.TurnSubmitParams{SessionID: h.sid, Prompt: prompt}); err != nil {
		h.t.Fatal(err)
	}
}

// waitFor returns the first event of one of kinds; turn_failed fails the test
// unless it is one of them.
func (h *profileHarness) waitFor(kinds ...string) protocol.SessionEventParams {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case evt := <-h.live:
			for _, k := range kinds {
				if evt.Kind == k {
					return evt
				}
			}
			if evt.Kind == "turn_failed" {
				h.t.Fatalf("turn failed: %s", evt.Payload)
			}
		case <-deadline:
			h.t.Fatalf("timed out waiting for %v", kinds)
		}
	}
}

func lastToolResult(t *testing.T, req llm.StreamRequest) session.ContentBlock {
	t.Helper()
	for i := len(req.Messages) - 1; i >= 0; i-- {
		for _, b := range req.Messages[i].Blocks {
			if b.Type == "tool_result" {
				return b
			}
		}
	}
	t.Fatal("no tool_result in request")
	return session.ContentBlock{}
}

func TestProfileRoutesModelNameToOperation(t *testing.T) {
	run := &recordingRunner{}
	var second llm.StreamRequest
	prov := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "MyRead", Arguments: json.RawMessage(`{"file_path":"a.txt"}`)}}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			second = req
			return llm.StreamResult{Text: "done"}, nil
		},
	)
	myRead := scenario.Tool{Spec: llm.ToolSpec{Name: "MyRead", Description: "read a file"}, Op: "fs.read", Target: scenario.TargetPrimary}
	h := newProfileHarness(t, protocol.PermissionModeDefault, run, prov, testProfile(nil, myRead))
	h.submit("read it")
	h.waitFor("turn_completed")

	if len(prov.Reqs) == 0 || prov.Reqs[0].SystemPrompt != "TEST PROFILE PROMPT" {
		t.Fatalf("system prompt not taken from the profile: %+v", prov.Reqs)
	}
	if len(prov.Reqs[0].Tools) != 1 || prov.Reqs[0].Tools[0].Name != "MyRead" {
		t.Fatalf("offered tools = %+v, want only MyRead", prov.Reqs[0].Tools)
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.calls) != 1 || run.calls[0].ToolName != "fs.read" || run.ids[0] != "r_primary" {
		t.Fatalf("runner calls = %+v on %v, want one fs.read on r_primary", run.calls, run.ids)
	}
	if res := lastToolResult(t, second); res.IsError || res.Content != "ok" {
		t.Fatalf("tool result = %+v", res)
	}
}

func TestProfileRejectsToolOutsideProfile(t *testing.T) {
	run := &recordingRunner{}
	var second llm.StreamRequest
	prov := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "Bash", Arguments: json.RawMessage(`{"command":"ls"}`)}}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			second = req
			return llm.StreamResult{Text: "done"}, nil
		},
	)
	myRead := scenario.Tool{Spec: llm.ToolSpec{Name: "MyRead"}, Op: "fs.read", Target: scenario.TargetPrimary}
	h := newProfileHarness(t, protocol.PermissionModeBypass, run, prov, testProfile(nil, myRead))
	h.submit("run it")
	h.waitFor("turn_completed")

	res := lastToolResult(t, second)
	if !res.IsError || !strings.Contains(res.Content, "not available") {
		t.Fatalf("tool result = %+v, want a not-available error", res)
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.calls) != 0 {
		t.Fatalf("runner must not be called, got %+v", run.calls)
	}
}

func TestHandlerSuspendResumesThroughResumeGate(t *testing.T) {
	lc := &lifecycleRecorder{}
	dispatched := make(chan string, 1)
	var second llm.StreamRequest
	prov := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "ask_colleague", Arguments: json.RawMessage(`{"to":"bob"}`)}}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			second = req
			return llm.StreamResult{Text: "done"}, nil
		},
	)
	ask := scenario.Tool{
		Spec:   llm.ToolSpec{Name: "ask_colleague"},
		Effect: protocol.EffectSandbox,
		Handler: scenario.HandlerFuncs{
			PrepareFunc: func(context.Context, scenario.ToolCall) (scenario.Preflight, error) {
				return scenario.Preflight{Reason: "waiting for bob"}, nil
			},
			ExecuteFunc: func(context.Context, scenario.ToolCall) (scenario.ToolResult, error) {
				return scenario.ToolResult{Suspend: &scenario.Suspend{
					Kind: "delegation",
					Dispatch: func(_ context.Context, gateID string) error {
						dispatched <- gateID
						return nil
					},
				}}, nil
			},
		},
	}
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(lc, ask))
	h.submit("ask bob")

	var gateID string
	select {
	case gateID = <-dispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("Dispatch was not called")
	}
	cp, err := h.store.Checkpoint(context.Background(), gateID)
	if err != nil {
		t.Fatal(err)
	}
	if cp.GateKind != "delegation" || cp.Reason != "waiting for bob" || cp.GatedCall.Name != "ask_colleague" {
		t.Fatalf("checkpoint = %+v", cp)
	}
	// A user-resolved gate cannot take a ResumeGate result, and vice versa.
	if err := h.eng.RespondApproval(context.Background(), protocol.ApprovalRespondParams{ApprovalID: gateID, Decision: protocol.ApprovalAllowOnce}); err == nil {
		t.Fatal("RespondApproval must reject a delegation gate")
	}

	// The checkpoint is saved before Dispatch, but the worker may still be parking.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := h.eng.ResumeGate(context.Background(), gateID, h.sid, scenario.ToolResult{Output: "bob says hi"})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ResumeGate: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.waitFor("turn_completed")

	if res := lastToolResult(t, second); res.IsError || res.Content != "bob says hi" {
		t.Fatalf("tool result after resume = %+v", res)
	}
	got := lc.snapshot()
	if len(got.gates) != 1 || got.gates[0].Kind != "delegation" || got.gates[0].GateID != gateID {
		t.Fatalf("OnGate = %+v", got.gates)
	}
}

func TestHandlerDispatchFailureResumesWithError(t *testing.T) {
	var second llm.StreamRequest
	prov := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "ask_colleague", Arguments: json.RawMessage(`{}`)}}}, nil
		},
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			second = req
			return llm.StreamResult{Text: "done"}, nil
		},
	)
	ask := scenario.Tool{
		Spec:   llm.ToolSpec{Name: "ask_colleague"},
		Effect: protocol.EffectSandbox,
		Handler: scenario.HandlerFuncs{ExecuteFunc: func(context.Context, scenario.ToolCall) (scenario.ToolResult, error) {
			return scenario.ToolResult{Suspend: &scenario.Suspend{
				Kind:     "delegation",
				Dispatch: func(context.Context, string) error { return errors.New("bob is offline") },
			}}, nil
		}},
	}
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(nil, ask))
	h.submit("ask bob")
	h.waitFor("turn_completed")

	if res := lastToolResult(t, second); !res.IsError || res.Content != "bob is offline" {
		t.Fatalf("tool result = %+v, want the dispatch error", res)
	}
}

func TestHandlerEndTurnAndQuiet(t *testing.T) {
	lc := &lifecycleRecorder{}
	prov := llm.NewScriptedProvider(
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "hand_off", Arguments: json.RawMessage(`{}`)}}}, nil
		},
	)
	handOff := scenario.Tool{
		Spec:   llm.ToolSpec{Name: "hand_off"},
		Effect: protocol.EffectNone,
		Handler: scenario.HandlerFuncs{ExecuteFunc: func(context.Context, scenario.ToolCall) (scenario.ToolResult, error) {
			return scenario.ToolResult{Output: "handed off", EndTurn: true, Quiet: true}, nil
		}},
	}
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(lc, handOff))
	h.submit("hand it off")
	evt := h.waitFor("turn_completed")

	var payload struct {
		HandedOff bool `json:"handed_off"`
		Quiet     bool `json:"quiet"`
	}
	_ = json.Unmarshal(evt.Payload, &payload)
	if !payload.HandedOff || !payload.Quiet {
		t.Fatalf("turn_completed payload = %s", evt.Payload)
	}
	if n := len(prov.Reqs); n != 1 {
		t.Fatalf("model called %d times, want 1 (EndTurn ends the turn)", n)
	}
	got := lc.waitEnds(t, 1)
	if len(got.ends) != 1 || got.ends[0].Status != session.TurnCompleted || !got.ends[0].Quiet || got.ends[0].Seq != evt.Seq {
		t.Fatalf("OnTurnEnd = %+v, want completed+quiet at seq %d", got.ends, evt.Seq)
	}
}

func TestLifecycleCallbacks(t *testing.T) {
	t.Run("completed turn with an approval", func(t *testing.T) {
		lc := &lifecycleRecorder{}
		prov := llm.NewScriptedProvider(
			func(req llm.StreamRequest) (llm.StreamResult, error) {
				return llm.StreamResult{
					ToolCalls: []llm.ToolCall{{ID: "c1", Name: "Shell", Arguments: json.RawMessage(`{"command":"make deploy"}`)}},
					Usage:     llm.Usage{InputTokens: 10, OutputTokens: 2},
				}, nil
			},
			func(req llm.StreamRequest) (llm.StreamResult, error) {
				return llm.StreamResult{Text: "done", Usage: llm.Usage{InputTokens: 20, OutputTokens: 3}}, nil
			},
		)
		run := &recordingRunner{}
		shell := scenario.Tool{Spec: llm.ToolSpec{Name: "Shell"}, Op: "bash.exec", Target: scenario.TargetPrimary}
		// A command on the primary computer runs unconfirmed unless a role rule
		// requires confirmation.
		prof := testProfile(lc, shell)
		prof.Rules.RequireRules = []string{`make deploy`}
		h := newProfileHarness(t, protocol.PermissionModeDefault, run, prov, prof)
		h.submit("build")
		evt := h.waitFor("approval_requested")
		var req struct {
			ApprovalID string `json:"approval_id"`
		}
		_ = json.Unmarshal(evt.Payload, &req)

		got := lc.snapshot()
		if len(got.before) != 1 || got.before[0].Session.SessionID != h.sid || got.before[0].Session.PrimaryRunnerID != "r_primary" {
			t.Fatalf("BeforeTurn = %+v", got.before)
		}
		if len(got.gates) != 1 || got.gates[0].Kind != "approval" || got.gates[0].ToolName != "Shell" || got.gates[0].GateID != req.ApprovalID {
			t.Fatalf("OnGate = %+v", got.gates)
		}

		if err := h.eng.RespondApproval(context.Background(), protocol.ApprovalRespondParams{SessionID: h.sid, ApprovalID: req.ApprovalID, Decision: protocol.ApprovalAllowOnce}); err != nil {
			t.Fatal(err)
		}
		done := h.waitFor("turn_completed")

		got = lc.waitEnds(t, 1)
		if len(got.usage) != 2 || got.usage[0].Purpose != scenario.PurposeMain || got.usage[1].Usage.InputTokens != 20 || got.usage[0].Model != "test-model" {
			t.Fatalf("OnUsage = %+v", got.usage)
		}
		if len(got.ends) != 1 || got.ends[0].Status != session.TurnCompleted || got.ends[0].Seq != done.Seq {
			t.Fatalf("OnTurnEnd = %+v", got.ends)
		}
		run.mu.Lock()
		defer run.mu.Unlock()
		if len(run.calls) != 1 || run.calls[0].ToolName != "bash.exec" {
			t.Fatalf("runner calls = %+v", run.calls)
		}
	})

	t.Run("BeforeTurn error fails the turn", func(t *testing.T) {
		lc := &lifecycleRecorder{beforeErr: errors.New("daily budget exhausted")}
		prov := llm.NewScriptedProvider()
		h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(lc))
		h.submit("hi")
		evt := h.waitFor("turn_failed")
		if !strings.Contains(string(evt.Payload), "daily budget exhausted") {
			t.Fatalf("turn_failed payload = %s", evt.Payload)
		}
		if len(prov.Reqs) != 0 {
			t.Fatal("the model must not be called when BeforeTurn fails")
		}
		got := lc.waitEnds(t, 1)
		if len(got.ends) != 1 || got.ends[0].Status != session.TurnFailed {
			t.Fatalf("OnTurnEnd = %+v", got.ends)
		}
	})
}
