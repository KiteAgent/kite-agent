package main

import (
	"testing"

	"kite-agent/internal/llm"
)

// TestMessagesAttachToolImagesToAssistantItem：read_image 的图片随 tool 消息落盘，
// /session/messages 要把它们挂到含该 tool-call 的 assistant 条目的 images 上
// （DSH history-derive 的 toolImages 同口径；App 把 item.images 画在气泡上方）。
func TestMessagesAttachToolImagesToAssistantItem(t *testing.T) {
	store, _ := newTestStore(t)
	// 重新开一个会话写工具消息
	if _, err := store.Create("s2", "m", "/tmp"); err != nil {
		t.Fatal(err)
	}
	sess, err := store.Open("s2")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "看图", Seq: 1, TimeMs: 1000},
		{Role: llm.RoleAssistant, Content: "", Seq: 2, TimeMs: 1100,
			ToolCalls: []llm.ToolCall{{ID: "call_img", Name: "read_image", Arguments: `{"path":"a.png"}`}}},
		{Role: llm.RoleTool, ToolCallID: "call_img", Name: "read_image", Content: "已读取图片", Seq: 3, TimeMs: 1200,
			ToolImages: []string{"data:image/png;base64,AAAA"}},
		{Role: llm.RoleAssistant, Content: "图看完了", Seq: 4, TimeMs: 1300},
	}
	for _, m := range msgs {
		if err := sess.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := sess.SetTurnStartSeq(1, 1, 900); err != nil {
		t.Fatal(err)
	}
	if err := sess.SetTurnEnd(1, 5, 5000, "completed"); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	a := &agentAPI{store: store}
	items := a.Messages("s2")
	var withCall, withText bool
	for _, it := range items {
		row := it.(map[string]any)
		blocks, _ := row["blocks"].([]any)
		hasCall := false
		for _, b := range blocks {
			bm, _ := b.(map[string]any)
			if bm["type"] == "tool-call" {
				hasCall = true
			}
		}
		if !hasCall {
			if _, ok := row["images"]; ok {
				t.Errorf("无 tool-call 的条目不应带 images: %v", row["images"])
			}
			continue
		}
		withCall = true
		imgs, _ := row["images"].([]any)
		if len(imgs) != 1 {
			t.Fatalf("assistant tool-call 条目 images = %v, want 1", row["images"])
		}
		im := imgs[0].(map[string]any)
		if im["mediaType"] != "image/png" || im["data"] != "AAAA" {
			t.Errorf("image entry = %v", im)
		}
	}
	for _, it := range items {
		row := it.(map[string]any)
		for _, b := range row["blocks"].([]any) {
			if bm, _ := b.(map[string]any); bm["type"] == "text" {
				withText = true
			}
		}
	}
	if !withCall || !withText {
		t.Fatalf("缺少 tool-call(%v)/text(%v) 条目", withCall, withText)
	}
}
