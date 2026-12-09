package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/profiles/coding"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
)

// fakeClock drives an activityTracker by hand.
type fakeClock struct {
	now     time.Time
	pending []*fakeTimer
}

type fakeTimer struct {
	at      time.Time
	f       func()
	stopped bool
}

func (c *fakeClock) afterFunc(d time.Duration, f func()) func() bool {
	t := &fakeTimer{at: c.now.Add(d), f: f}
	c.pending = append(c.pending, t)
	return func() bool { t.stopped = true; return true }
}

// advance moves the clock and runs the timers that came due.
func (c *fakeClock) advance(d time.Duration) {
	c.now = c.now.Add(d)
	due := c.pending
	c.pending = nil
	for _, t := range due {
		if t.stopped {
			continue
		}
		if t.at.After(c.now) {
			c.pending = append(c.pending, t)
			continue
		}
		t.f()
	}
}

func newTestTracker() (*activityTracker, *fakeClock, *[]protocol.ActivityPayload) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	var sent []protocol.ActivityPayload
	a := newActivityTracker(func(p protocol.ActivityPayload) { sent = append(sent, p) })
	a.now = func() time.Time { return clock.now }
	a.afterFunc = clock.afterFunc
	return a, clock, &sent
}

func setStep(s string) func(*protocol.ActivityPayload) {
	return func(p *protocol.ActivityPayload) { p.Step = s }
}

func TestActivityTrackerDedupesAndRateLimits(t *testing.T) {
	a, clock, sent := newTestTracker()
	a.update(func(p *protocol.ActivityPayload) { p.TurnID, p.Phase = "t1", protocol.ActivityWorking })
	if len(*sent) != 1 {
		t.Fatalf("the first update must be sent at once, got %d", len(*sent))
	}

	// An update equal to the last event is dropped.
	a.update(func(p *protocol.ActivityPayload) { p.Phase = protocol.ActivityWorking })
	// Updates within the interval are merged; the latest goes out when it ends.
	clock.advance(100 * time.Millisecond)
	a.update(setStep("Reading a.go"))
	a.update(setStep("Reading b.go"))
	if len(*sent) != 1 {
		t.Fatalf("updates inside the interval must wait, got %+v", *sent)
	}
	clock.advance(400 * time.Millisecond)
	if len(*sent) != 2 || (*sent)[1].Step != "Reading b.go" {
		t.Fatalf("trailing send = %+v, want only the latest step", *sent)
	}

	// Once the interval has passed, an update goes out at once.
	clock.advance(600 * time.Millisecond)
	a.update(setStep("Running go test"))
	if len(*sent) != 3 {
		t.Fatalf("an update after the interval must be sent at once, got %d", len(*sent))
	}

	// A phase change is sent at once and supersedes the pending update.
	clock.advance(10 * time.Millisecond)
	a.update(setStep("Running make"))
	a.update(func(p *protocol.ActivityPayload) { p.Phase = protocol.ActivityWaitingApproval })
	if len(*sent) != 4 || (*sent)[3].Phase != protocol.ActivityWaitingApproval || (*sent)[3].Step != "Running make" {
		t.Fatalf("phase change = %+v", *sent)
	}
	clock.advance(time.Second)
	if len(*sent) != 4 {
		t.Fatalf("a cancelled trailing send went out: %+v", (*sent)[4:])
	}

	// A change that is undone within the interval sends nothing.
	a.update(setStep("Running other"))
	if len(*sent) != 5 {
		t.Fatalf("an update after the interval must be sent at once, got %d", len(*sent))
	}
	clock.advance(100 * time.Millisecond)
	a.update(setStep("Running make"))
	a.update(setStep("Running other"))
	clock.advance(time.Second)
	if len(*sent) != 5 {
		t.Fatalf("an undone change was sent: %+v", (*sent)[5:])
	}
}

