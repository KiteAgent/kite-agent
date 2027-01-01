package aihub

// 待发队列（inbox）测试：隔离，不碰真实工作区。

import (
	"encoding/json"
	"testing"
	"time"
)

// steerQueueAgent 可控制「是否在跑」，并记录带 id 的投递。
type steerQueueAgent struct {
	*testAgent
	running bool
	steered []string
	queued  []string
}

func (a *steerQueueAgent) IsRunning(string) bool { return a.running }
func (a *steerQueueAgent) SteerPromptWithID(_, id, cid, text string) error {
	a.steered = append(a.steered, id+"|"+cid+"|"+text)
	return nil
}
func (a *steerQueueAgent) QueuePromptWithID(_, id, cid, text string) error {
	a.queued = append(a.queued, id+"|"+cid+"|"+text)
	return nil
}

// TestInboxSnapshotShape 校验 session/queue 的行形状（DSH queueItems 同形）。
func TestInboxSnapshotShape(t *testing.T) {
	b := NewInbox(20)
	// DSH 的摊平顺序：next-turn(queued) 在前，next-step(steering) 在后。
	if err := b.Add("s1", inboxItemFrom(inboxKindSteer, "i-steer", "插一句", "mobile-1")); err != nil {
		t.Fatal(err)
	}
	if err := b.Add("s1", inboxItemFrom(inboxKindQueue, "i-queue", "排一条", "mobile-2")); err != nil {
		t.Fatal(err)
	}
	items := b.Items("s1")
	if len(items) != 2 {
		t.Fatalf("items = %d", len(items))
	}
	if items[0]["placement"] != "queued" || items[0]["id"] != "i-queue" {
		t.Errorf("第一条应是 queued: %v", items[0])
	}
	if items[1]["placement"] != "steering" || items[1]["id"] != "i-steer" {
		t.Errorf("第二条应是 steering: %v", items[1])
	}
	// 每行必须带 message.id 与 source.rpcId（App 靠它们去重/认领）。
	for _, it := range items {
		msg, _ := it["message"].(map[string]any)
		if msg["id"] != it["id"] {
			t.Errorf("message.id 必须等于行 id: %v", it)
		}
		src, _ := msg["source"].(map[string]any)
		if src["rpcId"] == "" || src["kind"] != "user" {
			t.Errorf("缺投递身份: %v", msg)
		}
	}
	src, _ := items[0]["message"].(map[string]any)["source"].(map[string]any)
	if src["rpcId"] != "mobile:mobile-2" {
		t.Errorf("rpcId = %v", src["rpcId"])
	}
	// 别的会话看不到
	if got := b.Items("s2"); len(got) != 0 {
		t.Errorf("跨会话泄漏: %v", got)
	}
}

// TestInboxBounded 校验上限与明确错误（不静默丢）。
func TestInboxBounded(t *testing.T) {
	b := NewInbox(3)
	for i := 0; i < 3; i++ {
		if err := b.Add("s1", inboxItemFrom(inboxKindQueue, "i"+string(rune('a'+i)), "x", "")); err != nil {
			t.Fatalf("第 %d 条不该失败: %v", i+1, err)
		}
	}
	err := b.Add("s1", inboxItemFrom(inboxKindQueue, "i4", "x", ""))
	if err != ErrInboxFull {
		t.Fatalf("第 4 条应报 ErrInboxFull，实得 %v", err)
	}
	// 别的会话不受影响
	if err := b.Add("s2", inboxItemFrom(inboxKindQueue, "j1", "x", "")); err != nil {
		t.Errorf("会话隔离失败: %v", err)
	}
}

