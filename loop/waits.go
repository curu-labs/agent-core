package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

// maxWaitMinutes bounds a wait.for timeout, like the 24h checkpoint TTL.
const maxWaitMinutes = 24 * 60

// waitForSpec fills the profile's Waitables into the event enum of a wait.for
// spec. A spec without a schema gets the catalogue's.
func waitForSpec(spec llm.ToolSpec, waitables []scenario.Waitable) llm.ToolSpec {
	raw := spec.InputSchema
	if len(raw) == 0 {
		if c, ok := protocol.Tools().Lookup(opWaitFor); ok {
			raw = c.Args
		}
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return spec
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		schema["properties"] = props
	}
	event, _ := props["event"].(map[string]any)
	if event == nil {
		event = map[string]any{"type": "string"}
	}
	kinds := make([]string, 0, len(waitables))
	var desc []string
	for _, w := range waitables {
		kinds = append(kinds, w.Kind)
		if w.Description != "" {
			desc = append(desc, w.Kind+": "+w.Description)
		} else {
			desc = append(desc, w.Kind)
		}
	}
	event["enum"] = kinds
	event["description"] = "Kind of event to wait for. " + strings.Join(desc, "; ")
	props["event"] = event
	if out, err := json.Marshal(schema); err == nil {
		spec.InputSchema = out
	}
	return spec
}

func waitable(prof *scenario.Profile, kind string) bool {
	for _, w := range prof.Waitables {
		if w.Kind == kind {
			return true
		}
	}
	return false
}

// registerWait runs wait.for: it records the wait in the session store and ends
// the turn. Deliver or FireDueWaits starts the next one.
func (e *Engine) registerWait(prof *scenario.Profile, meta session.SessionMeta, turnID string, tc llm.ToolCall) session.ContentBlock {
	var p struct {
		Event          string `json:"event"`
		Key            string `json:"key"`
		TimeoutMinutes int    `json:"timeout_minutes"`
		Note           string `json:"note"`
	}
	if err := json.Unmarshal(tc.Arguments, &p); err != nil {
		return errBlock(tc.ID, "invalid "+tc.Name+" arguments: "+err.Error())
	}
	kind, key := strings.TrimSpace(p.Event), strings.TrimSpace(p.Key)
	if !waitable(prof, kind) {
		kinds := make([]string, 0, len(prof.Waitables))
		for _, w := range prof.Waitables {
			kinds = append(kinds, w.Kind)
		}
		return errBlock(tc.ID, fmt.Sprintf("cannot wait for event %q; this session can wait for: %s", kind, strings.Join(kinds, ", ")))
	}
	if p.TimeoutMinutes < 1 || p.TimeoutMinutes > maxWaitMinutes {
		return errBlock(tc.ID, fmt.Sprintf("timeout_minutes must be between 1 and %d", maxWaitMinutes))
	}

	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	origin := rt.originPrompt
	rt.mu.Unlock()
	now := time.Now()
	w := session.SessionWait{
		WaitID:       "wait_" + uuid.NewString(),
		SessionID:    meta.SessionID,
		OrgID:        meta.OrgID,
		UserID:       meta.UserID,
		TurnID:       turnID,
		Kind:         kind,
		Key:          key,
		Note:         p.Note,
		OriginPrompt: origin,
		DeadlineMs:   now.Add(time.Duration(p.TimeoutMinutes) * time.Minute).UnixMilli(),
		CreatedAtMs:  now.UnixMilli(),
	}
	bg := context.Background()
	if err := e.store.SaveWait(bg, w); err != nil {
		return errBlock(tc.ID, "failed to register the wait: "+err.Error())
	}
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "wait_registered", map[string]any{
		"wait_id":      w.WaitID,
		"tool_call_id": tc.ID,
		"event":        kind,
		"key":          key,
		"note":         p.Note,
		"deadline_ms":  w.DeadlineMs,
	})
	e.applyResultFlags(meta.SessionID, scenario.ToolResult{EndTurn: true})
	rt.mu.Lock()
	rt.waitingEvent = true
	rt.mu.Unlock()
	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: tc.ID,
		Content:    fmt.Sprintf("Waiting for %s for up to %d minutes. This turn ends now; you will be woken when the event arrives or the wait times out.", describeWait(kind, key), p.TimeoutMinutes),
	}
}

func describeWait(kind, key string) string {
	if key == "" {
		return kind
	}
	return kind + " (key " + key + ")"
}

