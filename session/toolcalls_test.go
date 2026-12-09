package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/curu-labs/agent-core/protocol"
)

type eventList []protocol.SessionEventParams

func (l eventList) ListEventsSince(_ context.Context, sessionID string, afterSeq uint64) ([]protocol.SessionEventParams, error) {
	var out []protocol.SessionEventParams
	for _, e := range l {
		if e.SessionID == sessionID && e.Seq > afterSeq {
			out = append(out, e)
		}
	}
	return out, nil
}

func TestTurnToolCalls(t *testing.T) {
	var evts eventList
	add := func(turnID, kind, payload string) {
		evts = append(evts, protocol.SessionEventParams{
			SessionID: "s1", Seq: uint64(len(evts) + 1), TurnID: turnID, Kind: kind,
			TimestampMs: uint64(1000 + len(evts)), Payload: json.RawMessage(payload),
		})
	}
	add("t1", "tool_started", `{"tool_call_id":"c1","tool_name":"Bash","arguments":{"command":"go test"}}`)
	add("t1", "tool_finished", `{"tool_call_id":"c1","status":"ok","output":"PASS","exit_code":0}`)
	add("t0", "tool_started", `{"tool_call_id":"c9","tool_name":"Read"}`)
	add("t1", "approval_requested", `{"tool_call_id":"c2","tool_name":"Bash","arguments":{"command":"make deploy"},"approval_id":"a1","reason":"external"}`)
	add("t1", "approval_resolved", `{"tool_call_id":"c2","approval_id":"a1","decision":"deny"}`)
	add("t1", "approval_requested", `{"tool_call_id":"c3","tool_name":"Edit","arguments":{"file_path":"a"},"approval_id":"a2"}`)
	add("t1", "approval_resolved", `{"tool_call_id":"c3","approval_id":"a2","decision":"allow_once"}`)
	// The approved call runs with patched arguments.
	add("t1", "tool_started", `{"tool_call_id":"c3","tool_name":"Edit","arguments":{"file_path":"b"}}`)
	add("t1", "tool_finished", `{"tool_call_id":"c3","status":"error","error":"no such file"}`)
	add("t1", "tool_denied", `{"tool_call_id":"c4","tool_name":"Bash","reason":"destructive"}`)
	add("t1", "hook_blocked", `{"tool_call_id":"c5","tool_name":"Write","reason":"policy"}`)
	add("t1", "tool_started", `{"tool_call_id":"c6","tool_name":"Grep","arguments":null}`)
	add("t1", "todos_updated", `{"tool_call_id":"c7"}`)

	got, err := TurnToolCalls(context.Background(), evts, "s1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ id, name, args, status, output, approval string }
	want := []row{
		{"c1", "Bash", `{"command":"go test"}`, "ok", "PASS", ""},
		{"c2", "Bash", `{"command":"make deploy"}`, ToolCallRejected, "external", "a1"},
		{"c3", "Edit", `{"file_path":"b"}`, "error", "no such file", "a2"},
		{"c4", "Bash", "", string(protocol.ToolStatusDenied), "destructive", ""},
		{"c5", "Write", "", ToolCallBlocked, "policy", ""},
		{"c6", "Grep", "", ToolCallRunning, "", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d calls: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		if g.ToolCallID != w.id || g.ToolName != w.name || string(g.Arguments) != w.args ||
			g.Status != w.status || g.Output != w.output || g.ApprovalID != w.approval {
			t.Errorf("call %d = %+v, want %+v", i, g, w)
		}
	}
	if c1 := got[0]; c1.ExitCode == nil || *c1.ExitCode != 0 || c1.StartedMs != 1000 || c1.FinishedMs != 1001 {
		t.Errorf("c1 timing/exit = %+v", c1)
	}
	if got[1].FinishedMs == 0 || got[5].FinishedMs != 0 {
		t.Errorf("rejected call must be finished, running call must not: %+v %+v", got[1], got[5])
	}
}
