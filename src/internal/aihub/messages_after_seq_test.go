package aihub

// 回归：增量拉取（afterSeq）必须把「游标之后才收尾的这一轮」整体带回，尤其是挂
// turnProcess 的 opener。DSH session-snapshot.js 的过滤规则：
//   seq > afterSeq || (item.turnLifecycle && item.turnLifecycle.seq > afterSeq)
// 只按 seq 过滤会把 opener（seq ≤ 游标）滤掉 → App 端最后一轮过程在 turn/end 后消失。

import "testing"

func TestMessagesAfterSeqKeepsTurnEndedAfterCursor(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()

	lc := map[string]any{"turn": int64(1), "seq": int64(119), "startSeq": int64(3), "state": "completed"}
	oldLC := map[string]any{"turn": int64(0), "seq": int64(65), "startSeq": int64(60), "state": "completed"}
	srv.Messages = func(string) []any {
		return []any{
			// 旧轮（turnLifecycle.seq=65 ≤ afterSeq）：不该被带回来
			map[string]any{"id": "user-60", "role": "user", "seq": int64(60), "turn": int64(0),
				"text": "旧", "blocks": []any{map[string]any{"type": "text", "text": "旧"}}, "turnLifecycle": oldLC},
			// 本轮 opener：seq=70 ≤ afterSeq=118，但 turnLifecycle.seq=119 > 118 → 必须带回
			map[string]any{"id": "user-70", "role": "user", "seq": int64(70), "turn": int64(1),
				"text": "问", "blocks": []any{map[string]any{"type": "text", "text": "问"}},
				"turnLifecycle": lc,
				"turnProcess": map[string]any{"count": 1, "startSeq": int64(70), "steps": []any{
					map[string]any{"kind": "think", "index": 0, "seq": int64(114), "summary": "想"},
				}}},
			// 本轮 assistant（seq=118 = afterSeq，不在增量窗口里；DSH 只按
			// turnLifecycle.seq 把整轮消息都带给 App，检查它也回来）
			map[string]any{"id": "assistant-118", "role": "assistant", "seq": int64(118), "turn": int64(1),
				"text": "答", "blocks": []any{map[string]any{"type": "text", "text": "答"}}, "turnLifecycle": lc},
		}
	}
	_, body := c.call("GET", "session/messages", "sessionId=s1&afterSeq=118&limit=200", nil)
	if body["ok"] != true {
		t.Fatalf("响应 = %v", body)
	}
	items, _ := body["items"].([]any)
	ids := map[string]map[string]any{}
	for _, v := range items {
		m, _ := v.(map[string]any)
		id, _ := m["id"].(string)
		ids[id] = m
	}
	if _, ok := ids["user-60"]; ok {
		t.Error("旧轮（turnLifecycle.seq=65 ≤ 游标）不应被带回")
	}
	opener, ok := ids["user-70"]
	if !ok {
		t.Fatal("本轮 opener（turnLifecycle.seq=119 > 游标）必须带回，否则最后一轮没有 turnProcess")
	}
	tp, _ := opener["turnProcess"].(map[string]any)
	if tp == nil {
		t.Fatal("opener 没带 turnProcess")
	}
	if got, _ := toInt64(tp["startSeq"]); got != 70 {
		t.Errorf("turnProcess.startSeq = %v, want 70", tp["startSeq"])
	}
	if _, ok := ids["assistant-118"]; !ok {
		t.Error("本轮 assistant 也应随整轮带回")
	}
}

