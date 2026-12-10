package prompt

import (
	"strings"
	"testing"
)

func TestCompactPromptAndSummaryFormatting(t *testing.T) {
	cp := GetCompactPrompt("Preserve ticket IDs.")
	if !strings.Contains(cp, "CRITICAL: Respond with TEXT ONLY") || !strings.Contains(cp, "Preserve ticket IDs.") {
		t.Fatalf("unexpected compact prompt:\n%s", cp)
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
