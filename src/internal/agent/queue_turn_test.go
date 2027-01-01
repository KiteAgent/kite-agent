package agent

// 回归：排队消息（queue）不得在当前轮内消费，插话（steer）必须留在当前轮。
//
// 对齐 DSH 核心 dsh-agent-loop：followup = inbox "next-turn"（先 turn/end 再开新轮），
// steer = inbox "next-step"（留在当前轮，下一个模型步就能看到）。
// 这里锁 Runner 的循环语义：Run 只跑一轮，TakeQueue 只能由调用方在下一轮取。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// noopTool 是测试用的零副作用工具：模型第一步调它，好让 Runner 进入第二个模型步
// （steer 只在「下一个模型步开始前」注入）。
type noopTool struct{}

func (noopTool) Name() string        { return "noop" }
func (noopTool) Description() string { return "noop" }
func (noopTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (noopTool) Risk() perm.Risk { return perm.RiskRead }
func (noopTool) Run(_ context.Context, _ json.RawMessage, _ *tool.Env) (string, error) {
	return "ok", nil
}

// fakeLLM 起一个最小 OpenAI SSE 服务：第 1 次请求回一个 tool_call，第 2 次回文本。
func fakeLLM(t *testing.T, firstHasTool bool, onFirstRequest func()) *httptest.Server {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 && onFirstRequest != nil {
			onFirstRequest()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		write := func(delta map[string]any, finish string) {
			chunk := map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": finish}}}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
			if fl != nil {
				fl.Flush()
			}
		}
		if n == 1 && firstHasTool {
			write(map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_1", "type": "function",
				"function": map[string]any{"name": "noop", "arguments": "{}"},
			}}}, "tool_calls")
		} else {
			write(map[string]any{"content": fmt.Sprintf("A%d", n)}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestRunner(srv *httptest.Server, ctl *Control) *Runner {
	reg := tool.NewRegistry()
	reg.Register(noopTool{})
	return &Runner{
		Client:       llm.New(srv.URL, "test-key"),
		Registry:     reg,
		Model:        "test-model",
		SystemPrompt: "",
		MaxSteps:     4,
		Control:      ctl,
	}
}

func TestRunKeepsSteerInCurrentTurnAndDoesNotConsumeQueue(t *testing.T) {
	ctl := NewControl()
	srv := fakeLLM(t, true, func() {
		// 第一个模型请求发出时注入：steer 应留在本轮下一个模型步，queue 不得进本轮。
		ctl.Steer("插话内容")
		ctl.Queue("排队内容")
	})
	r := newTestRunner(srv, ctl)
	res, msgs, err := r.Run(context.Background(), nil, "第一轮提问", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.Steps != 2 {
		t.Fatalf("steps = %v, want 2（第一步工具 + 第二步正文）", res)
	}
	var joined []string
	hasSteer, hasQueue := false, false
	for _, m := range msgs {
		if m.Role == llm.RoleUser && strings.Contains(m.Content, "插话内容") {
			hasSteer = true
		}
		if m.Role == llm.RoleUser && strings.Contains(m.Content, "排队内容") {
			hasQueue = true
		}
		joined = append(joined, string(m.Role)+":"+m.Content)
	}
	if !hasSteer {
		t.Errorf("steer 消息应出现在当前轮的消息历史里，got %v", joined)
	}
	if hasQueue {
		t.Errorf("排队消息不得在当前轮被消费（应由调用方开新一轮），got %v", joined)
	}
	// 排队消息仍在控制句柄里，留给下一轮。
	if next := ctl.TakeQueue(); next != "排队内容" {
		t.Errorf("TakeQueue() = %q, want 排队内容", next)
	}
}

// TestRunContinuesCurrentTurnForPendingSteer：插话在最后一步返回后到达时，本轮要继续跑一个
// 模型步把插话吃掉（对齐 DSH：inbox nextStep 非空时不 break，turnEnds 只在没有 next-step 时结束）。
func TestRunContinuesCurrentTurnForPendingSteer(t *testing.T) {
	ctl := NewControl()
	srv := fakeLLM(t, false, func() {
		ctl.Steer("晚到的插话")
	})
	r := newTestRunner(srv, ctl)
	res, msgs, err := r.Run(context.Background(), nil, "第一轮提问", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.Steps != 2 {
		t.Fatalf("steps = %v, want 2（插话应让本轮再跑一步）", res)
	}
	hasSteer := false
	for _, m := range msgs {
		if m.Role == llm.RoleUser && strings.Contains(m.Content, "晚到的插话") {
			hasSteer = true
		}
	}
	if !hasSteer {
		t.Fatalf("插话未进入本轮消息历史")
	}
}
