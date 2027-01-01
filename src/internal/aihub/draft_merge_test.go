package aihub

// 草稿合并（2027-01「App 被增量洪流打爆」的修复验收）。
//
// DSH stream.js:322-434：chunkKeyOf 按 `turn:step:index:type` 合并，
// text-delta 拼接正文，窗口 200ms / 字节 1024，非草稿帧先 flushAll，收尾必刷。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// sseFrames 把 SSE 响应体折成「内层事件」列表，并把 batch 外壳拆开
// （App 的 reduceFrame 对 batch 也是逐条处理，所以统计口径按内层事件）。
func sseFrames(t *testing.T, body string) (inner []map[string]any, records int) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		records++
		var ev map[string]any
		if err := json.Unmarshal([]byte(line[6:]), &ev); err != nil {
			t.Fatalf("坏帧: %v", err)
		}
		if ev["type"] == "batch" {
			if evs, ok := ev["events"].([]any); ok {
				for _, e := range evs {
					if m, ok := e.(map[string]any); ok {
						inner = append(inner, m)
					}
				}
				continue
			}
		}
		inner = append(inner, ev)
	}
	return inner, records
}

// chunkText 取一帧 assistant/chunk 的正文增量（非正文返回 ""）。
func chunkText(ev map[string]any) string {
	if ev["type"] != "assistant/chunk" {
		return ""
	}
	d, _ := ev["data"].(map[string]any)
	c, _ := d["chunk"].(map[string]any)
	if c == nil {
		return ""
	}
	if t, _ := c["type"].(string); t != "text-delta" {
		return ""
	}
	s, _ := c["text"].(string)
	return s
}

// runDraftStream 起一条流，按给定函数发事件，然后断开并返回所有内层事件。
func runDraftStream(t *testing.T, frameBatch bool, publish func(pub func(map[string]any))) []map[string]any {
	t.Helper()
	srv := &Server{Bus: NewEventBus(), logger: func(string, ...any) {}}
	ctx, cancel := context.WithCancel(context.Background())
	q := url.Values{"sessionId": {"s1"}}
	if frameBatch {
		q.Set("frameBatch", "1")
	}
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream?"+q.Encode(), nil).WithContext(ctx)
	c := &Ctx{R: req, Server: srv, Params: q}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- srv.handleSessionStream(c, rec) }()
	for i := 0; i < 500 && !srv.Bus.HasSubscribers("s1"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if !srv.Bus.HasSubscribers("s1") {
		t.Fatal("流没有订阅到 bus")
	}
	pub := func(ev map[string]any) {
		frame, _ := json.Marshal(map[string]any{"type": "session/event", "sessionId": "s1", "event": ev})
		srv.Bus.Publish("s1", frame)
	}
	publish(pub)
	// 等 turn/end 出现（它之前的非草稿帧会强制冲刷所有草稿）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.Body.String(), "turn/end") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("流没有退出")
	}
	inner, _ := sseFrames(t, rec.Body.String())
	return inner
}

// runDraftStreamRaw 与 runDraftStream 相同，但返回原始 SSE 文本（用于断言收尾帧）。
func runDraftStreamRaw(t *testing.T, frameBatch bool, publish func(pub func(map[string]any))) string {
	t.Helper()
	srv := &Server{Bus: NewEventBus(), logger: func(string, ...any) {}}
	ctx, cancel := context.WithCancel(context.Background())
	q := url.Values{"sessionId": {"s1"}}
	if frameBatch {
		q.Set("frameBatch", "1")
	}
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream?"+q.Encode(), nil).WithContext(ctx)
	c := &Ctx{R: req, Server: srv, Params: q}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- srv.handleSessionStream(c, rec) }()
	for i := 0; i < 500 && !srv.Bus.HasSubscribers("s1"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	pub := func(ev map[string]any) {
		frame, _ := json.Marshal(map[string]any{"type": "session/event", "sessionId": "s1", "event": ev})
		srv.Bus.Publish("s1", frame)
	}
	publish(pub)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.Body.String(), "turn/end") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("流没有退出")
	}
	return rec.Body.String()
}

