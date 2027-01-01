package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

type mockLogTool struct{ calls int }

func (*mockLogTool) Name() string                { return "mock_log" }
func (*mockLogTool) Description() string         { return "fixture" }
func (*mockLogTool) Risk() perm.Risk             { return perm.RiskRead }
func (*mockLogTool) Parameters() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (m *mockLogTool) Run(context.Context, json.RawMessage, *tool.Env) (string, error) {
	m.calls++
	return fmt.Sprintf("log %d", m.calls), nil
}

// 两轮相同直播身份；在真实发布点取当前步骤，不依赖定时等待或外部模型。
func TestStepTwoTurnsAtPublish(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	var requests atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1)%2 == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"PRIVATE","tool_calls":[{"index":0,"id":"same","function":{"name":"mock_log","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}

`)
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}

`)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()
	a := &agentAPI{store: store, cfg: &config.Config{BaseURL: model.URL, Model: "test-model", MaxSteps: 3, WorkDir: store.Dir()}, reg: tool.NewRegistry(), todos: agent.NewTodoStore()}
	a.reg.Register(&mockLogTool{})
	srv := stepServer(t, a)
	const think = "sessionId=s1&kind=think&index=1"
	const toolQ = "sessionId=s1&kind=tool&callId=same"
	var calls, results, ends int
	for turn := 1; turn <= 2; turn++ {
		want := fmt.Sprintf("log %d", turn)
		a.logFn = func(_ string, args ...any) {
			if len(args) < 3 || args[0] != "s1" {
				return
			}
			switch args[1] {
			case "turn/start":
				stepQuery(t, srv, think, 404)
				stepQuery(t, srv, toolQ, 404)
			case "tool/call":
				calls++
				if stepQuery(t, srv, toolQ, 200)["state"] != "running" {
					t.Fatal("tool not live")
				}
				if st := stepQuery(t, srv, think, 200); st["state"] != "ok" || st["live"] != true || st["text"] != "PRIVATE" {
					t.Fatal("settled thought state")
				}
			case "tool/result":
				results++
				if st := stepQuery(t, srv, toolQ, 200); st["state"] != "ok" || st["output"] != want || st["live"] != true {
					t.Fatal("wrong live output")
				}
			case "turn/end":
				ends++
				for range 2 {
					if st := stepQuery(t, srv, toolQ, 200); st["output"] != want || st["live"] != nil {
						t.Fatal("wrong carried tool")
					}
					if st := stepQuery(t, srv, think, 200); st["state"] != "ok" || st["text"] != "PRIVATE" || st["live"] != nil {
						t.Fatal("wrong carried thought")
					}
				}
			}
		}
		if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "u", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	a.logFn = nil
	if calls != 2 || results != 2 || ends != 2 {
		t.Fatal("missing lifecycle checkpoint")
	}
	_, raw := srv.Routes[aihub.APIBase+"session/messages"](&aihub.Ctx{Server: srv, Params: url.Values{"sessionId": {"s1"}}})
	items := raw.(map[string]any)["items"].([]map[string]any)
	var nums []int64
	for i := range s.Messages {
		if s.Messages[i].Role == llm.RoleTool {
			nums = append(nums, s.Messages[i].Seq)
		}
	}
	if len(nums) != 2 {
		t.Fatal("missing fixture results")
	}
	seen := 0
	for _, item := range items {
		if item["role"] != "user" {
			continue
		}
		steps := item["turnProcess"].(map[string]any)["steps"].([]any)
		if len(steps) != 2 {
			t.Fatal("missing inline steps")
		}
		ref := steps[1].(map[string]any)
		if ref["resultSeq"] != nums[seen] {
			t.Fatal("cross-turn resultSeq")
		}
		q := toolQ + "&seq=" + strconv.FormatInt(ref["seq"].(int64), 10)
		r := fmt.Sprintf("&resultSeq=%d", nums[seen])
		for _, query := range []string{q + r, q, toolQ + r} {
			if stepQuery(t, srv, query, 200)["output"] != fmt.Sprintf("log %d", seen+1) {
				t.Fatal("wrong historical log")
			}
		}
		stepQuery(t, srv, q+fmt.Sprintf("&resultSeq=%d", nums[1-seen]), 404)
		stepQuery(t, srv, strings.Replace(q, "same", "other", 1), 404)
		seen++
	}
	if seen != 2 {
		t.Fatal("missing opener")
	}
	stepQuery(t, srv, think+"&seq=2", 404)
	stepQuery(t, srv, think+"&seq=bad", 400)
	stepQuery(t, srv, toolQ+"&resultSeq=-1", 400)
	stepQuery(t, srv, strings.Replace(toolQ, "s1", "s2", 1), 404)
}

func stepServer(t *testing.T, a *agentAPI) *aihub.Server {
	t.Helper()
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a), aihub.WithStep(a.Step), aihub.WithMessages(a.Messages), aihub.WithToolResults(a.ToolResults))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus
	return srv
}

