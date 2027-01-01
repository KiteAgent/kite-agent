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

// ── /session/attachment 的 DSH 同形（POST {sessionId, attachmentId}）──────

// pngHeader 造一个最小可识别的 PNG 头（24 字节：签名 + IHDR 宽高）。
func pngHeader(w, h uint32) []byte {
	b := make([]byte, 24)
	copy(b, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	b[8], b[9], b[10], b[11] = 0, 0, 0, 0x0d
	copy(b[12:16], "IHDR")
	b[16], b[17], b[18], b[19] = byte(w>>24), byte(w>>16), byte(w>>8), byte(w)
	b[20], b[21], b[22], b[23] = byte(h>>24), byte(h>>16), byte(h>>8), byte(h)
	return b
}

// uploadFixture 走真实 begin→chunk→finish，回 finish 的回包。
func uploadFixture(t *testing.T, c *testClient, sessionID, name string, payload []byte) map[string]any {
	t.Helper()
	_, body := c.call("POST", "upload/begin", "", map[string]any{"name": name, "sessionId": sessionID})
	if body["ok"] != true {
		t.Fatalf("begin = %v", body)
	}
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
	return body
}

func TestAttachmentDSHShape(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	payload := pngHeader(64, 48)
	fin := uploadFixture(t, c, "s1", "pic.png", payload)
	att, _ := fin["attachmentId"].(string)
	if !strings.HasPrefix(att, "sha256:") || len(att) != len("sha256:")+64 {
		t.Fatalf("finish 未返回 DSH 同形 attachmentId: %v", fin)
	}

	// POST 按 attachmentId 取字节：data 是裸 base64（不带 data: 前缀）
	status, body := c.call("POST", "session/attachment", "", map[string]any{"sessionId": "s1", "attachmentId": att})
	if status != 200 || body["ok"] != true {
		t.Fatalf("attachment = %d %v", status, body)
	}
	if body["mediaType"] != "image/png" || body["name"] != "pic.png" {
		t.Errorf("mediaType/name = %v / %v", body["mediaType"], body["name"])
	}
	got, _ := body["data"].(string)
	if strings.HasPrefix(got, "data:") {
		t.Errorf("data 不应带 data: 前缀: %.20s", got)
	}
	decoded, err := base64.StdEncoding.DecodeString(got)
	if err != nil || string(decoded) != string(payload) {
		t.Errorf("字节不一致: %v", err)
	}

	// 同一个附件也收 uploadId 形态（我们 begin 发的编号）
	if _, b := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": fin["uploadId"],
	}); b["ok"] != true {
		t.Errorf("按 uploadId 取字节失败: %v", b)
	}

	// dims:true 只回宽高，不回字节
	_, body = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": att, "dims": true,
	})
	if body["ok"] != true || body["width"] != float64(64) || body["height"] != float64(48) {
		t.Fatalf("dims = %v", body)
	}
	if _, leaked := body["data"]; leaked {
		t.Error("dims:true 不应回 data（省流量）")
	}

	// GET 旧路径行为不变
	_, body = c.call("GET", "session/attachment", "uploadId="+fin["uploadId"].(string), nil)
	if body["ok"] != true {
		t.Fatalf("旧 GET 路径坏了: %v", body)
	}
	if body["uploadId"] != fin["uploadId"] || body["bytes"] != float64(len(payload)) {
		t.Errorf("旧 GET 字段变了: %v", body)
	}
}

func TestAttachmentCrossSessionRejected(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	fin := uploadFixture(t, c, "s1", "secret.png", pngHeader(10, 10))
	att := fin["attachmentId"].(string)

	status, body := c.call("POST", "session/attachment", "", map[string]any{"sessionId": "s2", "attachmentId": att})
	if status != 404 {
		t.Fatalf("跨会话应 404，实得 %d", status)
	}
	errObj, _ := body["error"].(map[string]any)
	if body["ok"] != false || errObj["code"] != "not-found" || errObj["message"] != "附件已不可读" {
		t.Fatalf("跨会话错误形状不对: %v", body)
	}
	if _, leaked := body["data"]; leaked {
		t.Error("跨会话不应回字节")
	}

	// 批量那档同样不能跨会话
	_, body = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s2", "attachmentIds": []any{att},
	})
	dims, _ := body["dims"].(map[string]any)
	if body["ok"] != true || len(dims) != 0 {
		t.Fatalf("批量跨会话应回空 dims: %v", body)
	}

	// 归属正确的会话照常取到
	if _, b := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": att,
	}); b["ok"] != true {
		t.Errorf("归属会话取不到: %v", b)
	}
}

