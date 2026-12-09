package botcompat

import (
	"encoding/json"

	"github.com/curu-labs/agent-core/llm"
)

// OfficeBotToolSpecs returns workspace and interaction tools tailored for persistent VBot
// office teammates running against their dedicated lightweight Office VM (`/workspace`).
// Heavy IDE/SWE-only primitives (`EnterWorktree`, `ExitWorktree`, `EnterPlanMode`, `ExitPlanMode`,
// `Agent` code subagents) are omitted by default unless explicitly listed in `explicitAllow`.
func OfficeBotToolSpecs(explicitAllow map[string]bool) []llm.ToolSpec {
	base := []llm.ToolSpec{
		{
			Name: "Read",
			Description: `Reads a document, report, configuration, or data file from the Office VM workspace (/workspace).
- Reads up to 2000 lines by default; pass offset and limit for large files.
- Always Read an existing file at least once in the session before modifying it with Edit or Write.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string","description":"Path to the file in /workspace"},"offset":{"type":"integer","description":"1-indexed starting line number"},"limit":{"type":"integer","description":"Maximum number of lines to read"}},"required":["file_path"],"additionalProperties":false}`),
		},
		{
			Name: "Write",
			Description: `Creates or overwrites a file in the Office VM workspace (/workspace), such as Markdown reports (*.md), meeting summaries, CSV/JSON tables, or automation scripts.
- If overwriting an existing file, Read it first.
- After generating a user-facing report or artifact, call deliver_file so it appears in the Deliverables panel.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string","description":"Target path in /workspace"},"content":{"type":"string","description":"Complete file content"}},"required":["file_path","content"],"additionalProperties":false}`),
		},
		{
			Name:        "Edit",
			Description: `Performs exact string replacements in an existing workspace file (must have been Read first in this session).`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string","description":"Path to the file to update"},"old_string":{"type":"string","description":"Exact existing text to replace"},"new_string":{"type":"string","description":"Replacement text"},"replace_all":{"type":"boolean","description":"Replace all occurrences (default false)"}},"required":["file_path","old_string","new_string"],"additionalProperties":false}`),
		},
		{
			Name:        "Glob",
			Description: `Lists files in the Office VM workspace matching a glob pattern (e.g. "deliverables/*.md", "**/*.csv"), sorted by modification time.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string","description":"Glob pattern"},"path":{"type":"string","description":"Optional subdirectory"}},"required":["pattern"],"additionalProperties":false}`),
		},
		{
			Name:        "Grep",
			Description: `Searches file contents in the Office VM workspace using regular expressions.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string","description":"Regular expression pattern"},"path":{"type":"string","description":"Optional file or directory"},"glob":{"type":"string","description":"Optional file glob filter"},"output_mode":{"type":"string","enum":["content","files_with_matches","count"]},"case_insensitive":{"type":"boolean"},"context":{"type":"integer"},"head_limit":{"type":"integer"}},"required":["pattern"],"additionalProperties":false}`),
		},
		{
			Name: "Bash",
			Description: `Executes shell or data-processing commands (e.g. python3 scripts for CSV/Excel/JSON analysis, jq, curl, health checks) inside the user's Office VM (/workspace).
- For heavy multi-file repository compilation or software engineering tasks, dispatch to vcoder-cloud (K8s Coder Workspace) instead of compiling inside the Office VM.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","description":"Shell command to execute"},"cwd":{"type":"string","description":"Optional working directory within /workspace"},"description":{"type":"string","description":"Short 5-10 word summary"},"run_in_background":{"type":"boolean","description":"Run in background and inspect via TaskOutput"}},"required":["command"],"additionalProperties":false}`),
		},
		{
			Name:        "TaskOutput",
			Description: `Reads output and completion status from a background task started via Bash(run_in_background=true).`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string"},"offset":{"type":"integer"},"block":{"type":"boolean"},"timeout":{"type":"integer"}},"required":["task_id"],"additionalProperties":false}`),
		},
		{
			Name:        "TaskStop",
			Description: `Stops a running background shell task by task_id.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string"}},"required":["task_id"],"additionalProperties":false}`),
		},
		{
			Name:        "TodoWrite",
			Description: `Tracks structured checklist items on multi-step office or coordination workflows.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"todos":{"type":"array","items":{"type":"object","properties":{"content":{"type":"string"},"activeForm":{"type":"string"},"status":{"type":"string","enum":["pending","in_progress","completed"]}},"required":["content","status"]}}},"required":["todos"],"additionalProperties":false}`),
		},
		{
			Name:        "AskUserQuestion",
			Description: `Asks the user structured multiple-choice questions to clarify ambiguous goals or confirm preferences.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"questions":{"type":"array","items":{"type":"object","properties":{"question":{"type":"string"},"options":{"type":"array","items":{"type":"string"}},"multiSelect":{"type":"boolean"}},"required":["question","options"]}}},"required":["questions"],"additionalProperties":false}`),
		},
	}

	if len(explicitAllow) > 0 {
		have := make(map[string]bool, len(base))
		for _, sp := range base {
			have[sp.Name] = true
		}
		for _, cliSpec := range llm.CLIParityToolSpecs(nil) {
			if !have[cliSpec.Name] && explicitAllow[cliSpec.Name] {
				base = append(base, cliSpec)
			}
		}
	}
	return base
}
