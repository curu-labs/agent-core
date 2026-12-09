package loop

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/loop/botcompat"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/prompt"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
)

// scenarioHooks is a minimal botcompat.BotHooks stub. Methods a plain text turn does not
// reach are left to the embedded nil interface so an unexpected call panics loudly.
type scenarioHooks struct {
	botcompat.BotHooks
	prof botcompat.BotRuntimeProfile
}

func (h *scenarioHooks) ResolveSessionBot(context.Context, string) (botcompat.BotRuntimeProfile, bool) {
	return h.prof, true
}
func (h *scenarioHooks) CheckBotDailyBudget(context.Context, string) error { return nil }
func (h *scenarioHooks) RecordBotUsage(context.Context, string, string, llm.Usage) {
}
func (h *scenarioHooks) MarkBotTurnFinished(context.Context, string, uint64, bool) {}
func (h *scenarioHooks) OnBotTurnTerminated(context.Context, string, string, session.TurnStatus) {
}
func (h *scenarioHooks) EnsureRunnerAwake(context.Context, string, string, string) error {
	return nil
}
func (h *scenarioHooks) ResolveBotCloudTools(context.Context, tenant.Principal, string, botcompat.BotRuntimeProfile) []llm.ToolSpec {
	return nil
}

func TestBotScenarioSelectsPromptAndTools(t *testing.T) {
	cases := []struct {
		name       string
		scenario   botcompat.Scenario
		wantPrefix string
		wantTool   string // present only in this scenario's catalogue
		denyTool   string
	}{
		{"default is office", "", botcompat.OfficeSyspromptPrefix, "", "EnterPlanMode"},
		{"office", botcompat.ScenarioOffice, botcompat.OfficeSyspromptPrefix, "", "EnterPlanMode"},
		{"unknown falls back to office", botcompat.Scenario("bogus"), botcompat.OfficeSyspromptPrefix, "", "EnterPlanMode"},
		{"swe", botcompat.ScenarioSWE, prompt.CLISyspromptPrefix, "EnterPlanMode", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

			var mu sync.Mutex
			var first *llm.StreamRequest
			prov := funcProvider{fn: func(_ context.Context, req llm.StreamRequest, _ llm.StreamCallbacks) (llm.StreamResult, error) {
				mu.Lock()
				if first == nil {
					r := req
					first = &r
				}
				mu.Unlock()
				return llm.StreamResult{Text: "done"}, nil
			}}
			eng := NewEngine(store, &fakeRunner{}, policy.NewBroker(), prov, Config{MaxIterations: 3})
			eng.SetProfiles(botcompat.Resolver(&scenarioHooks{prof: botcompat.BotRuntimeProfile{BotID: "b1", Name: "Bot", Scenario: tc.scenario}}, botcompat.Options{}))

			liveCh, unsub := store.SubscribeEvents(sess.SessionID)
			defer unsub()
			if _, err := eng.Submit(ctx, protocol.TurnSubmitParams{SessionID: sess.SessionID, Prompt: "hi"}); err != nil {
				t.Fatal(err)
			}
			deadline := time.After(3 * time.Second)
		wait:
			for {
				select {
				case evt := <-liveCh:
					if evt.Kind == "turn_completed" {
						break wait
					}
					if evt.Kind == "turn_failed" {
						t.Fatalf("turn failed: %s", evt.Payload)
					}
				case <-deadline:
					t.Fatal("timed out waiting for turn_completed")
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if first == nil {
				t.Fatal("provider was never called")
			}
			if !strings.HasPrefix(first.SystemPrompt, tc.wantPrefix) {
				t.Fatalf("system prompt prefix: want %q, got %.80q", tc.wantPrefix, first.SystemPrompt)
			}
			names := map[string]bool{}
			for _, ts := range first.Tools {
				names[ts.Name] = true
			}
			if tc.wantTool != "" && !names[tc.wantTool] {
				t.Fatalf("expected tool %q in scenario %q", tc.wantTool, tc.scenario)
			}
			if tc.denyTool != "" && names[tc.denyTool] {
				t.Fatalf("tool %q must not be offered in scenario %q", tc.denyTool, tc.scenario)
			}
			// Bot intrinsic tools are scenario-independent.
			if !names["memory_save"] {
				t.Fatalf("expected bot intrinsic tool memory_save in scenario %q", tc.scenario)
			}
		})
	}
}

func TestEffectiveScenario(t *testing.T) {
	for in, want := range map[botcompat.Scenario]botcompat.Scenario{"": botcompat.ScenarioOffice, botcompat.ScenarioOffice: botcompat.ScenarioOffice, botcompat.ScenarioSWE: botcompat.ScenarioSWE, "x": botcompat.ScenarioOffice} {
		if got := (botcompat.BotRuntimeProfile{Scenario: in}).EffectiveScenario(); got != want {
			t.Fatalf("EffectiveScenario(%q) = %q, want %q", in, got, want)
		}
	}
}
