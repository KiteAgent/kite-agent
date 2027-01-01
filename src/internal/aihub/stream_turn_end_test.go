package aihub

// turn/end 之前必须先发一帧 session/live-steps(full:true)：
// App 在 runningProcessId 非空→空的瞬间把 liveStepsSnapshot 拍成 carriedSteps，
// 只有终态清单先到，已完成行的兜底才有数据。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestTurnEndEmitsFullLiveStepsBeforeTurnEnd(t *testing.T) {
	srv := &Server{Bus: NewEventBus(), logger: func(string, ...any) {}}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream?sessionId=s1", nil).WithContext(ctx)
	c := &Ctx{R: req, Server: srv, Params: url.Values{"sessionId": {"s1"}}}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- srv.handleSessionStream(c, rec) }()
	for i := 0; i < 200 && !srv.Bus.HasSubscribers("s1"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if !srv.Bus.HasSubscribers("s1") {
		t.Fatal("流没有订阅到 bus")
	}
	pub := func(seq int64, typ string, data map[string]any) {
		ev := map[string]any{"type": typ, "seq": seq, "time": time.Now().UnixMilli(), "data": data}
		frame, _ := json.Marshal(map[string]any{"type": "session/event", "sessionId": "s1", "event": ev})
		srv.Bus.Publish("s1", frame)
	}
	pub(1, "turn/start", map[string]any{"turn": 1})
	pub(2, "assistant/chunk", map[string]any{"turn": 1, "chunk": map[string]any{"type": "reasoning-delta", "index": 0, "text": "先想一想"}})
	pub(3, "tool/call", map[string]any{"turn": 1, "callId": "call_1", "name": "list"})
	pub(4, "tool/result", map[string]any{"turn": 1, "toolCallId": "call_1"})
	pub(5, "assistant/message", map[string]any{"turn": 1, "message": map[string]any{"role": "assistant", "content": []any{}}})
	pub(6, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}})

	// 等 turn/end 出现在响应里（最多 2s）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.Body.String(), `"type":"turn/end"`) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("流没有退出")
	}

	// 解析 SSE data 行 → 帧序列
	type frame struct {
		Type  string         `json:"type"`
		Full  bool           `json:"full"`
		Turn  int64          `json:"turn"`
		Steps []any          `json:"steps"`
		Data  map[string]any `json:"data"`
	}
	var frames []frame
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var f frame
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f) == nil {
			frames = append(frames, f)
		}
	}
	fullIdx, endIdx, assistantIdx := -1, -1, -1
	var fullFrame frame
	for i, f := range frames {
		switch {
		case f.Type == "session/live-steps" && f.Full && fullIdx < 0:
			fullIdx, fullFrame = i, f
		case f.Type == "turn/end":
			endIdx = i
		case f.Type == "assistant/message" && assistantIdx < 0:
			assistantIdx = i
		}
	}
	if fullIdx < 0 {
		t.Fatalf("turn/end 之前没有 full:true 的 live-steps 帧: %v", frames)
	}
	if endIdx < 0 || fullIdx > endIdx {
		t.Fatalf("full:true 必须在 turn/end 之前（full=%d end=%d）", fullIdx, endIdx)
	}
	if assistantIdx < 0 || assistantIdx > fullIdx {
		t.Fatalf("顺序应为 assistant/message → live-steps(full) → turn/end（assistant=%d full=%d end=%d）", assistantIdx, fullIdx, endIdx)
	}
	if fullFrame.Turn != 1 || len(fullFrame.Steps) < 2 {
		t.Fatalf("full 快照应有本轮全部步骤（think+tool）：%+v", fullFrame)
	}
	for _, v := range fullFrame.Steps {
		m, _ := v.(map[string]any)
		step, _ := m["step"].(map[string]any)
		state, _ := step["state"].(string)
		if state != "ok" && state != "error" && state != "stopped" {
			t.Errorf("full 快照步骤状态应为终态，实得 %q: %v", state, step)
		}
	}
	// 空轮次（无步骤）不发 full:true
	// （这里用独立 Server 验证：只发 turn/start/turn/end）
}

// TestTurnEndNoStepsNoFullFrame：空轮次不补发空快照。
func TestTurnEndNoStepsNoFullFrame(t *testing.T) {
	srv := &Server{Bus: NewEventBus(), logger: func(string, ...any) {}}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream?sessionId=s2", nil).WithContext(ctx)
	c := &Ctx{R: req, Server: srv, Params: url.Values{"sessionId": {"s2"}}}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- srv.handleSessionStream(c, rec) }()
	for i := 0; i < 200 && !srv.Bus.HasSubscribers("s2"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	pub := func(seq int64, typ string, data map[string]any) {
		ev := map[string]any{"type": typ, "seq": seq, "time": time.Now().UnixMilli(), "data": data}
		frame, _ := json.Marshal(map[string]any{"type": "session/event", "sessionId": "s2", "event": ev})
		srv.Bus.Publish("s2", frame)
	}
	pub(1, "turn/start", map[string]any{"turn": 1})
	pub(2, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.Body.String(), `"type":"turn/end"`) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if strings.Contains(rec.Body.String(), `"full":true`) {
		t.Errorf("空轮次不应发 full:true 快照: %s", rec.Body.String())
	}
}
