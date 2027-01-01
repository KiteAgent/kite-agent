package aihub

// 回放事件与实时事件必须同形：message 必带 id/source（App 用 message.id 当消息身份），
// 否则重进会话时「工具之后的步骤不显示」。

import "testing"

func TestHistoryEventHasMessageIDAndSource(t *testing.T) {
	u, err := historyEvent("s1", map[string]any{
		"role":    "user",
		"blocks":  []any{map[string]any{"type": "text", "text": "hi"}},
		"seq":     int64(7),
		"turn":    int64(1),
		"summary": "hi",
	}, 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	if u["type"] != "user/message" || u["seq"] != int64(7) {
		t.Fatalf("event = %v", u)
	}
	data, _ := u["data"].(map[string]any)
	msg, _ := data["message"].(map[string]any)
	if msg["id"] != "user-7" || msg["role"] != "user" {
		t.Fatalf("user message = %v", msg)
	}
	src, _ := msg["source"].(map[string]any)
	if src["kind"] != "user" {
		t.Fatalf("user source = %v", msg["source"])
	}

	a, err := historyEvent("s1", map[string]any{
		"role":   "assistant",
		"blocks": []any{map[string]any{"type": "text", "text": "ok"}},
		"seq":    int64(9),
		"turn":   int64(2),
	}, 9, 2)
	if err != nil {
		t.Fatal(err)
	}
	adata, _ := a["data"].(map[string]any)
	amsg, _ := adata["message"].(map[string]any)
	if amsg["id"] != "assistant-9" {
		t.Fatalf("assistant message id = %v", amsg["id"])
	}
	asrc, _ := amsg["source"].(map[string]any)
	if asrc["kind"] != "model" {
		t.Fatalf("assistant source = %v", amsg["source"])
	}
}

// TestHistoryEventUserCarriesClientMessageID：回放的 user/message 要让 App 能认出
// clientMessageId —— DSH 的消息 source.rpcId 是 `mobile:<clientMessageId>`，
// App 的 clientMessageIdFromSource 从它剥出来。历史 item 带 cid 时回放事件必须同源。
func TestHistoryEventUserCarriesClientMessageID(t *testing.T) {
	ev, err := historyEvent("s1", map[string]any{
		"role":            "user",
		"blocks":          []any{map[string]any{"type": "text", "text": "hi"}},
		"clientMessageId": "mobile-1798731585479-abc",
	}, 7, 1)
	if err != nil {
		t.Fatal(err)
	}
	data := ev["data"].(map[string]any)
	msg := data["message"].(map[string]any)
	src := msg["source"].(map[string]any)
	if src["kind"] != "user" || src["rpcId"] != "mobile:mobile-1798731585479-abc" {
		t.Fatalf("source = %v, want {kind:user, rpcId:mobile:<cid>}", src)
	}
	// 没有 cid 的老消息：source 不带 rpcId，不能伪造
	ev2, err := historyEvent("s1", map[string]any{
		"role":   "user",
		"blocks": []any{map[string]any{"type": "text", "text": "hi"}},
	}, 8, 1)
	if err != nil {
		t.Fatal(err)
	}
	src2 := ev2["data"].(map[string]any)["message"].(map[string]any)["source"].(map[string]any)
	if _, ok := src2["rpcId"]; ok {
		t.Fatalf("老消息不应带 rpcId: %v", src2)
	}
}