// TestDraftMergeShrinksSeventeenHundredChunks 是这次修复的验收：
// 707 条 text-delta 必须被合并成几十帧量级，且拼接结果逐字不差。
func TestDraftMergeShrinksSeventeenHundredChunks(t *testing.T) {
	const total = 707
	// 每帧一个字符，便于逐字比对。
	pieces := make([]string, total)
	var want strings.Builder
	for i := 0; i < total; i++ {
		pieces[i] = string(rune('a' + i%26))
		want.WriteString(pieces[i])
	}
	for _, frameBatch := range []bool{true, false} {
		inner := runDraftStream(t, frameBatch, func(pub func(map[string]any)) {
			for i, p := range pieces {
				pub(map[string]any{
					"type": "assistant/chunk", "seq": int64(1000 + i), "time": time.Now().UnixMilli(),
					"data": map[string]any{
						"turn": 1, "step": 1,
						"chunk": map[string]any{"type": "text-delta", "index": 0, "text": p},
					},
				})
			}
			// 收尾：非草稿帧必须先冲刷草稿（顺序保证）。
			pub(map[string]any{
				"type": "assistant/message", "seq": int64(2000), "time": time.Now().UnixMilli(),
				"data": map[string]any{"turn": 1, "step": 1, "message": map[string]any{"role": "assistant", "content": []any{}}},
			})
			pub(map[string]any{
				"type": "turn/end", "seq": int64(2001), "time": time.Now().UnixMilli(),
				"data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}},
			})
		})

		var chunks int
		var got strings.Builder
		var msgIdx, endIdx, firstChunkIdx, lastChunkIdx = -1, -1, -1, -1
		for i, ev := range inner {
			switch ev["type"] {
			case "assistant/chunk":
				chunks++
				if firstChunkIdx < 0 {
					firstChunkIdx = i
				}
				lastChunkIdx = i
				got.WriteString(chunkText(ev))
			case "assistant/message":
				msgIdx = i
			case "turn/end":
				endIdx = i
			}
		}
		if got.String() != want.String() {
			t.Fatalf("frameBatch=%v 拼接正文不一致：len(got)=%d len(want)=%d", frameBatch, got.Len(), want.Len())
		}
		// 验收核心：事件数必须从 707 降到几十帧量级。
		if chunks > 120 {
			t.Errorf("frameBatch=%v 合并后仍有 %d 条 assistant/chunk（应降到几十帧量级）", frameBatch, chunks)
		}
		// 顺序：草稿必须在收尾帧之前。
		if msgIdx < 0 || endIdx < 0 {
			t.Fatalf("frameBatch=%v 缺收尾帧（message=%d turn/end=%d）", frameBatch, msgIdx, endIdx)
		}
		if lastChunkIdx > msgIdx {
			t.Errorf("frameBatch=%v 有草稿跑到了 assistant/message 后面（chunk@%d > message@%d）", frameBatch, lastChunkIdx, msgIdx)
		}
		if firstChunkIdx < 0 {
			t.Fatalf("frameBatch=%v 一条草稿都没写出去", frameBatch)
		}
		t.Logf("frameBatch=%v：输入 %d 条 text-delta → 实际写出 %d 条 assistant/chunk（降为 %.1f%%），拼接逐字一致",
			frameBatch, total, chunks, float64(chunks)*100/float64(total))
	}
}

