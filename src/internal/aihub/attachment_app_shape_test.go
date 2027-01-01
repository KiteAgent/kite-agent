package aihub

// App 真实请求形态的回归（2027-01 真机「图片接收失败」）。
//
// 反编译证据（app.js）：
//   - `sessionAttachmentTarget`（939255）构造 `{sessionId, attachmentId, raw: true}`
//     —— **每次都带 raw:true**；
//   - `sessionAttachment` 里另有一条回退请求（939163 起），body 只有
//     `{sessionId, attachmentId}`。
//   两条路都按 `{mediaType, data, name}` 解析响应。我们以前对 raw:true 一律 400
//   `e2ee-required`，等于把两条路一起堵死 → App 显示「图片接收失败」。

import (
	"encoding/base64"
	"testing"
)

// uploadTinyPNG 走真实上传，回 attachmentId。
func uploadTinyPNG(t *testing.T, c *testClient) string {
	t.Helper()
	_, body := c.call("POST", "upload/begin", "", map[string]any{"name": "shot.png", "sessionId": "s1"})
	id := body["uploadId"].(string)
	idx := int64(0)
	_, body = c.call("POST", "upload/chunk", "", map[string]any{
		"uploadId": id, "index": idx, "data": base64.StdEncoding.EncodeToString(pngHeader(217, 121)),
	})
	if body["ok"] != true {
		t.Fatalf("chunk = %v", body)
	}
	_, body = c.call("POST", "upload/finish", "", map[string]any{"uploadId": id})
	if body["ok"] != true {
		t.Fatalf("finish = %v", body)
	}
	att, _ := body["attachmentId"].(string)
	if att == "" {
		t.Fatalf("finish 没回 attachmentId: %v", body)
	}
	return att
}

// TestAttachmentAppShapeWithRaw 是这次修复的核心：App 的 `{sessionId, attachmentId, raw:true}`
// 必须拿到字节，而不是 400。
func TestAttachmentAppShapeWithRaw(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()
	att := uploadTinyPNG(t, c)

	status, body := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": att, "raw": true,
	})
	if status != 200 || body["ok"] != true {
		t.Fatalf("App 的 raw:true 请求应成功：%d %v", status, body)
	}
	if body["mediaType"] != "image/png" {
		t.Errorf("mediaType = %v", body["mediaType"])
	}
	raw, _ := body["data"].(string)
	if raw == "" {
		t.Fatal("没回字节")
	}
	// 裸 base64（App 自己拼 data: 前缀）。
	if len(raw) > 0 && raw[:5] == "data:" {
		t.Errorf("data 不该是 data URL：%.20s", raw)
	}
	if _, err := base64.StdEncoding.DecodeString(raw); err != nil {
		t.Errorf("data 不是合法 base64: %v", err)
	}
}

// TestAttachmentAppShapeFallbackNoRaw 覆盖 App 的回退形态：不带 raw 也要成功。
func TestAttachmentAppShapeFallbackNoRaw(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()
	att := uploadTinyPNG(t, c)

	for _, body := range []map[string]any{
		{"sessionId": "s1", "attachmentId": att},
		{"sessionId": "s1", "attachmentId": att, "raw": false},
		{"sessionId": "s1", "attachmentId": att, "dims": false},
	} {
		status, resp := c.call("POST", "session/attachment", "", body)
		if status != 200 || resp["ok"] != true {
			t.Errorf("body=%v → %d %v", body, status, resp)
		}
	}
}

// TestAttachmentCrossSessionStillRejected 确认放宽 raw 没有顺带放宽归属校验。
func TestAttachmentCrossSessionStillRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()
	att := uploadTinyPNG(t, c)

	for _, raw := range []bool{false, true} {
		status, body := c.call("POST", "session/attachment", "", map[string]any{
			"sessionId": "别的会话", "attachmentId": att, "raw": raw,
		})
		if status != 404 {
			t.Errorf("raw=%v 跨会话应 404，实得 %d %v", raw, status, body)
		}
	}
}
