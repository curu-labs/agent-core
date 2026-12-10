package policy

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
)

// unchanged marks a case whose verdict is the v0.2 one. Every other note names
// the section of docs/design/v0.3-engine.md that changes it.
const unchanged = "不变"

func cmd(c string) json.RawMessage { return args(map[string]any{"command": c}) }
func file(p string) json.RawMessage {
	return args(map[string]any{"file_path": p, "content": "x"})
}
func args(m map[string]any) json.RawMessage {
	b, _ := json.Marshal(m)
	return b
}

// device grants as botcompat converts the v0.2 permission modes of a session on
// a desktop runner: default → ask, auto_edit → edit, bypass → all.
func dev(g scenario.DeviceGrant) *scenario.Device {
	return &scenario.Device{RunnerID: "desk", Grant: g}
}

var (
	askDev  = dev(scenario.GrantAsk)
	editDev = dev(scenario.GrantEdit)
	allDev  = dev(scenario.GrantAll)
)

// TestGateCoversBrokerEvaluate replays every case of the v0.2 Broker.Evaluate
// (with the engine's role-rule overlay) through Gate. A v0.2 session on a
// sandboxed runner is the primary computer; one on a desktop runner is a device
// whose grant comes from the session's mode. v02 is what Broker.Evaluate decided.
func TestGateCoversBrokerEvaluate(t *testing.T) {
	saved := func(keys ...string) func(string) bool {
		return func(k string) bool {
			for _, s := range keys {
				if s == k {
					return true
				}
			}
			return false
		}
	}
	A, Q, D := VerdictAllow, VerdictAsk, VerdictDeny
	cases := []struct {
		name string
		v02  Verdict
		in   GateInput
		want Verdict
		key  string
		note string
	}{
		// Read-only operations.
		{"grep on primary", A, GateInput{Name: "Grep", Op: "search.grep", Args: args(map[string]any{"pattern": "x"})}, A, "", unchanged},
		{"read on device", A, GateInput{Name: "Read", Op: "fs.read", Args: file("a.go"), Device: askDev}, A, "", unchanged},
		{"read on device, tainted", A, GateInput{Name: "Read", Op: "fs.read", Args: file("a.go"), Device: askDev, Tainted: true}, A, "", unchanged},
		{"task output on device", A, GateInput{Name: "TaskOutput", Op: "bash.task_output", Device: askDev}, A, "", unchanged},
		{"todo write", A, GateInput{Name: "TodoWrite", Op: "todo.write"}, A, "", unchanged},

		// Web search always asks.
		{"web search", Q, GateInput{Name: "WebSearch", Op: "web.search"}, Q, "", unchanged},
		{"web search, allow rule", A, GateInput{Name: "WebSearch", Op: "web.search", Rules: scenario.Rules{AllowRules: []string{`^WebSearch`}}}, A, "", unchanged},
		{"web search in plan", Q, GateInput{Name: "WebSearch", Op: "web.search", Plan: true}, D, "", "4.4 plan 只放行 effect=none"},

		// Plan mode.
		{"plan: ask user", A, GateInput{Name: "AskUserQuestion", Op: "user.ask", Plan: true}, A, "", unchanged},
		{"plan: enter again", A, GateInput{Name: "EnterPlanMode", Op: "plan.enter", Plan: true}, A, "", unchanged},
		{"plan: exit", A, GateInput{Name: "ExitPlanMode", Op: "plan.exit", Plan: true}, Q, "", "4.4 plan.exit 需确认"},
		{"plan: Explore subagent", A, GateInput{Name: "Agent", Op: "agent.spawn", Effect: protocol.EffectNone, Plan: true}, A, "", unchanged},
		{"plan: general-purpose subagent", D, GateInput{Name: "Agent", Op: "agent.spawn", Effect: protocol.EffectSandbox, Plan: true}, D, "", unchanged},
		{"plan: read", A, GateInput{Name: "Read", Op: "fs.read", Plan: true}, A, "", unchanged},
		{"plan: bash", D, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("ls"), Plan: true}, D, "", unchanged},
		{"plan: write on device", D, GateInput{Name: "Write", Op: "fs.write", Args: file("a.go"), Device: allDev, Plan: true}, D, "", unchanged},
		{"plan: service tool with an effect", D, GateInput{Name: "pr_comment", Effect: protocol.EffectExternal, Plan: true}, D, "", unchanged},
		{"plan: MCP tool", D, GateInput{Name: "mcp__jira__get_issue", Plan: true}, D, "", unchanged},

		// Engine meta tools outside plan mode.
		{"spawn subagent", A, GateInput{Name: "Agent", Op: "agent.spawn", Effect: protocol.EffectSandbox}, A, "", unchanged},
		{"ask user", A, GateInput{Name: "AskUserQuestion", Op: "user.ask"}, A, "", unchanged},
		{"enter plan", A, GateInput{Name: "EnterPlanMode", Op: "plan.enter"}, A, "", unchanged},
		{"exit plan", Q, GateInput{Name: "ExitPlanMode", Op: "plan.exit"}, Q, "", unchanged},

		// Hard blocks, on any computer and at any grant.
		{"rm -rf / on primary", D, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("rm -rf /")}, D, "", unchanged},
		{"rm -rf / with grant all", D, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("rm -rf /"), Device: allDev}, D, "", unchanged},
		{"push to main", D, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push origin main")}, D, "", unchanged},
		{"force push with allow rule", D, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push -f origin feat"), Device: allDev, Rules: scenario.Rules{AllowRules: []string{`.*`}}}, D, "", unchanged},

		// Shell commands.
		{"bash on primary, default mode", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("cargo test --workspace")}, A, "", "4.6 主电脑写文件、跑命令不再确认"},
		{"bash on primary, bypass mode", A, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("cargo test")}, A, "", unchanged},
		{"bash on device, default mode", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("cargo test --workspace"), Device: askDev}, Q, "bash:cargo test", unchanged},
		{"bash on device, auto_edit mode", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("make"), Device: editDev}, Q, "bash:make", unchanged},
		{"bash on device, bypass mode", A, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("make"), Device: allDev}, A, "", unchanged},
		{"bash on device, family saved", A, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("cargo test -p fs"), Device: askDev, SavedRule: saved("bash:cargo test")}, A, "", unchanged},
		{"bash on device, saved but tainted", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("cargo test"), Device: askDev, SavedRule: saved("bash:cargo test"), Tainted: true}, Q, "", unchanged},
		{"read-only shell on primary", A, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git status")}, A, "", unchanged},
		{"read-only shell on device", A, GateInput{Name: "local__bash", Op: "bash.exec", Args: cmd("git status"), Device: askDev}, Q, "bash:git status", "4.6 去掉 shell 只读白名单"},

		// File writes.
		{"write on primary, default mode", Q, GateInput{Name: "Write", Op: "fs.write", Args: file("a.go")}, A, "", "4.6 主电脑写文件、跑命令不再确认"},
		{"edit on primary, auto_edit mode", A, GateInput{Name: "Edit", Op: "fs.edit", Args: file("a.go")}, A, "", unchanged},
		{"write on device, default mode", Q, GateInput{Name: "Write", Op: "fs.write", Args: file("a.go"), Device: askDev}, Q, "tool:Write", unchanged},
		{"write on device, auto_edit mode", A, GateInput{Name: "Write", Op: "fs.write", Args: file("a.go"), Device: editDev}, A, "", unchanged},
		{"write on device, Write saved", A, GateInput{Name: "Write", Op: "fs.write", Args: file("a.go"), Device: askDev, SavedRule: saved("tool:Write")}, A, "", unchanged},
		{"device rule from approval card", Q, GateInput{Name: "local__edit", Op: "fs.edit", Args: file("docs/a.md"), Device: &scenario.Device{RunnerID: "desk", Grant: scenario.GrantAsk, AllowRules: []string{`docs/`}}}, A, "", "4.3 始终允许这类操作"},
		{"write on device, tainted, auto_edit", A, GateInput{Name: "Write", Op: "fs.write", Args: file("a.go"), Device: editDev, Tainted: true}, Q, "", "4.3 被污染的回合"},
		{"git hook on primary", Q, GateInput{Name: "Write", Op: "fs.write", Args: file(".git/hooks/pre-commit")}, Q, "", unchanged},
		{"env file on device, bypass mode", Q, GateInput{Name: "Edit", Op: "fs.edit", Args: file("prod.env"), Device: allDev}, Q, "", unchanged},
		{"ssh key on device, saved", A, GateInput{Name: "Write", Op: "fs.write", Args: file(".ssh/authorized_keys"), Device: allDev, SavedRule: saved("sensitive_file:.ssh/authorized_keys", "tool:Write")}, Q, "", "4.3 硬拦截"},

		// Other runner operations.
		{"task stop on primary", Q, GateInput{Name: "TaskStop", Op: "bash.task_stop"}, A, "", "4.6 主电脑写文件、跑命令不再确认"},
		{"worktree on primary", Q, GateInput{Name: "EnterWorktree", Op: "worktree.enter"}, A, "", "4.6 主电脑写文件、跑命令不再确认"},
		{"task stop on device, auto_edit mode", Q, GateInput{Name: "TaskStop", Op: "bash.task_stop", Device: editDev}, Q, "tool:TaskStop", unchanged},
		{"worktree on device, bypass mode", A, GateInput{Name: "EnterWorktree", Op: "worktree.enter", Device: allDev}, A, "", unchanged},

		// Global MCP tools ran without any check in v0.2.
		{"MCP tool", A, GateInput{Name: "mcp__jira__get_issue"}, Q, "", "4.6 全局 MCP 按 external 处理"},
		{"MCP tool, allow rule", A, GateInput{Name: "mcp__jira__get_issue", Rules: scenario.Rules{AllowRules: []string{`^mcp__jira__`}}}, A, "", unchanged},

		// Role rules (v0.2 applyRules).
		{"require rule on bash", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push origin feat"), Rules: scenario.Rules{RequireRules: []string{`git\s+push`}}}, Q, "", unchanged},
		{"require rule beats allow rule", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push origin feat"), Rules: scenario.Rules{RequireRules: []string{`git\s+push`}, AllowRules: []string{`.*`}}}, Q, "", unchanged},
		{"require rule on device, grant all", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push origin feat"), Device: allDev, Rules: scenario.Rules{RequireRules: []string{`git\s+push`}}}, Q, "", unchanged},
		{"require rule on a read", Q, GateInput{Name: "Read", Op: "fs.read", Args: file("secrets/a"), Rules: scenario.Rules{RequireRules: []string{`secrets/`}}}, Q, "", unchanged},
		{"tainted bash, ConfirmWhenTainted", Q, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("ls"), Tainted: true, Rules: scenario.Rules{ConfirmWhenTainted: true}}, Q, "", unchanged},
		{"tainted read, ConfirmWhenTainted", A, GateInput{Name: "Read", Op: "fs.read", Tainted: true, Rules: scenario.Rules{ConfirmWhenTainted: true}}, A, "", unchanged},
		{"tainted bash in bypass mode, no ConfirmWhenTainted", A, GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("ls"), Tainted: true}, A, "", unchanged},

		// Service tools (v0.2 Bot overlay).
		{"service tool that asks", Q, GateInput{Name: "pr_comment", Effect: protocol.EffectExternal, Reason: "post a comment"}, Q, "", unchanged},
		{"service tool, allow rule", A, GateInput{Name: "feishu_send", Effect: protocol.EffectExternal, Rules: scenario.Rules{AllowRules: []string{`^feishu_send`}}}, A, "", unchanged},
		{"service tool exempt from allow rules", Q, GateInput{Name: "swe_propose_pr", Effect: protocol.EffectExternal, AlwaysConfirm: true, Rules: scenario.Rules{AllowRules: []string{`.*`}}}, Q, "", unchanged},
		{"service tool, allow rule, tainted", Q, GateInput{Name: "feishu_send", Effect: protocol.EffectExternal, Tainted: true, Rules: scenario.Rules{AllowRules: []string{`.*`}}}, Q, "", unchanged},
		{"allowed service tool, tainted", Q, GateInput{Name: "doc_update", Effect: protocol.EffectSandbox, Tainted: true, Rules: scenario.Rules{ConfirmWhenTainted: true}}, Q, "", unchanged},
		{"read-only service tool, tainted", A, GateInput{Name: "repo_list", Effect: protocol.EffectNone, Tainted: true, Rules: scenario.Rules{ConfirmWhenTainted: true}}, A, "", unchanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.note == unchanged) != (tc.v02 == tc.want) {
				t.Fatalf("note %q does not fit v0.2 %s → %s", tc.note, tc.v02, tc.want)
			}
			got := Gate(tc.in)
			if got.Verdict != tc.want || got.RuleKey != tc.key {
				t.Fatalf("Gate = %+v, want %s with rule key %q", got, tc.want, tc.key)
			}
			if got.Verdict != VerdictAllow && got.Reason == "" {
				t.Fatal("a confirmation or denial needs a reason")
			}
		})
	}
}

