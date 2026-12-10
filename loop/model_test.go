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

// modelLog records the model of every request a provider gets.
type modelLog struct {
	mu     sync.Mutex
	models []string
}

func (l *modelLog) add(m string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.models = append(l.models, m)
}

func (l *modelLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.models...)
}

// steps is a provider that runs one function per call and records the models.
func steps(log *modelLog, fns ...func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error)) llm.Provider {
	var mu sync.Mutex
	i := 0
	return funcProvider{fn: func(ctx context.Context, req llm.StreamRequest, cb llm.StreamCallbacks) (llm.StreamResult, error) {
		log.add(req.Model)
		mu.Lock()
		n := i
		i++
		mu.Unlock()
		if n >= len(fns) {
			return llm.StreamResult{Text: "Done."}, nil
		}
		return fns[n](ctx, cb)
	}}
}

func fail(err error) func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
	return func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) { return llm.StreamResult{}, err }
}

func reply(text string, usage llm.Usage) func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
	return func(_ context.Context, cb llm.StreamCallbacks) (llm.StreamResult, error) {
		if cb.OnTextDelta != nil {
			cb.OnTextDelta(text)
		}
		return llm.StreamResult{Text: text, StopReason: "end_turn", Usage: usage}, nil
	}
}

func eventsOf(t *testing.T, h *profileHarness, kind string) []protocol.SessionEventParams {
	t.Helper()
	evts, err := h.store.ListEventsSince(context.Background(), h.sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []protocol.SessionEventParams
	for _, e := range evts {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// VBOT-28: a failed model call fails the turn with the provider's error, once,
// instead of looping until "exceeded maximum agent loop iterations".
func TestModelErrorFailsTurnWithRealCause(t *testing.T) {
	var log modelLog
	prov := steps(&log, fail(&llm.StatusError{Provider: "anthropic", StatusCode: 400, Body: "max_tokens too large"}))
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(nil))
	h.submit("hi")
	evt := h.waitFor("turn_failed")

	var p struct {
		Error    string `json:"error"`
		Kind     string `json:"kind"`
		Model    string `json:"model"`
		Attempts int    `json:"attempts"`
	}
	if err := json.Unmarshal(evt.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.Error != "model call failed: anthropic status 400: max_tokens too large" || p.Kind != "model" || p.Model != "test-model" || p.Attempts != 1 {
		t.Fatalf("turn_failed = %+v", p)
	}
	if n := len(log.get()); n != 1 {
		t.Fatalf("a non-retryable error was sent %d times", n)
	}
	if cuts := eventsOf(t, h, "step_cut"); len(cuts) != 0 {
		t.Fatalf("a model error was taken for urgent steering: %+v", cuts)
	}
}

func TestModelRetriesOnTheSameModel(t *testing.T) {
	var log modelLog
	prov := steps(&log,
		func(_ context.Context, cb llm.StreamCallbacks) (llm.StreamResult, error) {
			cb.OnTextDelta("partial ")
			return llm.StreamResult{}, &llm.StatusError{Provider: "anthropic", StatusCode: 529, Body: "overloaded"}
		},
		fail(&llm.StatusError{Provider: "anthropic", StatusCode: 429, Body: "slow down", RetryAfter: 30 * time.Millisecond}),
		reply("answer", llm.Usage{}),
	)
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(nil))
	h.eng.modelRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	h.submit("hi")
	h.waitFor("turn_completed")

	if got := log.get(); strings.Join(got, ",") != "test-model,test-model,test-model" {
		t.Fatalf("models = %v", got)
	}
	deltas := eventsOf(t, h, "text_delta")
	retries := eventsOf(t, h, "model_retry")
	if len(retries) != 2 || len(deltas) != 2 {
		t.Fatalf("model_retry = %d, text_delta = %d", len(retries), len(deltas))
	}
	var r1, r2 map[string]any
	_ = json.Unmarshal(retries[0].Payload, &r1)
	_ = json.Unmarshal(retries[1].Payload, &r2)
	if r1["attempt"] != 1.0 || r1["max_attempts"] != 4.0 || r1["discard_from_seq"] != float64(deltas[0].Seq) || !strings.Contains(r1["error"].(string), "529") {
		t.Fatalf("first retry = %v", r1)
	}
	if r2["attempt"] != 2.0 || r2["delay_ms"] != 30.0 || r2["discard_from_seq"] != nil {
		t.Fatalf("second retry = %v (want the server's Retry-After)", r2)
	}
	chain, _ := h.store.ProjectActiveChain(context.Background(), h.sid)
	if last := chain[len(chain)-1]; last.Role != session.RoleAssistant || last.Blocks[0].Text != "answer" {
		t.Fatalf("assistant entry = %+v", last)
	}
}

func TestStreamModelRetryPolicy(t *testing.T) {
	unavailable := &llm.StatusError{Provider: "openai-compat", StatusCode: 503, Body: "down"}
	cases := []struct {
		name     string
		err      error
		attempts int
	}{
		{"unknown error", errors.New("boom"), 1},
		{"bad request", &llm.StatusError{StatusCode: 400}, 1},
		{"server error", unavailable, 4},
		{"interrupted stream", llm.ErrStreamIncomplete, 4},
		{"Retry-After beyond the limit", &llm.StatusError{StatusCode: 429, RetryAfter: 2 * time.Minute}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log modelLog
			prov := steps(&log, fail(tc.err), fail(tc.err), fail(tc.err), fail(tc.err), fail(tc.err))
			e := mustNewEngine(t, session.NewMemoryStore(), nil, prov, Config{})
			e.modelRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
			_, err := e.streamModel(context.Background(), scenario.PurposeMain, turnModel{provider: prov, model: "m"}, llm.StreamRequest{}, llm.StreamCallbacks{}, nil)
			var me *modelError
			if !errors.As(err, &me) || me.attempts != tc.attempts || len(log.get()) != tc.attempts || !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, calls = %d, want %d attempts", err, len(log.get()), tc.attempts)
			}
		})
	}

	t.Run("cancelled while waiting", func(t *testing.T) {
		var log modelLog
		prov := steps(&log, fail(unavailable))
		e := mustNewEngine(t, session.NewMemoryStore(), nil, prov, Config{})
		e.modelRetryDelays = []time.Duration{time.Hour}
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
		start := time.Now()
		if _, err := e.streamModel(ctx, scenario.PurposeMain, turnModel{provider: prov}, llm.StreamRequest{}, llm.StreamCallbacks{}, nil); err == nil || time.Since(start) > 5*time.Second {
			t.Fatalf("err = %v after %v", err, time.Since(start))
		}
	})
}

