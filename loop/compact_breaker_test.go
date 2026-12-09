package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/session"
)

type funcProvider struct {
	fn func(ctx context.Context, req llm.StreamRequest, cb llm.StreamCallbacks) (llm.StreamResult, error)
}

func (f funcProvider) StreamTurn(ctx context.Context, req llm.StreamRequest, cb llm.StreamCallbacks) (llm.StreamResult, error) {
	return f.fn(ctx, req, cb)
}

// VBOT-5: 连续压缩失败 3 次后停止重试并发出 compact_stopped 事件；任务本身继续正常完成。
func TestAutoCompactCircuitBreaker_StopsAfterThreeConsecutiveFailures(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewMemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	sess, err := store.CreateSession(ctx, session.SessionMeta{
		RunnerID:       "r_mock",
		Model:          "test-model",
		PermissionMode: protocol.PermissionModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}

	var agentCalls atomic.Int32
	var compactCalls atomic.Int32

	prov := funcProvider{fn: func(_ context.Context, req llm.StreamRequest, _ llm.StreamCallbacks) (llm.StreamResult, error) {
		// Compaction calls strictly pass Tools == nil
		if len(req.Tools) == 0 {
			compactCalls.Add(1)
			return llm.StreamResult{}, errors.New("compaction model overloaded")
		}
		step := int(agentCalls.Add(1))
		if step <= 5 {
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("call_%d", step),
					Name:      "fs.read",
					Arguments: json.RawMessage(fmt.Sprintf(`{"file_path":"file_%d.txt"}`, step)),
				}},
				Usage: llm.Usage{InputTokens: 2500, OutputTokens: 30},
			}, nil
		}
		return llm.StreamResult{
			Text:  "All 5 files inspected.",
			Usage: llm.Usage{InputTokens: 2600, OutputTokens: 40},
		}, nil
	}}

	eng := NewEngine(store, &fakeRunner{}, policy.NewBroker(), prov, Config{
		MaxIterations:       15,
		AutoCompactTokenCap: 1000,
	})

	liveCh, unsub := store.SubscribeEvents(sess.SessionID)
	defer unsub()

	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{
		SessionID: sess.SessionID,
		Prompt:    "Inspect 5 files with high token usage",
	}); err != nil {
		t.Fatal(err)
	}

	stoppedCount := 0
	compactedCount := 0
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-liveCh:
			switch evt.Kind {
			case "compact_stopped":
				stoppedCount++
			case "session_compacted":
				compactedCount++
			case "turn_completed":
				if stoppedCount != 1 {
					t.Fatalf("expected compact_stopped emitted once, got %d", stoppedCount)
				}
				if compactedCount != 0 {
					t.Fatalf("expected 0 session_compacted events, got %d", compactedCount)
				}
				if got := compactCalls.Load(); got != 3 {
					t.Fatalf("expected compaction to stop retrying after 3 consecutive failures (steps 4..6 skipped), got %d calls", got)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_completed")
		}
	}
}

// VBOT-5: 成功压缩一次后连续失败计数归零（2 次失败 -> 1 次成功 -> 2 次失败不熔断，再失败第 3 次才熔断）。
func TestAutoCompactCircuitBreaker_ResetsCounterOnSuccess(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewMemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	sess, err := store.CreateSession(ctx, session.SessionMeta{
		RunnerID:       "r_mock",
		Model:          "test-model",
		PermissionMode: protocol.PermissionModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}

	var agentCalls atomic.Int32
	var compactCalls atomic.Int32

	prov := funcProvider{fn: func(_ context.Context, req llm.StreamRequest, _ llm.StreamCallbacks) (llm.StreamResult, error) {
		if len(req.Tools) == 0 {
			n := int(compactCalls.Add(1))
			// Attempt 1 & 2 fail; attempt 3 succeeds (resets counter to 0!); attempts 4, 5, 6 fail -> trips on attempt 6!
			if n == 3 {
				return llm.StreamResult{
					Text: "<summary>Compacted first 3 steps cleanly.</summary>",
				}, nil
			}
			return llm.StreamResult{}, errors.New("temporary summary timeout")
		}
		step := int(agentCalls.Add(1))
		if step <= 7 {
			return llm.StreamResult{
				ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("step_%d", step),
					Name:      "fs.read",
					Arguments: json.RawMessage(fmt.Sprintf(`{"file_path":"part_%d.go"}`, step)),
				}},
				Usage: llm.Usage{InputTokens: 2200, OutputTokens: 25},
			}, nil
		}
		return llm.StreamResult{
			Text:  "Completed all 7 parts.",
			Usage: llm.Usage{InputTokens: 2200, OutputTokens: 35},
		}, nil
	}}

	eng := NewEngine(store, &fakeRunner{}, policy.NewBroker(), prov, Config{
		MaxIterations:       20,
		AutoCompactTokenCap: 1000,
	})

	liveCh, unsub := store.SubscribeEvents(sess.SessionID)
	defer unsub()

	if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{
		SessionID: sess.SessionID,
		Prompt:    "Run 7 steps testing counter reset",
	}); err != nil {
		t.Fatal(err)
	}

	stoppedCount := 0
	compactedCount := 0
	deadline := time.After(3 * time.Second)
	for {
		select {
		case evt := <-liveCh:
			switch evt.Kind {
			case "compact_stopped":
				stoppedCount++
			case "session_compacted":
				compactedCount++
			case "turn_completed":
				if compactedCount != 1 {
					t.Fatalf("expected 1 successful session_compacted event, got %d", compactedCount)
				}
				if stoppedCount != 1 {
					t.Fatalf("expected 1 compact_stopped after 3 post-reset consecutive failures, got %d", stoppedCount)
				}
				// 2 failures + 1 success (reset) + 3 failures (trip) = 6 total compaction calls (steps 7 & 8 skipped!)
				if got := compactCalls.Load(); got != 6 {
					t.Fatalf("expected exactly 6 compaction calls (2 fail + 1 ok + 3 fail), got %d", got)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn_completed")
		}
	}
}