// The primary computer decides by effect alone: whatever mode the session was
// in, the verdict is the same (§10).
func TestGatePrimaryIgnoresMode(t *testing.T) {
	rules := []scenario.Rules{{}, {AllowRules: []string{`.*`}}}
	for _, effect := range []protocol.ToolEffect{protocol.EffectNone, protocol.EffectSandbox, protocol.EffectExternal} {
		for _, tainted := range []bool{false, true} {
			for i, r := range rules {
				got := Gate(GateInput{Name: "svc", Effect: effect, Tainted: tainted, Rules: r}).Verdict
				want := VerdictAllow
				if effect == protocol.EffectExternal && (tainted || i == 0) {
					want = VerdictAsk
				}
				if got != want {
					t.Errorf("effect=%s tainted=%v allow=%v: %s want %s", effect, tainted, i == 1, got, want)
				}
			}
		}
	}
	if got := Gate(GateInput{Name: "Write", Op: "fs.write", Args: file("a"), Unsandboxed: true}); got.Verdict != VerdictAsk {
		t.Errorf("a primary runner that is not a sandbox must confirm writes: %+v", got)
	}
}

// DeviceGate: grant × category × tainted × hard × saved rule (§10).
func TestDeviceGateMatrix(t *testing.T) {
	grants := []scenario.DeviceGrant{scenario.GrantNever, scenario.GrantAsk, scenario.GrantEdit, scenario.GrantAll}
	cats := []protocol.ToolCategory{protocol.CategoryRead, protocol.CategoryEdit, protocol.CategoryExec}
	for _, g := range grants {
		for _, c := range cats {
			for _, tainted := range []bool{false, true} {
				for _, hard := range []bool{false, true} {
					for _, rule := range []bool{false, true} {
						in := DeviceGateInput{Grant: g, Category: c, Tainted: tainted, Hard: hard, RuleMatched: rule}
						want := expectDevice(in)
						if got := DeviceGate(in).Verdict; got != want {
							t.Errorf("%+v: %s want %s", in, got, want)
						}
					}
				}
			}
		}
	}
}

