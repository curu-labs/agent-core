package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/curu-labs/agent-core/cluster"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/session/sqlstore"
	"github.com/curu-labs/agent-core/tenant"
)

func TestSQLiteStoreLifecycleAndHotBusSnapshot(t *testing.T) {
	ctx := tenant.WithPrincipal(context.Background(), tenant.Principal{OrgID: "acme", UserID: "alice"})
	bus := cluster.NewMemoryEventBus(128)
	st, err := Open(":memory:", bus)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sess, err := st.CreateSession(ctx, session.SessionMeta{RunnerID: "r1", Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := st.AppendEntry(ctx, session.Entry{
		SessionID: sess.SessionID,
		Role:      session.RoleUser,
		Blocks:    []session.ContentBlock{{Type: "text", Text: "hello sqlite"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(ctx, sess.SessionID, "turn_1", "turn_started", map[string]any{"turn_id": "turn_1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(ctx, sess.SessionID, "turn_1", "text_delta", map[string]any{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	forked, err := st.ForkSession(ctx, sess.SessionID, e1.ID)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := st.ProjectActiveChain(ctx, forked.SessionID)
	if err != nil || len(chain) != 1 {
		t.Fatalf("forked chain = %d, err = %v", len(chain), err)
	}
	snap, err := st.ReadHistorySnapshot(ctx, tenant.Principal{OrgID: "acme", UserID: "alice"}, sess.SessionID)
	if err != nil || len(snap.Entries) != 1 || len(snap.MilestoneEvents) != 1 {
		t.Fatalf("unexpected snapshot: %+v, err=%v", snap, err)
	}
}

func TestClaimWaitIsExclusiveAcrossSQLiteStores(t *testing.T) {
	ctx := context.Background()
	dsn := "file:" + filepath.Join(t.TempDir(), "waits.db") + "?_pragma=busy_timeout(5000)"
	a, err := Open(dsn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(dsn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	sess, err := a.CreateSession(ctx, session.SessionMeta{RunnerID: "r", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SaveWait(ctx, session.SessionWait{WaitID: "w1", SessionID: sess.SessionID, Kind: "timer", DeadlineMs: 1}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i, st := range []*sqlstore.Store{a, b, a, b} {
		wg.Add(1)
		go func(i int, st *sqlstore.Store) {
			defer wg.Done()
			if _, err := st.ClaimWait(ctx, "w1", "turn_"+string(rune('a'+i))); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			} else if !errors.Is(err, session.ErrWaitNotFound) && !errors.Is(err, session.ErrTurnNotActive) {
				t.Errorf("ClaimWait: %v", err)
			}
		}(i, st)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d claims won, want exactly 1", wins)
	}
	_ = json.RawMessage(nil)
}
