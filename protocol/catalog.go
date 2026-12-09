package protocol

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	agentrpc "github.com/curu-labs/agent-core/specs/agent-rpc"
)

// ToolExecutor says which side runs an operation.
type ToolExecutor string

const (
	ExecutorRunner  ToolExecutor = "runner"  // vcoder-runner, via tool.execute
	ExecutorEngine  ToolExecutor = "engine"  // the agent loop itself
	ExecutorService ToolExecutor = "service" // a control-plane service (Bot cloud tools, MCP)
)

// ToolEffect classifies how far an operation's side effects reach.
type ToolEffect string

const (
	EffectNone     ToolEffect = "none"     // read-only
	EffectSandbox  ToolEffect = "sandbox"  // changes only the runner's workspace
	EffectExternal ToolEffect = "external" // reaches outside the sandbox
)

// ToolCategory classifies a runner operation for the user's device grant
// (docs/design/v0.3-engine.md §4.3).
type ToolCategory string

const (
	CategoryRead ToolCategory = "read" // reads files or task output
	CategoryEdit ToolCategory = "edit" // writes files
	CategoryExec ToolCategory = "exec" // runs or stops commands, switches worktrees
)

// Effect escalations a contract may declare.
const (
	// EscalateRequireRules: a call matching one of the role's require_rules is external.
	EscalateRequireRules = "require_rules"
	// EscalateSensitivePaths: a write to a sensitive path (git hooks and config,
	// .ssh, .env files) is external.
	EscalateSensitivePaths = "sensitive_paths"
)

// ToolExpectation is what a runner must return for a ToolExample.
type ToolExpectation struct {
	Status         ToolStatus `json:"status"`
	OutputContains string     `json:"output_contains,omitempty"`
	OutputExcludes string     `json:"output_excludes,omitempty"`
	OutputEquals   *string    `json:"output_equals,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	File           *struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"file,omitempty"`
}

// ToolExample is a golden call for one tool. Runner examples carry an expectation
// and are executed against the real runner by both the Rust and Go test suites.
type ToolExample struct {
	Name       string            `json:"name"`
	SetupFiles map[string]string `json:"setup_files,omitempty"`
	ReadFirst  bool              `json:"read_first,omitempty"`
	Arguments  json.RawMessage   `json:"arguments"`
	Expect     *ToolExpectation  `json:"expect,omitempty"`
}

// ToolContract is one entry of specs/agent-rpc/tools/*.json.
type ToolContract struct {
	// Name is the canonical operation name, the only name sent on the wire.
	Name string `json:"name"`
	// ModelNames are the names a Profile exposes to the model (e.g. "Read").
	ModelNames []string `json:"model_names"`
	// LegacyName is the name protocol 1.0 runners dispatch this operation under,
	// used only when talking to such a runner.
	LegacyName string       `json:"legacy_name,omitempty"`
	Executor   ToolExecutor `json:"executor"`
	// Capability a runner must report for this operation; empty for non-runner tools.
	Capability string     `json:"capability"`
	Since      string     `json:"since"`
	Effect     ToolEffect `json:"effect"`
	// EffectEscalation makes some calls external: "require_rules" those matching
	// one of the role's require_rules (bash.exec), "sensitive_paths" writes to a
	// sensitive path (fs.write, fs.edit).
	EffectEscalation string `json:"effect_escalation,omitempty"`
	// Category of a runner operation, which the user's device grant decides on.
	Category    ToolCategory `json:"category,omitempty"`
	Description string       `json:"description"`
	// Activity is the default one-line step shown while the call runs, e.g.
	// "Reading {file_path}"; {arg} placeholders name top-level arguments.
	Activity string          `json:"activity"`
	Args     json.RawMessage `json:"args"`
	Result   json.RawMessage `json:"result"`
	Examples []ToolExample   `json:"examples"`
}

// activityPlaceholder matches a {arg} placeholder of an activity template.
var activityPlaceholder = regexp.MustCompile(`\{([a-z_]+)\}`)

// maxActivityArg bounds how much of one argument an activity step shows.
const maxActivityArg = 80

// ActivityStep renders the activity template for a call: each placeholder is
// replaced by the first line of that argument, shortened to 80 characters, and
// by nothing when the argument is absent.
func (c ToolContract) ActivityStep(args json.RawMessage) string {
	var parsed map[string]json.RawMessage
	_ = json.Unmarshal(args, &parsed)
	out := activityPlaceholder.ReplaceAllStringFunc(c.Activity, func(m string) string {
		raw, ok := parsed[m[1:len(m)-1]]
		if !ok {
			return ""
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			s = string(raw)
		}
		return ShortLine(s, maxActivityArg)
	})
	return strings.Join(strings.Fields(out), " ")
}

