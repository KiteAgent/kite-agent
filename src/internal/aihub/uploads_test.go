package aihub

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUploadStoreFlow(t *testing.T) {
	st := NewUploadStore(t.TempDir())
	body, err := st.Begin("../evil/a.png", "s1", 0)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	id := body["uploadId"].(string)
	if body["chunkSize"] != uploadChunkBytes || body["maxChunkSize"] != uploadMaxChunkBytes {
		t.Errorf("begin resp = %v", body)
	}
	// 名字去路径（只留文件名）
	st.mu.Lock()
	name := st.jobs[id].Name
	st.mu.Unlock()
	if name != "a.png" {
		t.Errorf("name = %q, want a.png", name)
	}
	data := []byte("hello-upload-image-bytes-0123456789")
	mid := len(data) / 2
	idx0, idx1 := int64(0), int64(1)
	if _, _, err := st.Chunk(id, &idx0, nil, base64.StdEncoding.EncodeToString(data[:mid])); err != nil {
		t.Fatalf("chunk0: %v", err)
	}
	// 重复 index=0 幂等，不重复写
	if _, got, err := st.Chunk(id, &idx0, nil, base64.StdEncoding.EncodeToString(data[:mid])); err != nil || got != int64(mid) {
		t.Fatalf("repeat chunk should be idempotent: got=%d err=%v", got, err)
	}
	// 跳号 409
	idx2 := int64(2)
	if _, _, err := st.Chunk(id, &idx2, nil, "AA=="); err == nil || !strings.Contains(err.Error(), "期望分片") {
		t.Fatalf("out-of-order 应报错，实得 %v", err)
	}
	if _, _, err := st.Chunk(id, &idx1, nil, base64.StdEncoding.EncodeToString(data[mid:])); err != nil {
		t.Fatalf("chunk1: %v", err)
	}
	// 非法 base64
	if _, _, err := st.Chunk(id, &idx2, nil, "!!!"); err == nil {
		t.Error("bad base64 应拒绝")
	}
	resp, err := st.Finish(id)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	path := resp["path"].(string)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读完文件失败: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("合并内容不一致: %q", got)
	}
	if resp["bytes"] != int64(len(data)) {
		t.Errorf("bytes = %v, want %d", resp["bytes"], len(data))
	}
	// 同 uploadId 重放 finish → 同一结果
	again, err := st.Finish(id)
	if err != nil || again["path"] != path {
		t.Fatalf("finish replay = %v, %v", again, err)
	}
	// Resolve（session/send 内联用）
	d, ok := st.Resolve(id)
	if !ok || d.Name != "a.png" || d.MediaType != "image/png" {
		t.Errorf("Resolve = %+v, %v", d, ok)
	}
	// abort 已完成 → 仍 ok，不删成品
	st.Abort(id)
	if _, err := os.Stat(path); err != nil {
		t.Error("abort 已完成上传不应删成品")
	}
	// abort 未完成 → 暂存消失
	b2, _ := st.Begin("b.bin", "", 0)
	id2 := b2["uploadId"].(string)
	st.Abort(id2)
	if _, err := os.Stat(st.partPath(id2)); !os.IsNotExist(err) {
		t.Error("abort 应删除暂存文件")
	}
	// 未知 uploadId
	z := int64(0)
	if _, _, err := st.Chunk("nope", &z, nil, "AA=="); err == nil {
		t.Error("未知 uploadId 应拒绝")
	}
	if _, err := st.Finish("nope"); err == nil {
		t.Error("未知 Finis 应拒绝")
	}
}

// TestUploadStoreOffsetAndLimits：offset 幂等写入 + 分片过大/超总量拒绝。
func TestUploadStoreOffsetAndLimits(t *testing.T) {
	st := NewUploadStore(t.TempDir())
	body, _ := st.Begin("c.bin", "", 0)
	id := body["uploadId"].(string)
	data := []byte("abcdefghij")
	off := int64(0)
	if _, _, err := st.Chunk(id, nil, &off, base64.StdEncoding.EncodeToString(data[:4])); err != nil {
		t.Fatal(err)
	}
	// 重复同一偏移（整片已收）幂等
	if _, got, err := st.Chunk(id, nil, &off, base64.StdEncoding.EncodeToString(data[:4])); err != nil || got != 4 {
		t.Fatalf("offset repeat: got=%d err=%v", got, err)
	}
	// 重叠片：只追加尾巴
	off2 := int64(2)
	if _, got, err := st.Chunk(id, nil, &off2, base64.StdEncoding.EncodeToString(data[2:6])); err != nil || got != 6 {
		t.Fatalf("overlap: got=%d err=%v", got, err)
	}
	// 跳偏移 409
	off9 := int64(9)
	if _, _, err := st.Chunk(id, nil, &off9, "AA=="); err == nil {
		t.Error("offset 跳号应拒绝")
	}
	// 分片过大
	huge := base64.StdEncoding.EncodeToString(make([]byte, uploadMaxChunkBytes+1))
	off6 := int64(6)
	if _, _, err := st.Chunk(id, nil, &off6, huge); err == nil {
		t.Error("分片过大应拒绝")
	}
	// finish 合并出 abcdefghij? 已收 6 字节（"abcdef"）
	resp, err := st.Finish(id)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(resp["path"].(string))
	if string(raw) != "abcdef" {
		t.Errorf("content = %q, want abcdef", raw)
	}

	// 声明 size 且 finish 时不足 → incomplete
	body, _ = st.Begin("d.png", "", 10)
	id3 := body["uploadId"].(string)
	idx := int64(0)
	_, _, _ = st.Chunk(id3, &idx, nil, base64.StdEncoding.EncodeToString([]byte("abc")))
	if _, err := st.Finish(id3); err == nil || !strings.Contains(err.Error(), "还没收齐") {
		t.Errorf("size 不足应 incomplete: %v", err)
	}
	// begin size 超上限
	if _, err := st.Begin("e.bin", "", uploadMaxFileBytes+1); err == nil {
		t.Error("超过单文件上限应拒绝")
	}
}

