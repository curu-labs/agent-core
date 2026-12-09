package loop

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
)

// activityInterval spaces a session's activity events: at most two a second.
const activityInterval = 500 * time.Millisecond

// maxActivityStep bounds the step line.
const maxActivityStep = 120

// activityTracker holds what a session's agent is doing and sends it as
// "activity" events (docs/design/v0.3-engine.md §5): an update equal to the last
// event is dropped; updates closer than the interval are merged and the latest
// is sent when the interval ends; a phase or turn change is sent at once.
type activityTracker struct {
	interval  time.Duration
	now       func() time.Time
	afterFunc func(time.Duration, func()) (stop func() bool)
	emit      func(protocol.ActivityPayload)

	mu      sync.Mutex
	cur     protocol.ActivityPayload
	sent    protocol.ActivityPayload
	hasSent bool
	lastAt  time.Time
	stop    func() bool // the pending trailing send, if any
}

func newActivityTracker(emit func(protocol.ActivityPayload)) *activityTracker {
	return &activityTracker{
		interval: activityInterval,
		now:      time.Now,
		afterFunc: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
		emit: emit,
	}
}

// update changes the current activity and sends it when the rules allow.
func (a *activityTracker) update(change func(*protocol.ActivityPayload)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change(&a.cur)
	a.flushLocked()
}

func (a *activityTracker) flushLocked() {
	if a.hasSent && a.cur.Equal(a.sent) {
		a.cancelLocked()
		return
	}
	now := a.now()
	urgent := !a.hasSent || a.cur.Phase != a.sent.Phase || a.cur.TurnID != a.sent.TurnID
	wait := a.interval - now.Sub(a.lastAt)
	if urgent || wait <= 0 {
		a.cancelLocked()
		a.emit(a.cur)
		a.sent, a.hasSent, a.lastAt = a.cur, true, now
		return
	}
	if a.stop == nil {
		a.stop = a.afterFunc(wait, a.trailing)
	}
}

func (a *activityTracker) trailing() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stop = nil
	a.flushLocked()
}

func (a *activityTracker) cancelLocked() {
	if a.stop != nil {
		a.stop()
		a.stop = nil
	}
}

// activity returns the session's tracker, creating it on first use.
func (e *Engine) activity(sessionID string) *activityTracker {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.activity == nil {
		rt.activity = newActivityTracker(func(p protocol.ActivityPayload) {
			_, _ = e.store.AppendEvent(context.Background(), sessionID, p.TurnID, protocol.EventActivity, p)
		})
	}
	return rt.activity
}

// activityWorking marks the session working on turnID. A turn new to this
// tracker (a fresh turn, or one resumed on this pod) starts from the session's
// todo list.
func (e *Engine) activityWorking(sessionID, turnID string) {
	todos, _ := e.store.GetTodos(context.Background(), sessionID)
	e.activity(sessionID).update(func(p *protocol.ActivityPayload) {
		if p.TurnID != turnID {
			*p = protocol.ActivityPayload{TurnID: turnID}
			applyTodos(p, todos)
		}
		p.Phase = protocol.ActivityWorking
	})
}

// activityTodos follows a todo.write.
func (e *Engine) activityTodos(sessionID string, todos []session.TodoItem) {
	e.activity(sessionID).update(func(p *protocol.ActivityPayload) { applyTodos(p, todos) })
}

// applyTodos takes the headline from the in-progress todo, keeping the last one
// when none is in progress, and counts the plan.
func applyTodos(p *protocol.ActivityPayload, todos []session.TodoItem) {
	if len(todos) == 0 {
		p.Plan = nil
		return
	}
	plan := &protocol.ActivityPlan{Total: len(todos)}
	for _, t := range todos {
		switch t.Status {
		case "completed":
			plan.Done++
		case "in_progress":
			if h := protocol.ShortLine(firstNonEmpty(t.ActiveForm, t.Content), maxActivityStep); h != "" {
				p.Headline = h
			}
		}
	}
	p.Plan = plan
}

// activityStep shows the tool call about to run.
func (e *Engine) activityStep(prof *scenario.Profile, meta session.SessionMeta, turnID string, tool scenario.Tool, tc llm.ToolCall) {
	if tool.Op == opTodoWrite {
		return // the todo list itself updates the headline and plan
	}
	step := describeStep(prof, e.toolCall(meta, turnID, tc), tool.Op)
	e.activity(meta.SessionID).update(func(p *protocol.ActivityPayload) { p.Step = step })
}

// describeStep picks the step line for a call: the call's own description
// argument, then the profile's DescribeActivity, then the catalogue template.
func describeStep(prof *scenario.Profile, call scenario.ToolCall, op string) string {
	var args struct {
		Description string `json:"description"`
	}
	if json.Unmarshal(call.Arguments, &args) == nil && strings.TrimSpace(args.Description) != "" {
		return protocol.ShortLine(args.Description, maxActivityStep)
	}
	if prof != nil && prof.DescribeActivity != nil {
		if s := protocol.ShortLine(prof.DescribeActivity(call), maxActivityStep); s != "" {
			return s
		}
	}
	name := op
	if name == "" {
		name = call.Name
	}
	if c, ok := protocol.Tools().Lookup(name); ok {
		return protocol.ShortLine(c.ActivityStep(call.Arguments), maxActivityStep)
	}
	return protocol.ShortLine("Using "+call.Name, maxActivityStep)
}

// activityPhase sets the phase, e.g. when the turn parks on a pending item.
func (e *Engine) activityPhase(sessionID string, phase protocol.ActivityPhase) {
	e.activity(sessionID).update(func(p *protocol.ActivityPayload) { p.Phase = phase })
}

// activityEnded follows the end of turnID: idle, or waiting for an event when
// the turn ended on wait.for.
func (e *Engine) activityEnded(sessionID, turnID string, status session.TurnStatus) {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	waiting := rt.waitingEvent
	rt.waitingEvent = false
	rt.mu.Unlock()
	phase := protocol.ActivityIdle
	if waiting && status == session.TurnCompleted {
		phase = protocol.ActivityWaitingEvent
	}
	e.activity(sessionID).update(func(p *protocol.ActivityPayload) {
		if p.TurnID != turnID {
			*p = protocol.ActivityPayload{TurnID: turnID}
		}
		p.Step, p.Phase = "", phase
	})
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