// Urgent steering still cuts the stream and the turn goes on.
func TestUrgentSteeringCutsTheStream(t *testing.T) {
	streaming := make(chan struct{})
	var log modelLog
	prov := steps(&log,
		func(ctx context.Context, cb llm.StreamCallbacks) (llm.StreamResult, error) {
			cb.OnTextDelta("thinking aloud")
			close(streaming)
			<-ctx.Done()
			return llm.StreamResult{}, ctx.Err()
		},
		reply("after steering", llm.Usage{}),
	)
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, testProfile(nil))
	h.submit("hi")
	<-streaming
	h.eng.NotifyUrgentSteering(h.sid)
	h.waitFor("turn_completed")
	if cuts := eventsOf(t, h, "step_cut"); len(cuts) != 1 {
		t.Fatalf("step_cut = %d", len(cuts))
	}
	if retries := eventsOf(t, h, "model_retry"); len(retries) != 0 {
		t.Fatalf("a cut stream was retried: %d", len(retries))
	}
}

// errRunner fails every tool call, or blocks until cancelled when block is set.
type errRunner struct {
	recordingRunner
	block   bool
	started chan struct{}
}

func (r *errRunner) ExecuteTool(ctx context.Context, _ string, _ protocol.ToolExecuteParams, _ runner.StreamCallback) (protocol.ToolExecuteResult, error) {
	if !r.block {
		return protocol.ToolExecuteResult{}, errors.New("runner connection lost")
	}
	close(r.started)
	<-ctx.Done()
	return protocol.ToolExecuteResult{}, ctx.Err()
}

