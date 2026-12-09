package policy

import (
	"encoding/json"
	"strings"

	"github.com/curu-labs/agent-core/protocol"
)

type Verdict string

const (
	VerdictAllow Verdict = "allow"
	VerdictAsk   Verdict = "ask"
	VerdictDeny  Verdict = "deny"
)

// Evaluation is a gate decision. RuleKey is set on a confirmation the user may
// answer with "always allow" (allow_session): only calls on the user's device,
// where the answer is remembered as a device rule.
type Evaluation struct {
	Verdict Verdict
	Reason  string
	RuleKey string
}

// Broker was the v0.2 permission broker. Approvals are now decided by Gate and
// parked on durable checkpoints, so it holds nothing.
//
// Deprecated: kept so that callers of loop.NewEngine compile unchanged.
type Broker struct{}

// NewBroker returns an empty Broker.
//
// Deprecated: see Broker.
func NewBroker() *Broker { return &Broker{} }

var hardBlockedBashSubstrings = []string{
	"rm -rf /",
	"rm -rf ~",
	"mkfs.",
	":(){:|:&};:",
	"/proc/1/environ",
}

// hardBlock denies, on any computer and whatever the grant, destructive shell
// commands and pushes to protected branches.
func hardBlock(op string, args json.RawMessage) (Evaluation, bool) {
	if op != "bash.exec" {
		return Evaluation{}, false
	}
	cmd := commandOf(args)
	for _, bad := range hardBlockedBashSubstrings {
		if strings.Contains(cmd, bad) {
			return Evaluation{Verdict: VerdictDeny, Reason: "destructive command blocked by central security policy"}, true
		}
	}
	if isProtectedGitPush(cmd) {
		return Evaluation{
			Verdict: VerdictDeny,
			Reason:  "direct git push to protected branch or force-push is forbidden; use swe_propose_pr for controlled branch PR publishing",
		}, true
	}
	return Evaluation{}, false
}

func commandOf(args json.RawMessage) string {
	var payload struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(args, &payload)
	return strings.TrimSpace(payload.Command)
}

// ruleName names a catalogue operation by its first model name ("fs.write" →
// "Write") in rule keys, so that rules saved before the engine evaluated
// canonical names keep matching.
func ruleName(toolName string) string {
	if c, ok := protocol.Tools().Lookup(toolName); ok && len(c.ModelNames) > 0 {
		return c.ModelNames[0]
	}
	return toolName
}

func extractCommandFamily(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return "empty"
	}
	if fields[0] == "git" && len(fields) >= 2 {
		return "git " + fields[1]
	}
	if (fields[0] == "cargo" || fields[0] == "go" || fields[0] == "pnpm" || fields[0] == "npm") && len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	return fields[0]
}

func isProtectedGitPush(cmd string) bool {
	fields := strings.Fields(cmd)
	if len(fields) < 2 || fields[0] != "git" || fields[1] != "push" {
		return false
	}
	for _, tok := range fields[2:] {
		clean := strings.TrimSpace(tok)
		if clean == "--force" || clean == "-f" || strings.HasPrefix(clean, "--force-with-lease") {
			return true
		}
		ref := clean
		if idx := strings.LastIndex(ref, ":"); idx >= 0 {
			ref = ref[idx+1:]
		}
		ref = strings.TrimPrefix(ref, "refs/heads/")
		if ref == "main" || ref == "master" || ref == "production" || ref == "prod" {
			return true
		}
	}
	return false
}

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
