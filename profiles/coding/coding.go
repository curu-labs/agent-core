// Package coding is the coding scenario: the CLI-parity system prompt, the coding
// tool set, compaction prompt, task reminder and the Explore / Plan /
// general-purpose subagents. Both vbot-controld (plain coding sessions) and
// vcoder-cloud (SWE tasks) use it; the engine itself never imports it.
package coding

import (
	"fmt"
	"slices"
	"strings"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/prompt"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
)

// Name is the profile name reported in logs and metrics.
const Name = "coding"

// DevicePrefix marks device tools when the session also has a primary computer.
const DevicePrefix = "local__"

// MCPSource supplies external MCP tools and usage instructions (implemented by
// *ecosystem.McpManager or custom MCP adapters) without coupling coding to ecosystem.
type MCPSource interface {
	Tools() []scenario.Tool
	InstructionsSection() string
}

// Options shape the coding profile for one session.
type Options struct {
	// Identity overrides the opening identity sentence of the system prompt.
	// When empty, DefaultIdentity is used (brand-neutral).
	Identity string
	// HasPrimary is true when the session has its own sandboxed computer
	// (SessionRef.PrimaryRunnerID != "").
	HasPrimary bool
	// Device is the user's own computer when connected and granted; nil otherwise.
	Device *scenario.Device
	// WebSearch is the pluggable web.search service tool when a trusted backend is configured.
	WebSearch *scenario.Tool
	// MCP optionally attaches discovered MCP server tools and their prompt instructions.
	MCP MCPSource
	// Exclude drops tools by model-facing name (e.g. a role's allowlist complement).
	Exclude map[string]bool
	// Extra tools appended after the coding tools (service tools, MCP adapters).
	Extra []scenario.Tool
	// Rules are the role's approval rules, if any.
	Rules scenario.Rules
	// Language, when set, asks the model to answer in that language.
	Language string
}

// runnerModelNames are the coding tools that run on a computer, in prompt order.
var runnerModelNames = []string{"Read", "Edit", "Write", "Glob", "Grep", "Bash", "TaskOutput", "TaskStop", "EnterWorktree", "ExitWorktree"}

// deviceModelNames are the runner tools offered on the user's device when the
// session also has a primary computer. Worktrees stay on the primary computer.
var deviceModelNames = []string{"Read", "Edit", "Write", "Glob", "Grep", "Bash", "TaskOutput", "TaskStop"}

// engineModelNames are the coding tools the engine runs itself.
var engineModelNames = []string{"Agent", "TodoWrite", "AskUserQuestion", "EnterPlanMode", "ExitPlanMode"}

