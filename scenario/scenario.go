// Package scenario defines what a deployment plugs into the agent engine: the
// per-session Profile (prompts, tools, rules, reminders, subagents), the service
// tools it implements, the turn lifecycle it observes and the models it uses.
//
// The engine depends only on these types. Scenario content lives with whoever
// owns it: the coding scenario in agent-core/profiles/coding, the office scenario
// in vbot-controld. See docs/design/v0.3-engine.md.
package scenario

import (
	"context"
	"encoding/json"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/session"
)

// SessionRef identifies the session a profile is resolved for.
type SessionRef struct {
	SessionID string
	OrgID     string
	UserID    string
	// PrimaryRunnerID is the session's own (sandboxed) computer. It may be empty,
	// e.g. for a desktop coding session that works only on the user's computer.
	PrimaryRunnerID string
	IsSidechain     bool
	// Model is the model the session asked for (SessionMeta.Model); may be empty.
	Model string
}

// ProfileResolver decides the scenario per session; one control plane can host
// Bot sessions and coding sessions side by side. The engine resolves once at the
// start of each turn and again when a turn resumes from a checkpoint.
type ProfileResolver interface {
	Resolve(ctx context.Context, s SessionRef) (*Profile, error)
}

// ProfileResolverFunc adapts a function to ProfileResolver.
type ProfileResolverFunc func(ctx context.Context, s SessionRef) (*Profile, error)

func (f ProfileResolverFunc) Resolve(ctx context.Context, s SessionRef) (*Profile, error) {
	return f(ctx, s)
}

// PromptContext is what the engine knows when it builds the system prompt.
type PromptContext struct {
	// Snapshot of the primary computer's workspace; nil when there is none or it
	// could not be taken.
	Snapshot *protocol.WorkspaceSnapshotResult
	// EnabledTools are the model-facing names offered this turn, after filtering by
	// runner capability and availability.
	EnabledTools map[string]bool
	// MCPInstructions are the connected MCP servers' usage notes.
	MCPInstructions string
	// AppendSystemPrompt is the session's own addition (user or role prompt).
	AppendSystemPrompt string
	// Plan is set while the session is in plan mode.
	Plan bool
}

// Profile is everything scenario-specific about a session.
type Profile struct {
	// Name is for logs and metrics only ("coding", "office", "swe").
	Name          string
	SystemPrompt  func(PromptContext) string
	CompactPrompt string
	// MCPInstructions are optional usage notes from connected MCP servers, passed
	// into PromptContext.MCPInstructions when building the turn system prompt.
	MCPInstructions string
	Tools           []Tool
	// Hooks optionally supplies per-session runner command hooks (PreToolUse, etc.).
	Hooks HookSource
	// Device is the user's own computer when it is connected and granted for this
	// session; nil otherwise. Tools with TargetDevice run there.
	Device *Device
	Rules  Rules
	// Reminders are evaluated before each model call; each may inject one message.
	Reminders []Reminder
	// Subagents are the agent types the agent.spawn tool may start, keyed by type.
	Subagents map[string]Subagent
	// Waitables are the event kinds the wait.for tool may wait on.
	Waitables []Waitable
	// DescribeActivity optionally turns a tool call into a one-line activity step.
	DescribeActivity func(ToolCall) string
	// Lifecycle is optional.
	Lifecycle Lifecycle
	// Models picks the main and compaction model; nil uses the engine's default
	// provider with the session's model, or Engine Config.DefaultModel.
	Models ModelResolver
	// SubagentRouter picks each subagent's model when it starts; nil uses
	// TierRouter{Catalog: Engine Config.Catalog}, inheriting the parent model
	// when no catalogue is configured.
	SubagentRouter SubagentRouter
}

// Tool looks up a profile tool by its model-facing name.
func (p *Profile) Tool(name string) (Tool, bool) {
	for _, t := range p.Tools {
		if t.Spec.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// Specs returns the model-facing specs of the profile's tools.
func (p *Profile) Specs() []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(p.Tools))
	for _, t := range p.Tools {
		out = append(out, t.Spec)
	}
	return out
}

// DeviceGrant is the user's standing permission for their own computer. It belongs
// to the user and device, not to a session.
type DeviceGrant string