// TestUploadRoutesAndInline：走 HTTP（App 路径）+ session/send 的 uploadId 内联解析。
func TestUploadRoutesAndInline(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "upload/begin", "", map[string]any{"name": "pic.png", "sessionId": "s1"})
	if body["ok"] != true {
		t.Fatalf("begin = %v", body)
	}
	id := body["uploadId"].(string)
	payload := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	idx := int64(0)
	_, body = c.call("POST", "upload/chunk", "", map[string]any{
		"uploadId": id, "index": idx, "data": base64.StdEncoding.EncodeToString(payload),
	})
	if got, _ := toInt64(body["receivedBytes"]); body["ok"] != true || got != int64(len(payload)) {
		t.Fatalf("chunk = %v", body)
	}
	_, body = c.call("POST", "upload/finish", "", map[string]any{"uploadId": id})
	if got, _ := toInt64(body["bytes"]); body["ok"] != true || got != int64(len(payload)) {
		t.Fatalf("finish = %v", body)
	}
	// session/attachment 取回字节
	_, body = c.call("GET", "session/attachment", "uploadId="+id, nil)
	if body["ok"] != true {
		t.Fatalf("attachment = %v", body)
	}
	decoded, _ := base64.StdEncoding.DecodeString(body["data"].(string))
	if string(decoded) != string(payload) {
		t.Errorf("attachment bytes mismatch")
	}
	// session/send 的 content image block 带 uploadId → parseAttachments 内联成 data URL
	imgs := srv.parseAttachments(map[string]any{"content": []any{
		map[string]any{"type": "image", "uploadId": id, "mediaType": "image/png"},
	}})
	if len(imgs) != 1 || !strings.HasPrefix(imgs[0], "data:image/png;base64,") {
		t.Fatalf("parseAttachments(uploadId) = %v", imgs)
	}
	// 未知 uploadId：begin 拒绝缺 name、chunk 未知 404-ish、finish 未知
	if _, b := c.call("POST", "upload/begin", "", map[string]any{}); b["ok"] != false {
		t.Errorf("begin without name should fail: %v", b)
	}
	_, b := c.call("POST", "upload/finish", "", map[string]any{"uploadId": "missing"})
	if b["ok"] != false {
		t.Errorf("finish unknown should fail: %v", b)
	}
	if e, _ := b["error"].(map[string]any); e["code"] != "unknown-upload" {
		t.Errorf("finish unknown code = %v", e["code"])
	}
	_ = json.Marshal
}

type captureImageAgent struct {
	*testAgent
	got chan []string
}

func (a *captureImageAgent) SendPromptWithImages(id, text string, images []string) (string, error) {
	a.got <- images
	return a.SendPrompt(id, text)
}

func TestUploadSendWithImageBlock(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	agent := &captureImageAgent{testAgent: &testAgent{}, got: make(chan []string, 1)}
	srv.Agent = agent
	c := newTestClient(t, srv)
	c.pair()
	_, body := c.call("POST", "upload/begin", "", map[string]any{"name": "pic.png", "sessionId": "s1"})
	if body["ok"] != true {
		t.Fatalf("begin = %v", body)
	}
	id := body["uploadId"].(string)
	payload := []byte("\x89PNG\r\n\x1a\nactual-png-fixture")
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
	_, body = c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1",
		"content": []any{
			map[string]any{"type": "text", "text": "请看一下"},
			map[string]any{"type": "image", "uploadId": id, "mediaType": "image/png"},
		},
	})
	if body["ok"] != true || body["accepted"] != true {
		t.Fatalf("send = %v", body)
	}
	select {
	case images := <-agent.got:
		if len(images) != 1 || !strings.HasPrefix(images[0], "data:image/png;base64,") {
			t.Fatalf("send received images = %d", len(images))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session/send did not deliver image")
	}
}
