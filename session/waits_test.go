package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestSessionWaitsMatchArriveAndClaim(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	defer store.Close()
	sess, err := store.CreateSession(ctx, SessionMeta{RunnerID: "r", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	save := func(id, kind, key string, deadline int64) {
		t.Helper()
		if err := store.SaveWait(ctx, SessionWait{WaitID: id, SessionID: sess.SessionID, Kind: kind, Key: key, DeadlineMs: deadline, OriginPrompt: "watch the build"}); err != nil {
			t.Fatal(err)
		}
	}
	save("w_any", "task_done", "", now+60_000)
	save("w_42", "task_done", "task_42", now+60_000)
	save("w_old", "timer", "", now-1)
	save("w_42b", "task_done", "task_42", now+120_000)

	ids := func(ws []SessionWait) []string {
		var out []string
		for _, w := range ws {
			out = append(out, w.WaitID)
		}
		return out
	}
	if got, _ := store.SessionWaits(ctx, sess.SessionID); len(got) != 3 {
		t.Fatalf("SessionWaits = %v, want 3 (w_42 replaced)", ids(got))
	}
	if got, _ := store.MatchWaits(ctx, "task_done", "task_42", ""); len(got) != 2 {
		t.Fatalf("keyed event matches %v, want w_any and w_42b", ids(got))
	}
	if got, _ := store.MatchWaits(ctx, "task_done", "", ""); len(got) != 1 || got[0].WaitID != "w_any" {
		t.Fatalf("unkeyed event matches %v, want only w_any", ids(got))
	}
	if got, _ := store.MatchWaits(ctx, "task_done", "task_42", "sess_other"); len(got) != 0 {
		t.Fatalf("event for another session matches %v", ids(got))
	}
	if got, _ := store.DueWaits(ctx, now, 10); len(got) != 1 || got[0].WaitID != "w_old" {
		t.Fatalf("DueWaits = %v, want w_old", ids(got))
	}

	if ok, err := store.TryStartTurn(ctx, sess.SessionID, "turn_busy"); err != nil || !ok {
		t.Fatalf("TryStartTurn: %v %v", ok, err)
	}
	if _, err := store.ClaimWait(ctx, "w_any", "turn_wake"); !errors.Is(err, ErrTurnNotActive) {
		t.Fatalf("ClaimWait on a busy session: %v, want ErrTurnNotActive", err)
	}
	payload := json.RawMessage(`{"status":"done"}`)
	if ok, err := store.MarkWaitArrived(ctx, "w_any", payload, now); err != nil || !ok {
		t.Fatalf("MarkWaitArrived: %v %v", ok, err)
	}
	if ok, _ := store.MarkWaitArrived(ctx, "w_any", json.RawMessage(`"again"`), now); ok {
		t.Fatal("a second event must not overwrite the first")
	}
	if got, _ := store.DueWaits(ctx, now, 10); len(got) != 2 {
		t.Fatalf("DueWaits after arrival = %v, want w_old and w_any", ids(got))
	}
	if _, _, err := store.FinishTurn(ctx, sess.SessionID, "turn_busy", TurnCompleted); err != nil {
		t.Fatal(err)
	}

	w, err := store.ClaimWait(ctx, "w_any", "turn_wake")
	if err != nil {
		t.Fatal(err)
	}
	if !w.Arrived || string(w.Payload) != string(payload) || w.OriginPrompt != "watch the build" {
		t.Fatalf("claimed wait = %+v", w)
	}
	meta, _ := store.GetSession(ctx, sess.SessionID)
	if meta.ActiveTurnID != "turn_wake" || meta.TurnStatus != TurnRunning {
		t.Fatalf("session after claim: turn %q status %q", meta.ActiveTurnID, meta.TurnStatus)
	}
	if _, err := store.ClaimWait(ctx, "w_any", "turn_again"); !errors.Is(err, ErrWaitNotFound) {
		t.Fatalf("second claim: %v, want ErrWaitNotFound", err)
	}
}