const (
	GrantNever DeviceGrant = "never" // device tools are not offered
	GrantAsk   DeviceGrant = "ask"   // reads run; writes and commands need confirmation
	GrantEdit  DeviceGrant = "edit"  // reads and writes run; commands need confirmation
	GrantAll   DeviceGrant = "all"   // everything runs, except what hard rules or taint gate
)

// Device is the user's own computer, connected through the desktop vcoder-runner.
type Device struct {
	// RunnerID of the desktop runner; it must belong to the session's user.
	RunnerID string
	// Name shown to the user and the model, e.g. "kwean's MacBook".
	Name  string
	Grant DeviceGrant
	// AllowRules are the "always allow this kind of action" rules the user saved
	// from approval cards (regular expressions over the call).
	AllowRules []string
}

// Usable reports whether device tools may be offered at all.
func (d *Device) Usable() bool {
	return d != nil && d.RunnerID != "" && d.Grant != GrantNever && d.Grant != ""
}

// Rules are a role's approval rules, regular expressions matched against
// "<tool name> <arguments>". Invalid patterns never match. policy.Gate applies
// them to every call: catalogue operations, service tools and MCP tools.
type Rules struct {
	// DenyRules hard-deny matching calls regardless of device grant or allow rules.
	DenyRules []string
	// AllowRules waive confirmation for external effects, except in tainted turns
	// and for calls a require rule matches.
	AllowRules []string
	// RequireRules make the calls they match external, so they always need
	// confirmation (on the user's device too, whatever the grant).
	RequireRules []string
	// ProtectedBranches overrides the git branches protected from direct git push
	// when non-empty (defaults to main, master, production, prod).
	ProtectedBranches []string
	// ProtectedPushReason overrides the denial message when a protected git push or
	// force-push is blocked (allowing scenarios with a PR service tool to guide the
	// model without hardcoding product tool names in core policy).
	ProtectedPushReason string
	// SensitivePaths appends scenario-specific regular expressions matched against
	// fs.write / fs.edit target paths to escalate them to external confirmation.
	SensitivePaths []string
	// ConfirmWhenTainted also confirms sandbox-effect calls (writes and commands
	// on the primary computer, service tools that change something) in a tainted
	// turn. Bot roles set it; the office VM holds the user's own accounts.
	ConfirmWhenTainted bool
}

// Denies returns the first deny rule matching haystack.
func (r Rules) Denies(haystack string) (string, bool) {
	return protocol.MatchAnyPattern(r.DenyRules, haystack)
}

// Allows returns the first allow rule matching haystack.
func (r Rules) Allows(haystack string) (string, bool) {
	return protocol.MatchAnyPattern(r.AllowRules, haystack)
}

// Requires returns the first require rule matching haystack.
func (r Rules) Requires(haystack string) (string, bool) {
	return protocol.MatchAnyPattern(r.RequireRules, haystack)
}

// ReminderContext is what a reminder can look at.
type ReminderContext struct {
	Chain []session.Entry
	// Todos loads the session's todo list on demand.
	Todos func() []session.TodoItem
}

// Reminder may inject a user-role message (typically a <system-reminder>) before a
// model call.
type Reminder struct {
	Name  string
	Check func(ReminderContext) (message string, ok bool)
}

// Subagent is an agent type that agent.spawn can start. Subagents run on the
// session's primary computer only; they never get device tools.
type Subagent struct {
	Type         string
	Description  string
	SystemPrompt string
	Tools        []Tool
	// ReadOnly subagents only get tools whose effect is none.
	ReadOnly bool
}

// Waitable is an event kind the wait.for tool can wait on. The engine offers a
// profile's wait.for tool only when the profile has Waitables, and fills their
// kinds into the tool's event enum.
type Waitable struct {
	Kind        string
	Description string
}

// Event is delivered through Engine.Deliver to the sessions waiting for it.
type Event struct {
	Kind string
	// Key picks the waits registered with this key, plus the waits of the kind
	// registered without one. An event without a key wakes only the latter.
	Key string
	// SessionID, when set, restricts delivery to that session.
	SessionID string
	// Payload is shown to the model when it wakes: a JSON string as text,
	// anything else as JSON.
	Payload json.RawMessage
}

// RawArgs is a convenience for building a ToolCall in tests and adapters.
func RawArgs(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