// TestMessagesPageFieldsMatchDSH：增量响应的 hasMore/lastSeq/oldestSeq 必须与 DSH
// session-snapshot.js 同口径：增量是完整增量 → hasMore=false；lastSeq 取事件窗口最大
// seq（含 turn/end）；oldestSeq 取窗口最老 seq（不是过滤后子集）。全量页被 limit 截断
// 时 hasMore=true、oldestSeq=返回页最老 item。
func TestMessagesPageFieldsMatchDSH(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	lc := map[string]any{"turn": int64(1), "seq": int64(111), "startSeq": int64(1), "state": "completed"}
	srv.Messages = func(string) []any {
		return []any{
			map[string]any{"id": "user-3", "role": "user", "seq": int64(3), "turn": int64(1),
				"text": "问", "blocks": []any{map[string]any{"type": "text", "text": "问"}}, "turnLifecycle": lc},
			map[string]any{"id": "assistant-107", "role": "assistant", "seq": int64(107), "turn": int64(1),
				"text": "中间", "blocks": []any{map[string]any{"type": "text", "text": "中间"}}, "turnLifecycle": lc},
			map[string]any{"id": "assistant-110", "role": "assistant", "seq": int64(110), "turn": int64(1),
				"text": "答", "blocks": []any{map[string]any{"type": "text", "text": "答"}}, "turnLifecycle": lc},
		}
	}
	// 增量：afterSeq=110&limit=200
	_, body := c.call("GET", "session/messages", "sessionId=s1&afterSeq=110&limit=200", nil)
	if body["hasMore"] != false {
		t.Errorf("增量 hasMore = %v, want false（完整增量，不是还有更旧）", body["hasMore"])
	}
	if got, _ := toInt64(body["lastSeq"]); got != 111 {
		t.Errorf("增量 lastSeq = %v, want 111（含 turn/end seq）", body["lastSeq"])
	}
	if got, _ := toInt64(body["oldestSeq"]); got != 3 {
		t.Errorf("增量 oldestSeq = %v, want 3（窗口最老）", body["oldestSeq"])
	}
	items, _ := body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("增量 items = %d, want 3（整轮含 opener）", len(items))
	}
	if _, hasResync := body["resyncRequired"]; hasResync {
		t.Error("完整增量不应带 resyncRequired")
	}

	// 全量 limit=2：截断 → hasMore=true、oldestSeq=返回页最老（107）、lastSeq=111
	_, body = c.call("GET", "session/messages", "sessionId=s1&limit=2", nil)
	if body["hasMore"] != true {
		t.Errorf("截断页 hasMore = %v, want true", body["hasMore"])
	}
	items, _ = body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("limit=2 items = %d", len(items))
	}
	if got, _ := toInt64(body["oldestSeq"]); got != 107 {
		t.Errorf("截断页 oldestSeq = %v, want 107", body["oldestSeq"])
	}
	if got, _ := toInt64(body["lastSeq"]); got != 111 {
		t.Errorf("全量 lastSeq = %v, want 111", body["lastSeq"])
	}

	// 全量不截断：hasMore=false、oldestSeq=3
	_, body = c.call("GET", "session/messages", "sessionId=s1&limit=200", nil)
	if body["hasMore"] != false {
		t.Errorf("全量完整页 hasMore = %v, want false", body["hasMore"])
	}
	if got, _ := toInt64(body["oldestSeq"]); got != 3 {
		t.Errorf("全量 oldestSeq = %v, want 3", body["oldestSeq"])
	}
}

