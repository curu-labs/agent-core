package session

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/queue"
	"github.com/curu-labs/agent-core/tenant"
)

var (
	ErrSessionNotFound    = errors.New("session not found")
	ErrEntryNotFound      = errors.New("transcript entry not found")
	ErrCheckpointNotFound = errors.New("pending turn checkpoint not found")
	ErrWaitNotFound       = errors.New("session wait not found")
	ErrTurnNotActive      = errors.New("turn is no longer active")
)

const (
	RewindLeaseMaxAgeMs = 2 * 60 * 1000
	DefaultTurnLeaseMs  = 45_000
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
)

type ContentBlock struct {
	Type       string          `json:"type"` // "text", "tool_use", "tool_result"
	Text       string          `json:"text,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	Content    string          `json:"content,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
}

type PreservedSegment struct {
	HeadID   string `json:"head_id"`
	TailID   string `json:"tail_id"`
	AnchorID string `json:"anchor_id"`
}

// StreamedThinkingPart stores display-only thinking text and its exact UTF-16 offset
// relative to `Blocks[BlockIndex]`. Kept out of `Blocks` so model replay never sends
// unsigned thinking or empty placeholders.
type StreamedThinkingPart struct {
	BlockIndex int    `json:"block_index"`
	TextOffset int    `json:"text_offset"`
	Text       string `json:"text"`
}

type Entry struct {
	ID               string                 `json:"id"`
	SessionID        string                 `json:"session_id"`
	TurnID           string                 `json:"turn_id,omitempty"`
	EventSeq         uint64                 `json:"event_seq,omitempty"`
	ParentID         string                 `json:"parent_id,omitempty"`
	Role             Role                   `json:"role"`
	Subtype          string                 `json:"subtype,omitempty"` // e.g. "compact_boundary"
	Blocks           []ContentBlock         `json:"blocks"`
	StreamedThinking []StreamedThinkingPart `json:"streamed_thinking,omitempty"`
	PreservedSegment *PreservedSegment      `json:"preserved_segment,omitempty"`
	CreatedAtMs      int64                  `json:"created_at_ms"`
}

// IsDisplayOnlyThinking returns true when an assistant entry carries streamed thinking
// for UI history/fork display but has zero model-visible text or tool blocks.
func (e Entry) IsDisplayOnlyThinking() bool {
	if e.Role != RoleAssistant || len(e.StreamedThinking) == 0 {
		return false
	}
	for _, b := range e.Blocks {
		if b.Type == "tool_use" || b.Type == "tool_result" {
			return false
		}
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			return false
		}
	}
	return true
}

type TodoItem struct {
	Content    string `json:"content"`
	ActiveForm string `json:"activeForm,omitempty"`
	Status     string `json:"status"` // "pending" | "in_progress" | "completed"
}

type TurnStatus string

const (
	TurnIdle             TurnStatus = "idle"
	TurnRunning          TurnStatus = "running"
	TurnAwaitingApproval TurnStatus = "awaiting_approval"
	TurnAwaitingQuestion TurnStatus = "awaiting_question"
	TurnRewinding        TurnStatus = "rewinding"
	TurnCompleted        TurnStatus = "completed"
	TurnCancelled        TurnStatus = "cancelled"
	TurnFailed           TurnStatus = "failed"
)

type SessionMeta struct {
	SessionID      string                  `json:"session_id"`
	OrgID          string                  `json:"org_id"`
	UserID         string                  `json:"user_id"`
	RunnerID       string                  `json:"runner_id"`
	Model          string                  `json:"model"`
	PermissionMode protocol.PermissionMode `json:"permission_mode"`
	SystemPrompt   string                  `json:"system_prompt"`
	IsSidechain    bool                    `json:"is_sidechain,omitempty"`
	ActiveLeafID   string                  `json:"active_leaf_id"`
	ActiveTurnID   string                  `json:"active_turn_id"`
	TurnStatus     TurnStatus              `json:"turn_status"`
	CreatedAtMs    int64                   `json:"created_at_ms"`
}

// PendingToolCall is serialized into `TurnCheckpoint` so zero goroutines stay parked
// while waiting for human approval, AskUserQuestion, or external gate responses.
type PendingToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type TurnCheckpoint struct {
	GateID           string            `json:"gate_id"`
	GateKind         string            `json:"gate_kind"`
	SessionID        string            `json:"session_id"`
	OrgID            string            `json:"org_id"`
	UserID           string            `json:"user_id"`
	TurnID           string            `json:"turn_id"`
	Iteration        int               `json:"iteration"`
	RuleKey          string            `json:"rule_key,omitempty"`
	Reason           string            `json:"reason,omitempty"`
	Tainted          bool              `json:"tainted,omitempty"`
	Quiet            bool              `json:"quiet,omitempty"`
	OutboundRequest  json.RawMessage   `json:"outbound_request,omitempty"`
	CompletedResults []ContentBlock    `json:"completed_results"`
	GatedCall        PendingToolCall   `json:"gated_call"`
	RemainingCalls   []PendingToolCall `json:"remaining_calls"`
	CreatedAtMs      int64             `json:"created_at_ms"`
}

