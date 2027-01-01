package main

// user/message 必须带图片块（真机「发图卡死」的修复验收）。
//
// 依据：DSH 的 content 部件类型是 ImageAttachmentRef
// （dsh-api-session-controller/lib/typert.host.js:3442，**没有 data**），
// 插件 history-derive.js:781 靠 blocks.filter(type==='image') 投出 user 的 item.images。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/tool"
)

// TestUserMessageEventCarriesImageBlocks 单元：事件形状。
func TestUserMessageEventCarriesImageBlocks(t *testing.T) {
	const aid = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ev := userMessageEvent("user-7", "能看见吗", 2, "mobile-x", []llm.AttachmentRef{{
		AttachmentID: aid, MediaType: "image/png", Name: "a.png", Width: 640, Height: 480, Bytes: 10553,
	}})
	content, _ := ev["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content 应有 text + image 两块，实得 %v", content)
	}
	text := content[0].(map[string]any)
	if text["type"] != "text" || text["text"] != "能看见吗" {
		t.Errorf("文本块不对：%v", text)
	}
	img := content[1].(map[string]any)
	if img["type"] != "image" {
		t.Fatalf("第二块应是 image：%v", img)
	}
	// ★ 实时帧是**嵌套**的 attachment（DSH 51887 实测形状）。
	att, _ := img["attachment"].(map[string]any)
	if att == nil {
		t.Fatalf("实时 image 块必须是嵌套 attachment：%v", img)
	}
	if att["attachmentId"] != aid || att["mediaType"] != "image/png" {
		t.Errorf("attachment 字段不对：%v", att)
	}
	if att["width"] != 640 || att["height"] != 480 {
		t.Errorf("宽高必须带上：%v", att)
	}
	if att["bytes"] != int64(10553) || att["name"] != "a.png" {
		t.Errorf("bytes/name 必须带上：%v", att)
	}
	// ★ 不带 data（DSH 实时帧也没有），也不该把 attachmentId 平铺在外层。
	if _, leaked := img["data"]; leaked {
		t.Errorf("实时 image 块不该带 data：%v", img)
	}
	if _, flat := img["attachmentId"]; flat {
		t.Errorf("实时 image 块不该有扁平 attachmentId：%v", img)
	}
	// 空文本 + 有图：不能退化成空 content。
	ev2 := userMessageEvent("user-8", "", 2, "", []llm.AttachmentRef{{AttachmentID: aid, MediaType: "image/png"}})
	if c2, _ := ev2["content"].([]any); len(c2) != 1 || c2[0].(map[string]any)["type"] != "image" {
		t.Errorf("只有图时 content 应只有一块 image：%v", ev2["content"])
	}
	// 完全没内容：兜底一条空 text，绝不能是空数组。
	ev3 := userMessageEvent("user-9", "", 3, "", nil)
	if c3, _ := ev3["content"].([]any); len(c3) == 0 {
		t.Error("content 不能是空数组")
	}
}

// TestSendPublishesImageInUserMessage 端到端：真 sendTurn → 抓 user/message 帧。
//
// 回归的是那个更严重的 bug：带图时 text 被清空，于是权威行是「空文本 + 无图」。
func TestSendPublishesImageInUserMessage(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"看见了\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()

	a := &agentAPI{cfg: &config.Config{BaseURL: model.URL, Model: "test-model", MaxSteps: 2, WorkDir: t.TempDir()},
		store: store, reg: tool.NewRegistry()}
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus
	ch, cancel := srv.Bus.Subscribe("s1")
	defer cancel()

	const aid = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	refs := []llm.AttachmentRef{{AttachmentID: aid, MediaType: "image/png", Name: "shot.png", Width: 640, Height: 480, Bytes: 10553}}
	if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "能看见吗",
		[]string{"data:image/png;base64,iVBORw0KGgo="}, refs); err != nil {
		t.Fatalf("sendTurn: %v", err)
	}

	var userMsg map[string]any
	deadline := time.After(3 * time.Second)
	for userMsg == nil {
		select {
		case raw := <-ch:
			var frame struct {
				Event map[string]any `json:"event"`
			}
			if err := json.Unmarshal(raw, &frame); err != nil || frame.Event == nil {
				continue
			}
			if frame.Event["type"] == "user/message" {
				if d, ok := frame.Event["data"].(map[string]any); ok {
					userMsg = d
				}
			}
		case <-deadline:
			t.Fatal("没收到 user/message 事件")
		}
	}

	content, _ := userMsg["content"].([]any)
	var gotText string
	var gotImg map[string]any
	for _, raw := range content {
		part, _ := raw.(map[string]any)
		switch part["type"] {
		case "text":
			gotText, _ = part["text"].(string)
		case "image":
			gotImg = part
		}
	}
	// ★ 核心回归：带图消息的权威行必须**同时**有原文与图片块。
	if gotText != "能看见吗" {
		t.Errorf("user/message 的文本丢了（带图时 text 被清空的老 bug）：%q", gotText)
	}
	if gotImg == nil {
		t.Fatalf("user/message 没有 image 块（App 拿不到图，只能靠本地乐观行）：%v", content)
	}
	att, _ := gotImg["attachment"].(map[string]any)
	if att == nil {
		t.Fatalf("实时 image 块必须是嵌套 attachment：%v", gotImg)
	}
	if att["attachmentId"] != aid {
		t.Errorf("attachmentId = %v", att["attachmentId"])
	}
	// 帧过了 JSON：数字是 float64。
	if att["width"] != float64(640) || att["height"] != float64(480) {
		t.Errorf("宽高没带上：%v", att)
	}
	// 实时帧**不带** data（对齐 DSH 实时形状）。
	if _, leaked := gotImg["data"]; leaked {
		t.Errorf("实时 image 块不该带 data：%v", gotImg)
	}
	// 投递身份仍然要在（App 靠它认领乐观行）。
	src, _ := userMsg["source"].(map[string]any)
	if src["kind"] != "user" {
		t.Errorf("source.kind = %v", src["kind"])
	}
}

// TestUserMessageEventNeverInlinesData 实时帧一律不带 data（对齐 DSH）。
//
// 历史投影那边是「有 attachmentId 就不给 data」的互斥口径（DSH
// history-derive.js:791），实时帧则根本不含 data —— 两处都不该把 base64 塞进流。
func TestUserMessageEventNeverInlinesData(t *testing.T) {
	const aid = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	refs := []llm.AttachmentRef{{AttachmentID: aid, MediaType: "image/png", Width: 10, Height: 20}}
	ev := userMessageEvent("user-1", "看", 1, "", refs)
	img := ev["content"].([]any)[1].(map[string]any)
	if _, leaked := img["data"]; leaked {
		t.Errorf("实时 image 块不应内联 data：%v", img)
	}
	att, _ := img["attachment"].(map[string]any)
	if att == nil || att["attachmentId"] != aid {
		t.Errorf("应保留嵌套 attachment 引用：%v", img)
	}
}