// DeviceToolName is the model-facing name of a device tool when the session also
// has a primary computer, e.g. "Bash" → "local__bash".
func DeviceToolName(modelName string) string {
	var b strings.Builder
	for i, r := range modelName {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return DevicePrefix + b.String()
}

// Profile builds the coding profile for one session.
//
// With a primary computer the coding tools run there, and a usable device adds
// local__* tools for the user's computer. Without one, the coding tools run on the
// device under their usual names; such sessions get no subagents, since subagents
// only ever run on a primary computer.
func Profile(opts Options) *scenario.Profile {
	specs := specsByName()
	device := opts.Device
	if !device.Usable() {
		device = nil
	}

	var tools []scenario.Tool
	seen := make(map[string]bool)
	add := func(t scenario.Tool) {
		if !opts.Exclude[t.Spec.Name] && !seen[t.Spec.Name] {
			seen[t.Spec.Name] = true
			tools = append(tools, t)
		}
	}
	switch {
	case opts.HasPrimary:
		for _, n := range runnerModelNames {
			add(runnerTool(specs[n], scenario.TargetPrimary))
		}
		if device != nil {
			for _, n := range deviceModelNames {
				add(deviceTool(specs[n], device))
			}
		}
	case device != nil:
		for _, n := range runnerModelNames {
			t := runnerTool(specs[n], scenario.TargetDevice)
			t.Spec.Description = onDevice(device) + t.Spec.Description
			add(t)
		}
	}
	for _, n := range engineModelNames {
		if n == "Agent" && !opts.HasPrimary {
			continue
		}
		add(engineTool(specs[n]))
	}
	if opts.WebSearch != nil {
		add(*opts.WebSearch)
	}
	for _, t := range opts.Extra {
		add(t)
	}
	var mcpInstructions string
	if opts.MCP != nil {
		for _, t := range opts.MCP.Tools() {
			add(t)
		}
		mcpInstructions = opts.MCP.InstructionsSection()
	}

	p := &scenario.Profile{
		Name:            Name,
		CompactPrompt:   prompt.GetCompactPrompt(""),
		MCPInstructions: mcpInstructions,
		Tools:           tools,
		Device:          device,
		Rules:           opts.Rules,
	}
	p.SystemPrompt = func(pc scenario.PromptContext) string {
		appendSys := pc.AppendSystemPrompt
		if device != nil {
			appendSys = strings.TrimSpace(deviceSection(device, opts.HasPrimary) + "\n\n" + appendSys)
		}
		mode := protocol.PermissionModeDefault
		if pc.Plan {
			mode = protocol.PermissionModePlan
		}
		return BuildSystemPrompt(SystemPromptOptions{
			Identity:           opts.Identity,
			EnabledTools:       pc.EnabledTools,
			Snapshot:           pc.Snapshot,
			Language:           opts.Language,
			MCPInstructions:    pc.MCPInstructions,
			AppendSystemPrompt: appendSys,
			PermissionMode:     mode,
		})
	}
	if _, ok := p.Tool("TodoWrite"); ok {
		p.Reminders = []scenario.Reminder{TaskReminder()}
	}
	if _, ok := p.Tool("Agent"); ok {
		p.Subagents = subagents(specs)
	}
	return p
}

// TaskReminder nudges the model to keep its todo list current, the CLI behaviour.
func TaskReminder() scenario.Reminder {
	return scenario.Reminder{
		Name: "task",
		Check: func(rc scenario.ReminderContext) (string, bool) {
			if !ShouldInjectTaskReminder(rc.Chain, true) {
				return "", false
			}
			if rc.Todos == nil {
				return BuildTaskReminderMessage(nil), true
			}
			return BuildTaskReminderMessage(rc.Todos()), true
		},
	}
}

// subagents are the built-in agent types. They run on the primary computer only;
// the read-only ones get only effect-none tools.
func subagents(specs map[string]llm.ToolSpec) map[string]scenario.Subagent {
	out := make(map[string]scenario.Subagent, 3)
	for _, typ := range []string{"Explore", "Plan", "general-purpose"} {
		def := LookupSubagentDefinition(typ)
		sa := scenario.Subagent{
			Type:         def.AgentType,
			Description:  def.Description,
			SystemPrompt: def.SystemPrompt,
			ReadOnly:     def.ReadOnly,
		}
		for _, n := range runnerModelNames {
			if def.DisallowedTools[n] {
				continue
			}
			t := runnerTool(specs[n], scenario.TargetPrimary)
			if def.ReadOnly && scenario.ToolEffect(t) != protocol.EffectNone {
				continue
			}
			sa.Tools = append(sa.Tools, t)
		}
		out[def.AgentType] = sa
	}
	return out
}

func specsByName() map[string]llm.ToolSpec {
	all := ToolSpecs(nil)
	m := make(map[string]llm.ToolSpec, len(all))
	for _, s := range all {
		m[s.Name] = s
	}
	return m
}

func opFor(modelName string) string {
	c, ok := protocol.Tools().Lookup(modelName)
	if !ok {
		panic(fmt.Sprintf("coding: %s is not in the tool catalogue", modelName))
	}
	return c.Name
}

func runnerTool(spec llm.ToolSpec, target scenario.Target) scenario.Tool {
	return scenario.Tool{Spec: spec, Op: opFor(spec.Name), Target: target}
}

func engineTool(spec llm.ToolSpec) scenario.Tool {
	return scenario.Tool{Spec: spec, Op: opFor(spec.Name)}
}

func deviceTool(spec llm.ToolSpec, d *scenario.Device) scenario.Tool {
	t := runnerTool(spec, scenario.TargetDevice)
	t.Spec.Name = DeviceToolName(spec.Name)
	t.Spec.Description = onDevice(d) + spec.Description
	return t
}

func onDevice(d *scenario.Device) string {
	return fmt.Sprintf("Runs on the user's own computer (%s), not in a sandbox.\n", deviceName(d))
}

func deviceName(d *scenario.Device) string {
	if strings.TrimSpace(d.Name) != "" {
		return d.Name
	}
	return "the user's computer"
}

func deviceSection(d *scenario.Device, hasPrimary bool) string {
	name := deviceName(d)
	lines := []string{"# The user's computer"}
	if hasPrimary {
		names := make([]string, 0, len(deviceModelNames))
		for _, n := range deviceModelNames {
			names = append(names, DeviceToolName(n))
		}
		lines = append(lines,
			fmt.Sprintf(" - Your own workspace is a sandbox. You can also work on the user's own computer (%s) with the %s tools.", name, strings.Join(names, ", ")),
			" - Use the user's computer only when the task is about files or programs there; do everything else in your sandbox.",
		)
	} else {
		lines = append(lines, fmt.Sprintf(" - You are working directly on the user's own computer (%s); there is no sandbox.", name))
	}
	lines = append(lines, " - Changes there affect the user's real machine. Depending on the user's settings, writes and commands may need their confirmation.")
	return strings.Join(lines, "\n")
}

// ModelNames lists every model-facing name the coding profile can offer, for
// callers that build role allowlists.
func ModelNames() []string {
	out := slices.Clone(runnerModelNames)
	for _, n := range deviceModelNames {
		out = append(out, DeviceToolName(n))
	}
	return append(out, engineModelNames...)
}