// ReapedTurn summarizes an orphaned running turn or expired checkpoint recovered by store coordination.
type ReapedTurn struct {
	SessionID   string
	OrgID       string
	UserID      string
	TurnID      string
	GateID      string
	GateKind    string
	FinalStatus TurnStatus
	Reason      string
}

type SessionSummary struct {
	SessionID      string                  `json:"session_id"`
	Title          string                  `json:"title"`
	RunnerID       string                  `json:"runner_id"`
	Model          string                  `json:"model"`
	PermissionMode protocol.PermissionMode `json:"permission_mode"`
	TurnStatus     TurnStatus              `json:"turn_status"`
	CreatedAtMs    int64                   `json:"created_at_ms"`
	UpdatedAtMs    int64                   `json:"updated_at_ms"`
}

type ConsistentHistorySnapshot struct {
	Meta             SessionMeta
	Entries          []Entry
	Todos            []TodoItem
	LastSeq          uint64
	ActiveCheckpoint *TurnCheckpoint
	Queue            []queue.QueuedItem
	MilestoneEvents  []protocol.SessionEventParams
	InflightEvents   []protocol.SessionEventParams
}

// SessionWait is a wait.for registration: the session sleeps until an event of
// Kind (and Key, when set) is delivered or DeadlineMs passes.
type SessionWait struct {
	WaitID       string
	SessionID    string
	OrgID        string
	UserID       string
	TurnID       string
	Kind         string
	Key          string
	Note         string
	OriginPrompt string
	DeadlineMs   int64
	CreatedAtMs  int64
	Arrived      bool
	Payload      json.RawMessage
}

type Store interface {
	CreateSession(ctx context.Context, meta SessionMeta) (SessionMeta, error)
	GetSession(ctx context.Context, sessionID string) (SessionMeta, error)
	GetSessionAuthorized(ctx context.Context, p tenant.Principal, sessionID string) (SessionMeta, error)
	ReadHistorySnapshot(ctx context.Context, p tenant.Principal, sessionID string) (ConsistentHistorySnapshot, error)
	ListSessions(ctx context.Context, p tenant.Principal, limit int) ([]SessionSummary, error)
	DeleteSession(ctx context.Context, p tenant.Principal, sessionID string) error
	UpdatePermissionMode(ctx context.Context, sessionID string, mode protocol.PermissionMode) error
	UpdateModel(ctx context.Context, sessionID, model string) error
	UpdateRunnerID(ctx context.Context, sessionID, runnerID string) error
	UpdateTurnState(ctx context.Context, sessionID, turnID string, status TurnStatus) error
	AppendEntry(ctx context.Context, entry Entry) (Entry, error)
	ProjectActiveChain(ctx context.Context, sessionID string) ([]Entry, error)
	ForkSession(ctx context.Context, sourceSessionID, fromEntryID string) (SessionMeta, error)
	RewindSession(ctx context.Context, sessionID, toEntryID string) error
	BeginRewind(ctx context.Context, sessionID, toEntryID string, rewindConversation bool) (string, error)
	CompleteRewind(ctx context.Context, sessionID, rewindID, toEntryID string, rewindConversation bool) error
	AbortRewind(ctx context.Context, sessionID, rewindID string) error
	CompactSession(ctx context.Context, sessionID, summaryText string, keepRecent int) (Entry, error)

	SetTodos(ctx context.Context, sessionID string, todos []TodoItem) error
	GetTodos(ctx context.Context, sessionID string) ([]TodoItem, error)

	SaveSessionRule(ctx context.Context, sessionID, ruleKey string) error
	HasSessionRule(ctx context.Context, sessionID, ruleKey string) (bool, error)

	SaveWait(ctx context.Context, w SessionWait) error
	SessionWaits(ctx context.Context, sessionID string) ([]SessionWait, error)
	MatchWaits(ctx context.Context, kind, key, sessionID string) ([]SessionWait, error)
	DueWaits(ctx context.Context, nowMs int64, limit int) ([]SessionWait, error)
	MarkWaitArrived(ctx context.Context, waitID string, payload json.RawMessage, nowMs int64) (bool, error)
	ClaimWait(ctx context.Context, waitID, turnID string) (SessionWait, error)

	SaveCheckpoint(ctx context.Context, cp TurnCheckpoint) error
	ClaimCheckpoint(ctx context.Context, gateID string) (TurnCheckpoint, error)
	Checkpoint(ctx context.Context, gateID string) (TurnCheckpoint, error)
	ActiveCheckpoint(ctx context.Context, sessionID string) (*TurnCheckpoint, error)
	ListQueuedMessages(ctx context.Context, sessionID string) ([]queue.QueuedItem, error)
	RemoveQueuedMessage(ctx context.Context, sessionID, messageID string) (bool, error)
	ClearQueuedMessages(ctx context.Context, sessionID string) ([]string, error)
	SteerQueuedMessage(ctx context.Context, sessionID, messageID string) (bool, error)
	UpdateQueuedMessage(ctx context.Context, sessionID, messageID, prompt string) (bool, error)
	EnsureTurnIdle(ctx context.Context, sessionID string) error
	QueueIfBusy(context.Context, string, queue.QueuedItem) (string, bool, error)
	TryStartTurn(context.Context, string, string) (bool, error)
	RequestCancel(context.Context, string) (string, bool, []string, error)
	TurnCancelled(context.Context, string, string) (bool, error)
	RenewTurnLease(ctx context.Context, sessionID, turnID string, leaseUntilMs int64) error
	FinishTurn(context.Context, string, string, TurnStatus) (TurnStatus, bool, error)
	TakeSteering(context.Context, string, string) ([]queue.QueuedItem, error)
	StartQueuedTurn(context.Context, string, string) (queue.QueuedItem, bool, error)

	AppendEvent(ctx context.Context, sessionID, turnID, kind string, payload any) (protocol.SessionEventParams, error)
	ListEventsSince(ctx context.Context, sessionID string, afterSeq uint64) ([]protocol.SessionEventParams, error)
	ListMilestoneEvents(ctx context.Context, sessionID string, upToSeq uint64) ([]protocol.SessionEventParams, error)
	LatestEventSeq(context.Context, string) (uint64, error)
	SubscribeEvents(sessionID string) (<-chan protocol.SessionEventParams, func())
}

