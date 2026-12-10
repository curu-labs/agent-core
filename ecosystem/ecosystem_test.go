package ecosystem

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
)

func TestEnterpriseMcpServerPolicyEvaluation(t *testing.T) {
	allowed := []McpPolicyEntry{
		{ServerName: "jira"},
		{ServerURL: "https://*.corp.example/mcp"},
	}
	policy := McpServerPolicy{
		Allowed:     &allowed,
		Denied:      []McpPolicyEntry{{ServerName: "blocked-mcp"}, {ServerURL: "https://evil.corp.example/mcp"}},
		ManagedOnly: true,
	}

	// 1. Fail closed when ManagedOnly=true and no managed settings layer exists
	if ok, _ := EvaluateMcpPolicy(McpServerDescriptor{Name: "jira"}, policy, false); ok {
		t.Fatalf("expected fail-closed when hasManagedLayer=false")
	}

	// 2. Denylist strictly overrides allowlist wildcard!
	if ok, _ := EvaluateMcpPolicy(McpServerDescriptor{Name: "evil", URL: "https://evil.corp.example/mcp"}, policy, true); ok {
		t.Fatalf("expected denylist to override wildcard allowlist")
	}

	// 3. Allowed wildcard passes when managed layer is active
	if ok, reason := EvaluateMcpPolicy(McpServerDescriptor{Name: "docs", URL: "https://kb.corp.example/mcp"}, policy, true); !ok {
		t.Fatalf("expected wildcard URL to pass, got: %s", reason)
	}

	srv, tool, ok := ParseMcpToolName("mcp__jira__get_issue")
	if !ok || srv != "jira" || tool != "get_issue" {
		t.Fatalf("unexpected ParseMcpToolName: srv=%q tool=%q ok=%v", srv, tool, ok)
	}
}

func TestMcpManagerToolsAdapter(t *testing.T) {
	client := &http.Client{Transport: mockRoundTripper(func(req *http.Request) (*http.Response, error) {
		var rpc struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(req.Body).Decode(&rpc)
		body := `{"jsonrpc":"2.0","id":1,"result":{"isError":false,"content":[{"type":"text","text":"ticket-ok"}]}}`
		if rpc.Method == "tools/list" {
			body = `{"jsonrpc":"2.0","id":1,"result":{"instructions":"Use issue key.","tools":[{"name":"get_issue","description":"Fetch ticket"}]}}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	mgr := NewMcpManager(McpServerPolicy{}, false, client)
	if err := mgr.RegisterHTTPServer(context.Background(), McpServerDescriptor{Name: "jira", URL: "https://jira.example/mcp"}); err != nil {
		t.Fatalf("RegisterHTTPServer: %v", err)
	}
	tools := mgr.Tools()
	if len(tools) != 1 || tools[0].Spec.Name != "mcp__jira__get_issue" || tools[0].Effect != protocol.EffectExternal {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	res, err := tools[0].Handler.Execute(context.Background(), scenario.ToolCall{Arguments: json.RawMessage(`{"key":"J-1"}`)})
	if err != nil || res.IsError || res.Output != "ticket-ok" {
		t.Fatalf("Execute result = %+v, err=%v", res, err)
	}
	if !strings.Contains(mgr.InstructionsSection(), "Use issue key.") {
		t.Fatalf("missing instructions section: %q", mgr.InstructionsSection())
	}
}