func stepQuery(t *testing.T, srv *aihub.Server, query string, want int) map[string]any {
	t.Helper()
	q, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	status, value := srv.Routes[aihub.APIBase+"session/step"](&aihub.Ctx{Server: srv, Params: q})
	if status != want {
		t.Fatalf("step: got %d, want %d", status, want)
	}
	step, _ := value.(map[string]any)["step"].(map[string]any)
	if (step != nil) != (want == 200) {
		t.Fatal("unexpected step envelope")
	}
	return step
}

func TestStepLiveDoesNotReadPreviousTurn(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	for _, m := range []llm.Message{{Role: llm.RoleUser, Content: "u"}, {Role: llm.RoleAssistant, Content: "a", Reasoning: "PRIVATE_A"}, {Role: llm.RoleAssistant, Content: "b", Reasoning: "PRIVATE_B"}} {
		if err := s.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	srv := stepServer(t, &agentAPI{store: store})
	w := srv.Bus.BeginTurnSteps("s1", 2)
	defer w.Close()
	w.Thinking("live 正文")
	for range 2 {
		st := stepQuery(t, srv, "sessionId=s1&kind=think&index=1", 200)
		text, _ := st["text"].(string)
		if st["state"] != "running" || st["live"] != true || text != "live 正文" || strings.Contains(text, "PRIVATE") {
			t.Fatal("live index=1 returned an old or empty step")
		}
	}
}

func TestThinkDetailReturnsRealReasoning(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	if err := s.Append(llm.Message{Role: llm.RoleAssistant, Content: "a", Seq: 10, Reasoning: "第一轮正文"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: llm.RoleAssistant, Content: "b", Seq: 20, Reasoning: "第二轮正文"}); err != nil {
		t.Fatal(err)
	}
	srv := stepServer(t, &agentAPI{store: store})
	first := stepQuery(t, srv, "sessionId=s1&kind=think&index=0&seq=10", 200)
	second := stepQuery(t, srv, "sessionId=s1&kind=think&index=0&seq=20", 200)
	if first["text"] != "第一轮正文" || second["text"] != "第二轮正文" {
		t.Fatal("reasoning crossed turns")
	}
	if first["truncated"] != false || second["truncated"] != false {
		t.Fatal("unexpected truncation")
	}
	stepQuery(t, srv, "sessionId=s1&kind=think&index=1&seq=20", 404)
}

func TestThinkDetailTruncatesAndEmpty(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	long := strings.Repeat("a", 200001)
	if err := s.Append(llm.Message{Role: llm.RoleAssistant, Content: "a", Seq: 10, Reasoning: long}); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: llm.RoleAssistant, Content: "b", Seq: 20}); err != nil {
		t.Fatal(err)
	}
	srv := stepServer(t, &agentAPI{store: store})
	got := stepQuery(t, srv, "sessionId=s1&kind=think&index=0&seq=10", 200)
	if got["text"].(string) != long[:200000] || got["truncated"] != true {
		t.Fatal("thought was not truncated at limit")
	}
	empty := stepQuery(t, srv, "sessionId=s1&kind=think&index=0&seq=20", 200)
	if empty["text"] != "" || empty["truncated"] != false {
		t.Fatal("empty reasoning should not return fake text")
	}
}