// TestInboxSessionIsolation 校验按 id 的定位不能跨会话。
func TestInboxSessionIsolation(t *testing.T) {
	b := NewInbox(20)
	if err := b.Add("s1", inboxItemFrom(inboxKindQueue, "i1", "秘密", "")); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Get("s2", "i1"); ok {
		t.Error("跨会话 Get 应查不到")
	}
	if _, ok := b.Remove("s2", "i1"); ok {
		t.Error("跨会话 Remove 不应成功")
	}
	if _, err := b.Edit("s2", "i1", []any{map[string]any{"type": "text", "text": "改"}}); err == nil {
		t.Error("跨会话 Edit 应失败")
	}
	if _, err := b.SetKind("s2", "i1", inboxKindSteer); err == nil {
		t.Error("跨会话 SetKind 应失败")
	}
	// 原会话仍可读可改
	if _, err := b.Edit("s1", "i1", []any{map[string]any{"type": "text", "text": "改好"}}); err != nil {
		t.Errorf("原会话 Edit 失败: %v", err)
	}
}

// TestSendSteersIntoInbox 校验运行中 mode=steer/queue 进 inbox，不当普通消息。
func TestSendSteersIntoInbox(t *testing.T) {
	srv, _ := newTestServer(t)
	ag := &steerQueueAgent{testAgent: &testAgent{}, running: true}
	srv.Agent = ag
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "mode": "steer", "clientMessageId": "mobile-aaa",
		"content": []any{map[string]any{"type": "text", "text": "插一句"}},
	})
	if body["ok"] != true || body["queued"] != true || body["placement"] != "steering" {
		t.Fatalf("steer 入队 = %v", body)
	}
	itemID, _ := body["itemId"].(string)
	if itemID == "" {
		t.Fatalf("没回 itemId: %v", body)
	}
	// 同一份必须交给 agent（否则模型看不到插话）
	if len(ag.steered) != 1 {
		t.Fatalf("没交给 agent: %v", ag.steered)
	}
	if ag.steered[0] != itemID+"|mobile-aaa|插一句" {
		t.Errorf("交给 agent 的 id 不对: %q", ag.steered[0])
	}

	// 排队：placement=queued
	_, body = c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "mode": "queue", "clientMessageId": "mobile-bbb",
		"content": []any{map[string]any{"type": "text", "text": "排一条"}},
	})
	if body["ok"] != true || body["placement"] != "queued" {
		t.Fatalf("queue 入队 = %v", body)
	}
	if len(ag.queued) != 1 {
		t.Fatalf("排队没交给 agent: %v", ag.queued)
	}

	// 快照里两行都在，queued 在前
	if got := srv.QueueItems("s1"); len(got) != 2 || got[0]["placement"] != "queued" {
		t.Errorf("快照 = %v", got)
	}

	// 没有在跑 → 不进队列（维持原行为：直接开新一轮）
	ag.running = false
	_, body = c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "mode": "steer",
		"content": []any{map[string]any{"type": "text", "text": "现在没在跑"}},
	})
	if body["ok"] != true || body["queued"] != nil {
		t.Errorf("没在跑时不应入队: %v", body)
	}
}

