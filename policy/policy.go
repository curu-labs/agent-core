package policy

import (
	"encoding/json"
	"strings"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
)

type Verdict string

const (
	VerdictAllow Verdict = "allow"
	VerdictAsk   Verdict = "ask"
	VerdictDeny  Verdict = "deny"
)

const defaultProtectedPushReason = "direct git push to protected branch or force-push is forbidden by security policy"

var defaultProtectedBranches = []string{"main", "master", "production", "prod"}

// Evaluation is a gate decision. RuleKey is set on a confirmation the user may
// answer with "always allow" (allow_session): only calls on the user's device,
// where the answer is remembered as a device rule.
type Evaluation struct {
	Verdict Verdict
	Reason  string
	RuleKey string
}

var hardBlockedBashSubstrings = []string{
	"rm -rf /",
	"rm -rf ~",
	"mkfs.",
	":(){:|:&};:",
	"/proc/1/environ",
}

// hardBlock denies, on any computer and whatever the grant, destructive shell
// commands and pushes to protected branches.
func hardBlock(op string, args json.RawMessage, rules scenario.Rules) (Evaluation, bool) {
	if op != "bash.exec" {
		return Evaluation{}, false
	}
	cmd := commandOf(args)
	for _, bad := range hardBlockedBashSubstrings {
		if strings.Contains(cmd, bad) {
			return Evaluation{Verdict: VerdictDeny, Reason: "destructive command blocked by central security policy"}, true
		}
	}
	if isProtectedGitPush(cmd, rules.ProtectedBranches) {
		reason := strings.TrimSpace(rules.ProtectedPushReason)
		if reason == "" {
			reason = defaultProtectedPushReason
		}
		return Evaluation{
			Verdict: VerdictDeny,
			Reason:  reason,
		}, true
	}
	return Evaluation{}, false
}

func filePathOf(args json.RawMessage) string {
	var payload struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	_ = json.Unmarshal(args, &payload)
	if payload.FilePath != "" {
		return strings.TrimSpace(payload.FilePath)
	}
	return strings.TrimSpace(payload.Path)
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
		if sub, _ := findGitSubcommand(fields); sub != "" {
			return "git " + sub
		}
		return "git " + fields[1]
	}
	if (fields[0] == "cargo" || fields[0] == "go" || fields[0] == "pnpm" || fields[0] == "npm") && len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	return fields[0]
}

func findGitSubcommand(fields []string) (string, []string) {
	for i := 1; i < len(fields); i++ {
		tok := fields[i]
		switch tok {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix":
			i++ // skip flag argument
			continue
		}
		if strings.HasPrefix(tok, "-") {
			continue
		}
		return tok, fields[i+1:]
	}
	return "", nil
}

func isProtectedGitPush(cmd string, branches []string) bool {
	if len(branches) == 0 {
		branches = defaultProtectedBranches
	}
	for _, seg := range strings.FieldsFunc(cmd, func(r rune) bool { return r == ';' || r == '&' || r == '|' || r == '\n' }) {
		fields := strings.Fields(seg)
		if len(fields) < 2 || fields[0] != "git" {
			continue
		}
		sub, rest := findGitSubcommand(fields)
		if sub != "push" {
			continue
		}
		for _, tok := range rest {
			clean := strings.TrimSpace(tok)
			if clean == "--force" || clean == "-f" || strings.HasPrefix(clean, "--force-with-lease") || strings.HasPrefix(clean, "+") {
				return true
			}
			ref := clean
			if idx := strings.LastIndex(ref, ":"); idx >= 0 {
				ref = ref[idx+1:]
			}
			ref = strings.TrimPrefix(ref, "refs/heads/")
			for _, b := range branches {
				if ref == b {
					return true
				}
			}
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
