package protocol

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// validateSchema checks v against the subset of JSON Schema the catalogue uses:
// type, required, properties, additionalProperties:false, enum, items, minLength.
func validateSchema(schema map[string]any, v any, at string) error {
	if typ, ok := schema["type"].(string); ok {
		okType := false
		switch typ {
		case "object":
			_, okType = v.(map[string]any)
		case "array":
			_, okType = v.([]any)
		case "string":
			_, okType = v.(string)
		case "boolean":
			_, okType = v.(bool)
		case "integer":
			f, isNum := v.(float64)
			okType = isNum && f == math.Trunc(f)
		case "number":
			_, okType = v.(float64)
		default:
			return fmt.Errorf("%s: unsupported schema type %q", at, typ)
		}
		if !okType {
			return fmt.Errorf("%s: want %s, got %T", at, typ, v)
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
		return fmt.Errorf("%s: %v not in enum %v", at, v, enum)
	}
	if ml, ok := schema["minLength"].(float64); ok {
		if s, _ := v.(string); len([]rune(s)) < int(ml) {
			return fmt.Errorf("%s: shorter than %v", at, ml)
		}
	}
	if obj, ok := v.(map[string]any); ok {
		props, _ := schema["properties"].(map[string]any)
		for _, r := range asStrings(schema["required"]) {
			if _, present := obj[r]; !present {
				return fmt.Errorf("%s: missing required %q", at, r)
			}
		}
		for k, val := range obj {
			sub, known := props[k].(map[string]any)
			if !known {
				if schema["additionalProperties"] == false {
					return fmt.Errorf("%s: unexpected property %q", at, k)
				}
				continue
			}
			if err := validateSchema(sub, val, at+"."+k); err != nil {
				return err
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if items, ok := schema["items"].(map[string]any); ok {
			for i, el := range arr {
				if err := validateSchema(items, el, fmt.Sprintf("%s[%d]", at, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func asStrings(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func mustSchema(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestToolCatalogLoads(t *testing.T) {
	all := Tools().All()
	if len(all) == 0 {
		t.Fatal("empty tool catalogue")
	}
	for _, tool := range all {
		args := mustSchema(t, tool.Args)
		if args["type"] != "object" {
			t.Errorf("%s: args schema must be an object", tool.Name)
		}
		if tool.Executor == ExecutorRunner {
			res := mustSchema(t, tool.Result)
			if !slices.Contains(asStrings(res["required"]), "status") {
				t.Errorf("%s: runner result schema must require status", tool.Name)
			}
		}
	}
}

// Every example is a golden call: its arguments must satisfy the tool's args schema,
// and a schema-valid call must not be rejected by the catalogue's own validator.
func TestToolExamplesMatchArgSchemas(t *testing.T) {
	for _, tool := range Tools().All() {
		schema := mustSchema(t, tool.Args)
		for _, ex := range tool.Examples {
			var v any
			if err := json.Unmarshal(ex.Arguments, &v); err != nil {
				t.Fatalf("%s/%s: %v", tool.Name, ex.Name, err)
			}
			if err := validateSchema(schema, v, tool.Name+"/"+ex.Name); err != nil {
				t.Errorf("%v", err)
			}
		}
	}
}

func TestRunnerExamplesExpectationsMatchResultSchema(t *testing.T) {
	statuses := []ToolStatus{ToolStatusOk, ToolStatusError, ToolStatusDenied, ToolStatusCancelled}
	for _, tool := range Tools().All() {
		if tool.Executor != ExecutorRunner {
			continue
		}
		for _, ex := range tool.Examples {
			if !slices.Contains(statuses, ex.Expect.Status) {
				t.Errorf("%s/%s: unknown expected status %q", tool.Name, ex.Name, ex.Expect.Status)
			}
		}
	}
}

func TestCatalogNamesResolve(t *testing.T) {
	c := Tools()
	cases := map[string]string{
		"Read": "fs.read", "fs.read": "fs.read", "Edit": "fs.edit", "Bash": "bash.exec",
		"TaskOutput": "bash.task_output", "ExitWorktree": "worktree.exit", "WebSearch": "web.search",
		"mcp__github__list": "mcp__github__list", "memory_save": "memory_save",
	}
	for in, want := range cases {
		if got := c.Canonical(in); got != want {
			t.Errorf("Canonical(%q)=%q want %q", in, got, want)
		}
	}
}

func TestWireNameDowngradesForLegacyRunners(t *testing.T) {
	c := Tools()
	for _, tc := range []struct{ name, proto, want string }{
		{"bash.task_output", "1.1", "bash.task_output"},
		{"bash.task_output", "", "TaskOutput"},
		{"TaskOutput", "1.0", "TaskOutput"},
		{"worktree.enter", "1.0", "EnterWorktree"},
		{"Read", "1.0", "fs.read"}, // 1.0 runners already knew the canonical fs.* names
		{"Read", "1.1", "fs.read"},
		{"Bash", "1.0", "bash.exec"},
		{"custom_tool", "1.0", "custom_tool"},
	} {
		if got := c.WireName(tc.name, tc.proto); got != tc.want {
			t.Errorf("WireName(%q,%q)=%q want %q", tc.name, tc.proto, got, tc.want)
		}
	}
}

func TestCapabilities(t *testing.T) {
	c := Tools()
	legacyReported := []string{"fs.read", "fs.write", "fs.edit", "search.glob", "search.grep", "bash.exec", "workspace.snapshot", "pty"}
	legacy := c.EffectiveCapabilities(legacyReported, "")
	for _, want := range []string{"bash.background", "worktree"} {
		if !slices.Contains(legacy, want) {
			t.Errorf("1.0 runner should imply %s: %v", want, legacy)
		}
	}
	if got := c.EffectiveCapabilities([]string{"fs.read"}, "1.1"); !slices.Equal(got, []string{"fs.read"}) {
		t.Errorf("1.1 capabilities must be taken as reported: %v", got)
	}
	readOnly := []string{"fs.read", "search.glob", "search.grep"}
	for name, want := range map[string]bool{"Read": true, "Grep": true, "Bash": false, "Write": false, "TaskOutput": false, "Agent": true, "TodoWrite": true, "mcp__x__y": true} {
		if got := c.Supports(name, readOnly); got != want {
			t.Errorf("Supports(%q)=%v want %v", name, got, want)
		}
	}
}

func TestEffectFor(t *testing.T) {
	c := Tools()
	bash, _ := c.Lookup("Bash")
	rules := []string{`git\s+push`, `git\s+reset\s+--hard`}
	if got := bash.EffectFor(json.RawMessage(`{"command":"go test ./..."}`), rules); got != EffectSandbox {
		t.Errorf("plain command effect=%s", got)
	}
	if got := bash.EffectFor(json.RawMessage(`{"command":"git push origin main"}`), rules); got != EffectExternal {
		t.Errorf("require_rules match effect=%s", got)
	}
	if got := bash.EffectFor(json.RawMessage(`{"command":"git push"}`), nil); got != EffectSandbox {
		t.Errorf("no rules effect=%s", got)
	}
	read, _ := c.Lookup("Read")
	if got := read.EffectFor(json.RawMessage(`{"file_path":"git push"}`), rules); got != EffectNone {
		t.Errorf("only require_rules tools escalate, got %s", got)
	}
	web, _ := c.Lookup("WebSearch")
	if web.Effect != EffectExternal {
		t.Errorf("web.search must be external")
	}

	for _, name := range []string{"Write", "Edit", "fs.write_raw"} {
		w, _ := c.Lookup(name)
		for path, want := range map[string]ToolEffect{
			"src/main.go":             EffectSandbox,
			".git/hooks/pre-commit":   EffectExternal,
			".git/config":             EffectExternal,
			"repo/.git/config":        EffectExternal,
			".ssh/authorized_keys":    EffectExternal,
			"/home/u/.ssh/id_ed25519": EffectExternal,
			"deploy/.env":             EffectExternal,
			`config\prod.env`:         EffectExternal,
			"docs/environment.md":     EffectSandbox,
		} {
			args, _ := json.Marshal(map[string]string{"file_path": path})
			if got := w.EffectFor(args, nil); got != want {
				t.Errorf("%s %s: effect=%s want %s", name, path, got, want)
			}
		}
	}
}

// Runner operations carry the category the device grant decides on; read is
// exactly the effect-none ones.
func TestToolCategories(t *testing.T) {
	want := map[string]ToolCategory{
		"fs.read": CategoryRead, "fs.read_raw": CategoryRead, "search.glob": CategoryRead,
		"search.grep": CategoryRead, "bash.task_output": CategoryRead,
		"fs.write": CategoryEdit, "fs.write_raw": CategoryEdit, "fs.edit": CategoryEdit,
		"bash.exec": CategoryExec, "bash.task_stop": CategoryExec,
		"worktree.enter": CategoryExec, "worktree.exit": CategoryExec,
	}
	for _, tc := range Tools().All() {
		if tc.Executor != ExecutorRunner {
			if tc.Category != "" {
				t.Errorf("%s: %s tool has category %s", tc.Name, tc.Executor, tc.Category)
			}
			continue
		}
		if tc.Category != want[tc.Name] {
			t.Errorf("%s: category %q want %q", tc.Name, tc.Category, want[tc.Name])
		}
	}
}

func TestActivityStep(t *testing.T) {
	long := strings.Repeat("x", 100)
	cases := []struct {
		op, args, want string
	}{
		{"fs.read", `{"file_path":"src/main.go","limit":10}`, "Reading src/main.go"},
		{"bash.exec", `{"command":"go test ./...\necho done"}`, "Running go test ./..."},
		{"bash.exec", `{"command":"` + long + `"}`, "Running " + strings.Repeat("x", 79) + "…"},
		{"search.grep", `{"pattern":"TODO"}`, "Searching for TODO"},
		{"worktree.enter", `{}`, "Entering worktree"},
		{"bash.task_output", `{"task_id":7}`, "Checking background task 7"},
		{"fs.write", `not json`, "Writing"},
	}
	for _, tc := range cases {
		c, _ := Tools().Lookup(tc.op)
		if got := c.ActivityStep(json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("%s %s: %q want %q", tc.op, tc.args, got, tc.want)
		}
	}
}

func TestActivityTemplateValidation(t *testing.T) {
	base := ToolContract{
		Name: "x.y", Executor: ExecutorEngine, Since: "1.0", Effect: EffectNone,
		Args: json.RawMessage(`{"properties":{"path":{}}}`), Result: json.RawMessage(`{}`),
		Examples: []ToolExample{{Name: "e", Arguments: json.RawMessage(`{}`)}},
	}
	for tpl, ok := range map[string]bool{"Reading {path}": true, "": false, "Reading {file_path}": false} {
		c := base
		c.Activity = tpl
		if err := c.validate(); (err == nil) != ok {
			t.Errorf("activity %q: err = %v", tpl, err)
		}
	}
}

func TestProtocolNegotiation(t *testing.T) {
	for _, v := range []string{"", "1.0", "1.1", "1.7", "v1.3.0"} {
		if rej := CheckRunnerProtocol(v); rej != nil {
			t.Errorf("%q rejected: %v", v, rej)
		}
	}
	for v, upgrade := range map[string]string{"2.0": "server", "0.9": "runner"} {
		rej := CheckRunnerProtocol(v)
		if rej == nil || rej.Code != CodeProtocolUnsupported {
			t.Fatalf("%q: want CodeProtocolUnsupported, got %v", v, rej)
		}
		var data ProtocolRejection
		if err := json.Unmarshal(rej.Data, &data); err != nil || data.Upgrade != upgrade {
			t.Errorf("%q: upgrade=%q (%v) want %q", v, data.Upgrade, err, upgrade)
		}
		if !strings.Contains(rej.Message, "upgrade") {
			t.Errorf("%q: message lacks an upgrade hint: %s", v, rej.Message)
		}
	}
	if rej := CheckRunnerProtocol("one"); rej == nil || rej.Code != CodeInvalidParams {
		t.Errorf("garbage version: %v", rej)
	}
	if !ProtocolAtLeast("", "1.0") || ProtocolAtLeast("", "1.1") || !ProtocolAtLeast("1.1", "1.1") {
		t.Error("ProtocolAtLeast")
	}
}

// The Go and Rust halves are released under one tag, so their versions must agree.
func TestCoreVersionMatchesCrates(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "crates", "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)\[workspace\.package\].*?\nversion\s*=\s*"([^"]+)"`).FindSubmatch(raw)
	if m == nil || string(m[1]) != CoreVersion {
		t.Fatalf("crates version %q != protocol.CoreVersion %q", m, CoreVersion)
	}
	rs, err := os.ReadFile(filepath.Join("..", "crates", "vcoder-protocol", "src", "lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rs), fmt.Sprintf(`pub const PROTOCOL_VERSION: &str = "%s";`, ProtocolVersion)) {
		t.Fatalf("Rust PROTOCOL_VERSION differs from Go ProtocolVersion %s", ProtocolVersion)
	}
}
