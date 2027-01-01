package llm

// 图片引用的 wire 回归（2027-01 图片落盘改造）。
//
// 落盘只存引用（AttachmentRef），但**发给模型的请求体一个字都不能变**：
// wire.go 是显式读 m.Images 拼 parts 的，引用不该出现在线上。

import (
	"encoding/json"
	"strings"
	"testing"
)

// captureChat 构造**发给模型的请求体**（与 client.go:110 同一入口 toWire + 同一序列化），
// 返回解析后的 JSON。
//
// 为什么不走 Client.Chat：那次调用内部有 ~15s 的超时路径（假端点不是 SSE 流），
// 用它做断言每个用例要白等 15 秒。这里断言的正是请求体本身。
func captureChat(t *testing.T, msgs []Message) map[string]any {
	t.Helper()
	body, err := json.Marshal(wireRequest{Messages: toWire(msgs)})
	if err != nil {
		t.Fatalf("序列化请求体失败: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("请求体不是 JSON: %v", err)
	}
	return parsed
}

// TestWireImageURLUnchanged 断言带图消息的 image_url 部分与改造前一致。
func TestWireImageURLUnchanged(t *testing.T) {
	const dataURL = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
	req := captureChat(t, []Message{
		{Role: RoleUser, Content: "看这张", Images: []string{dataURL}},
	})
	msgs, _ := req["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages = %v", req["messages"])
	}
	m, _ := msgs[0].(map[string]any)
	parts, ok := m["content"].([]any)
	if !ok {
		t.Fatalf("带图时 content 必须是 parts 数组，实得 %T", m["content"])
	}
	if len(parts) != 2 {
		t.Fatalf("parts 应有 text + image_url 两块，实得 %d: %v", len(parts), parts)
	}
	text, _ := parts[0].(map[string]any)
	if text["type"] != "text" || text["text"] != "看这张" {
		t.Errorf("text 块不对: %v", text)
	}
	img, _ := parts[1].(map[string]any)
	if img["type"] != "image_url" {
		t.Errorf("第二块应是 image_url: %v", img)
	}
	imageURL, _ := img["image_url"].(map[string]any)
	// ★ 线上要的是**完整 data URL**（不是裸 base64）—— 与改造前一致。
	if imageURL["url"] != dataURL {
		t.Errorf("image_url.url = %v, want 完整 data URL", imageURL["url"])
	}
}

// TestWireAttachmentRefNotInRequest 断言引用字段不进线上请求体。
//
// 这是「落盘存引用」与「发给模型」两条路互不干扰的证明：会话文件里的
// attachments 只服务历史回看，不能污染 wire。
func TestWireAttachmentRefNotInRequest(t *testing.T) {
	req := captureChat(t, []Message{{
		Role:    RoleUser,
		Content: "看这张",
		Images:  []string{"data:image/jpeg;base64,AAAA"},
		Attachments: []AttachmentRef{{
			AttachmentID: "sha256:" + strings.Repeat("a", 64),
			MediaType:    "image/jpeg", Name: "a.jpg", Width: 10, Height: 20, Bytes: 3,
		}},
	}})
	raw, _ := json.Marshal(req)
	for _, banned := range []string{"attachments", "attachmentId", "sha256:"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("引用字段 %q 泄漏进了 wire 请求体：%s", banned, raw)
		}
	}
	// image_url 仍然在
	if !strings.Contains(string(raw), "image_url") {
		t.Errorf("image_url 丢了：%s", raw)
	}
}

// TestWireImagesStillExcludedFromJSON 兜底：Message 直接序列化时图片字节不落盘。
func TestWireImagesStillExcludedFromJSON(t *testing.T) {
	raw, err := json.Marshal(Message{
		Role: RoleUser, Content: "x",
		Images: []string{"data:image/png;base64,AAAA"},
		Attachments: []AttachmentRef{{
			AttachmentID: "sha256:" + strings.Repeat("b", 64), MediaType: "image/png", Width: 1, Height: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "iVBOR") || strings.Contains(string(raw), "AAAA") {
		t.Errorf("Images 不该被序列化进会话文件：%s", raw)
	}
	if !strings.Contains(string(raw), "attachments") || !strings.Contains(string(raw), "sha256:") {
		t.Errorf("Attachments 必须落盘：%s", raw)
	}
}