func TestAttachmentErrorShapes(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	// 缺参
	status, body := c.call("POST", "session/attachment", "", map[string]any{"attachmentId": "x"})
	errObj, _ := body["error"].(map[string]any)
	if status != 400 || errObj["code"] != "bad-request" {
		t.Fatalf("缺 sessionId 应 400 bad-request: %d %v", status, body)
	}
	// 不存在的 id：404 + DSH 同形错误
	status, body = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": "sha256:" + strings.Repeat("0", 64),
	})
	errObj, _ = body["error"].(map[string]any)
	if status != 404 || errObj["code"] != "not-found" || errObj["message"] != "附件已不可读" {
		t.Fatalf("未知 id 错误形状不对: %d %v", status, body)
	}
	// 形状非法的 id：不当成路径片段
	if status, _ = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": "../../etc/passwd",
	}); status != 404 {
		t.Errorf("非法 id 应 404，实得 %d", status)
	}
	// raw:true 用真实附件：按普通 JSON 返回（见 dshAttachment 的注释）。
	real := uploadFixture(t, c, "s1", "raw.png", pngHeader(8, 8))
	status, body = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": real["attachmentId"], "raw": true,
	})
	if status != 200 || body["ok"] != true {
		t.Fatalf("raw:true 应回 200 普通 JSON: %d %v", status, body)
	}
	if _, leaked := body["error"]; leaked {
		t.Errorf("raw:true 不该报错：%v", body["error"])
	}
	// 未知 id + raw:true：先解析引用，仍然 404（顺序与 DSH 一致）
	if status, _ = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": "sha256:" + strings.Repeat("0", 64), "raw": true,
	}); status != 404 {
		t.Errorf("未知 id + raw 应先 404，实得 %d", status)
	}
	// 非图片量不出宽高 → 404 no-dims
	fin := uploadFixture(t, c, "s1", "note.txt", []byte("not an image"))
	status, body = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": fin["attachmentId"], "dims": true,
	})
	errObj, _ = body["error"].(map[string]any)
	if status != 404 || errObj["code"] != "no-dims" {
		t.Fatalf("非图片 dims 应 404 no-dims: %d %v", status, body)
	}
	// 同一个非图片取字节仍然正常
	if _, b := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": fin["attachmentId"],
	}); b["ok"] != true {
		t.Errorf("非图片取字节失败: %v", b)
	}
}

func TestAttachmentDimsBatch(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	a := uploadFixture(t, c, "s1", "a.png", pngHeader(31, 17))
	b := uploadFixture(t, c, "s1", "b.png", pngHeader(200, 100))
	_, body := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId":     "s1",
		"attachmentIds": []any{a["attachmentId"], b["attachmentId"], "sha256:" + strings.Repeat("f", 64)},
	})
	dims, _ := body["dims"].(map[string]any)
	if body["ok"] != true || len(dims) != 2 {
		t.Fatalf("批量宽高 = %v", body)
	}
	attA, _ := a["attachmentId"].(string)
	first, _ := dims[attA].(map[string]any)
	if first["width"] != float64(31) || first["height"] != float64(17) {
		t.Errorf("a 的宽高 = %v", first)
	}
	// 批量不夹带字节
	if _, leaked := body["data"]; leaked {
		t.Error("批量不应回 data")
	}

	// 空数组 / 缺 sessionId → 400
	if status, bd := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentIds": []any{},
	}); status != 400 || bd["ok"] != false {
		t.Errorf("空批量应 400: %d %v", status, bd)
	}
}

// 内容完全相同的图在两个会话各传一次：共享内容哈希，但不能互相串。
func TestAttachmentSameContentTwoSessions(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	shared := pngHeader(12, 34)
	one := uploadFixture(t, c, "s1", "same.png", shared)
	two := uploadFixture(t, c, "s2", "same.png", shared)
	if one["attachmentId"] != two["attachmentId"] {
		t.Fatalf("相同内容应得同一 attachmentId: %v vs %v", one["attachmentId"], two["attachmentId"])
	}
	for _, sessionID := range []string{"s1", "s2"} {
		status, body := c.call("POST", "session/attachment", "", map[string]any{
			"sessionId": sessionID, "attachmentId": one["attachmentId"],
		})
		if status != 200 || body["ok"] != true {
			t.Fatalf("%s 取不到自己传的那份: %d %v", sessionID, status, body)
		}
	}
	// 第三方会话仍然拿不到
	if status, _ := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s3", "attachmentId": one["attachmentId"],
	}); status != 404 {
		t.Errorf("s3 应被拒，实得 %d", status)
	}
}