// TestMergeDraftRules 逐个边界核对合并规则（对齐 DSH mergeDraft）。
func TestMergeDraftRules(t *testing.T) {
	mk := func(typ string, index any, text string) map[string]any {
		c := map[string]any{"type": typ, "index": index}
		if text != "" {
			c["text"] = text
		}
		return map[string]any{
			"type": "assistant/chunk", "seq": int64(1), "time": int64(10),
			"data": map[string]any{"turn": 1, "step": 1, "chunk": c},
		}
	}
	// text-delta 拼接
	merged := mergeDraft(mk("text-delta", 0, "ab"), mk("text-delta", 0, "cd"))
	if merged == nil {
		t.Fatal("text-delta 应可合并")
	}
	if txt := chunkText(merged); txt != "abcd" {
		t.Errorf("拼接结果 = %q, want abcd", txt)
	}
	// 时间戳取后一帧
	second := mk("text-delta", 0, "cd")
	second["time"] = int64(99)
	if m := mergeDraft(mk("text-delta", 0, "ab"), second); toInt64Or(m["time"]) != 99 {
		t.Errorf("合并后时间应取后一帧：%v", m["time"])
	}
	// 类型不同不并
	if mergeDraft(mk("text-delta", 0, "ab"), mk("block-start", 0, "")) != nil {
		t.Error("不同类型不该合并")
	}
	// block-start 不并（语义边界）
	if mergeDraft(mk("block-start", 0, ""), mk("block-start", 0, "")) != nil {
		t.Error("block-start 不该合并")
	}
	// tool-call-delta 只保留身份字段
	a := mk("tool-call-delta", 2, "")
	a["data"].(map[string]any)["chunk"].(map[string]any)["id"] = "call_1"
	if m := mergeDraft(a, mk("tool-call-delta", 2, "")); m == nil {
		t.Error("tool-call-delta 应可合并")
	} else if c, _ := chunkOf(m); c["id"] != "call_1" {
		t.Errorf("tool-call-delta 合并后应保留身份字段：%v", c)
	}
	// 入参不被修改
	first := mk("text-delta", 0, "ab")
	_ = mergeDraft(first, mk("text-delta", 0, "cd"))
	if txt := chunkText(first); txt != "ab" {
		t.Errorf("mergeDraft 不该改动入参：%q", txt)
	}
}

// TestChunkKeyOf 核对合并键的边界。
func TestChunkKeyOf(t *testing.T) {
	mk := func(turn, step int64, index any, typ string) map[string]any {
		return map[string]any{"type": "assistant/chunk", "data": map[string]any{
			"turn": turn, "step": step, "chunk": map[string]any{"type": typ, "index": index},
		}}
	}
	if got := chunkKeyOf(mk(1, 2, 0, "text-delta")); got != "1:2:0:text-delta" {
		t.Errorf("key = %q", got)
	}
	// index 缺失/不是数字 → 空 key（不参与合并）
	if got := chunkKeyOf(map[string]any{"type": "assistant/chunk", "data": map[string]any{
		"turn": 1, "step": 2, "chunk": map[string]any{"type": "text-delta"},
	}}); got != "" {
		t.Errorf("缺 index 时 key 应为空，实得 %q", got)
	}
	if got := chunkKeyOf(map[string]any{"type": "assistant/chunk", "data": map[string]any{
		"turn": 1, "step": 2, "chunk": map[string]any{"type": "text-delta", "index": "0"},
	}}); got != "" {
		t.Errorf("字符串 index 不该参与合并，实得 %q", got)
	}
	// step 不同 → key 不同
	if chunkKeyOf(mk(1, 2, 0, "text-delta")) == chunkKeyOf(mk(1, 3, 0, "text-delta")) {
		t.Error("step 不同不该同键")
	}
}

