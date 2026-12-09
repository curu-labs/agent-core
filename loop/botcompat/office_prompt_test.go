package botcompat

import (
	"strings"
	"testing"

	"github.com/curu-labs/agent-core/prompt"
	"github.com/curu-labs/agent-core/protocol"
)

func TestBuildOfficeBotSystemPromptRemovesSWEBiasAndEncouragesDeliverables(t *testing.T) {
	sp := BuildOfficeBotSystemPrompt(prompt.SystemPromptOptions{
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