// TurnBusy reports whether status holds an active or parked turn lock.
func TurnBusy(status TurnStatus) bool {
	return status == TurnRunning || status == TurnAwaitingApproval || status == TurnAwaitingQuestion
}

// RewindLeaseExpired reports whether a `rewind_<timestamp>_<nonce>` lease has exceeded RewindLeaseMaxAgeMs.
func RewindLeaseExpired(turnID string, nowMs int64) bool {
	if !strings.HasPrefix(turnID, "rewind_") {
		return false
	}
	rest := strings.TrimPrefix(turnID, "rewind_")
	sep := strings.IndexByte(rest, '_')
	if sep <= 0 {
		return false
	}
	startedMs, err := strconv.ParseInt(rest[:sep], 10, 64)
	if err != nil {
		return false
	}
	return nowMs-startedMs > RewindLeaseMaxAgeMs
}

// ProjectChainFromEntries walks parent links from activeLeafID back to the root
// or most recent compact_boundary (splicing in its PreservedSegment).
func ProjectChainFromEntries(entries []Entry, activeLeafID string) []Entry {
	if activeLeafID == "" || len(entries) == 0 {
		return nil
	}
	byID := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}

	visited := make(map[string]bool)
	var rev []Entry
	currID := activeLeafID
	for currID != "" {
		if visited[currID] {
			break
		}
		visited[currID] = true
		node, ok := byID[currID]
		if !ok {
			break
		}
		rev = append(rev, node)

		if node.Subtype == "compact_boundary" {
			if seg := node.PreservedSegment; seg != nil && seg.TailID != "" {
				var segRev []Entry
				pCurr := seg.TailID
				for pCurr != "" && !visited[pCurr] {
					visited[pCurr] = true
					pNode, exists := byID[pCurr]
					if !exists {
						break
					}
					segRev = append(segRev, pNode)
					if pCurr == seg.HeadID {
						break
					}
					pCurr = pNode.ParentID
				}
				if len(segRev) > 0 {
					boundaryIdx := len(rev) - 1
					withSeg := make([]Entry, 0, len(rev)+len(segRev))
					withSeg = append(withSeg, rev[:boundaryIdx]...)
					withSeg = append(withSeg, segRev...)
					withSeg = append(withSeg, rev[boundaryIdx])
					rev = withSeg
				}
			}
			break
		}
		currID = node.ParentID
	}

	chain := make([]Entry, len(rev))
	for i := range rev {
		chain[i] = rev[len(rev)-1-i]
	}
	return chain
}

// SortEventsBySeq orders session events by monotonically increasing sequence number.
func SortEventsBySeq(events []protocol.SessionEventParams) {
	for i := 1; i < len(events); i++ {
		cur := events[i]
		j := i - 1
		for j >= 0 && events[j].Seq > cur.Seq {
			events[j+1] = events[j]
			j--
		}
		events[j+1] = cur
	}
}

// IsHotTransientEvent identifies high-frequency streaming delta events that can
// be served from an in-memory/Redis hot bus without hitting cold SQL storage.
func IsHotTransientEvent(kind string) bool {
	return kind == "text_delta" || kind == "thinking_delta" || kind == "tool_stream"
}