// A failed tool call used to be reported as preempted by urgent steering, since
// the tool context was cancelled before the check, hiding the real error.
func TestToolErrorIsNotReportedAsPreemption(t *testing.T) {
	var log modelLog
	prov := steps(&log,
		func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{call("c1", "MyRead", `{"file_path":"a"}`)}}, nil
		},
		reply("done", llm.Usage{}),
	)
	prof := testProfile(nil, scenario.Tool{Spec: llm.ToolSpec{Name: "MyRead"}, Op: "fs.read", Target: scenario.TargetPrimary})
	h := newProfileHarness(t, protocol.PermissionModeDefault, &errRunner{}, prov, prof)
	h.submit("read")
	h.waitFor("turn_completed")
	fin := toolFinished(t, h)
	if len(fin) != 1 || fin[0].Status != "error" || !strings.Contains(fin[0].Error, "runner connection lost") {
		t.Fatalf("tool_finished = %+v, want the runner error", fin)
	}
}

// Urgent steering still interrupts a blocking tool after the grace period.
func TestUrgentSteeringPreemptsABlockingTool(t *testing.T) {
	var log modelLog
	prov := steps(&log,
		func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{call("c1", "MyRead", `{"file_path":"a"}`)}}, nil
		},
		reply("done", llm.Usage{}),
	)
	run := &errRunner{block: true, started: make(chan struct{})}
	prof := testProfile(nil, scenario.Tool{Spec: llm.ToolSpec{Name: "MyRead"}, Op: "fs.read", Target: scenario.TargetPrimary})
	h := newProfileHarness(t, protocol.PermissionModeDefault, run, prov, prof)
	h.submit("read")
	<-run.started
	h.eng.NotifyUrgentSteering(h.sid)
	h.waitFor("turn_completed")
	if fin := toolFinished(t, h); len(fin) != 1 || fin[0].Status != "preempted" {
		t.Fatalf("tool_finished = %+v, want preempted", fin)
	}
}

type finishedTool struct{ Status, Error string }

func toolFinished(t *testing.T, h *profileHarness) []finishedTool {
	t.Helper()
	var out []finishedTool
	for _, e := range eventsOf(t, h, "tool_finished") {
		var f finishedTool
		if err := json.Unmarshal(e.Payload, &f); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

// fixedModels is a ModelResolver that records its calls.
type fixedModels struct {
	mu              sync.Mutex
	main, compact   turnModel
	mainN, compactN int
	refs            []scenario.SessionRef
}

func (m *fixedModels) Main(_ context.Context, s scenario.SessionRef) (llm.Provider, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mainN++
	m.refs = append(m.refs, s)
	return m.main.provider, m.main.model, nil
}

func (m *fixedModels) Compact(_ context.Context, s scenario.SessionRef) (llm.Provider, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compactN++
	return m.compact.provider, m.compact.model, nil
}

func TestModelResolverIsAskedOncePerTurn(t *testing.T) {
	var mainLog, compactLog, defaultLog modelLog
	mainProv := steps(&mainLog,
		func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{call("c1", "MyRead", `{"file_path":"a"}`)}, Usage: llm.Usage{InputTokens: 10}}, nil
		},
		reply("done", llm.Usage{InputTokens: 500, OutputTokens: 5}),
	)
	compactProv := steps(&compactLog, reply("<summary>short</summary>", llm.Usage{InputTokens: 7}))
	models := &fixedModels{main: turnModel{provider: mainProv, model: "main-model"}, compact: turnModel{provider: compactProv, model: "compact-model"}}
	lc := &lifecycleRecorder{}
	prof := testProfile(lc, scenario.Tool{Spec: llm.ToolSpec{Name: "MyRead"}, Op: "fs.read", Target: scenario.TargetPrimary})
	prof.Models = models

	h := newGateHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, steps(&defaultLog), Config{Profiles: staticProfiles(prof), AutoCompactTokenCap: 100})
	h.submit("read")
	got := lc.waitEnds(t, 1)

	if models.mainN != 1 || models.compactN != 1 {
		t.Fatalf("Main called %d times, Compact %d times; want once each per turn", models.mainN, models.compactN)
	}
	if models.refs[0].Model != "test-model" {
		t.Fatalf("resolver saw %+v, want the session's model", models.refs[0])
	}
	if m := mainLog.get(); strings.Join(m, ",") != "main-model,main-model" {
		t.Fatalf("main calls = %v", m)
	}
	if m := compactLog.get(); strings.Join(m, ",") != "compact-model" {
		t.Fatalf("compaction calls = %v", m)
	}
	if n := len(defaultLog.get()); n != 0 {
		t.Fatalf("the default provider was called %d times", n)
	}
	var usage []string
	for _, u := range got.usage {
		usage = append(usage, u.Purpose+":"+u.Model)
	}
	if strings.Join(usage, ",") != "main:main-model,main:main-model,compact:compact-model" {
		t.Fatalf("OnUsage = %v", usage)
	}
}