// Deliver wakes the sessions waiting for ev. A session that is idle starts a
// turn at once; a busy one keeps the event and wakes on the next FireDueWaits
// after its turn ends. It returns how many waits took the event.
func (e *Engine) Deliver(ctx context.Context, ev scenario.Event) (int, error) {
	if strings.TrimSpace(ev.Kind) == "" {
		return 0, errors.New("event kind is required")
	}
	waits, err := e.store.MatchWaits(ctx, ev.Kind, ev.Key, ev.SessionID)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, w := range waits {
		res, err := e.wake(ctx, w, true, ev.Payload)
		switch {
		case err != nil:
			if firstErr == nil {
				firstErr = err
			}
			// Keep the event so the wait still wakes on a later FireDueWaits.
			if ok, _ := e.store.MarkWaitArrived(ctx, w.WaitID, ev.Payload, time.Now().UnixMilli()); ok {
				n++
			}
		case res == wakeStarted:
			n++
		case res == wakeBusy:
			ok, err := e.store.MarkWaitArrived(ctx, w.WaitID, ev.Payload, time.Now().UnixMilli())
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if ok {
				n++
			}
		}
	}
	return n, firstErr
}

// FireDueWaits wakes the sessions whose wait timed out or whose event arrived
// while they were busy. Deployments call it periodically; across pods each wait
// wakes its session exactly once. A session still busy is retried on the next
// call. It returns how many sessions it woke.
func (e *Engine) FireDueWaits(ctx context.Context, now time.Time) (int, error) {
	waits, err := e.store.DueWaits(ctx, now.UnixMilli(), 100)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, w := range waits {
		res, err := e.wake(ctx, w, w.Arrived, w.Payload)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if res == wakeStarted {
			n++
		}
	}
	return n, firstErr
}

type wakeResult int

const (
	wakeStarted wakeResult = iota
	wakeBusy
	wakeGone
)

// wake claims w and starts a hidden turn that tells the model why it woke.
func (e *Engine) wake(ctx context.Context, w session.SessionWait, arrived bool, payload json.RawMessage) (wakeResult, error) {
	releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: w.OrgID, UserID: w.UserID})
	if err != nil {
		return wakeBusy, err
	}
	turnID := "turn_" + uuid.NewString()
	claimed, err := e.store.ClaimWait(ctx, w.WaitID, turnID)
	if err != nil {
		releaseSlot()
		switch {
		case errors.Is(err, session.ErrTurnNotActive):
			return wakeBusy, nil
		case errors.Is(err, session.ErrWaitNotFound):
			return wakeGone, nil
		}
		return wakeBusy, err
	}
	// The stored event wins over the caller's: it may have arrived in between.
	if claimed.Arrived {
		arrived, payload = true, claimed.Payload
	}
	prompt := wakePrompt(claimed, arrived, payload)
	originPrompt := claimed.OriginPrompt
	if originPrompt == "" {
		originPrompt = prompt
	}
	reason := "timeout"
	if arrived {
		reason = "event"
	}
	e.launchTurn(claimed.SessionID, turnID, releaseSlot, func(turnCtx context.Context) {
		e.startHiddenTurn(turnCtx, claimed.SessionID, turnID, hiddenTurn{
			prompt:       prompt,
			originPrompt: originPrompt,
			origin:       "wait",
			extra: map[string]any{
				"wait_id": claimed.WaitID,
				"event":   claimed.Kind,
				"key":     claimed.Key,
				"reason":  reason,
			},
		})
	})
	return wakeStarted, nil
}

// wakePrompt is the hidden message that starts the turn after a wait.
func wakePrompt(w session.SessionWait, arrived bool, payload json.RawMessage) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n")
	what := describeWait(w.Kind, w.Key)
	if arrived {
		b.WriteString("The event you were waiting for has arrived: " + what + ".\n")
		if text := payloadText(payload); text != "" {
			b.WriteString("Event details:\n" + text + "\n")
		}
	} else {
		minutes := (w.DeadlineMs - w.CreatedAtMs) / int64(time.Minute/time.Millisecond)
		fmt.Fprintf(&b, "Your wait for %s ended after %d minutes without a matching event (timeout).\n", what, minutes)
	}
	if strings.TrimSpace(w.Note) != "" {
		b.WriteString("Your note: " + strings.TrimSpace(w.Note) + "\n")
	}
	if strings.TrimSpace(w.OriginPrompt) != "" {
		b.WriteString("Original request: " + strings.TrimSpace(w.OriginPrompt) + "\n")
	}
	b.WriteString("Continue the task from where you left off.\n</system-reminder>")
	return b.String()
}

func payloadText(payload json.RawMessage) string {
	if len(payload) == 0 || string(payload) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(payload, &s) == nil {
		return strings.TrimSpace(s)
	}
	return string(payload)
}
