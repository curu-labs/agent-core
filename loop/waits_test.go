package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
)

var testWaitables = []scenario.Waitable{
	{Kind: "task_done", Description: "a dispatched task finished"},
	{Kind: "timer", Description: "just wake up after the timeout"},
}

func waitProfile(waitables []scenario.Waitable) *scenario.Profile {
	p := testProfile(nil, scenario.Tool{Spec: llm.ToolSpec{Name: "wait_for", Description: "wait"}, Op: "wait.for"})
	p.Waitables = waitables
	return p
}

func callWait(args string) llm.ScriptedStep {
	return func(llm.StreamRequest) (llm.StreamResult, error) {
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "w1", Name: "wait_for", Arguments: json.RawMessage(args)}}}, nil
	}
}

func lastUserText(req llm.StreamRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != session.RoleUser {
			continue
		}
		for _, b := range req.Messages[i].Blocks {
			if b.Type == "text" {
				return b.Text
			}
		}
	}
	return ""
}

func TestWaitForSpecTakesProfileWaitables(t *testing.T) {
	prov := llm.NewScriptedProvider()
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, waitProfile(testWaitables))
	h.submit("hi")
	h.waitFor("turn_completed")
	if len(prov.Reqs[0].Tools) != 1 {
		t.Fatalf("tools = %+v", prov.Reqs[0].Tools)
	}
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(prov.Reqs[0].Tools[0].InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if got := schema.Properties["event"].Enum; len(got) != 2 || got[0] != "task_done" || got[1] != "timer" {
		t.Fatalf("event enum = %v", got)
	}
	if _, ok := schema.Properties["timeout_minutes"]; !ok {
		t.Fatal("a spec without a schema must get the catalogue's arguments")
	}

	prov2 := llm.NewScriptedProvider()
	h2 := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov2, waitProfile(nil))
	h2.submit("hi")
	h2.waitFor("turn_completed")
	if len(prov2.Reqs[0].Tools) != 0 {
		t.Fatalf("wait.for must not be offered without Waitables: %+v", prov2.Reqs[0].Tools)
	}
}

func TestWaitForEndsTurnAndDeliverWakesSession(t *testing.T) {
	var woke llm.StreamRequest
	prov := llm.NewScriptedProvider(
		callWait(`{"event":"task_done","key":"t1","timeout_minutes":30,"note":"report the result"}`),
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			woke = req
			return llm.StreamResult{Text: "reported"}, nil
		},
	)
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, waitProfile(testWaitables))
	h.submit("watch task t1")
	done := h.waitFor("turn_completed")
	if !strings.Contains(string(done.Payload), `"handed_off":true`) || len(prov.Reqs) != 1 {
		t.Fatalf("wait.for must end the turn: %s after %d model calls", done.Payload, len(prov.Reqs))
	}
	ctx := context.Background()
	waits, _ := h.store.SessionWaits(ctx, h.sid)
	if len(waits) != 1 || waits[0].Key != "t1" || waits[0].OriginPrompt != "watch task t1" {
		t.Fatalf("waits = %+v", waits)
	}

	if n, err := h.eng.Deliver(ctx, scenario.Event{Kind: "task_done", Key: "t2"}); err != nil || n != 0 {
		t.Fatalf("Deliver for another key woke %d (%v)", n, err)
	}
	if n, err := h.eng.Deliver(ctx, scenario.Event{Kind: "task_done", Key: "t1", Payload: json.RawMessage(`"all tests green"`)}); err != nil || n != 1 {
		t.Fatalf("Deliver woke %d (%v), want 1", n, err)
	}
	started := h.waitFor("turn_started")
	if !strings.Contains(string(started.Payload), `"origin":"wait"`) || !strings.Contains(string(started.Payload), `"hidden":true`) {
		t.Fatalf("turn_started = %s", started.Payload)
	}
	h.waitFor("turn_completed")
	text := lastUserText(woke)
	for _, want := range []string{"has arrived: task_done (key t1)", "all tests green", "report the result", "Original request: watch task t1"} {
		if !strings.Contains(text, want) {
			t.Fatalf("wake prompt lacks %q:\n%s", want, text)
		}
	}
	if waits, _ := h.store.SessionWaits(ctx, h.sid); len(waits) != 0 {
		t.Fatalf("the wait must be consumed: %+v", waits)
	}
}