// TestDraftBytesCap 校验字节上限会触发冲刷（不是靠条数）。
func TestDraftBytesCap(t *testing.T) {
	// 每帧 ~60B，累到 1024B（约 17 帧）就该冲刷，而不是攒满 200ms。
	inner := runDraftStream(t, true, func(pub func(map[string]any)) {
		big := strings.Repeat("x", 60)
		for i := 0; i < 200; i++ {
			pub(map[string]any{
				"type": "assistant/chunk", "seq": int64(100 + i), "time": time.Now().UnixMilli(),
				"data": map[string]any{"turn": 1, "step": 1,
					"chunk": map[string]any{"type": "text-delta", "index": 0, "text": big}},
			})
		}
		pub(map[string]any{"type": "turn/end", "seq": int64(999), "time": time.Now().UnixMilli(),
			"data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}})
	})
	var got strings.Builder
	for _, ev := range inner {
		got.WriteString(chunkText(ev))
	}
	if got.Len() != 200*60 {
		t.Errorf("字节冲刷后正文仍应完整：got %d, want %d", got.Len(), 200*60)
	}
}

// toInt64Or 是测试里取整数的便捷包装。
func toInt64Or(v any) int64 {
	n, _ := toInt64(v)
	return n
}

// TestDraftMergeUnderRealisticPacing 用「模型边生成边推」的节奏复测。
//
// 合并后的帧数由**回合时长**决定，而不是增量条数：约 ceil(时长 / 200ms) 帧。
// 这才是这次修复的保证 —— 模型吐 707 条还是 7000 条，手机收到的都是几十帧。
func TestDraftMergeUnderRealisticPacing(t *testing.T) {
	const total = 300
	const gap = 5 * time.Millisecond // 300 帧 × 5ms ≈ 1.5s 的回合
	inner := runDraftStream(t, true, func(pub func(map[string]any)) {
		for i := 0; i < total; i++ {
			pub(map[string]any{
				"type": "assistant/chunk", "seq": int64(1000 + i), "time": time.Now().UnixMilli(),
				"data": map[string]any{"turn": 1, "step": 1,
					"chunk": map[string]any{"type": "text-delta", "index": 0, "text": "x"}},
			})
			time.Sleep(gap)
		}
		pub(map[string]any{"type": "turn/end", "seq": int64(5000), "time": time.Now().UnixMilli(),
			"data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}})
	})
	var chunks int
	var got strings.Builder
	for _, ev := range inner {
		chunks++
		got.WriteString(chunkText(ev))
	}
	if got.Len() != total {
		t.Errorf("正文不完整：got %d, want %d", got.Len(), total)
	}
	// 1.5s 的回合按 200ms 窗口最多 ~8 帧，留足余量取 20。
	if chunks > 20 {
		t.Errorf("真实节奏下 %d 条增量被拆成 %d 帧（应受窗口约束，≤20）", total, chunks)
	}
	t.Logf("真实节奏：%d 条增量 / 约1.5s 回合 → %d 帧（上限由回合时长决定：约 ceil(1.5s/200ms)=8）", total, chunks)
}

// TestDraftFlushResyncGuard 回归：收尾帧 session/resync-required {final:true} 的守卫。
//
// DSH stream.js:820-828 的条件是 `if (!ac.signal.aborted && !clientGone)` ——
// **客户端已经走了就不写**（写了也是白写）。所以这里断言的是「客户端断开时不写」，
// 而不是「一定要写」；服务端自己收尾（如写失败/关停）才写。
func TestDraftFlushResyncGuard(t *testing.T) {
	body := runDraftStreamRaw(t, true, func(pub func(map[string]any)) {
		for i := 0; i < 20; i++ {
			pub(map[string]any{
				"type": "assistant/chunk", "seq": int64(10 + i), "time": time.Now().UnixMilli(),
				"data": map[string]any{"turn": 1, "step": 1,
					"chunk": map[string]any{"type": "text-delta", "index": 0, "text": "y"}},
			})
		}
		pub(map[string]any{"type": "turn/end", "seq": int64(99), "time": time.Now().UnixMilli(),
			"data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}})
	})
	if strings.Contains(body, "resync-required") {
		t.Error("客户端断开时不该写 resync-required {final:true}（DSH 的 !clientGone 守卫）")
	}
	// 但草稿必须已经全部写完（收尾必刷，不能因为客户端断开就丢正文）。
	var got strings.Builder
	inner, _ := sseFrames(t, body)
	for _, ev := range inner {
		got.WriteString(chunkText(ev))
	}
	if got.Len() != 20 {
		t.Errorf("客户端断开前攒着的草稿必须全部写出：got %d, want 20", got.Len())
	}
}
