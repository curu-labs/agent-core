package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
)

// Model call retries (docs/design/v0.3-engine.md §6): the same model, after 1s,
// 2s and 4s, or after the server's Retry-After when it sends one. A Retry-After
// longer than maxModelRetryAfter is not waited out.
var defaultModelRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}

const maxModelRetryAfter = time.Minute

// errUrgentSteering is the cause of a stream cut by queue.steer "now".
var errUrgentSteering = errors.New("cut for urgent steering")

// turnModel is a resolved provider and model. custom is set when the provider
// came from the profile's ModelResolver rather than the engine.
type turnModel struct {
	provider llm.Provider
	model    string
	custom   bool
}

// turnModels caches a turn's models so that they stay fixed for the turn.
type turnModels struct {
	turnID  string
	main    *turnModel
	compact *turnModel
}

// modelError is a model call that failed for good. Its message keeps the
// provider's own error, so that turn_failed shows the real cause.
type modelError struct {
	purpose  string
	model    string
	attempts int
	err      error
}

func (e *modelError) Error() string {
	what := "model call failed"
	if e.purpose == scenario.PurposeCompact {
		what = "compaction model call failed"
	}
	if e.attempts > 1 {
		return fmt.Sprintf("%s after %d attempts: %v", what, e.attempts, e.err)
	}
	return fmt.Sprintf("%s: %v", what, e.err)
}

func (e *modelError) Unwrap() error { return e.err }

// mainModel is the turn's main model: the profile's ModelResolver, or the
// engine's provider with the session's model.
func (e *Engine) mainModel(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, turnID string) (turnModel, error) {
	return e.cachedModel(ctx, prof, meta, turnID, false)
}

// compactModel is the turn's compaction model.
func (e *Engine) compactModel(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, turnID string) (turnModel, error) {
	return e.cachedModel(ctx, prof, meta, turnID, true)
}

func (e *Engine) cachedModel(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, turnID string, compact bool) (turnModel, error) {
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	if rt.models.turnID != turnID {
		rt.models = turnModels{turnID: turnID}
	}
	slot := &rt.models.main
	if compact {
		slot = &rt.models.compact
	}
	if *slot != nil {
		m := **slot
		rt.mu.Unlock()
		return m, nil
	}
	rt.mu.Unlock()

	m := turnModel{provider: e.provider, model: meta.Model}
	if prof != nil && prof.Models != nil {
		resolve := prof.Models.Main
		if compact {
			resolve = prof.Models.Compact
		}
		p, model, err := resolve(ctx, e.sessionRef(meta))
		if err != nil {
			return turnModel{}, fmt.Errorf("resolve model: %w", err)
		}
		if p != nil {
			m.provider, m.custom = p, true
		}
		if strings.TrimSpace(model) != "" {
			m.model = model
		}
	}
	if strings.TrimSpace(m.model) == "" {
		m.model = strings.TrimSpace(e.cfg.DefaultModel)
	}
	if strings.TrimSpace(m.model) == "" {
		return turnModel{}, llm.ErrModelRequired
	}
	if m.provider == nil {
		return turnModel{}, errors.New("no model provider configured")
	}
	rt.mu.Lock()
	if rt.models.turnID == turnID {
		*slot = &m
	}
	rt.mu.Unlock()
	return m, nil
}

// subagentRoute is the model a subagent runs on, chosen once when it starts.
type subagentRoute struct {
	model        turnModel
	tier, reason string
}