func TestDescribeStep(t *testing.T) {
	call := func(name, args string) scenario.ToolCall {
		return scenario.ToolCall{Name: name, Arguments: json.RawMessage(args)}
	}
	describe := &scenario.Profile{DescribeActivity: func(c scenario.ToolCall) string {
		if c.Name == "send_message" {
			return "Asking a colleague"
		}
		return ""
	}}
	cases := []struct {
		prof *scenario.Profile
		call scenario.ToolCall
		op   string
		want string
	}{
		{nil, call("Bash", `{"command":"go test ./...","description":"Run unit tests"}`), "bash.exec", "Run unit tests"},
		{nil, call("Bash", `{"command":"go test ./..."}`), "bash.exec", "Running go test ./..."},
		{nil, call("local__read", `{"file_path":"/home/u/a"}`), "fs.read", "Reading /home/u/a"},
		{nil, call("fs.read", `{"file_path":"a"}`), "", "Reading a"},
		{describe, call("send_message", `{"to":"bob"}`), "", "Asking a colleague"},
		{describe, call("Read", `{"file_path":"a"}`), "fs.read", "Reading a"},
		{nil, call("mcp__jira__get_issue", `{}`), "", "Using mcp__jira__get_issue"},
	}
	for _, tc := range cases {
		if got := describeStep(tc.prof, tc.call, tc.op); got != tc.want {
			t.Errorf("%s %s: %q want %q", tc.call.Name, tc.call.Arguments, got, tc.want)
		}
	}
}