// subagentRouter records its requests and answers with route or err.
type subagentRouter struct {
	mu    sync.Mutex
	reqs  []scenario.SubagentRequest
	route scenario.Route
	err   error
}

func (r *subagentRouter) Route(_ context.Context, req scenario.SubagentRequest) (scenario.Route, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	return r.route, r.err
}

func TestSubagentRouterPicksTheSubagentModel(t *testing.T) {
	var mainLog, subLog modelLog
	var last llm.StreamRequest
	var first llm.StreamRequest
	mainProv := steps(&mainLog,
		func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{call("c1", "Agent", `{"subagent_type":"Explore","description":"look","prompt":"find it","difficulty":"light"}`)}}, nil
		},
		func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
			return llm.StreamResult{Text: "ok"}, nil
		},
	)
	subProv := steps(&subLog,
		func(context.Context, llm.StreamCallbacks) (llm.StreamResult, error) {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{call("s1", "Read", `{"file_path":"a"}`)}, Usage: llm.Usage{InputTokens: 3}}, nil
		},
		reply("report", llm.Usage{InputTokens: 4}),
	)
	recordMain := funcProvider{fn: func(ctx context.Context, req llm.StreamRequest, cb llm.StreamCallbacks) (llm.StreamResult, error) {
		if len(mainLog.get()) == 0 {
			first = req
		} else {
			last = req
		}
		return mainProv.StreamTurn(ctx, req, cb)
	}}
	router := &subagentRouter{route: scenario.Route{Provider: subProv, Model: "light-model", Tier: "light", Reason: "model said light"}}
	lc := &lifecycleRecorder{}
	prof := coding.Profile(coding.Options{HasPrimary: true})
	prof.Lifecycle, prof.SubagentRouter = lc, router

	h := newGateHarness(t, protocol.PermissionModeDefault, sandboxedPrimary(), recordMain, Config{Profiles: staticProfiles(prof)})
	h.submit("explore")
	got := lc.waitEnds(t, 1)

	if len(router.reqs) != 1 {
		t.Fatalf("router called %d times, want once for the subagent", len(router.reqs))
	}
	if r := router.reqs[0]; r.AgentType != "Explore" || r.Difficulty != "light" || r.ParentStuck || r.Session.SessionID != h.sid {
		t.Fatalf("route request = %+v", r)
	}
	if m := subLog.get(); strings.Join(m, ",") != "light-model,light-model" {
		t.Fatalf("subagent calls = %v", m)
	}
	if m := mainLog.get(); strings.Join(m, ",") != "test-model,test-model" {
		t.Fatalf("main calls = %v", m)
	}
	if !strings.Contains(string(specOf(t, first, "Agent").InputSchema), `"difficulty"`) {
		t.Fatal("the Agent tool does not offer difficulty though the profile has a router")
	}
	if res := resultFor(t, last, "c1"); res.IsError || res.Content != "report" {
		t.Fatalf("Agent result = %+v", res)
	}
	var usage []string
	for _, u := range got.usage {
		usage = append(usage, u.Purpose+":"+u.Model+":"+u.Tier+":"+u.Reason)
	}
	want := "main:test-model::,subagent:light-model:light:model said light,subagent:light-model:light:model said light,main:test-model::"
	if strings.Join(usage, ",") != want {
		t.Fatalf("OnUsage = %v", usage)
	}
	started := eventsOf(t, h, "subagent_started")
	var sp map[string]any
	_ = json.Unmarshal(started[0].Payload, &sp)
	if sp["model"] != "light-model" || sp["tier"] != "light" {
		t.Fatalf("subagent_started = %v", sp)
	}

	// Without a router or catalogue of its own, a profile's subagent inherits the
	// parent turn's model; when Config.Catalog is configured, TierRouter resolves
	// difficulty tiers from the catalogue while custom user providers still inherit.
	plain := coding.Profile(coding.Options{HasPrimary: true})
	specs := h.eng.turnToolSpecs(context.Background(), plain, h.meta())
	if !strings.Contains(string(specOf(t, llm.StreamRequest{Tools: specs}, "Agent").InputSchema), `"difficulty"`) {
		t.Fatal("difficulty not offered with the default router")
	}
	if r, err := h.eng.routeSubagent(context.Background(), plain, h.meta(), "t_inherit", "Explore", "heavy"); err != nil || r.model.model != "test-model" {
		t.Fatalf("route without catalog = %+v, %v; want inherited parent model", r, err)
	}

	catalog := llm.NewModelCatalog(
		llm.Model{ID: "pool-light", Tier: "light", ContextWindow: 128_000, MaxOutputTokens: 8192},
		llm.Model{ID: "pool-heavy", Tier: "heavy", ContextWindow: 200_000, MaxOutputTokens: 16384},
	)
	catHarness := newGateHarness(t, protocol.PermissionModeDefault, sandboxedPrimary(), recordMain, Config{
		Profiles: staticProfiles(plain),
		Catalog:  catalog,
	})
	for difficulty, want := range map[string]string{"": "pool-light", "bogus": "pool-light", "heavy": "pool-heavy"} {
		r, err := catHarness.eng.routeSubagent(context.Background(), plain, catHarness.meta(), "t_other", "Explore", difficulty)
		if err != nil || r.model.model != want {
			t.Fatalf("catalog route for %q = %+v, %v; want %s", difficulty, r, err, want)
		}
	}
	if cap := catHarness.eng.autoCompactCap("pool-heavy"); cap != 150_000 {
		t.Fatalf("autoCompactCap(pool-heavy) = %d, want 150000 (75%% of 200000)", cap)
	}
	if cap := catHarness.eng.autoCompactCap("unknown-model"); cap != DefaultAutoCompactTokenCap {
		t.Fatalf("autoCompactCap(unknown-model) = %d, want %d", cap, DefaultAutoCompactTokenCap)
	}

	byok := coding.Profile(coding.Options{HasPrimary: true})
	byok.Models = &fixedModels{main: turnModel{provider: llm.NewScriptedProvider(), model: "deepseek-v4.1-flash"}}
	if r, _ := catHarness.eng.routeSubagent(context.Background(), byok, catHarness.meta(), "t_byok", "Explore", "light"); r.model.model != "deepseek-v4.1-flash" {
		t.Fatalf("subagent of a parent on the user's provider = %+v, want the parent's model", r)
	}
}