// ShortLine returns the first non-empty line of s, cut to max runes with an
// ellipsis.
func ShortLine(s string, max int) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			s = line
			break
		}
	}
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return s
}

// EffectFor resolves the effect of a concrete call. With the "require_rules"
// escalation a call whose command (or raw arguments) matches one of requireRules
// is external; invalid patterns are ignored. With "sensitive_paths" a write to a
// sensitive path is external.
func (c ToolContract) EffectFor(args json.RawMessage, requireRules []string) ToolEffect {
	switch c.EffectEscalation {
	case EscalateRequireRules:
		if _, ok := MatchRequireRule(args, requireRules); ok {
			return EffectExternal
		}
	case EscalateSensitivePaths:
		if _, ok := SensitivePath(args); ok {
			return EffectExternal
		}
	}
	return c.Effect
}

// MatchRequireRule returns the first of requireRules matching a call's command,
// or its raw arguments when it has no command.
func MatchRequireRule(args json.RawMessage, requireRules []string) (string, bool) {
	if len(requireRules) == 0 {
		return "", false
	}
	haystack := string(args)
	var parsed struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(args, &parsed) == nil && parsed.Command != "" {
		haystack = parsed.Command
	}
	for _, pat := range requireRules {
		if re, err := regexp.Compile(pat); err == nil && re.MatchString(haystack) {
			return pat, true
		}
	}
	return "", false
}

// SensitivePath reports the normalised target of a file write when it is
// sensitive: a git hook or the git config, anything under .ssh, or an .env file.
func SensitivePath(args json.RawMessage) (string, bool) {
	var p struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	_ = json.Unmarshal(args, &p)
	target := p.FilePath
	if target == "" {
		target = p.Path
	}
	norm := strings.ReplaceAll(strings.TrimSpace(target), "\\", "/")
	if norm == "" {
		return "", false
	}
	if strings.Contains(norm, ".git/hooks") ||
		norm == ".git/config" || strings.HasSuffix(norm, "/.git/config") ||
		strings.HasPrefix(norm, ".ssh/") || strings.Contains(norm, "/.ssh/") ||
		strings.HasSuffix(norm, ".env") {
		return norm, true
	}
	return "", false
}

// ToolCatalog indexes the contracts by canonical, model and legacy name.
type ToolCatalog struct {
	tools  []ToolContract
	byName map[string]int
}

var (
	catalogOnce sync.Once
	catalog     *ToolCatalog
	catalogErr  error
)

// Tools returns the embedded tool catalogue. It panics if the embedded files are
// invalid, which TestToolCatalogLoads rules out at build time.
func Tools() *ToolCatalog {
	catalogOnce.Do(func() { catalog, catalogErr = LoadToolCatalog(agentrpc.ToolsFS, "tools") })
	if catalogErr != nil {
		panic(catalogErr)
	}
	return catalog
}

// LoadToolCatalog parses every *.json file in dir and validates the catalogue's
// structural invariants.
func LoadToolCatalog(fsys fs.FS, dir string) (*ToolCatalog, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	c := &ToolCatalog{byName: make(map[string]int)}
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var t ToolContract
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&t); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if err := t.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if e.Name() != t.Name+".json" {
			return nil, fmt.Errorf("%s: file must be named %s.json", e.Name(), t.Name)
		}
		idx := len(c.tools)
		c.tools = append(c.tools, t)
		for _, n := range append([]string{t.Name, t.LegacyName}, t.ModelNames...) {
			if n == "" {
				continue
			}
			if prev, dup := c.byName[n]; dup && prev != idx {
				return nil, fmt.Errorf("%s: name %q already used by %s", e.Name(), n, c.tools[prev].Name)
			}
			c.byName[n] = idx
		}
	}
	sort.SliceStable(c.tools, func(i, j int) bool { return c.tools[i].Name < c.tools[j].Name })
	for i, t := range c.tools {
		for _, n := range append([]string{t.Name, t.LegacyName}, t.ModelNames...) {
			if n != "" {
				c.byName[n] = i
			}
		}
	}
	return c, nil
}