func TestDeliverToBusySessionWakesOnFireDueWaits(t *testing.T) {
	var woke llm.StreamRequest
	prov := llm.NewScriptedProvider(
		callWait(`{"event":"task_done","timeout_minutes":60}`),
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			woke = req
			return llm.StreamResult{Text: "ok"}, nil
		},
	)
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, waitProfile(testWaitables))
	h.submit("wait for any task")
	h.waitFor("turn_completed")

	ctx := context.Background()
	st := h.store
	// Another turn holds the session when the event arrives.
	if ok, err := st.TryStartTurn(ctx, h.sid, "turn_other"); err != nil || !ok {
		t.Fatalf("TryStartTurn: %v %v", ok, err)
	}
	if n, err := h.eng.Deliver(ctx, scenario.Event{Kind: "task_done", Key: "t9", Payload: json.RawMessage(`{"task":"t9"}`)}); err != nil || n != 1 {
		t.Fatalf("Deliver = %d (%v), want the event kept", n, err)
	}
	if n, _ := h.eng.FireDueWaits(ctx, time.Now()); n != 0 {
		t.Fatalf("FireDueWaits woke %d sessions while busy", n)
	}
	if _, _, err := st.FinishTurn(ctx, h.sid, "turn_other", session.TurnCompleted); err != nil {
		t.Fatal(err)
	}
	if n, err := h.eng.FireDueWaits(ctx, time.Now()); err != nil || n != 1 {
		t.Fatalf("FireDueWaits = %d (%v), want 1", n, err)
	}
	h.waitFor("turn_completed")
	if text := lastUserText(woke); !strings.Contains(text, "has arrived") || !strings.Contains(text, `{"task":"t9"}`) {
		t.Fatalf("wake prompt:\n%s", text)
	}
}

func TestFireDueWaitsTimesOutOnce(t *testing.T) {
	var woke llm.StreamRequest
	prov := llm.NewScriptedProvider(
		callWait(`{"event":"timer","timeout_minutes":10,"note":"check again"}`),
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			woke = req
			return llm.StreamResult{Text: "checked"}, nil
		},
	)
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, waitProfile(testWaitables))
	h.submit("check in 10 minutes")
	h.waitFor("turn_completed")

	ctx := context.Background()
	if n, _ := h.eng.FireDueWaits(ctx, time.Now()); n != 0 {
		t.Fatalf("woke %d before the deadline", n)
	}
	later := time.Now().Add(11 * time.Minute)
	if n, err := h.eng.FireDueWaits(ctx, later); err != nil || n != 1 {
		t.Fatalf("FireDueWaits = %d (%v), want 1", n, err)
	}
	h.waitFor("turn_completed")
	if n, _ := h.eng.FireDueWaits(ctx, later); n != 0 {
		t.Fatalf("a wait must fire once, fired again %d", n)
	}
	text := lastUserText(woke)
	if !strings.Contains(text, "ended after 10 minutes") || !strings.Contains(text, "check again") {
		t.Fatalf("timeout prompt:\n%s", text)
	}
}

func TestWaitForRejectsUnknownEvent(t *testing.T) {
	var second llm.StreamRequest
	prov := llm.NewScriptedProvider(
		callWait(`{"event":"lunch","timeout_minutes":10}`),
		func(req llm.StreamRequest) (llm.StreamResult, error) {
			second = req
			return llm.StreamResult{Text: "ok"}, nil
		},
	)
	h := newProfileHarness(t, protocol.PermissionModeDefault, &recordingRunner{}, prov, waitProfile(testWaitables))
	h.submit("wait for lunch")
	h.waitFor("turn_completed")
	res := lastToolResult(t, second)
	if !res.IsError || !strings.Contains(res.Content, "task_done, timer") {
		t.Fatalf("tool result = %+v", res)
	}
}
