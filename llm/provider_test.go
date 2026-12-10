package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/curu-labs/agent-core/session"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAnthropicSSEStreamingParser(t *testing.T) {
	sseStream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":120}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Let me "}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"read that."}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01","name":"fs.read"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"README.md\"}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":35}}`,
		``,
	}, "\n")

	p := NewAnthropicProvider("https://mock.anthropic.local", "sk-ant-test")
	p.Client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("x-api-key") != "sk-ant-test" {
				t.Fatalf("missing x-api-key header")
			}
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}),
	}

	var deltas []string
	res, err := p.StreamTurn(context.Background(), StreamRequest{
		Model: "claude-sonnet-4-5",
		Messages: []session.Entry{
			{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "Read README"}}},
		},
		Tools: []ToolSpec{
			{Name: "fs.read", Description: "Read file", InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"}}}`)},
		},
	}, StreamCallbacks{
		OnTextDelta: func(d string) { deltas = append(deltas, d) },
	})
	if err != nil {
		t.Fatalf("StreamTurn failed: %v", err)
	}
	if res.Text != "Let me read that." || len(deltas) != 2 {
		t.Fatalf("unexpected text result: %q, deltas=%v", res.Text, deltas)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "fs.read" || string(res.ToolCalls[0].Arguments) != `{"file_path":"README.md"}` {
		t.Fatalf("unexpected tool calls: %+v", res.ToolCalls)
	}
	if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 35 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
}

func TestOpenAICompatibleSSEStreamingParser(t *testing.T) {
	sseStream := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"Checking "}}]}`,
		`data: {"choices":[{"delta":{"content":"files..."}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_9","function":{"name":"search.glob","arguments":"{\"pat"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"tern\":\"*.go\"}"}}]}}]}`,
		fmt.Sprintf(`data: {"choices":[],"usage":{"input_tokens":88,"output_tokens":19}}`),
		`data: [DONE]`,
		``,
	}, "\n")

	p := NewOpenAICompatibleProvider("https://gateway.example.local", "acme-key")
	p.Client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Authorization") != "Bearer acme-key" {
				t.Fatalf("unexpected Authorization: %s", req.Header.Get("Authorization"))
			}
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}),
	}

	res, err := p.StreamTurn(context.Background(), StreamRequest{
		Model:        "acme-coder",
		SystemPrompt: "System rules",
		Messages: []session.Entry{
			{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "List go files"}}},
		},
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamTurn failed: %v", err)
	}
	if res.Text != "Checking files..." {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "call_9" || string(res.ToolCalls[0].Arguments) != `{"pattern":"*.go"}` {
		t.Fatalf("unexpected tool calls: %+v", res.ToolCalls)
	}
	if res.Usage.InputTokens != 88 || res.Usage.OutputTokens != 19 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
}

// Chat Completions gateways report usage as prompt_tokens / completion_tokens,
// here on the chunk carrying finish_reason as the Voyah gateway does. Reading only
// the Anthropic names left every OpenAI-compatible turn at zero tokens.
func TestOpenAICompatibleReadsOpenAIUsageNames(t *testing.T) {
	sseStream := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"content":"ok","role":"assistant"}}]}`,
		`data: {"choices":[{"finish_reason":"stop","index":0,"delta":{"content":null}}],"usage":{"completion_tokens":4,"prompt_tokens":1200,"prompt_tokens_details":{"cached_tokens":1000},"total_tokens":1204}}`,
		`data: [DONE]`,
		``,
	}, "\n")
	p := NewOpenAICompatibleProvider("https://gateway.example.local", "k")
	p.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sseStream))}, nil
	})}
	res, err := p.StreamTurn(context.Background(), StreamRequest{Model: "claude-haiku-5.5"}, StreamCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Usage{InputTokens: 1200, CacheReadTokens: 1000, OutputTokens: 4}); res.Usage != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}
}

