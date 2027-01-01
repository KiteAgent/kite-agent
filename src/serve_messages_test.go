package main

// Messages() 的历史口径回归：
//
//  1. turn 由 turn/start 的 seq 边界推导（排队/插话的 user 消息仍在同一轮）；
//  2. turnLifecycle 只写这一轮自己的 startedAt/endedAt，缺了就不写（不回退会话时间）；
//  3. lifecycle.state 按 turn/end 的 reason.kind 映射（interrupted→aborted）；
//  4. item.text 不截断；
//  5. item.time 用消息真实时间（llm.Message.TimeMs）。

import (
	"strings"
	"testing"

	"kite-agent/internal/llm"
	"kite-agent/internal/session"
)

func newTestStore(t *testing.T) (*session.Store, *session.Session) {
	t.Helper()
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("s1", "test-model", "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	return store, sess
}

func TestMessagesTurnBoundariesAndLifecycle(t *testing.T) {
	store, sess := newTestStore(t)
	long := strings.Repeat("字", 1000)

	// turn 1：turn/start(1) → user(2) → assistant(5) → tool(6) → assistant(7)
	//        → 排队/插话的 user(8，仍在这一轮) → assistant(9) → turn/end(10)
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "第一问", Seq: 2, TimeMs: 1100},
		{Role: llm.RoleAssistant, Content: long, Reasoning: "想想", Seq: 5, TimeMs: 2000,
			ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "read", Arguments: `{"path":"/a.go"}`}}},
		{Role: llm.RoleTool, ToolCallID: "call_1", Name: "read", Content: "包内容", Seq: 6, TimeMs: 2100},
		{Role: llm.RoleAssistant, Content: "第二段", Seq: 7, TimeMs: 2200},
		{Role: llm.RoleUser, Content: "插话", Seq: 8, TimeMs: 2300},
		{Role: llm.RoleAssistant, Content: "第三段", Seq: 9, TimeMs: 2400},
		// turn 2
		{Role: llm.RoleUser, Content: "第二问", Seq: 12, TimeMs: 3000},
		{Role: llm.RoleAssistant, Content: "回答二", Seq: 13, TimeMs: 3200},
	}
	for _, m := range msgs {
		if err := sess.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := sess.SetTurnStartSeq(1, 1, 1000); err != nil {
		t.Fatal(err)
	}
	if err := sess.SetTurnEnd(1, 10, 5000, "completed"); err != nil {
		t.Fatal(err)
	}
	if err := sess.SetTurnStartSeq(2, 11, 6000); err != nil {
		t.Fatal(err)
	}
	if err := sess.SetTurnEnd(2, 14, 6500, "interrupted"); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	a := &agentAPI{store: store}
	items := a.Messages("s1")
	if len(items) != 7 { // 8 条消息里 1 条是 role=tool，不作为 item 下发
		t.Fatalf("items = %d, want 7", len(items))
	}
	row := func(i int) map[string]any { return items[i].(map[string]any) }
	wantTurns := []int64{1, 1, 1, 1, 1, 2, 2} // 插话的 user(8) 仍属于 turn 1
	for i, want := range wantTurns {
		if got, _ := asInt64(row(i)["turn"]); got != want {
			t.Errorf("item[%d].turn = %d, want %d", i, got, want)
		}
	}
	// lifecycle：这一轮自己的起止时刻 + reason 映射
	lc := row(0)["turnLifecycle"].(map[string]any)
	if got, _ := asInt64(lc["startedAt"]); got != 1000 {
		t.Errorf("turn1 startedAt = %v, want 1000", lc["startedAt"])
	}
	if got, _ := asInt64(lc["endedAt"]); got != 5000 {
		t.Errorf("turn1 endedAt = %v, want 5000", lc["endedAt"])
	}
	if lc["state"] != "completed" {
		t.Errorf("turn1 state = %v, want completed", lc["state"])
	}
	lc2 := row(5)["turnLifecycle"].(map[string]any)
	if lc2["state"] != "aborted" {
		t.Errorf("turn2 state = %v, want aborted (interrupted)", lc2["state"])
	}
	// 正文不截断 + time 用真实消息时间
	if text, _ := row(1)["text"].(string); text != long {
		t.Errorf("assistant text truncated: len=%d, want %d", len(text), len(long))
	}
	if got, _ := asInt64(row(1)["time"]); got != 2000 {
		t.Errorf("item[1].time = %d, want 2000", got)
	}
	// 思考只出现在 turnProcess.steps（DSH 会裁掉 blocks 里的 reasoning 块）：
	// Messages() 把本轮 assistant 的 Reasoning 折成 think 步挂在 opener（本轮第一条 user）上。
	// 这条测试里只有 seq5 的 assistant 带 Reasoning，所以 turn1 的 opener 应有 1 步。
	tp, ok := row(0)["turnProcess"].(map[string]any)
	if !ok {
		t.Fatal("opener 缺 turnProcess（think 步）")
	}
	if got, _ := asInt64(tp["startSeq"]); got != 2 {
		t.Errorf("turnProcess.startSeq = %v, want 2", tp["startSeq"])
	}
	steps, _ := tp["steps"].([]any)
	if len(steps) != 1 {
		t.Fatalf("think steps = %d, want 1", len(steps))
	}
	if st, _ := steps[0].(map[string]any); st["kind"] != "think" {
		t.Errorf("step = %v, want think", steps[0])
	} else if got, _ := asInt64(st["seq"]); got != 5 {
		t.Errorf("think.seq = %v, want 5", st["seq"])
	}
	// blocks 里不能有 reasoning 块（否则 App 会在正文上方再画一遍，思考重复）
	for i, it := range items {
		row := it.(map[string]any)
		all, _ := row["blocks"].([]any)
		for _, b := range all {
			if bm, _ := b.(map[string]any); bm["type"] == "reasoning" {
				t.Errorf("item[%d].blocks 里不应有 reasoning 块（DSH cutAssistantBlock 会裁掉）", i)
			}
		}
	}
}

