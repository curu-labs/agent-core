package coding

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
)

func names(p *scenario.Profile) []string {
	var out []string
	for _, t := range p.Tools {
		out = append(out, t.Spec.Name)
	}
	return out
}

func device(grant scenario.DeviceGrant) *scenario.Device {
	return &scenario.Device{RunnerID: "desk-1", Name: "kwean's MacBook", Grant: grant}
}

// Every coding tool maps to the catalogue operation whose model_names list its name,
// and its argument names match the catalogue schema, so the engine can send the
// model's arguments to the runner unchanged.
func TestToolsMatchCatalogue(t *testing.T) {
	cat := protocol.Tools()
	p := Profile(Options{HasPrimary: true, Device: device(scenario.GrantAsk)})
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range p.Tools {
		c, ok := cat.Lookup(tool.Op)
		if !ok {
			t.Fatalf("%s: op %q not in catalogue", tool.Spec.Name, tool.Op)
		}
		base := tool.Spec.Name
		if tool.Target == scenario.TargetDevice {
			base = baseName(t, base)
		}
		if !slices.Contains(c.ModelNames, base) {
			t.Errorf("%s → %s, but the catalogue lists model names %v", tool.Spec.Name, tool.Op, c.ModelNames)
		}
		if c.Executor != protocol.ExecutorRunner {
			continue
		}
		got, want := schemaProps(t, tool.Spec.InputSchema), schemaProps(t, c.Args)
		for _, k := range got {
			if !slices.Contains(want, k) {
				t.Errorf("%s offers argument %q that %s does not accept (%v)", tool.Spec.Name, k, tool.Op, want)
			}
		}
	}
}

func baseName(t *testing.T, deviceName string) string {
	t.Helper()
	for _, n := range deviceModelNames {
		if DeviceToolName(n) == deviceName {
			return n
		}
	}
	t.Fatalf("%s is not a device tool name", deviceName)
	return ""
}

func schemaProps(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	var out []string
	for k := range s.Properties {
		out = append(out, k)
	}
	return out
}

func TestPrimaryOnly(t *testing.T) {
	p := Profile(Options{HasPrimary: true})
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(runnerModelNames), engineModelNames...)
	if got := names(p); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	for _, tool := range p.Tools {
		if tool.Target == scenario.TargetDevice {
			t.Fatalf("%s targets a device without one connected", tool.Spec.Name)
		}
	}
	if p.Device != nil || len(p.Subagents) != 3 || len(p.Reminders) != 1 {
		t.Fatalf("device %v, %d subagents, %d reminders", p.Device, len(p.Subagents), len(p.Reminders))
	}
	if strings.Contains(p.SystemPrompt(scenario.PromptContext{}), "user's own computer") {
		t.Fatal("no device section without a device")
	}
}

func TestPrimaryWithDeviceAddsLocalTools(t *testing.T) {
	p := Profile(Options{HasPrimary: true, Device: device(scenario.GrantEdit)})
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	bash, ok := p.Tool("local__bash")
	if !ok || bash.Target != scenario.TargetDevice || bash.Op != "bash.exec" {
		t.Fatalf("local__bash: %+v %v", bash, ok)
	}
	if !strings.Contains(bash.Spec.Description, "kwean's MacBook") {
		t.Fatalf("device tool must say where it runs: %q", bash.Spec.Description)
	}
	if out, ok := p.Tool("local__task_output"); !ok || out.Op != "bash.task_output" {
		t.Fatalf("local__task_output: %+v %v", out, ok)
	}
	if _, ok := p.Tool("local__enter_worktree"); ok {
		t.Fatal("worktrees stay on the primary computer")
	}
	if b, _ := p.Tool("Bash"); b.Target != scenario.TargetPrimary {
		t.Fatal("unprefixed tools stay on the primary computer")
	}
	sys := p.SystemPrompt(scenario.PromptContext{})
	if !strings.Contains(sys, "local__bash") || !strings.Contains(sys, "Your own workspace is a sandbox") {
		t.Fatalf("system prompt must explain both computers:\n%s", sys)
	}
}

func TestDeviceOnlySession(t *testing.T) {
	p := Profile(Options{Device: device(scenario.GrantAsk)})
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, n := range runnerModelNames {
		tool, ok := p.Tool(n)
		if !ok || tool.Target != scenario.TargetDevice {
			t.Fatalf("%s must run on the device in a session without a primary computer: %+v", n, tool)
		}
	}
	if _, ok := p.Tool("Agent"); ok || len(p.Subagents) != 0 {
		t.Fatal("subagents run on a primary computer only")
	}
	for _, n := range names(p) {
		if strings.HasPrefix(n, DevicePrefix) {
			t.Fatalf("no local__ prefix without a primary computer: %s", n)
		}
	}
	if !strings.Contains(p.SystemPrompt(scenario.PromptContext{}), "there is no sandbox") {
		t.Fatal("system prompt must say the agent works on the user's machine")
	}
}