func activities(t *testing.T, h *profileHarness, turnID string) ([]protocol.SessionEventParams, []protocol.ActivityPayload) {
	t.Helper()
	evts, err := h.store.ListEventsSince(context.Background(), h.sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	var raw []protocol.SessionEventParams
	var out []protocol.ActivityPayload
	for _, e := range evts {
		if e.Kind != protocol.EventActivity || e.TurnID != turnID {
			continue
		}
		var p protocol.ActivityPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		raw, out = append(raw, e), append(out, p)
	}
	return raw, out
}

func (h *profileHarness) submitTurn(prompt string) string {
	h.t.Helper()
	res, err := h.eng.Submit(context.Background(), protocol.TurnSubmitParams{SessionID: h.sid, Prompt: prompt})
	if err != nil {
		h.t.Fatal(err)
	}
	return res.TurnID
}

func TestActivityEventsFollowTheTurn(t *testing.T) {
	prof := coding.Profile(coding.Options{HasPrimary: true, Rules: scenario.Rules{RequireRules: []string{`make deploy`}}})
	prov := llm.NewScriptedProvider(
		calls(call("c1", "TodoWrite", `{"todos":[{"content":"Fix login","activeForm":"Fixing the login page","status":"in_progress"},{"content":"Test","status":"pending"}]}`)),
		calls(
			call("c2", "Read", `{"file_path":"login.css"}`),
			call("c3", "Bash", `{"command":"go test ./...","description":"Run unit tests"}`),
		),
		calls(call("c4", "Bash", `{"command":"make deploy"}`)),
	)
	run := sandboxedPrimary()
	h := newGateHarness(t, protocol.PermissionModeDefault, run, prov, Config{Profiles: staticProfiles(prof)})
	turnID := h.submitTurn("fix it")

	a, _ := h.approval()
	h.respond(a.ApprovalID, protocol.ApprovalAllowOnce)
	h.waitFor("turn_completed")
	// The idle event follows turn_completed.
	deadline := time.Now().Add(5 * time.Second)
	var evts []protocol.SessionEventParams
	var acts []protocol.ActivityPayload
	for {
		evts, acts = activities(t, h, turnID)
		if (len(acts) > 0 && acts[len(acts)-1].Phase == protocol.ActivityIdle) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if len(acts) < 3 {
		t.Fatalf("activity events = %+v", acts)
	}
	if acts[0].Phase != protocol.ActivityWorking || acts[0].TurnID != turnID {
		t.Fatalf("first activity = %+v", acts[0])
	}
	last := acts[len(acts)-1]
	if last.Phase != protocol.ActivityIdle || last.Step != "" || last.Headline != "Fixing the login page" ||
		last.Plan == nil || *last.Plan != (protocol.ActivityPlan{Done: 0, Total: 2}) {
		t.Fatalf("last activity = %+v", last)
	}
	var sawWaiting, sawResumed bool
	for i, p := range acts {
		if i > 0 && p.Equal(acts[i-1]) {
			t.Errorf("activity %d repeats the previous one: %+v", i, p)
		}
		if i > 0 && p.Phase == acts[i-1].Phase && evts[i].TimestampMs-evts[i-1].TimestampMs < 450 {
			t.Errorf("activities %d and %d are %dms apart without a phase change", i-1, i, evts[i].TimestampMs-evts[i-1].TimestampMs)
		}
		if p.Phase == protocol.ActivityWaitingApproval {
			sawWaiting = p.Step == "Running make deploy"
		}
		if sawWaiting && p.Phase == protocol.ActivityWorking {
			sawResumed = true
		}
	}
	if !sawWaiting || !sawResumed {
		t.Fatalf("want waiting_approval on make deploy, then working again: %+v", acts)
	}

	calls, err := session.TurnToolCalls(context.Background(), h.store, h.sid, turnID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range calls {
		got = append(got, c.ToolName+":"+c.Status)
	}
	if strings.Join(got, ",") != "Read:ok,Bash:ok,Bash:ok" || calls[2].ApprovalID != a.ApprovalID {
		t.Fatalf("TurnToolCalls = %v (%+v)", got, calls)
	}
}

func TestActivityWaitingEvent(t *testing.T) {
	t.Run("wait.for", func(t *testing.T) {
		prov := llm.NewScriptedProvider(callWait(`{"event":"timer","timeout_minutes":5}`))
		h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, waitProfile(testWaitables))
		turnID := h.submitTurn("wait")
		h.waitFor("turn_completed")
		var acts []protocol.ActivityPayload
		deadline := time.Now().Add(5 * time.Second)
		for len(acts) == 0 || acts[len(acts)-1].Phase == protocol.ActivityWorking {
			if time.Now().After(deadline) {
				t.Fatalf("activities = %+v", acts)
			}
			time.Sleep(10 * time.Millisecond)
			_, acts = activities(t, h, turnID)
		}
		if last := acts[len(acts)-1]; last.Phase != protocol.ActivityWaitingEvent || last.Step != "" {
			t.Fatalf("a turn ending on wait.for = %+v, want waiting_event", last)
		}
	})

	t.Run("suspend", func(t *testing.T) {
		parked := make(chan struct{})
		ask := scenario.Tool{
			Spec:   llm.ToolSpec{Name: "ask_colleague"},
			Effect: protocol.EffectNone,
			Handler: scenario.HandlerFuncs{ExecuteFunc: func(context.Context, scenario.ToolCall) (scenario.ToolResult, error) {
				return scenario.ToolResult{Suspend: &scenario.Suspend{Kind: "delegation", Dispatch: func(context.Context, string) error {
					close(parked)
					return nil
				}}}, nil
			}},
		}
		prof := testProfile(nil, ask)
		prof.DescribeActivity = func(scenario.ToolCall) string { return "Asking bob" }
		prov := llm.NewScriptedProvider(calls(call("c1", "ask_colleague", `{}`)))
		h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, prof)
		turnID := h.submitTurn("ask bob")
		<-parked
		_, acts := activities(t, h, turnID)
		if last := acts[len(acts)-1]; last.Phase != protocol.ActivityWaitingEvent || last.Step != "Asking bob" {
			t.Fatalf("a suspended turn = %+v, want waiting_event on Asking bob", last)
		}
	})
}