// TestMessagesMultiTurnIncrementalKeepsOpeners：多轮会话（≥3 轮，含纯思考轮）：
// 增量游标取「上一轮最后一条 seq」或「本轮 user 自己的 seq」时，本轮 opener（带
// turnProcess）必须随响应返回，且 count 与首屏全量一致；hasMore=false、lastSeq 取
// turn/end 的 seq。覆盖 App 实测的「第一屏有过程、后续轮次丢失」。
func TestMessagesMultiTurnIncrementalKeepsOpeners(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	lc1 := map[string]any{"turn": int64(1), "seq": int64(69), "startSeq": int64(1), "state": "completed"}
	lc2 := map[string]any{"turn": int64(2), "seq": int64(290), "startSeq": int64(71), "state": "completed"}
	lc3 := map[string]any{"turn": int64(3), "seq": int64(400), "startSeq": int64(291), "state": "completed"}
	tp := func(n int, start int64) map[string]any {
		steps := make([]any, 0, n)
		for i := 0; i < n; i++ {
			steps = append(steps, map[string]any{"kind": "think", "index": 0, "seq": start, "summary": "想"})
		}
		return map[string]any{"count": n, "startSeq": start, "steps": steps}
	}
	item := func(id, role string, seq int64, turn int64, lc map[string]any, extra map[string]any) map[string]any {
		m := map[string]any{"id": id, "role": role, "seq": seq, "turn": turn,
			"text": role, "blocks": []any{map[string]any{"type": "text", "text": role}}, "turnLifecycle": lc}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	srv.Messages = func(string) []any {
		return []any{
			// turn 1：纯思考
			item("user-3", "user", 3, 1, lc1, map[string]any{"clientMessageId": "cid-1", "turnProcess": tp(1, 3)}),
			item("assistant-68", "assistant", 68, 1, lc1, nil),
			// turn 2：带工具（用 think 步代表即可；count 与全量一致性是本测试重点）
			item("user-72", "user", 72, 2, lc2, map[string]any{"clientMessageId": "cid-2", "turnProcess": tp(2, 72)}),
			item("assistant-285", "assistant", 285, 2, lc2, nil),
			item("assistant-289", "assistant", 289, 2, lc2, nil),
			// turn 3：纯思考（opener 292，turn/end=400）
			item("user-292", "user", 292, 3, lc3, map[string]any{"clientMessageId": "cid-3", "turnProcess": tp(3, 292)}),
			item("assistant-395", "assistant", 395, 3, lc3, nil),
		}
	}
	openerTP := func(body map[string]any) map[string]int64 {
		out := map[string]int64{}
		items, _ := body["items"].([]any)
		for _, v := range items {
			m, _ := v.(map[string]any)
			if role, _ := m["role"].(string); role != "user" {
				continue
			}
			if tp, ok := m["turnProcess"].(map[string]any); ok {
				n, _ := toInt64(tp["count"])
				id, _ := m["id"].(string)
				out[id] = n
			}
		}
		return out
	}
	// 首屏全量
	_, fullBody := c.call("GET", "session/messages", "sessionId=s1&limit=200", nil)
	full := openerTP(fullBody)
	if len(full) != 3 || full["user-3"] != 1 || full["user-72"] != 2 || full["user-292"] != 3 {
		t.Fatalf("首屏 opener turnProcess = %v", full)
	}
	if fullBody["hasMore"] != false {
		t.Errorf("首屏 hasMore = %v", fullBody["hasMore"])
	}
	// 增量：afterSeq=上一轮最后一条 seq（turn2 的 assistant-289）
	_, inc := c.call("GET", "session/messages", "sessionId=s1&afterSeq=289&limit=200", nil)
	got := openerTP(inc)
	if got["user-72"] != 2 {
		t.Errorf("afterSeq=289 应带回 turn2 opener（生命週期 seq 290>289）: %v", got)
	}
	if got["user-292"] != 3 {
		t.Errorf("afterSeq=289 应带回 turn3 opener（seq 292>289）: %v", got)
	}
	if inc["hasMore"] != false {
		t.Errorf("增量 hasMore = %v, want false", inc["hasMore"])
	}
	if l, _ := toInt64(inc["lastSeq"]); l != 400 {
		t.Errorf("增量 lastSeq = %v, want 400（turn/end seq）", inc["lastSeq"])
	}
	// 增量：afterSeq=本轮 user 自己的 seq（App 流事件推进的游标）
	_, inc2 := c.call("GET", "session/messages", "sessionId=s1&afterSeq=292&limit=200", nil)
	got2 := openerTP(inc2)
	if got2["user-292"] != 3 {
		t.Errorf("afterSeq=292 应带回本轮 opener（lifecycle.seq 400>292）: %v", got2)
	}
	if _, ok := got2["user-72"]; ok {
		t.Errorf("afterSeq=292 不应带回 turn2 opener: %v", got2)
	}
	// 每轮 turnLifecycle.seq 都在，且 count 与全量一致
	if got2["user-292"] != full["user-292"] {
		t.Errorf("增量 count %d 与全量 %d 不一致", got2["user-292"], full["user-292"])
	}
}
