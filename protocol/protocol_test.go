package protocol

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestGoldenVectorsContract(t *testing.T) {
	goldenPath := filepath.Join("..", "specs", "agent-rpc", "golden_vectors.json")
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden_vectors.json: %v", err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal golden root: %v", err)
	}

	var regFrame RawFrame
	if err := json.Unmarshal(root["runner_register_request"], &regFrame); err != nil {
		t.Fatalf("unmarshal register frame: %v", err)
	}
	if !regFrame.IsRequest() || regFrame.Method != "runner.register" {
		t.Fatalf("unexpected register frame: %+v", regFrame)
	}
	var regParams RunnerRegisterParams
	if err := json.Unmarshal(regFrame.Params, &regParams); err != nil {
		t.Fatalf("unmarshal RunnerRegisterParams: %v", err)
	}
	if regParams.RunnerID != "runner_mac_local_01" || regParams.Mode != RunnerModeDesktopLocal {
		t.Fatalf("unexpected RunnerRegisterParams: %+v", regParams)
	}

	var execFrame RawFrame
	if err := json.Unmarshal(root["tool_execute_request"], &execFrame); err != nil {
		t.Fatalf("unmarshal tool_execute_request: %v", err)
	}
	var execParams ToolExecuteParams
	if err := json.Unmarshal(execFrame.Params, &execParams); err != nil {
		t.Fatalf("unmarshal ToolExecuteParams: %v", err)
	}
	if execParams.ToolName != "fs.edit" || execParams.IdempotencyKey != "sess_01:turn_01:call_edit_01" {
		t.Fatalf("unexpected ToolExecuteParams: %+v", execParams)
	}

	var evtFrame RawFrame
	if err := json.Unmarshal(root["session_event_notification"], &evtFrame); err != nil {
		t.Fatalf("unmarshal session_event_notification: %v", err)
	}
	if !evtFrame.IsNotification() {
		t.Fatalf("expected notification frame")
	}
	var evt SessionEventParams
	if err := json.Unmarshal(evtFrame.Params, &evt); err != nil {
		t.Fatalf("unmarshal SessionEventParams: %v", err)
	}
	if evt.Kind != "approval_requested" || evt.Seq != 7 {
		t.Fatalf("unexpected SessionEventParams: %+v", evt)
	}

	var actFrame RawFrame
	if err := json.Unmarshal(root["activity_event_notification"], &actFrame); err != nil {
		t.Fatalf("unmarshal activity_event_notification: %v", err)
	}
	var actEvt SessionEventParams
	if err := json.Unmarshal(actFrame.Params, &actEvt); err != nil {
		t.Fatalf("unmarshal activity SessionEventParams: %v", err)
	}
	var act ActivityPayload
	dec := json.NewDecoder(strings.NewReader(string(actEvt.Payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&act); err != nil {
		t.Fatalf("decode ActivityPayload: %v", err)
	}
	wantAct := ActivityPayload{TurnID: "turn_01", Headline: "Fixing the login page styles", Step: "Running npm test", Plan: &ActivityPlan{Done: 2, Total: 5}, Phase: ActivityWorking}
	if actEvt.Kind != EventActivity || !act.Equal(wantAct) {
		t.Fatalf("activity event = %s %+v", actEvt.Kind, act)
	}

	// Version negotiation (protocol 1.1).
	if regParams.ProtocolVersion != ProtocolVersion || regParams.RunnerVersion == "" || regParams.Sandboxed == nil || *regParams.Sandboxed {
		t.Fatalf("1.1 register params: %+v", regParams)
	}
	for _, c := range regParams.Capabilities {
		found := c == "workspace.snapshot" || c == "pty"
		for _, tool := range Tools().All() {
			found = found || tool.Capability == c
		}
		if !found {
			t.Errorf("golden capability %q is not declared by any catalogue tool", c)
		}
	}
	var regResp struct {
		Result RunnerRegisterResult `json:"result"`
	}
	if err := json.Unmarshal(root["runner_register_response"], &regResp); err != nil {
		t.Fatal(err)
	}
	if regResp.Result.ServerVersion == "" || regResp.Result.ProtocolVersion != ProtocolVersion {
		t.Fatalf("register response: %+v", regResp.Result)
	}

	var legacy struct {
		Params RunnerRegisterParams `json:"params"`
	}
	if err := json.Unmarshal(root["runner_register_request_legacy_1_0"], &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Params.ProtocolVersion != "" || CheckRunnerProtocol(legacy.Params.ProtocolVersion) != nil || !legacy.Params.IsSandboxed() {
		t.Fatalf("legacy 1.0 register must be accepted and default to sandboxed for cloud_vm: %+v", legacy.Params)
	}
	var legacyResp map[string]map[string]any
	_ = json.Unmarshal(root["runner_register_response_legacy_1_0"], &legacyResp)
	if _, has := legacyResp["result"]["protocol_version"]; has {
		t.Fatal("a 1.0 runner must not receive fields it does not know")
	}

	var rejected struct {
		Error RpcError `json:"error"`
	}
	if err := json.Unmarshal(root["runner_register_rejected"], &rejected); err != nil {
		t.Fatal(err)
	}
	want := CheckRunnerProtocol("2.0")
	var gotData, wantData ProtocolRejection
	_ = json.Unmarshal(rejected.Error.Data, &gotData)
	_ = json.Unmarshal(want.Data, &wantData)
	// server_version (and the release named in the message) changes every release;
	// the contract is the code, the upgrade direction and the protocol versions.
	gotData.ServerVersion, wantData.ServerVersion = "", ""
	if rejected.Error.Code != want.Code || !reflect.DeepEqual(gotData, wantData) || !strings.Contains(rejected.Error.Message, "upgrade the control plane") {
		t.Fatalf("golden rejection drifted from CheckRunnerProtocol:\n got %s %s\nwant %s %s", rejected.Error.Message, rejected.Error.Data, want.Message, want.Data)
	}
}

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn, 4),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

func TestBidirectionalPeerOverWebSocket(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	serverPeerCh := make(chan *Peer, 1)
	ln := newPipeListener()
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			peer := NewPeer(conn, func(ctx context.Context, method string, params json.RawMessage) (any, *RpcError) {
				if method == "runner.register" {
					return RunnerRegisterResult{
						LeaseID:             "lease_test",
						HeartbeatIntervalMs: 5000,
						ServerVersion:       "0.1.0",
					}, nil
				}
				return nil, &RpcError{Code: CodeMethodNotFound, Message: method}
			}, nil)
			serverPeerCh <- peer
			_ = peer.Serve(r.Context())
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	dialer := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			ln.ch <- c1
			return c2, nil
		},
	}
	clientConn, _, err := dialer.Dial("ws://pipe/ws", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	clientPeer := NewPeer(clientConn, func(ctx context.Context, method string, params json.RawMessage) (any, *RpcError) {
		if method == "workspace.snapshot" {
			return WorkspaceSnapshotResult{
				WorkspaceRoot: "/tmp/ws",
				VcoderMd:      "# Team Rules",
			}, nil
		}
		return nil, &RpcError{Code: CodeMethodNotFound, Message: method}
	}, nil)
	go func() { _ = clientPeer.Serve(context.Background()) }()
	defer clientPeer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// 1. Client -> Server RPC
	var regRes RunnerRegisterResult
	if err := clientPeer.Call(ctx, "runner.register", RunnerRegisterParams{RunnerID: "r1"}, &regRes); err != nil {
		t.Fatalf("client->server call failed: %v", err)
	}
	if regRes.LeaseID != "lease_test" {
		t.Fatalf("unexpected lease: %+v", regRes)
	}

	// 2. Server -> Client reverse RPC over the same outbound connection!
	serverPeer := <-serverPeerCh
	var snap WorkspaceSnapshotResult
	if err := serverPeer.Call(ctx, "workspace.snapshot", WorkspaceSnapshotParams{MaxFiles: 50}, &snap); err != nil {
		t.Fatalf("server->client reverse call failed: %v", err)
	}
	if snap.VcoderMd != "# Team Rules" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}
