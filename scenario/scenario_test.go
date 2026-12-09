package scenario

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
)

func spec(name string) llm.ToolSpec {
	return llm.ToolSpec{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func profile(tools ...Tool) *Profile {
	return &Profile{Name: "t", SystemPrompt: func(PromptContext) string { return "" }, Tools: tools}
}

var handler = HandlerFuncs{ExecuteFunc: func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{Output: "ok"}, nil }}

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		p    *Profile
		err  string
	}{
		{"runner op on primary", profile(Tool{Spec: spec("Read"), Op: "fs.read", Target: TargetPrimary}), ""},
		{"runner op on device", profile(Tool{Spec: spec("local__read"), Op: "fs.read", Target: TargetDevice}), ""},
		{"engine op", profile(Tool{Spec: spec("TodoWrite"), Op: "todo.write"}), ""},
		{"service tool", profile(Tool{Spec: spec("memory_save"), Handler: handler, Effect: protocol.EffectNone}), ""},
		{"runner op without target", profile(Tool{Spec: spec("Read"), Op: "fs.read"}), "needs Target"},
		{"runner op with handler", profile(Tool{Spec: spec("Read"), Op: "fs.read", Target: TargetPrimary, Handler: handler}), "must not have a Handler"},
		{"engine op with target", profile(Tool{Spec: spec("TodoWrite"), Op: "todo.write", Target: TargetPrimary}), "neither Target nor Handler"},
		{"model name as op", profile(Tool{Spec: spec("Read"), Op: "Read", Target: TargetPrimary}), "not a canonical"},
		{"unknown op", profile(Tool{Spec: spec("X"), Op: "fs.nope", Target: TargetPrimary}), "not a canonical"},
		{"neither op nor handler", profile(Tool{Spec: spec("X")}), "needs an Op or a Handler"},
		{"service tool with target", profile(Tool{Spec: spec("X"), Handler: handler, Target: TargetDevice}), "only runner operations"},
		{"duplicate", profile(Tool{Spec: spec("Read"), Op: "fs.read", Target: TargetPrimary}, Tool{Spec: spec("Read"), Op: "fs.read", Target: TargetDevice}), "duplicate"},
		{"no system prompt", &Profile{Name: "t"}, "SystemPrompt"},
		{"subagent on device", func() *Profile {
			p := profile()
			p.Subagents = map[string]Subagent{"x": {Tools: []Tool{{Spec: spec("Read"), Op: "fs.read", Target: TargetDevice}}}}
			return p
		}(), "primary computer only"},
		{"read-only subagent with writer", func() *Profile {
			p := profile()
			p.Subagents = map[string]Subagent{"x": {ReadOnly: true, Tools: []Tool{{Spec: spec("Write"), Op: "fs.write", Target: TargetPrimary}}}}
			return p
		}(), "read-only"},
	}
	for _, c := range cases {
		err := c.p.Validate()
		if c.err == "" && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: want error containing %q, got %v", c.name, c.err, err)
		}
	}
}

func TestToolEffect(t *testing.T) {
	for _, c := range []struct {
		tool Tool
		want protocol.ToolEffect
	}{
		{Tool{Op: "fs.read"}, protocol.EffectNone},
		{Tool{Op: "bash.exec"}, protocol.EffectSandbox},
		{Tool{Op: "web.search"}, protocol.EffectExternal},
		{Tool{Handler: handler, Effect: protocol.EffectNone}, protocol.EffectNone},
		{Tool{Handler: handler}, protocol.EffectExternal}, // undeclared fails closed
	} {
		if got := ToolEffect(c.tool); got != c.want {
			t.Errorf("%+v: %s, want %s", c.tool, got, c.want)
		}
	}
}

func TestDeviceUsable(t *testing.T) {
	var nilDev *Device
	for _, c := range []struct {
		d    *Device
		want bool
	}{
		{nilDev, false},
		{&Device{RunnerID: "r", Grant: GrantNever}, false},
		{&Device{RunnerID: "r"}, false},
		{&Device{Grant: GrantAll}, false},
		{&Device{RunnerID: "r", Grant: GrantAsk}, true},
	} {
		if got := c.d.Usable(); got != c.want {
			t.Errorf("%+v: %v", c.d, got)
		}
	}
}

func TestRules(t *testing.T) {
	r := Rules{AllowRules: []string{`^Bash .*"git status`, `[`}, RequireRules: []string{`git push`}}
	if p, ok := r.Allows(`Bash {"command":"git status"}`); !ok || p != `^Bash .*"git status` {
		t.Fatal("allow rule must match")
	}
	if _, ok := r.Allows("anything ["); ok {
		t.Fatal("invalid patterns never match")
	}
	if _, ok := r.Requires(`Bash {"command":"git push origin main"}`); !ok {
		t.Fatal("require rule must match")
	}
}

func TestProfileLookup(t *testing.T) {
	p := profile(Tool{Spec: spec("Read"), Op: "fs.read", Target: TargetPrimary}, Tool{Spec: spec("TodoWrite"), Op: "todo.write"})
	if _, ok := p.Tool("TodoWrite"); !ok {
		t.Fatal("lookup by model name")
	}
	if _, ok := p.Tool("fs.read"); ok {
		t.Fatal("lookup is by model name, not op")
	}
	if s := p.Specs(); len(s) != 2 || s[0].Name != "Read" {
		t.Fatalf("specs: %+v", s)
	}
	var lc Lifecycle = NopLifecycle{}
	if lc.BeforeTurn(context.Background(), TurnInfo{}) != nil {
		t.Fatal("nop lifecycle")
	}
}