func TestMessagesLifecycleNoSessionFallback(t *testing.T) {
	store, sess := newTestStore(t)
	if err := sess.Append(llm.Message{Role: llm.RoleUser, Content: "问", Seq: 2, TimeMs: 1100}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Append(llm.Message{Role: llm.RoleAssistant, Content: "答", Seq: 3, TimeMs: 1200}); err != nil {
		t.Fatal(err)
	}
	// 只有序号、没有任何时间戳（老数据 / 写盘前崩溃）：
	// 不许回退到 Meta.CreatedAt/UpdatedAt，缺的键就不写。
	sess.Meta.TurnEvents = []session.TurnEventSeq{{Turn: 1, Start: 1, End: 4}}
	if err := sess.WriteMeta(); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	a := &agentAPI{store: store}
	items := a.Messages("s1")
	lc := items[0].(map[string]any)["turnLifecycle"].(map[string]any)
	if _, ok := lc["startedAt"]; ok {
		t.Errorf("startedAt 不应存在（无 per-turn 时间戳）: %v", lc["startedAt"])
	}
	if _, ok := lc["endedAt"]; ok {
		t.Errorf("endedAt 不应存在（无 per-turn 时间戳）: %v", lc["endedAt"])
	}
	if lc["state"] != "completed" {
		t.Errorf("state = %v, want completed", lc["state"])
	}
}

// TestListSessionsShapeMatchesDSH 锁住 /sessions 的 item 形状：
// 只给 DSH 的 10 个键（probe 基准），别把内部字段（id/createdAt/messages/
// model/turns/workspaceId/workspaceName）漏给 App —— 多给时 App 的归档页
// 会抛「读取已归档会话失败：加载会话列表失败」。
func TestListSessionsShapeMatchesDSH(t *testing.T) {
	store, sess := newTestStore(t)
	if err := sess.Append(llm.Message{Role: llm.RoleUser, Content: "问", Seq: 2, TimeMs: 1100}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Append(llm.Message{Role: llm.RoleAssistant, Content: "答", Seq: 3, TimeMs: 1200}); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	a := &agentAPI{store: store}
	rows, err := a.ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	want := map[string]bool{
		"archived": true, "blank": true, "completed": true, "cwd": true,
		"lastMessage": true, "lastTurn": true, "running": true,
		"sessionId": true, "title": true, "updatedAt": true,
	}
	got := map[string]bool{}
	for k := range rows[0] {
		got[k] = true
	}
	for k := range want {
		if !got[k] {
			t.Errorf("缺 DSH 字段 %q", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("多出 App 基准没有的字段 %q", k)
		}
	}
}

// TestUserMessageEventMatchesDSH 锁住 user/message 事件的 data 形状（必须本身是
// message 对象，source.rpcId = mobile:<clientMessageId>），否则 App 的
// messageFromEvent 读不到 content/source，整条事件被丢弃（本地气泡永远停在「已交给 AI」）。
func TestUserMessageEventMatchesDSH(t *testing.T) {
	ev := userMessageEvent("user-7", "你好", 3, "mobile-1798731585479-2apt9tsd")
	if ev["role"] != "user" {
		t.Fatalf("role = %v, want user", ev["role"])
	}
	if ev["id"] != "user-7" {
		t.Fatalf("id = %v", ev["id"])
	}
	blocks, _ := ev["content"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("content = %v", ev["content"])
	}
	// 旧实现把 body 包成 {turn, message:{...}, clientMessageId}，data.content 取不到。
	if _, bad := ev["message"]; bad {
		t.Fatalf("data 不应再包一层 message：%v", ev)
	}
	src, _ := ev["source"].(map[string]any)
	if src["kind"] != "user" {
		t.Fatalf("source.kind = %v", src["kind"])
	}
	if src["rpcId"] != "mobile:mobile-1798731585479-2apt9tsd" {
		t.Fatalf("source.rpcId = %v（App 用 mobile: 前缀取 clientMessageId）", src["rpcId"])
	}
	if turn, _ := asInt64(ev["turn"]); turn != 3 {
		t.Fatalf("turn = %v", ev["turn"])
	}
}

// TestAssistantMessageEventHasID：assistant 消息必须带唯一 id 与 source，否则同一轮
// 多个模型步的 id 全是 "undefined"，后面的步骤会把前面的覆盖掉（工具后过程不刷新）。
func TestAssistantMessageEventHasID(t *testing.T) {
	content := []any{map[string]any{"type": "text", "text": "答案"}}
	ev := assistantMessageEvent("assistant-21", 1, 2, content, "longcat", "LongCat-2.6-Flash-Preview")
	msg, _ := ev["message"].(map[string]any)
	if msg["id"] != "assistant-21" {
		t.Fatalf("message.id = %v", msg["id"])
	}
	src, _ := msg["source"].(map[string]any)
	if src["kind"] != "model" || src["provider"] != "longcat" {
		t.Fatalf("message.source = %v", msg["source"])
	}
	if ev["turn"] != 1 || ev["step"] != 2 {
		t.Fatalf("turn/step = %v/%v", ev["turn"], ev["step"])
	}
}

// TestClientMessageIDIsFIFO：连发两条（queue）时每轮要按发送顺序拿回各自的 clientMessageId。
func TestClientMessageIDIsFIFO(t *testing.T) {
	a := &agentAPI{}
	a.SetPendingClientMessageID("s1", "cid-1")
	a.SetPendingClientMessageID("s1", "cid-2")
	if got := a.takeClientMessageID("s1"); got != "cid-1" {
		t.Fatalf("第一次取到 %q, want cid-1", got)
	}
	if got := a.takeClientMessageID("s1"); got != "cid-2" {
		t.Fatalf("第二次取到 %q, want cid-2", got)
	}
	if got := a.takeClientMessageID("s1"); got != "" {
		t.Fatalf("第三次取到 %q, want 空", got)
	}
}

// TestMessagesItemCarriesClientMessageID：`/session/messages` 的 user item 必须回带
// clientMessageId（App 用它把本地乐观气泡认领成权威条目；少了它，刚结束那一轮的
// opener 停在本地行上没有 turnProcess，过程区空白）。assistant 不带。
func TestMessagesItemCarriesClientMessageID(t *testing.T) {
	store, sess := newTestStore(t)
	if err := sess.Append(llm.Message{Role: llm.RoleUser, Content: "问", Seq: 2, TimeMs: 1000, ClientMessageID: "mobile-1798731585479-abc"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Append(llm.Message{Role: llm.RoleAssistant, Content: "答", Seq: 3, TimeMs: 1100}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Append(llm.Message{Role: llm.RoleUser, Content: "再问", Seq: 4, TimeMs: 1200}); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	a := &agentAPI{store: store}
	items := a.Messages("s1")
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	row0 := items[0].(map[string]any)
	if got, _ := row0["clientMessageId"].(string); got != "mobile-1798731585479-abc" {
		t.Fatalf("user item clientMessageId = %q, want mobile-…-abc", got)
	}
	// 与流里 user-<seq> 同一个消息 id（App 是按 id 合并、按 clientMessageId 认领）
	if row0["id"] != "user-2" {
		t.Errorf("id = %v, want user-2", row0["id"])
	}
	if _, ok := items[1].(map[string]any)["clientMessageId"]; ok {
		t.Error("assistant item 不应带 clientMessageId")
	}
	if _, ok := items[2].(map[string]any)["clientMessageId"]; ok {
		t.Error("没有 clientMessageId 的 user item 不应凭空带一个")
	}
}