// 同名不同内容的两个会话：按 attachmentId 各取各的，不串。
func TestAttachmentSameNameDifferentSessions(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Uploads = NewUploadStore(t.TempDir())
	c := newTestClient(t, srv)
	c.pair()

	left := pngHeader(1, 2)
	right := pngHeader(3, 4)
	one := uploadFixture(t, c, "s1", "photo.png", left)
	two := uploadFixture(t, c, "s2", "photo.png", right)

	_, body := c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s1", "attachmentId": one["attachmentId"],
	})
	if got, _ := base64.StdEncoding.DecodeString(body["data"].(string)); string(got) != string(left) {
		t.Error("s1 取到了别人的字节")
	}
	_, body = c.call("POST", "session/attachment", "", map[string]any{
		"sessionId": "s2", "attachmentId": two["attachmentId"],
	})
	if got, _ := base64.StdEncoding.DecodeString(body["data"].(string)); string(got) != string(right) {
		t.Error("s2 取到了别人的字节")
	}
}

func TestImageSizeOf(t *testing.T) {
	if w, h, ok := imageSizeOf(pngHeader(640, 480)); !ok || w != 640 || h != 480 {
		t.Errorf("png = %d x %d ok=%v", w, h, ok)
	}
	gif := make([]byte, 10)
	copy(gif, "GIF89a")
	gif[6], gif[7], gif[8], gif[9] = 0x2c, 0x01, 0xf0, 0x00 // 300 x 240
	if w, h, ok := imageSizeOf(gif); !ok || w != 300 || h != 240 {
		t.Errorf("gif = %d x %d ok=%v", w, h, ok)
	}
	// WebP VP8X：宽高各 -1 存在 24/27 偏移
	webp := make([]byte, 30)
	copy(webp, "RIFF")
	copy(webp[8:12], "WEBP")
	copy(webp[12:16], "VP8X")
	webp[24], webp[25], webp[26] = 0xff, 0x00, 0x00 // 256
	webp[27], webp[28], webp[29] = 0x7f, 0x00, 0x00 // 128
	if w, h, ok := imageSizeOf(webp); !ok || w != 256 || h != 128 {
		t.Errorf("webp vp8x = %d x %d ok=%v", w, h, ok)
	}
	// 认不出来的返回 false
	if _, _, ok := imageSizeOf([]byte("not an image at all")); ok {
		t.Error("非图片不该量出宽高")
	}
	if _, _, ok := imageSizeOf(nil); ok {
		t.Error("空输入不该量出宽高")
	}

	// JPEG：SOF0 是 200x100，带 EXIF 朝向 6 时宽高对调
	jpeg := func(orientation int) []byte {
		var b []byte
		b = append(b, 0xff, 0xd8) // SOI
		if orientation > 0 {
			payload := []byte("Exif\x00\x00")
			tiff := []byte{'M', 'M', 0x00, 0x2a, 0x00, 0x00, 0x00, 0x08,
				0x00, 0x01, // IFD 条目数
				0x01, 0x12, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01, byte(orientation >> 8), byte(orientation), 0x00, 0x00,
				0x00, 0x00, 0x00, 0x00} // next IFD
			payload = append(payload, tiff...)
			b = append(b, 0xff, 0xe1, byte((len(payload)+2)>>8), byte(len(payload)+2))
			b = append(b, payload...)
		}
		b = append(b, 0xff, 0xc0, 0x00, 0x11, 0x08, 0x00, 0x64, 0x00, 0xc8, 0x03,
			0x01, 0x11, 0x00, 0x02, 0x11, 0x01, 0x03, 0x11, 0x01)
		b = append(b, 0xff, 0xd9)
		return b
	}
	if w, h, ok := imageSizeOf(jpeg(0)); !ok || w != 200 || h != 100 {
		t.Errorf("jpeg 无朝向 = %d x %d ok=%v", w, h, ok)
	}
	if w, h, ok := imageSizeOf(jpeg(6)); !ok || w != 100 || h != 200 {
		t.Errorf("jpeg 朝向 6 应交换宽高，实得 %d x %d ok=%v", w, h, ok)
	}
}
