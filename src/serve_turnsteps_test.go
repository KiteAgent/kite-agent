package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/session"
	"kite-agent/internal/tool"
)

// 在真实 sendTurn 的发布点同步取页：没有流订阅、没有定时等待，
// 模型只连回环假服务，历史只写测试临时目录。
func TestTurnStepsSendTurnNoSubscriber(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"r"}}]}

data: {"choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}

data: [DONE]

`)
	}))
	defer model.Close()
	a := &agentAPI{store: store, cfg: &config.Config{BaseURL: model.URL, Model: "test-model", MaxSteps: 2, WorkDir: store.Dir()}, reg: tool.NewRegistry(), todos: agent.NewTodoStore()}
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus
	get := srv.Routes[aihub.APIBase+"session/turn-steps"]
	var live, end int
	a.logFn = func(_ string, args ...any) {
		if len(args) < 3 || args[0] != "s1" || (args[1] != "assistant/chunk" && args[1] != "turn/end") {
			return
		}
		if srv.Bus.HasSubscribers("s1") {
			t.Fatal("unexpected SSE subscriber")
		}
		status, v := get(&aihub.Ctx{Server: srv, Params: url.Values{"sessionId": {"s1"}, "turn": {"1"}}})
		steps, _ := v.(map[string]any)["steps"].([]any)
		if status != 200 || len(steps) != 1 {
			t.Fatalf("at %s: http=%d steps=%d", args[1], status, len(steps))
			return
		}
		st := steps[0].(map[string]any)
		if st["kind"] != "think" || st["text"] != nil {
			t.Fatal("unexpected step shape")
		}
		if args[1] == "turn/end" {
			end++
			if st["seq"] == nil || st["index"] != int64(0) {
				t.Fatal("end should already use persisted identity")
			}
		} else {
			live++
			if st["seq"] != nil || st["index"] != int64(1) || st["state"] != "running" {
				t.Fatal("wrong live identity")
			}
		}
	}
	if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "u", nil, nil); err != nil {
		t.Fatal(err)
	}
	if live == 0 || end != 1 {
		t.Fatalf("missing checkpoints: live=%d end=%d", live, end)
	}
}

func readTurnPage(t *testing.T, store *session.Store, turn int) []any {
	t.Helper()
	// 每次重建服务，确保不依赖先前消息请求、流连接或缓存。
	a := &agentAPI{store: store}
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a), aihub.WithMessages(a.Messages), aihub.WithToolResults(a.ToolResults))
	if err != nil {
		t.Fatal(err)
	}
	get := srv.Routes[aihub.APIBase+"session/turn-steps"]
	status, raw := get(&aihub.Ctx{Server: srv, Params: url.Values{"sessionId": {"s1"}, "turn": {strconv.Itoa(turn)}}})
	if status != 200 {
		t.Fatalf("turn %d: http=%d", turn, status)
	}
	return raw.(map[string]any)["steps"].([]any)
}

func TestTurnStepsReopenAtEndBoundary(t *testing.T) {
	store, s := newTestStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SetTurnStartSeq(1, 1, 1000))
	must(s.Append(llm.Message{Role: llm.RoleUser, Seq: 2, Content: "u1"}))
	must(s.Append(llm.Message{Role: llm.RoleAssistant, Seq: 4, Reasoning: "a\nPRIVATE", ToolCalls: []llm.ToolCall{{ID: "same", Name: "read", Arguments: `{"path":"x"}`}}}))
	must(s.Append(llm.Message{Role: llm.RoleTool, Seq: 5, ToolCallID: "same", Content: "PRIVATE"}))
	must(s.SetTurnEnd(1, 6, 1100, "completed"))
	must(s.SetTurnStartSeq(2, 7, 1200))
	must(s.Append(llm.Message{Role: llm.RoleUser, Seq: 8, Content: "u2"}))
	must(s.Append(llm.Message{Role: llm.RoleAssistant, Seq: 10, ToolCalls: []llm.ToolCall{{ID: "same", Name: "list", Arguments: `{}`}}}))
	must(s.Append(llm.Message{Role: llm.RoleTool, Seq: 11, ToolCallID: "same", Content: "工具执行失败"}))
	// 无 sleep：同步停在消息已写入、SetTurnEnd 尚未执行的位置。
	before := readTurnPage(t, store, 2)
	if len(before) != 1 {
		t.Fatalf("before end: %d steps", len(before))
	}
	st := before[0].(map[string]any)
	if st["seq"] != int64(10) || st["resultSeq"] != int64(11) || st["state"] != "error" || st["output"] != nil || st["argsRaw"] != nil {
		t.Fatal("wrong or unsafe tool projection")
	}
	must(s.SetTurnEnd(2, 12, 1300, "completed"))
	must(s.Close())
	if !reflect.DeepEqual(readTurnPage(t, store, 2), before) {
		t.Fatal("terminal meta changed step list")
	}
	old := readTurnPage(t, store, 1)
	if len(old) != 2 || old[0].(map[string]any)["summary"] != "a" || old[1].(map[string]any)["resultSeq"] != int64(5) || old[1].(map[string]any)["state"] != "ok" {
		t.Fatal("previous turn was overwritten")
	}
	s, err := store.Open("s1")
	must(err)
	must(s.SetTurnStartSeq(3, 13, 1400))
	must(s.SetTurnEnd(3, 14, 1500, "completed"))
	must(s.Close())
	if len(readTurnPage(t, store, 3)) != 0 || !reflect.DeepEqual(readTurnPage(t, store, 2), before) {
		t.Fatal("empty turn or earlier turn changed")
	}
}

func TestTurnStepsLegacyReadOnly(t *testing.T) {
	store, s := newTestStore(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// 模拟旧会话：无 LastSeq、TurnEvents 和消息 seq。
	fixture := `{"meta":{"id":"s1"}}
{"message":{"role":"user","content":"u"}}
{"message":{"role":"assistant","content":"a","reasoning":"r"}}
`
	if err := os.WriteFile(store.Path("s1"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string]string {
		files, err := os.ReadDir(store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, file := range files {
			b, err := os.ReadFile(filepath.Join(store.Dir(), file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out[file.Name()] = string(b)
		}
		return out
	}
	before := snapshot()
	steps := readTurnPage(t, store, 1)
	if len(steps) != 1 || steps[0].(map[string]any)["seq"] != int64(2) {
		t.Fatal("missing legacy step")
	}
	if !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("GET modified legacy session files")
	}
}

func TestTurnStepsRetainedWithoutOpener(t *testing.T) {
	store, s := newTestStore(t)
	if err := s.SetTurnStartSeq(2, 12, 1000); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: llm.RoleAssistant, Seq: 13, Reasoning: "r"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	steps := readTurnPage(t, store, 2)
	if len(steps) != 1 || steps[0].(map[string]any)["seq"] != int64(13) {
		t.Fatal("missing retained step")
	}
}
