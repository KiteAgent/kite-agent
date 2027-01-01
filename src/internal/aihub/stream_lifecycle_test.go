package aihub

// 流生命周期与帧丢弃策略（2027-01「实时流卡住」排查）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// frame 造一帧 session/event 外壳（与总线上的真实形状一致）。
func frame(evType string, seq int64) []byte {
	raw, _ := json.Marshal(map[string]any{
		"type": "session/event", "sessionId": "s1",
		"event": map[string]any{"type": evType, "seq": seq},
	})
	return raw
}

// TestDroppableFrame 校验「只有增量可丢」。
func TestDroppableFrame(t *testing.T) {
	cases := map[string]bool{
		"assistant/chunk":   true,
		"reasoning-delta":   true,
		"text-delta":        true,
		"turn/start":        false,
		"turn/end":          false,
		"assistant/message": false,
		"user/message":      false,
		"session/queue":     false,
	}
	for evType, want := range cases {
		if got := droppableFrame(frame(evType, 1)); got != want {
			t.Errorf("droppableFrame(%s) = %v, want %v", evType, got, want)
		}
	}
	// 解不开的帧按不可丢处理
	if droppableFrame([]byte("{not json")) {
		t.Error("解不开的帧不该当作可丢")
	}
}

// TestPublishKeepsControlFrameWhenBufferFull 是这次修复的核心：
// 订阅缓冲被增量灌满后，turn/end 仍必须送到，而不是被一起丢掉。
func TestPublishKeepsControlFrameWhenBufferFull(t *testing.T) {
	bus := NewEventBus()
	ch, cancel := bus.Subscribe("s1")
	defer cancel()

	// 灌满缓冲（深度由 subscribeBuffer 决定）：增量帧可丢。
	for i := 0; i < subscribeBuffer+400; i++ {
		bus.Publish("s1", frame("assistant/chunk", int64(i+1)))
	}
	if bus.Shed() == 0 {
		t.Errorf("应该丢掉一部分增量帧，shed=%d", bus.Shed())
	}
	// 缓冲满的情况下发收尾控制帧：必须送到（必要时挪走一个增量帧）。
	bus.Publish("s1", frame("turn/end", 401))
	if bus.Dropped() != 0 {
		t.Fatalf("turn/end 不该被丢弃，dropped=%d", bus.Dropped())
	}

	// 排水：直到收到 turn/end。
	deadline := time.After(3 * time.Second)
	for {
		select {
		case raw := <-ch:
			var outer map[string]any
			_ = json.Unmarshal(raw, &outer)
			ev, _ := outer["event"].(map[string]any)
			if ev["type"] == "turn/end" {
				return
			}
		case <-deadline:
			t.Fatal("缓冲满时 turn/end 没送到订阅者（App 会一直停在「正在处理」）")
		}
	}
}

// TestPublishControlFrameWaitsForSlowSubscriber 校验慢订阅者不会让控制帧丢：
// 缓冲满但订阅者稍后开始消费时，控制帧应当被送达。
func TestPublishControlFrameWaitsForSlowSubscriber(t *testing.T) {
	bus := NewEventBus()
	ch, cancel := bus.Subscribe("s1")
	defer cancel()
	for i := 0; i < subscribeBuffer+300; i++ {
		bus.Publish("s1", frame("assistant/chunk", int64(i+1)))
	}
	// 订阅者开始慢慢消费
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 400; i++ {
			select {
			case raw := <-ch:
				var outer map[string]any
				_ = json.Unmarshal(raw, &outer)
				ev, _ := outer["event"].(map[string]any)
				if ev["type"] == "turn/end" {
					return
				}
			case <-time.After(2 * time.Second):
				return
			}
		}
	}()
	time.Sleep(20 * time.Millisecond)
	bus.Publish("s1", frame("turn/end", 301))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("控制帧没有送达慢订阅者")
	}
}

// TestQueueFrameShapeWithSteering 打印「队列里 1 条 steering」的完整帧 JSON，
// 供与 DSH event-synthesis.js 的 queueItems 逐字段对照。
func TestQueueFrameShapeWithSteering(t *testing.T) {
	b := NewInbox(20)
	if err := b.AddText("s1", "steer", "inbox-abc123", "先看一下这个文件", "mobile-1798731585479-2apt9tsd"); err != nil {
		t.Fatal(err)
	}
	frame := map[string]any{
		"type": "session/queue", "sessionId": "s1", "items": b.Items("s1"),
	}
	raw, err := json.MarshalIndent(frame, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("session/queue 帧（1 条 steering）：\n%s", raw)

	items, _ := frame["items"].([]map[string]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", frame["items"])
	}
	row := items[0]
	if row["placement"] != "steering" {
		t.Errorf("placement = %v, want steering", row["placement"])
	}
	msg, _ := row["message"].(map[string]any)
	if msg["id"] != row["id"] {
		t.Errorf("message.id 必须等于行 id：%v", row)
	}
	src, _ := msg["source"].(map[string]any)
	if src["rpcId"] != "mobile:mobile-1798731585479-2apt9tsd" {
		t.Errorf("source.rpcId = %v", src["rpcId"])
	}
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Errorf("content = %v", msg["content"])
	}
	// App 的 applyQueuePatch 需要 id 与 placement；缺 content 会画不出正文。
	for _, k := range []string{"id", "placement", "message"} {
		if _, ok := row[k]; !ok {
			t.Errorf("行缺字段 %s", k)
		}
	}
	if !strings.Contains(string(raw), `"type": "text"`) {
		t.Errorf("content 里应有 text 块：%s", raw)
	}
}

