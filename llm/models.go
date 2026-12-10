package llm

import (
	"errors"
	"strings"
	"sync"
)

// ErrModelRequired is returned when neither StreamRequest.Model nor the
// provider's DefaultModel names a model.
var ErrModelRequired = errors.New("llm: model ID is required")

// DefaultMaxOutputTokens is the fallback output budget when neither the request,
// the provider's ModelCatalog, nor the provider's DefaultMaxOutputTokens sets one.
const DefaultMaxOutputTokens = 8192

// Model describes a model's capabilities and routing tier within a deployment's
// ModelCatalog. Commercial pricing belongs to the control plane, not the core.
type Model struct {
	ID              string `json:"id"`
	Name            string `json:"name,omitempty"`
	Tier            string `json:"tier,omitempty"` // light | standard | heavy
	ContextWindow   int    `json:"context_window,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
}

// ModelCatalog is a concurrency-safe registry of models configured by a
// deployment (for output token budgets, auto-compaction context windows, and
// tier-based subagent routing). All read methods are safe to call on a nil
// *ModelCatalog.
type ModelCatalog struct {
	mu     sync.RWMutex
	models []Model
}

// NewModelCatalog constructs a catalogue seeded with models.
func NewModelCatalog(models ...Model) *ModelCatalog {
	c := &ModelCatalog{}
	c.Replace(models...)
	return c
}

// Models returns a snapshot of the registered models in registration order.
func (c *ModelCatalog) Models() []Model {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]Model(nil), c.models...)
}

// Lookup finds a model by ID, ignoring case, "[1m]"-style context suffixes, and
// dots versus dashes ("claude-haiku-5-5" matches "claude-haiku-5.5").
func (c *ModelCatalog) Lookup(id string) (Model, bool) {
	if c == nil {
		return Model{}, false
	}
	key := normalizeModelKey(id)
	if key == "" {
		return Model{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, m := range c.models {
		if normalizeModelKey(m.ID) == key {
			return m, true
		}
	}
	return Model{}, false
}

// ForTier returns the first model registered for tier (e.g. "light", "standard",
// "heavy").
func (c *ModelCatalog) ForTier(tier string) (Model, bool) {
	if c == nil || tier == "" {
		return Model{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, m := range c.models {
		if m.Tier == tier {
			return m, true
		}
	}
	return Model{}, false
}

// Register inserts or updates models by normalized ID.
func (c *ModelCatalog) Register(models ...Model) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range models {
		key := normalizeModelKey(m.ID)
		if key == "" {
			continue
		}
		replaced := false
		for i := range c.models {
			if normalizeModelKey(c.models[i].ID) == key {
				c.models[i] = m
				replaced = true
				break
			}
		}
		if !replaced {
			c.models = append(c.models, m)
		}
	}
}

// Replace atomically swaps the entire catalogue contents, useful when an admin
// reloads the deployment's model pool at runtime.
func (c *ModelCatalog) Replace(models ...Model) {
	if c == nil {
		return
	}
	next := make([]Model, 0, len(models))
	seen := make(map[string]int, len(models))
	for _, m := range models {
		key := normalizeModelKey(m.ID)
		if key == "" {
			continue
		}
		if idx, exists := seen[key]; exists {
			next[idx] = m
			continue
		}
		seen[key] = len(next)
		next = append(next, m)
	}
	c.mu.Lock()
	c.models = next
	c.mu.Unlock()
}

func normalizeModelKey(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if i := strings.IndexByte(id, '['); i >= 0 {
		id = id[:i]
	}
	return strings.ReplaceAll(id, ".", "-")
}