func TestStreamingThinkingInterleavingAndPureThinkingDisconnect(t *testing.T) {
	// 1. Interleaved Chinese text + Anthropic thinking_delta computes UTF-16 offsets accurately
	sseInterleaved := strings.Join([]string{
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"先分析架构"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"你好"}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"再补充细节"}}`,
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"世界"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`data: {"type":"message_stop"}`,
	}, "\n")

	anth := NewAnthropicProvider("https://mock.anthropic.local", "sk-test")
	anth.Client = &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(sseInterleaved)),
			}, nil
		}),
	}

	var thinkingChunks []string
	res, err := anth.StreamTurn(context.Background(), StreamRequest{
		Model:    "claude-sonnet-5.5",
		Messages: []session.Entry{{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "hi"}}}},
	}, StreamCallbacks{
		OnThinkingDelta: func(d string) { thinkingChunks = append(thinkingChunks, d) },
	})
	if err != nil {
		t.Fatalf("StreamTurn failed: %v", err)
	}
	if res.IncompleteStream || res.StopReason != "end_turn" {
		t.Fatalf("expected complete stream with end_turn, got incomplete=%v stop=%q", res.IncompleteStream, res.StopReason)
	}
	if res.Text != "你好世界" || len(thinkingChunks) != 2 {
		t.Fatalf("unexpected text/thinking: text=%q chunks=%v", res.Text, thinkingChunks)
	}
	if len(res.StreamedThinking) != 2 || res.StreamedThinking[0].TextOffset != 0 || res.StreamedThinking[1].TextOffset != 2 {
		t.Fatalf("expected UTF-16 offsets [0, 2] for Chinese text '你好', got %+v", res.StreamedThinking)
	}

	// 2. Prematurely truncated pure-thinking stream (missing message_stop / stop_reason) marks IncompleteStream=true
	truncatedSSE := `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"断流思考..."}}` + "\n"
	anth.Client = &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(truncatedSSE)),
			}, nil
		}),
	}
	truncRes, err := anth.StreamTurn(context.Background(), StreamRequest{Model: "claude-sonnet-5.5"}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !truncRes.IncompleteStream {
		t.Fatalf("expected IncompleteStream=true when pure-thinking SSE drops before message_stop")
	}

	// 3. OpenAI-compatible provider parses reasoning_content and omits pure-thinking entries from request payload
	var sentBody string
	oai := NewOpenAICompatibleProvider("https://gateway.example.local", "acme-tok")
	oai.Client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			sentBody = string(raw)
			sse := strings.Join([]string{
				`data: {"choices":[{"delta":{"reasoning_content":"深度推理中"}}]}`,
				`data: {"choices":[{"finish_reason":"stop","delta":{}}]}`,
				`data: [DONE]`,
			}, "\n")
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		}),
	}

	oaiRes, err := oai.StreamTurn(context.Background(), StreamRequest{
		Model: "kimi-k3",
		Messages: []session.Entry{
			{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "first"}}},
			{
				Role:             session.RoleAssistant,
				Blocks:           []session.ContentBlock{},
				StreamedThinking: []session.StreamedThinkingPart{{BlockIndex: 0, TextOffset: 0, Text: "仅供展示的纯思考"}},
			},
			{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "second"}}},
		},
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("oai StreamTurn failed: %v", err)
	}
	if oaiRes.IncompleteStream || oaiRes.Thinking != "深度推理中" {
		t.Fatalf("unexpected oai pure-thinking result: %+v", oaiRes)
	}
	if strings.Contains(sentBody, "仅供展示的纯思考") || strings.Contains(sentBody, `"role":"assistant"`) {
		t.Fatalf("pure-thinking display entry leaked into model context: %s", sentBody)
	}
}

func TestGatewayBearerAuthAndExplicitDefaultModel(t *testing.T) {
	var gotAuth, gotAPIKey, gotBody string
	anth := NewAnthropicProvider("https://gateway.example.com", "gateway-auth-tok")
	anth.UseBearerAuth = true
	anth.Client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotAuth = req.Header.Get("Authorization")
			gotAPIKey = req.Header.Get("x-api-key")
			raw, _ := io.ReadAll(req.Body)
			gotBody = string(raw)
			sse := `data: {"type":"message_stop"}` + "\n"
			return &http.Response{
				StatusCode: 200,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		}),
	}
	if _, err := anth.StreamTurn(context.Background(), StreamRequest{
		Model:    "",
		Messages: []session.Entry{{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "ping"}}}},
	}, StreamCallbacks{}); err != ErrModelRequired {
		t.Fatalf("expected ErrModelRequired when model is unset, got %v", err)
	}

	anth.DefaultModel = "custom-gateway-model"
	if _, err := anth.StreamTurn(context.Background(), StreamRequest{
		Model:    "",
		Messages: []session.Entry{{Role: session.RoleUser, Blocks: []session.ContentBlock{{Type: "text", Text: "ping"}}}},
	}, StreamCallbacks{}); err != nil {
		t.Fatalf("StreamTurn failed: %v", err)
	}
	if gotAuth != "Bearer gateway-auth-tok" || gotAPIKey != "" {
		t.Fatalf("expected Bearer auth without x-api-key, got Authorization=%q x-api-key=%q", gotAuth, gotAPIKey)
	}
	if !strings.Contains(gotBody, `"model":"custom-gateway-model"`) {
		t.Fatalf("expected empty model normalized to configured DefaultModel, got %s", gotBody)
	}
}

// Anthropic's input_tokens leaves out the cached prompt; Usage.InputTokens is the
// whole prompt, as for Chat Completions.
func TestAnthropicUsageIncludesCachedPrompt(t *testing.T) {
	sseStream := strings.Join([]string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":50,"cache_read_input_tokens":900,"cache_creation_input_tokens":40}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
		``,
	}, "\n")
	p := NewAnthropicProvider("https://mock.anthropic.local", "k")
	p.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sseStream))}, nil
	})}
	res, err := p.StreamTurn(context.Background(), StreamRequest{Model: "claude-haiku-5.5"}, StreamCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Usage{InputTokens: 990, CacheReadTokens: 900, OutputTokens: 3}); res.Usage != want {
		t.Fatalf("usage = %+v, want %+v", res.Usage, want)
	}
}

// Both providers ask for the configured catalogue's output budget unless the
// request sets one; models outside the catalogue get DefaultMaxOutputTokens.
func TestProvidersSendTheCatalogueOutputBudget(t *testing.T) {
	cat := NewModelCatalog(
		Model{ID: "tier-light", Tier: "light", MaxOutputTokens: 32_000},
		Model{ID: "tier-standard", Tier: "standard", MaxOutputTokens: 128_000},
		Model{ID: "tier-heavy", Tier: "heavy", MaxOutputTokens: 64_000},
	)
	sent := func(p Provider, client **http.Client, req StreamRequest) int {
		t.Helper()
		var maxTok int
		*client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body struct {
				MaxTokens int `json:"max_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			maxTok = body.MaxTokens
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n"))}, nil
		})}
		_, _ = p.StreamTurn(context.Background(), req, StreamCallbacks{})
		return maxTok
	}
	anth := NewAnthropicProvider("https://a.local", "k")
	anth.Catalog = cat
	anth.DefaultModel = "tier-light"
	oai := NewOpenAICompatibleProvider("https://o.local", "k")
	oai.Catalog = cat
	oai.DefaultModel = "tier-light"
	cases := []struct {
		req  StreamRequest
		want int
	}{
		{StreamRequest{Model: "tier-standard"}, 128_000},
		{StreamRequest{}, 32_000},
		{StreamRequest{Model: "some-other-model"}, DefaultMaxOutputTokens},
		{StreamRequest{Model: "tier-heavy", MaxTokens: 100}, 100},
	}
	for _, c := range cases {
		if got := sent(anth, &anth.Client, c.req); got != c.want {
			t.Errorf("anthropic %+v: max_tokens = %d, want %d", c.req, got, c.want)
		}
		if got := sent(oai, &oai.Client, c.req); got != c.want {
			t.Errorf("openai %+v: max_tokens = %d, want %d", c.req, got, c.want)
		}
	}
}

func TestOpenAICompatibleProviderDefaultsToOpenAI(t *testing.T) {
	if got := NewOpenAICompatibleProvider(" ", "k").BaseURL; got != "https://api.openai.com" {
		t.Fatalf("BaseURL = %q", got)
	}
}