// TestQueueUpdateActions 覆盖 edit / remove / steer 三种 action 与错误码。
func TestQueueUpdateActions(t *testing.T) {
	srv, _ := newTestServer(t)
	ag := &steerQueueAgent{testAgent: &testAgent{}, running: true}
	srv.Agent = ag
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "mode": "queue", "clientMessageId": "mobile-ccc",
		"content": []any{map[string]any{"type": "text", "text": "原话"}},
	})
	itemID := body["itemId"].(string)

	// edit：正文被替换，行仍在
	_, body = c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s1", "itemId": itemID,
		"action": map[string]any{"kind": "edit", "content": []any{map[string]any{"type": "text", "text": "改后的话"}}},
	})
	if body["ok"] != true || len(body["items"].([]any)) != 1 {
		t.Fatalf("edit = %v", body)
	}
	first := body["items"].([]any)[0].(map[string]any)
	msg := first["message"].(map[string]any)
	content := msg["content"].([]any)
	if content[0].(map[string]any)["text"] != "改后的话" {
		t.Errorf("edit 没生效: %v", content)
	}

	// steer：行保留，placement 变 steering，并交给 agent
	_, body = c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s1", "itemId": itemID, "action": map[string]any{"kind": "steer"},
	})
	if body["ok"] != true {
		t.Fatalf("steer = %v", body)
	}
	first = body["items"].([]any)[0].(map[string]any)
	if first["placement"] != "steering" {
		t.Errorf("steer 后 placement 应为 steering: %v", first)
	}
	if len(ag.steered) != 1 || ag.steered[0] != itemID+"|mobile-ccc|改后的话" {
		t.Errorf("steer 没把编辑后的正文交给 agent: %v", ag.steered)
	}

	// remove：行消失
	_, body = c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s1", "itemId": itemID, "action": map[string]any{"kind": "remove"},
	})
	if body["ok"] != true || len(body["items"].([]any)) != 0 {
		t.Fatalf("remove = %v", body)
	}

	// 不存在的 id
	status, body := c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s1", "itemId": "nope", "action": map[string]any{"kind": "remove"},
	})
	errObj, _ := body["error"].(map[string]any)
	if status != 400 || errObj["code"] != "not-found" {
		t.Errorf("未知 id 应 400 not-found: %d %v", status, body)
	}
	// 缺 action.kind
	status, body = c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s1", "itemId": itemID, "action": map[string]any{},
	})
	errObj, _ = body["error"].(map[string]any)
	if status != 400 || errObj["code"] != "bad-request" {
		t.Errorf("缺 action.kind 应 400 bad-request: %d %v", status, body)
	}
	// 跨会话按同一个 id 操作：查不到
	if _, body = c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s2", "itemId": itemID, "action": map[string]any{"kind": "remove"},
	}); body["ok"] != false {
		t.Errorf("跨会话不应成功: %v", body)
	}
}

// TestQueueUpdateSteerRequiresRunning 校验「非运行中不能插话」。
func TestQueueUpdateSteerRequiresRunning(t *testing.T) {
	srv, _ := newTestServer(t)
	ag := &steerQueueAgent{testAgent: &testAgent{}, running: true}
	srv.Agent = ag
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "mode": "queue", "content": []any{map[string]any{"type": "text", "text": "排队"}},
	})
	itemID := body["itemId"].(string)
	ag.running = false
	status, body := c.call("POST", "session/queue/update", "", map[string]any{
		"sessionId": "s1", "itemId": itemID, "action": map[string]any{"kind": "steer"},
	})
	errObj, _ := body["error"].(map[string]any)
	if status != 400 || errObj["code"] != "not-running" {
		t.Fatalf("非运行中应 400 not-running: %d %v", status, body)
	}
	// 行还在（没被误删）
	if len(srv.QueueItems("s1")) != 1 {
		t.Error("失败时不应删掉排队行")
	}
}

// TestPublishQueueFrame 校验广播出去的是真实快照（App 靠它更新排队条）。
func TestPublishQueueFrame(t *testing.T) {
	srv, _ := newTestServer(t)
	if srv.Inbox == nil {
		t.Fatal("NewServer 应初始化 Inbox")
	}
	ch, cancel := srv.Bus.Subscribe("s1")
	defer cancel()
	if err := srv.Inbox.Add("s1", inboxItemFrom(inboxKindSteer, "i1", "插一句", "mobile-x")); err != nil {
		t.Fatal(err)
	}
	srv.PublishQueue("s1")
	select {
	case raw := <-ch:
		var frame map[string]any
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		if frame["type"] != "session/queue" || frame["sessionId"] != "s1" {
			t.Fatalf("帧形状不对: %v", frame)
		}
		items, _ := frame["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("快照应为真实内容: %v", frame)
		}
		row := items[0].(map[string]any)
		if row["placement"] != "steering" {
			t.Errorf("placement = %v", row["placement"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没收到 session/queue 帧")
	}
}