func expectDevice(in DeviceGateInput) Verdict {
	if in.Grant == scenario.GrantNever {
		return VerdictDeny
	}
	if in.Hard {
		return VerdictAsk
	}
	if in.Category == protocol.CategoryRead {
		return VerdictAllow
	}
	if in.Tainted {
		return VerdictAsk
	}
	if in.RuleMatched {
		return VerdictAllow
	}
	table := map[scenario.DeviceGrant]map[protocol.ToolCategory]Verdict{
		scenario.GrantAsk:  {protocol.CategoryEdit: VerdictAsk, protocol.CategoryExec: VerdictAsk},
		scenario.GrantEdit: {protocol.CategoryEdit: VerdictAllow, protocol.CategoryExec: VerdictAsk},
		scenario.GrantAll:  {protocol.CategoryEdit: VerdictAllow, protocol.CategoryExec: VerdictAllow},
	}
	return table[in.Grant][in.Category]
}

func TestGateReasons(t *testing.T) {
	for _, tc := range []struct {
		in   GateInput
		want string
	}{
		{GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push origin feat"), Rules: scenario.Rules{RequireRules: []string{`git\s+push`}}}, `Matched role approval rule: git\s+push`},
		{GateInput{Name: "Write", Op: "fs.write", Args: file(".git/config")}, "modifying sensitive configuration file requires confirmation: .git/config"},
		{GateInput{Name: "pr_comment", Effect: protocol.EffectExternal, Reason: "Post review comment"}, "Post review comment"},
		{GateInput{Name: "WebSearch", Op: "web.search"}, "WebSearch reaches outside the sandbox and requires confirmation"},
		{GateInput{Name: "local__bash", Op: "bash.exec", Args: cmd("make test"), Device: askDev}, "shell command on the user's computer requires confirmation: make test"},
		{GateInput{Name: "WebSearch", Op: "web.search", Tainted: true}, taintedReason},
		{GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git -C subrepo push origin main")}, defaultProtectedPushReason},
		{GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("git push origin release"), Rules: scenario.Rules{ProtectedBranches: []string{"release"}, ProtectedPushReason: "custom pr tool required"}}, "custom pr tool required"},
		{GateInput{Name: "Bash", Op: "bash.exec", Args: cmd("curl https://internal"), Rules: scenario.Rules{DenyRules: []string{`https://internal`}}}, "blocked by scenario deny rule: https://internal"},
		{GateInput{Name: "Write", Op: "fs.write", Args: file("deploy/secrets.yaml"), Rules: scenario.Rules{SensitivePaths: []string{`secrets\.yaml$`}}}, "modifying sensitive configuration file requires confirmation: deploy/secrets.yaml"},
	} {
		if got := Gate(tc.in).Reason; got != tc.want {
			t.Errorf("%s: reason %q want %q", fmt.Sprint(tc.in.Name), got, tc.want)
		}
	}
}