func (t ToolContract) validate() error {
	if t.Name == "" || !strings.Contains(t.Name, ".") {
		return fmt.Errorf("canonical name %q must be namespaced (e.g. fs.read)", t.Name)
	}
	switch t.Executor {
	case ExecutorRunner:
		if t.Capability == "" {
			return fmt.Errorf("runner tool %s needs a capability", t.Name)
		}
	case ExecutorEngine, ExecutorService:
		if t.Capability != "" {
			return fmt.Errorf("%s tool %s must not require a runner capability", t.Executor, t.Name)
		}
		if t.LegacyName != "" {
			return fmt.Errorf("legacy_name only applies to runner tools")
		}
	default:
		return fmt.Errorf("unknown executor %q", t.Executor)
	}
	switch t.Effect {
	case EffectNone, EffectSandbox, EffectExternal:
	default:
		return fmt.Errorf("unknown effect %q", t.Effect)
	}
	switch t.EffectEscalation {
	case "", EscalateRequireRules, EscalateSensitivePaths:
	default:
		return fmt.Errorf("unknown effect_escalation %q", t.EffectEscalation)
	}
	switch t.Category {
	case CategoryRead, CategoryEdit, CategoryExec:
		if t.Executor != ExecutorRunner {
			return fmt.Errorf("category only applies to runner tools")
		}
		if (t.Category == CategoryRead) != (t.Effect == EffectNone) {
			return fmt.Errorf("category %s does not fit effect %s", t.Category, t.Effect)
		}
	case "":
		if t.Executor == ExecutorRunner {
			return fmt.Errorf("runner tool %s needs a category (read, edit or exec)", t.Name)
		}
	default:
		return fmt.Errorf("unknown category %q", t.Category)
	}
	if _, _, err := ParseProtocolVersion(t.Since); err != nil {
		return fmt.Errorf("since: %w", err)
	}
	if !ProtocolAtLeast(ProtocolVersion, t.Since) {
		return fmt.Errorf("since %s is newer than protocol %s", t.Since, ProtocolVersion)
	}
	if !json.Valid(t.Args) || !json.Valid(t.Result) {
		return fmt.Errorf("args and result must be JSON schemas")
	}
	if strings.TrimSpace(t.Activity) == "" {
		return fmt.Errorf("activity template is required")
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	_ = json.Unmarshal(t.Args, &schema)
	for _, m := range activityPlaceholder.FindAllStringSubmatch(t.Activity, -1) {
		if _, ok := schema.Properties[m[1]]; !ok {
			return fmt.Errorf("activity placeholder {%s} is not an argument", m[1])
		}
	}
	if len(t.Examples) == 0 {
		return fmt.Errorf("at least one example is required")
	}
	for _, ex := range t.Examples {
		if t.Executor == ExecutorRunner && ex.Expect == nil {
			return fmt.Errorf("runner example %q needs an expect block", ex.Name)
		}
	}
	return nil
}

// All returns the contracts sorted by canonical name.
func (c *ToolCatalog) All() []ToolContract { return slices.Clone(c.tools) }

// Lookup finds a contract by canonical, model or legacy name.
func (c *ToolCatalog) Lookup(name string) (ToolContract, bool) {
	i, ok := c.byName[name]
	if !ok {
		return ToolContract{}, false
	}
	return c.tools[i], true
}

// Canonical maps a model or legacy name to the canonical operation name and returns
// names outside the catalogue (MCP, Bot cloud tools) unchanged.
func (c *ToolCatalog) Canonical(name string) string {
	if t, ok := c.Lookup(name); ok {
		return t.Name
	}
	return name
}

// WireName is the name to put in tool.execute for a runner speaking runnerProtocol:
// the canonical name, or the legacy alias for protocol 1.0 runners that only know it.
func (c *ToolCatalog) WireName(name, runnerProtocol string) string {
	t, ok := c.Lookup(name)
	if !ok {
		return name
	}
	if t.LegacyName != "" && !ProtocolAtLeast(runnerProtocol, "1.1") {
		return t.LegacyName
	}
	return t.Name
}

// EffectiveCapabilities is the capability set to trust for a runner. Protocol 1.0
// runners dispatched the background-task and worktree tools under their legacy
// names without advertising a capability, so those capabilities are implied.
func (c *ToolCatalog) EffectiveCapabilities(reported []string, runnerProtocol string) []string {
	out := slices.Clone(reported)
	if !ProtocolAtLeast(runnerProtocol, "1.1") {
		for _, t := range c.tools {
			if t.LegacyName != "" && !slices.Contains(out, t.Capability) {
				out = append(out, t.Capability)
			}
		}
	}
	return out
}

// Supports reports whether a runner with the given effective capabilities can run
// the named tool. Tools outside the catalogue or not run by the runner are always
// supported as far as the runner is concerned.
func (c *ToolCatalog) Supports(name string, capabilities []string) bool {
	t, ok := c.Lookup(name)
	if !ok || t.Executor != ExecutorRunner {
		return true
	}
	return slices.Contains(capabilities, t.Capability)
}
