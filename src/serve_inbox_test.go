package main

// 待发队列在宿主侧的两个落点：steered 出队广播、插话行的历史投影形状。

import (
	"encoding/json"
	"testing"

	"kite-agent/internal/aihub"
	"kite-agent/internal/llm"
)

// TestDequeueOnSteered 校验「插话被消费 → 出队 → 广播最新快照」。
//
// 这是 Boss 反馈「插话位置不对」的修复点：以前 serve.go 的事件循环没有
// `case "steered"`，inbox 里的行永远不出队，App 只能把它当普通用户气泡。
func TestDequeueOnSteered(t *testing.T) {
	in := aihub.NewInbox(20)
	if err := in.AddText("s1", "steer", "i1", "插一句", "mobile-1"); err != nil {
		t.Fatal(err)
	}
	var published []string
	a := &agentAPI{inbox: in, publishQueue: func(sid string) { published = append(published, sid) }}

	a.dequeue("s1", "i1")
	if in.Len("s1") != 0 {
		t.Errorf("插话被消费后应从 inbox 出队，还剩 %d 条", in.Len("s1"))
	}
	if len(published) != 1 || published[0] != "s1" {
		t.Errorf("应广播一次 s1 的快照: %v", published)
	}
	// 未知 id 不广播（不然每次 steered 都空推一帧）
	a.dequeue("s1", "nope")
	if len(published) != 1 {
		t.Errorf("未知 id 不应广播: %v", published)
	}
	// 没配 inbox 时不能 panic
	(&agentAPI{}).dequeue("s1", "i1")
}

// TestProjectedSteerPlacement 校验插话行在历史投影里带 placement 与投递身份。
//
// App 靠 `placement === 'steering'` 认引导回执、靠 `source.rpcId`（mobile: 前缀）
// 把行认给自己的乐观行；两格缺任何一格都会画成普通用户气泡 / 画两条。
func TestProjectedSteerPlacement(t *testing.T) {
	_, s := newTestStore(t)
	defer s.Close()

	msgs := []llm.Message{
		// 本轮开头的普通 user 行
		{Role: llm.RoleUser, Content: "第一轮", Seq: 1, ClientMessageID: "mobile-open"},
		// 插话行：本轮中间注入，Placement=steering
		{Role: llm.RoleUser, Content: "插一句", Seq: 2, ClientMessageID: "mobile-steer", Placement: "steering"},
		{Role: llm.RoleAssistant, Content: "好的", Seq: 3},
	}
	for _, m := range msgs {
		if err := s.Append(m); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	items, _ := projectMessages(s, 0)
	if len(items) != 3 {
		t.Fatalf("items = %d", len(items))
	}
	steer := items[1].(map[string]any)
	if steer["placement"] != "steering" {
		t.Errorf("插话行应标 placement=steering: %v", steer)
	}
	src, _ := steer["source"].(map[string]any)
	if src["rpcId"] != "mobile:mobile-steer" {
		t.Errorf("插话行缺投递身份: %v", steer)
	}
	// 打印插话行的完整投影，供与 DSH history-derive 逐字段对照。
	if raw, err := json.MarshalIndent(steer, "", "  "); err == nil {
		t.Logf("插话行的历史投影：\n%s", raw)
	}
	// 普通行不带 placement（App 才会当普通气泡）
	open := items[0].(map[string]any)
	if _, leaked := open["placement"]; leaked {
		t.Errorf("普通 user 行不该有 placement: %v", open)
	}
	if src, _ := open["source"].(map[string]any); src["rpcId"] != "mobile:mobile-open" {
		t.Errorf("普通行也应有投递身份: %v", open)
	}
}

// TestSteerNotCountedAsNewTurn 说明插话行不会额外开一轮（轮号由 turn/start 边界决定）。
func TestSteerNotCountedAsNewTurn(t *testing.T) {
	_, s := newTestStore(t)
	defer s.Close()
	if err := s.Append(llm.Message{Role: llm.RoleUser, Content: "开头", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: llm.RoleUser, Content: "插话", Seq: 2, Placement: "steering"}); err != nil {
		t.Fatal(err)
	}
	items, _ := projectMessages(s, 0)
	turns := map[any]bool{}
	for _, it := range items {
		m := it.(map[string]any)
		turns[m["turn"]] = true
	}
	if len(turns) != 1 {
		t.Errorf("同一轮的插话不该开出第二轮: %v", turns)
	}
}
