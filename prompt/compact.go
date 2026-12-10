// Package prompt provides scenario-neutral context compaction prompts and
// <analysis>/<summary> formatting helpers used by the turn engine and profiles.
package prompt

import (
	"regexp"
	"strings"
)

const noToolsPreamble = `CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.

- Do NOT invoke ANY tool.
- You already have all the context you need in the conversation above.
- Tool calls will be REJECTED and will waste your only turn — you will fail the task.
- Your entire response must be plain text: an <analysis> block followed by a <summary> block.

`

const baseCompactPrompt = `Your task is to create a detailed summary of the conversation so far, paying close attention to the user's explicit requests and your previous actions.
This summary should be thorough in capturing key facts, technical details, and decisions that are essential for continuing the work seamlessly without losing context.

Before providing your final summary, wrap your analysis in <analysis> tags to organize your thoughts and ensure you've covered all necessary points.

Your summary inside <summary>...</summary> tags MUST include the following 9 sections:
1. Primary Request and Intent: Capture all of the user's explicit requests and intents in detail.
2. Key Concepts and Context: List all important domain concepts, constraints, and configurations discussed.
3. Artifacts, Files, and Resources: Enumerate specific files, documents, or resources examined, modified, or created.
4. Errors and Fixes: List all errors encountered and how they were resolved, plus specific user feedback.
5. Problem Solving: Document problems solved and ongoing troubleshooting efforts.
6. All User Messages: List ALL user messages that are not tool results.
7. Pending Tasks: Outline any pending tasks explicitly requested.
8. Current Work: Describe precisely what was being worked on immediately before this summary request.
9. Optional Next Step: List the next step directly in line with the user's most recent explicit request.`

const noToolsTrailer = "\n\nREMINDER: Do NOT call any tools. Respond with plain text only — an <analysis> block followed by a <summary> block."

var (
	analysisBlockRE = regexp.MustCompile(`(?s)<analysis>.*?</analysis>`)
	summaryBlockRE  = regexp.MustCompile(`(?s)<summary>(.*?)</summary>`)
	multiNewlineRE  = regexp.MustCompile(`\n{3,}`)
)

// GetCompactPrompt returns the default scenario-neutral compaction prompt,
// optionally appending custom instructions.
func GetCompactPrompt(customInstructions string) string {
	return WrapCompactPrompt(baseCompactPrompt, customInstructions)
}

// WrapCompactPrompt wraps a scenario's compaction instruction body between the
// strict no-tools preamble and trailer, appending any custom instructions.
func WrapCompactPrompt(body, customInstructions string) string {
	p := noToolsPreamble + body
	if strings.TrimSpace(customInstructions) != "" {
		p += "\n\nAdditional Instructions:\n" + strings.TrimSpace(customInstructions)
	}
	p += noToolsTrailer
	return p
}

// FormatCompactSummary strips `<analysis>` drafting scratchpads and normalizes `<summary>` blocks.
func FormatCompactSummary(raw string) string {
	out := analysisBlockRE.ReplaceAllString(raw, "")
	if m := summaryBlockRE.FindStringSubmatch(out); len(m) == 2 {
		out = summaryBlockRE.ReplaceAllString(out, "Summary:\n"+strings.TrimSpace(m[1]))
	}
	out = multiNewlineRE.ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// GetCompactUserSummaryMessage formats the synthetic continuation message
// inserted at the head of a compacted conversation chain.
func GetCompactUserSummaryMessage(rawSummary string, recentPreserved bool, suppressFollowUp bool) string {
	formatted := FormatCompactSummary(rawSummary)
	msg := "This session is being continued from a previous conversation that ran out of context. The summary below covers the earlier portion of the conversation.\n\n" + formatted
	if recentPreserved {
		msg += "\n\nRecent messages are preserved verbatim."
	}
	if suppressFollowUp {
		msg += "\nContinue the conversation from where it left off without asking the user any further questions. Resume directly — do not acknowledge the summary, do not recap what was happening, do not preface with \"I'll continue\" or similar. Pick up the last task as if the break never happened."
	}
	return msg
}