// routeSubagent asks the profile's SubagentRouter, or scenario.TierRouter, for a
// subagent's model; where the route leaves a field empty the parent turn's
// provider or model is used.
func (e *Engine) routeSubagent(ctx context.Context, prof *scenario.Profile, parent session.SessionMeta, parentTurnID, agentType, difficulty string) (subagentRoute, error) {
	main, err := e.mainModel(context.Background(), prof, parent, parentTurnID)
	if err != nil {
		return subagentRoute{}, err
	}
	r := subagentRoute{model: main}
	router := prof.SubagentRouter
	if router == nil {
		router = scenario.NewTierRouter(e.cfg.Catalog)
	}
	if !scenario.ValidDifficulty(difficulty) {
		difficulty = ""
	}
	rt := e.getRuntime(parent.SessionID)
	rt.mu.Lock()
	stuck := rt.stuckTurnID == parentTurnID
	rt.mu.Unlock()
	route, err := router.Route(ctx, scenario.SubagentRequest{
		Session:      e.sessionRef(parent),
		AgentType:    agentType,
		Difficulty:   difficulty,
		ParentStuck:  stuck,
		ParentModel:  main.model,
		UserProvider: main.custom,
	})
	if err != nil {
		return subagentRoute{}, fmt.Errorf("subagent routing failed: %w", err)
	}
	if route.Provider != nil {
		r.model.provider = route.Provider
	}
	if strings.TrimSpace(route.Model) != "" {
		r.model.model = route.Model
	}
	r.tier, r.reason = route.Tier, route.Reason
	return r, nil
}

// spawnSpec adds the optional difficulty argument to the agent.spawn spec; the
// subagent router picks the subagent's model from it.
func spawnSpec(spec llm.ToolSpec) llm.ToolSpec {
	var schema map[string]any
	if err := json.Unmarshal(spec.InputSchema, &schema); err != nil || schema == nil {
		return spec
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		schema["properties"] = props
	}
	if _, ok := props["difficulty"]; ok {
		return spec
	}
	props["difficulty"] = map[string]any{
		"type": "string",
		"enum": []string{scenario.DifficultyLight, scenario.DifficultyStandard, scenario.DifficultyHeavy},
		"description": "How demanding the task is, which picks the subagent's model: light for lookups and simple " +
			"searches, standard for ordinary multi-step work, heavy for deep reasoning or hard debugging. Defaults to light.",
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return spec
	}
	spec.InputSchema = raw
	return spec
}

// modelRetry describes a failed attempt that is about to be repeated.
type modelRetry struct {
	attempt int // 1-based number of the attempt that failed
	delay   time.Duration
	err     error
}

// streamModel calls the model, repeating retryable failures on the same model.
// An incomplete stream counts as a retryable failure. onRetry, if set, runs
// before each wait. The final error is a *modelError, or ctx's error when ctx
// ends first.
func (e *Engine) streamModel(ctx context.Context, purpose string, m turnModel, req llm.StreamRequest, cb llm.StreamCallbacks, onRetry func(modelRetry)) (llm.StreamResult, error) {
	req.Model = m.model
	delays := e.modelRetryDelays
	for attempt := 1; ; attempt++ {
		res, err := m.provider.StreamTurn(ctx, req, cb)
		if err == nil && res.IncompleteStream {
			err = llm.ErrStreamIncomplete
		}
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return res, err
		}
		retry, after := llm.Retryable(err)
		if !retry || attempt > len(delays) || after > maxModelRetryAfter {
			return res, &modelError{purpose: purpose, model: m.model, attempts: attempt, err: err}
		}
		delay := delays[attempt-1]
		if after > 0 {
			delay = after
		}
		if onRetry != nil {
			onRetry(modelRetry{attempt: attempt, delay: delay, err: err})
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return res, err
		case <-t.C:
		}
	}
}

// modelRetryEvent records a retry in the session's event log. discardFrom is the
// first text or thinking delta the failed attempt streamed (0 if none); clients
// drop the deltas from there on, since the next attempt streams anew.
func (e *Engine) modelRetryEvent(sessionID, turnID, purpose string, r modelRetry, discardFrom uint64) {
	payload := map[string]any{
		"purpose":      purpose,
		"attempt":      r.attempt,
		"max_attempts": len(e.modelRetryDelays) + 1,
		"delay_ms":     r.delay.Milliseconds(),
		"error":        r.err.Error(),
	}
	if discardFrom > 0 {
		payload["discard_from_seq"] = discardFrom
	}
	_, _ = e.store.AppendEvent(context.Background(), sessionID, turnID, "model_retry", payload)
}
