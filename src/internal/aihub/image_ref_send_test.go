package aihub

// /session/send 带图 → 引用交给宿主（落盘用）的接线测试。
//
// 没有这条，图能发给模型但**永远不会落盘**：宿主收不到 refs。

import (
	"encoding/base64"
	"testing"

	"kite-agent/internal/llm"
)

// refCaptureAgent 记录「带引用发送」的入参。
type refCaptureAgent struct {
	*testAgent
	gotURLs []string
	gotRefs []llm.AttachmentRef
	gotText string
}

func (a *refCaptureAgent) SendPromptWithImagesAndRefs(_, text string, urls []string, refs []llm.AttachmentRef) (string, error) {
	a.gotText = text
	a.gotURLs = urls
	a.gotRefs = refs
	return "ok", nil
}

// TestSendHandsAttachmentRefsToHost 校验 send 把引用交给宿主。
func TestSendHandsAttachmentRefsToHost(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	ag := &refCaptureAgent{testAgent: &testAgent{}}
	srv.Agent = ag
	c := newTestClient(t, srv)
	c.pair()

	// 造一个 PNG（24 字节头，带 64x48 宽高）并走真实上传流程。
	payload := make([]byte, 24)
	copy(payload, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	payload[8], payload[9], payload[10], payload[11] = 0, 0, 0, 0x0d
	copy(payload[12:16], "IHDR")
	payload[16], payload[17], payload[18], payload[19] = 0, 0, 0, 64
	payload[20], payload[21], payload[22], payload[23] = 0, 0, 0, 48

	_, body := c.call("POST", "upload/begin", "", map[string]any{"name": "pic.png", "sessionId": "s1"})
	id := body["uploadId"].(string)
	idx := int64(0)
	_, body = c.call("POST", "upload/chunk", "", map[string]any{
		"uploadId": id, "index": idx, "data": base64.StdEncoding.EncodeToString(payload),
	})
	if body["ok"] != true {
		t.Fatalf("chunk = %v", body)
	}
	_, body = c.call("POST", "upload/finish", "", map[string]any{"uploadId": id})
	if body["ok"] != true {
		t.Fatalf("finish = %v", body)
	}
	// finish 回包里就该有 attachmentId 与宽高（投影要用的两样）。
	att, _ := body["attachmentId"].(string)
	if len(att) != len("sha256:")+64 {
		t.Fatalf("finish 未回 attachmentId：%v", body)
	}
	if body["width"] != float64(64) || body["height"] != float64(48) {
		t.Errorf("finish 未回宽高：%v", body)
	}

	_, body = c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1",
		"content": []any{
			map[string]any{"type": "text", "text": "能看见吗"},
			map[string]any{"type": "image", "uploadId": id, "mediaType": "image/png"},
		},
	})
	if body["ok"] != true || body["accepted"] != true {
		t.Fatalf("send = %v", body)
	}
	if len(ag.gotRefs) != 1 {
		t.Fatalf("引用没交给宿主（图不会落盘）：%v", ag.gotRefs)
	}
	ref := ag.gotRefs[0]
	if ref.AttachmentID != att {
		t.Errorf("attachmentId = %q, want %q", ref.AttachmentID, att)
	}
	if ref.MediaType != "image/png" {
		t.Errorf("mediaType = %q", ref.MediaType)
	}
	if ref.Width != 64 || ref.Height != 48 {
		t.Errorf("宽高没带进引用：%+v", ref)
	}
	if len(ag.gotURLs) != 1 || len(ag.gotURLs[0]) < len("data:image/png;base64,") {
		t.Errorf("给模型的 data URL 不该丢：%v", ag.gotURLs)
	}
}

// TestParseImagePartsKeepsBothSides 直接校验解析函数两份产出顺序一致。
func TestParseImagePartsKeepsBothSides(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()
	payload := []byte("plain bytes")
	_, body := c.call("POST", "upload/begin", "", map[string]any{"name": "x.png", "sessionId": "s1"})
	id := body["uploadId"].(string)
	idx := int64(0)
	_, _ = c.call("POST", "upload/chunk", "", map[string]any{
		"uploadId": id, "index": idx, "data": base64.StdEncoding.EncodeToString(payload),
	})
	_, _ = c.call("POST", "upload/finish", "", map[string]any{"uploadId": id})

	urls, refs := srv.parseImageParts(map[string]any{"content": []any{
		map[string]any{"type": "text", "text": "看"},
		map[string]any{"type": "image", "uploadId": id, "mediaType": "image/png"},
		// 客户端直接塞 base64 的块：没有引用，只能内联
		map[string]any{"type": "image", "data": "AAAA", "mimeType": "image/jpeg"},
	}})
	if len(urls) != 2 {
		t.Fatalf("data URL 应有 2 条：%v", urls)
	}
	// 只有带 uploadId 的那块有引用。
	if len(refs) != 1 || refs[0].AttachmentID == "" {
		t.Fatalf("引用应只有 1 条：%+v", refs)
	}
}
