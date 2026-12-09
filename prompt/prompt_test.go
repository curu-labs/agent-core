package prompt

import (
	"strings"
	"testing"

	"github.com/curu-labs/agent-core/protocol"
)

func TestBuildCliParitySystemPromptAndCompactFormatting(t *testing.T) {
	sp := BuildCliParitySystemPrompt(SystemPromptOptions{
		EnabledTools: map[string]bool{
			"Read": true, "Edit": true, "Write": true, "Glob": true, "Grep": true,
			"Bash": true, "Agent": true, "TodoWrite": true, "AskUserQuestion": true,
		},
		Snapshot: &protocol.WorkspaceSnapshotResult{
			WorkspaceRoot: "/repo",
			GitBranch:     "main",
			VcoderMd:      "Always run unit tests.",
		},
		Language:       "Chinese",
		PermissionMode: protocol.PermissionModePlan,
	})

	for _, mustContain := range []string{
		CLISyspromptPrefix,
		"# Doing tasks",
		"# Executing actions with care",
		"# Using your tools",
		"subagent_type=Explore",
		"# Plan Mode Active",
		"Always run unit tests.",
		"Always respond in Chinese.",
	} {
		if !strings.Contains(sp, mustContain) {
			t.Fatalf("expected system prompt to contain %q", mustContain)
		}
	}

	rawSummary := "<analysis>\nDrafting thoughts that should be stripped...\n</analysis>\n\n<summary>\n1. Primary Request: Fix GerritTopic fallback.\n</summary>"
	formatted := GetCompactUserSummaryMessage(rawSummary, true, true)
	if strings.Contains(formatted, "Drafting thoughts") {
		t.Fatalf("expected <analysis> scratchpad to be stripped, got:\n%s", formatted)
	}
	if !strings.Contains(formatted, "Summary:\n1. Primary Request: Fix GerritTopic fallback.") {
		t.Fatalf("expected formatted Summary block, got:\n%s", formatted)
	}
	if !strings.Contains(formatted, "Recent messages are preserved verbatim.") {
		t.Fatalf("expected preserved verbatim note")
	}
}

func TestBuildOfficeBotSystemPromptRemovesSWEBiasAndEncouragesDeliverables(t *testing.T) {
	sp := BuildOfficeBotSystemPrompt(SystemPromptOptions{
		EnabledTools: map[string]bool{
			"Read": true, "Write": true, "Bash": true, "no_update": true, "vcoder_task_dispatch": true,
		},
		Snapshot: &protocol.WorkspaceSnapshotResult{
			WorkspaceRoot: "/workspace",
			TopFiles:      []string{"weekly-report.md", "metrics.csv"},
		},
	})
	for _, mustContain := range []string{
		OfficeSyspromptPrefix,
		"Persistent Office VM",
		"deliver_file",
		"vcoder-cloud",
		"vcoder_task_dispatch",
		"no_update",
		"weekly-report.md",
	} {
		if !strings.Contains(sp, mustContain) {
			t.Fatalf("expected office prompt to contain %q", mustContain)
		}
	}
	for _, forbidden := range []string{
		"primarily request you to perform software engineering tasks",
		"NEVER proactively create documentation",
		"rendered in a monospace font",
	} {
		if strings.Contains(sp, forbidden) {
			t.Fatalf("office prompt must NOT contain SWE CLI rule %q", forbidden)
		}
	}
	cp := GetOfficeCompactPrompt("")
	if !strings.Contains(cp, "Deliverables and Conclusions") {
		t.Fatalf("expected office compaction sections, got:\n%s", cp)
	}
}