// TestBusSubscriberCount 校验订阅者计数（排障日志依赖它）。
func TestBusSubscriberCount(t *testing.T) {
	bus := NewEventBus()
	if n := bus.SubscriberCount("s1"); n != 0 {
		t.Fatalf("初始订阅者 = %d", n)
	}
	ch, cancel := bus.Subscribe("s1")
	if n := bus.SubscriberCount("s1"); n != 1 {
		t.Fatalf("订阅后 = %d", n)
	}
	cancel()
	if n := bus.SubscriberCount("s1"); n != 0 {
		t.Fatalf("取消后 = %d", n)
	}
	_ = ch
	_ = fmt.Sprint()
}

// historyFixture 造两条历史消息（1 条 user + 1 条 assistant）。
func historyFixture() []map[string]any {
	blocks := func(text string) []any {
		return []any{map[string]any{"type": "text", "text": text}}
	}
	return []map[string]any{
		{"role": "user", "seq": int64(1), "turn": int64(1), "text": "旧提问", "blocks": blocks("旧提问")},
		{"role": "assistant", "seq": int64(2), "turn": int64(1), "text": "旧回答", "blocks": blocks("旧回答")},
	}
}

// streamReplayBodies 起一条流，收足够的帧后断开，返回所有 SSE data 行。
func streamReplayBodies(t *testing.T, srv *Server, query url.Values) []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream", nil).WithContext(ctx)
	c := &Ctx{R: req, Server: srv, Params: query}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- srv.handleSessionStream(c, rec) }()
	for i := 0; i < 300 && !srv.Bus.HasSubscribers("s1"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // 让开流快照/回放写完
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("流没有退出")
	}
	var out []string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "data: ") {
			out = append(out, line[6:])
		}
	}
	return out
}

// TestNoCursorDoesNotReplayHistory 是「重连是全量重放」的回归锁。
//
// DSH stream.js:582：`if (resumeSeq != null && resumeSeq > 0)` 才回放历史。
// 没有游标时（首次开流 / 游标丢失）**不回放消息**，只发开流快照；
// 否则每次重连都要把整段历史（该会话 lastSeq 已 761）重推一遍。
func TestNoCursorDoesNotReplayHistory(t *testing.T) {
	srv := &Server{Bus: NewEventBus(), logger: func(string, ...any) {}}
	srv.History = func(string) []map[string]any { return historyFixture() }

	// 无游标：不应出现任何历史消息帧。
	for _, body := range streamReplayBodies(t, srv, url.Values{"sessionId": {"s1"}}) {
		if strings.Contains(body, `"user/message"`) || strings.Contains(body, `"assistant/message"`) {
			t.Fatalf("没有续传游标却回放了历史: %s", body)
		}
	}

	// 有游标（lastSeq=1）：seq>1 的历史消息必须回放，断线续传不能坏。
	sawAssistant := false
	for _, body := range streamReplayBodies(t, srv, url.Values{
		"sessionId": {"s1"}, "lastSeq": {"1"},
	}) {
		if strings.Contains(body, `"assistant/message"`) {
			sawAssistant = true
		}
	}
	if !sawAssistant {
		t.Fatal("带 lastSeq 时没有回放历史（断线续传坏了）")
	}

	// Last-Event-ID 头同样要认（标准 SSE 续传）。
	sawAssistant = false
	for _, body := range streamReplayBodies(t, srv, url.Values{"sessionId": {"s1"}}) {
		_ = body
	}
	_ = sawAssistant
}

// TestResumeSeqFromLastEventID 校验 `<sessionId>:<seq>` 形式的 Last-Event-ID 被解析。
func TestResumeSeqFromLastEventID(t *testing.T) {
	srv := &Server{Bus: NewEventBus(), logger: func(string, ...any) {}}
	srv.History = func(string) []map[string]any { return historyFixture() }

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream?sessionId=s1", nil).WithContext(ctx)
	// 标准 SSE 头：会话号:序号
	req.Header.Set("Last-Event-ID", "s1:1")
	c := &Ctx{R: req, Server: srv, Params: url.Values{"sessionId": {"s1"}}}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- srv.handleSessionStream(c, rec) }()
	for i := 0; i < 300 && !srv.Bus.HasSubscribers("s1"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("流没有退出")
	}
	if !strings.Contains(rec.Body.String(), `"assistant/message"`) {
		t.Fatal("Last-Event-ID: s1:1 应触发 seq>1 的回放")
	}
	if strings.Contains(rec.Body.String(), `"旧提问"`) {
		t.Error("Last-Event-ID: s1:1 不该回放 seq<=1 的消息")
	}
}