func TestUnusableDeviceIsDropped(t *testing.T) {
	for _, d := range []*scenario.Device{nil, device(scenario.GrantNever), device(""), {Grant: scenario.GrantAll}} {
		p := Profile(Options{HasPrimary: true, Device: d})
		if p.Device != nil {
			t.Fatalf("device %+v must not be offered", d)
		}
		for _, tool := range p.Tools {
			if tool.Target == scenario.TargetDevice {
				t.Fatalf("device %+v offered %s", d, tool.Spec.Name)
			}
		}
	}
	if p := Profile(Options{Device: device(scenario.GrantNever)}); len(p.Tools) != len(engineModelNames)-1 {
		t.Fatalf("no computer at all leaves only engine tools (no Agent): %v", names(p))
	}
}

func TestSubagents(t *testing.T) {
	p := Profile(Options{HasPrimary: true, Device: device(scenario.GrantAll)})
	for typ, sa := range p.Subagents {
		for _, tool := range sa.Tools {
			if tool.Target != scenario.TargetPrimary {
				t.Errorf("%s: %s must run on the primary computer", typ, tool.Spec.Name)
			}
			if sa.ReadOnly && scenario.ToolEffect(tool) != protocol.EffectNone {
				t.Errorf("read-only %s offers %s", typ, tool.Spec.Name)
			}
		}
	}
	explore := p.Subagents["Explore"]
	if !explore.ReadOnly || slices.ContainsFunc(explore.Tools, func(t scenario.Tool) bool { return t.Spec.Name == "Bash" }) {
		t.Fatalf("Explore must be read-only without Bash: %+v", explore.Tools)
	}
	if gp := p.Subagents["general-purpose"]; gp.ReadOnly || !slices.ContainsFunc(gp.Tools, func(t scenario.Tool) bool { return t.Spec.Name == "Write" }) {
		t.Fatal("general-purpose subagent can write on the primary computer")
	}
}

func TestOptions(t *testing.T) {
	ws := scenario.Tool{
		Spec:    llm.ToolSpec{Name: "WebSearch", Description: "search", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Op:      "web.search",
		Handler: scenario.HandlerFuncs{},
		Effect:  protocol.EffectExternal,
	}
	extra := scenario.Tool{
		Spec:    llm.ToolSpec{Name: "swe_propose_pr", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: scenario.HandlerFuncs{},
		Effect:  protocol.EffectExternal,
	}
	p := Profile(Options{HasPrimary: true, WebSearch: &ws, Extra: []scenario.Tool{extra}, Exclude: map[string]bool{"EnterPlanMode": true, "ExitPlanMode": true}})
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if w, ok := p.Tool("WebSearch"); !ok || w.Op != "web.search" {
		t.Fatal("web search maps to web.search")
	}
	if _, ok := p.Tool("swe_propose_pr"); !ok {
		t.Fatal("extra tools are appended")
	}
	if _, ok := p.Tool("EnterPlanMode"); ok {
		t.Fatal("excluded tools are dropped")
	}
	if sys := p.SystemPrompt(scenario.PromptContext{Plan: true, AppendSystemPrompt: "ROLE-NOTE"}); !strings.Contains(sys, "Plan Mode Active") || !strings.Contains(sys, "ROLE-NOTE") || !strings.Contains(sys, DefaultIdentity) {
		t.Fatal("plan banner, default neutral identity, and appended prompt")
	}
	branded := Profile(Options{HasPrimary: true, Identity: "You are AcmeCoder.", Language: "Chinese"})
	bsys := branded.SystemPrompt(scenario.PromptContext{
		Snapshot: &protocol.WorkspaceSnapshotResult{WorkspaceRoot: "/repo", GitBranch: "main", VcoderMd: "Always run unit tests."},
	})
	if !strings.Contains(bsys, "You are AcmeCoder.") || strings.Contains(bsys, DefaultIdentity) || !strings.Contains(bsys, "Always run unit tests.") || !strings.Contains(bsys, "Always respond in Chinese.") {
		t.Fatalf("custom identity and snapshot rendering failed:\n%s", bsys)
	}
}

func TestTaskReminder(t *testing.T) {
	r := TaskReminder()
	if _, ok := r.Check(scenario.ReminderContext{}); ok {
		t.Fatal("no reminder on an empty chain")
	}
	var chain []session.Entry
	for i := 0; i < 12; i++ {
		chain = append(chain, session.Entry{Role: session.RoleAssistant, Blocks: []session.ContentBlock{{Type: "text", Text: "working"}}})
	}
	msg, ok := r.Check(scenario.ReminderContext{Chain: chain, Todos: func() []session.TodoItem {
		return []session.TodoItem{{Content: "Run tests", Status: "pending"}}
	}})
	if !ok || !strings.Contains(msg, "Run tests") {
		t.Fatalf("reminder after %d silent turns: %v %q", len(chain), ok, msg)
	}
}

func TestDeviceToolName(t *testing.T) {
	for in, want := range map[string]string{"Bash": "local__bash", "TaskOutput": "local__task_output", "Read": "local__read"} {
		if got := DeviceToolName(in); got != want {
			t.Errorf("%s → %s, want %s", in, got, want)
		}
	}
	if n := ModelNames(); !slices.Contains(n, "local__grep") || !slices.Contains(n, "Agent") {
		t.Fatalf("ModelNames: %v", n)
	}
}