// A session that names no model falls back to Config.DefaultModel, and returns
// llm.ErrModelRequired when neither session nor engine configures one.
func TestDefaultModelFallbackAndRequirement(t *testing.T) {
	e := mustNewEngine(t, session.NewMemoryStore(), nil, llm.NewScriptedProvider(), Config{DefaultModel: "configured-default"})
	m, err := e.mainModel(context.Background(), testProfile(nil), session.SessionMeta{SessionID: "s"}, "t")
	if err != nil || m.model != "configured-default" {
		t.Fatalf("main model with DefaultModel = %+v, %v; want configured-default", m, err)
	}

	eNoDefault := mustNewEngine(t, session.NewMemoryStore(), nil, llm.NewScriptedProvider(), Config{})
	if _, err := eNoDefault.mainModel(context.Background(), testProfile(nil), session.SessionMeta{SessionID: "s"}, "t"); !errors.Is(err, llm.ErrModelRequired) {
		t.Fatalf("main model without DefaultModel err = %v, want ErrModelRequired", err)
	}
}

func TestSubagentRoutingErrorFailsTheSpawn(t *testing.T) {
	var last llm.StreamRequest
	prov := llm.NewScriptedProvider(
		calls(call("c1", "Agent", `{"subagent_type":"Explore","description":"look","prompt":"find it"}`)),
		capture(&last),
	)
	prof := coding.Profile(coding.Options{HasPrimary: true})
	prof.SubagentRouter = &subagentRouter{err: errors.New("no tier available")}
	h := newGateHarness(t, protocol.PermissionModeDefault, sandboxedPrimary(), prov, Config{Profiles: staticProfiles(prof)})
	h.submit("explore")
	h.waitFor("turn_completed")
	if res := resultFor(t, last, "c1"); !res.IsError || res.Content != "subagent routing failed: no tier available" {
		t.Fatalf("Agent result = %+v", res)
	}
}

func specOf(t *testing.T, req llm.StreamRequest, name string) llm.ToolSpec {
	t.Helper()
	for _, s := range req.Tools {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("%s not offered", name)
	return llm.ToolSpec{}
}
