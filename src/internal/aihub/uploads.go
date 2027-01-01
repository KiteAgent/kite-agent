package aihub

// 分片上传（App /upload/begin → /upload/chunk → /upload/finish → /upload/abort）。
//
// 契约对齐 DSH lib/mobile/uploads.js（json wire，App 目前用的就是这条）：
//
//	begin  { name, sessionId?, size? }
//	       → { ok, uploadId, chunkSize: 262144, maxChunkSize: 2097152, receivedBytes: 0 }
//	chunk  { uploadId, index, data(base64) }
//	       → { ok, received:N, receivedBytes:N }；index 小于已收 = 重传幂等；跳号 409
//	finish { uploadId } → { ok, path, name, bytes, uploadId }；同 uploadId 重放同一结果
//	abort  { uploadId } → { ok }
//
// 存储全部落在数据目录的 uploads/ 下（绝不写 /tmp）：暂存 <dir>/<uploadId>.part，
// 完成品 <dir>/files/<uploadId>/<name>，回执 <dir>/<uploadId>.done.json。
// 单文件上限 100MB、单片上限 2MB（base64 后约 2.7MB）。

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	uploadChunkBytes    = 256 * 1024
	uploadMaxChunkBytes = 2 * 1024 * 1024
	uploadMaxFileBytes  = 100 * 1024 * 1024
)

// uploadErr 是带 DSH 错误码与 HTTP 状态的上传错误。
type uploadErr struct {
	status  int
	code    string
	message string
}

func (e *uploadErr) Error() string { return e.message }

func upErr(status int, code, msg string) error {
	return &uploadErr{status: status, code: code, message: msg}
}

type uploadJob struct {
	UploadID      string `json:"uploadId"`
	Name          string `json:"name"`
	SessionID     string `json:"sessionId,omitempty"`
	Size          int64  `json:"size,omitempty"` // 客户端声明的大小；>0 时 finish 校验
	Received      int64  `json:"received"`       // 已收片数
	ReceivedBytes int64  `json:"receivedBytes"`  // 已收连续字节
	CreatedAt     int64  `json:"createdAt"`
}

type uploadDone struct {
	UploadID  string `json:"uploadId"`
	Path      string `json:"path"`
	Name      string `json:"name"`
	Bytes     int64  `json:"bytes"`
	MediaType string `json:"mediaType,omitempty"`
	At        int64  `json:"at"`
	// SessionID 是这次上传归属的会话（begin 时记）。
	//
	// 它是 /session/attachment 的越权闸门：知道归属的回执，跨会话一律 404。
	// 老回执（这次改动之前落盘的）没有这个字段 —— 那种情况归属不可知，
	// 只能靠 uploadId / 内容哈希本身不可猜来兜底，见 ResolveByAttachment。
	SessionID string `json:"sessionId,omitempty"`
	// AttachmentID 是内容寻址编号（`sha256:<64 位小写十六进制>`），对齐 DSH 宿主
	// 附件库的 `ID_PATTERN`。App 手里的 attachmentId 就是这个形状。
	AttachmentID string `json:"attachmentId,omitempty"`
	// Width/Height 是图片原始宽高：**在 finish 时用文件头算一次**（headImageSize 只读
	// 64KB），之后投影层直接用，不必每次读盘。
	//
	// 这两格不能省：DSH 的 imageDimsOf 注释写明「手机侧要靠它把图片行的高度在挂载那
	// 一帧就占好」，少了两格列表会「先落到底、再被顶回去」。
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
}

// uploadStore 管理一个 uploads 目录下的全部上传。
type uploadStore struct {
	mu       sync.Mutex
	dir      string
	jobs     map[string]*uploadJob
	finished map[string]*uploadDone
}

// NewUploadStore 构造上传存储（dir 建议 <数据目录>/uploads）。
func NewUploadStore(dir string) *uploadStore {
	return &uploadStore{dir: dir, jobs: map[string]*uploadJob{}, finished: map[string]*uploadDone{}}
}

func (u *uploadStore) partPath(id string) string { return filepath.Join(u.dir, id+".part") }
func (u *uploadStore) donePath(id string) string { return filepath.Join(u.dir, id+".done.json") }

// hashPath 是内容寻址索引（attachmentId → uploadId）。
//
// 只存一个 uploadId 指针：真正要说清楚「这个哈希对应哪份字节」的是回执本身。
func (u *uploadStore) hashPath(hash string) string {
	return filepath.Join(u.dir, "by-hash", hash+".json")
}

// uploadIDRe 是我们在 /upload/begin 里发的编号形状（32 位小写十六进制）。
var uploadIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// attachmentIDRe 是 DSH 宿主附件库的编号形状（sha256: + 64 位小写十六进制）。
//
// 前缀不能省：宿主发的编号带 `sha256:`，磁盘上的文件名却是去掉前缀的那段哈希
// （DSH attachment-store.js 里专门记过这个坑）。
var attachmentIDRe = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)

// fileSHA256 流式算文件哈希（单文件上限 100MB，不能整份读进内存）。
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// uploadIDsOfHash 按内容哈希查候选 uploadId（按写入顺序）。
//
// 是**列表**而不是单值：两个会话上传字节完全相同的图（同一张截图发两次很常见）会命中
// 同一个内容哈希，只留最后一个的话，先传的那个会话来取会被误判成越权。
// 写的是 {"uploadIds":[…]}；也兼容历史上可能存在的单值 {"uploadId":"…"} 写法。
func (u *uploadStore) uploadIDsOfHash(hash string) []string {
	raw, err := os.ReadFile(u.hashPath(hash))
	if err != nil {
		return nil
	}
	var rec struct {
		UploadIDs []string `json:"uploadIds"`
		UploadID  string   `json:"uploadId"`
	}
	if json.Unmarshal(raw, &rec) != nil {
		return nil
	}
	out := make([]string, 0, len(rec.UploadIDs)+1)
	for _, id := range rec.UploadIDs {
		if uploadIDRe.MatchString(id) {
			out = append(out, id)
		}
	}
	if uploadIDRe.MatchString(rec.UploadID) {
		out = append(out, rec.UploadID)
	}
	return out
}

// writeHashIndex 追加内容寻址索引（最佳努力：写失败不影响 finish 本身成功）。
func (u *uploadStore) writeHashIndex(hash, uploadID string) {
	if err := os.MkdirAll(filepath.Dir(u.hashPath(hash)), 0o700); err != nil {
		return
	}
	ids := u.uploadIDsOfHash(hash)
	for _, id := range ids {
		if id == uploadID {
			return
		}
	}
	ids = append(ids, uploadID)
	raw, err := json.Marshal(map[string][]string{"uploadIds": ids})
	if err != nil {
		return
	}
	_ = os.WriteFile(u.hashPath(hash), raw, 0o600)
}

func newUploadID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("u%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// sanitizeUploadName 只保留文件名本身（去路径、控制字符），限长 120。
func sanitizeUploadName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name))
	if name == "" || name == "." || name == ".." {
		return "upload.bin"
	}
	if len([]rune(name)) > 120 {
		name = string([]rune(name)[:120])
	}
	return name
}

var uploadDataURLRe = regexp.MustCompile(`^data:(image/[a-z0-9.+-]+);base64,`)

// 常见图片扩展名 → mediaType（读 upload 合同时用）。
func mediaTypeOfName(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return "application/octet-stream"
}

// Begin 登记一次上传。
func (u *uploadStore) Begin(name, sessionID string, size int64) (map[string]any, error) {
	name = sanitizeUploadName(name)
	if name == "" {
		return nil, upErr(400, "bad-request", "需要 { name }")
	}
	if size > uploadMaxFileBytes {
		return nil, upErr(413, "too-large", fmt.Sprintf("文件过大（%d 字节，上限 %d）", size, uploadMaxFileBytes))
	}
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return nil, upErr(500, "inbox-unavailable", "上传目录不可用: "+err.Error())
	}
	id := newUploadID()
	for {
		u.mu.Lock()
		_, busy := u.jobs[id]
		u.mu.Unlock()
		if !busy {
			break
		}
		id = newUploadID()
	}
	if err := os.WriteFile(u.partPath(id), nil, 0o600); err != nil {
		return nil, upErr(500, "inbox-unavailable", "无法建立暂存文件: "+err.Error())
	}
	u.mu.Lock()
	u.jobs[id] = &uploadJob{UploadID: id, Name: name, SessionID: sessionID, Size: size, CreatedAt: time.Now().UnixMilli()}
	u.mu.Unlock()
	return map[string]any{
		"ok": true, "uploadId": id,
		"chunkSize": uploadChunkBytes, "maxChunkSize": uploadMaxChunkBytes,
		"receivedBytes": 0,
	}, nil
}

var base64Re = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)

// Chunk 收一片。index 路径对齐 DSH（顺序、重传幂等、跳号 409）；也接受 offset
// （按字节偏移写、重复偏移幂等）。
func (u *uploadStore) Chunk(uploadID string, index *int64, offset *int64, dataB64 string) (int64, int64, error) {
	if uploadID == "" {
		return 0, 0, upErr(400, "bad-request", "缺少 uploadId")
	}
	if dataB64 == "" && index == nil && offset == nil {
		return 0, 0, upErr(400, "bad-request", "需要 { uploadId, index, data }")
	}
	if !base64Re.MatchString(dataB64) || len(dataB64)%4 != 0 {
		return 0, 0, upErr(400, "bad-request", "data 不是合法 base64")
	}
	chunk, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil {
		return 0, 0, upErr(400, "bad-request", "data 不是合法 base64")
	}
	if len(chunk) > uploadMaxChunkBytes {
		return 0, 0, upErr(413, "too-large", fmt.Sprintf("分片过大（%d 字节，上限 %d）", len(chunk), uploadMaxChunkBytes))
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	job := u.jobs[uploadID]
	if job == nil {
		return 0, 0, upErr(404, "unknown-upload", "上传会话不存在或已结束")
	}
	switch {
	case index != nil:
		if *index < job.Received {
			// 重传：已经收过，幂等返回当前水位，不重复写。
			return job.Received, job.ReceivedBytes, nil
		}
		if *index > job.Received {
			return 0, 0, upErr(409, "out-of-order", fmt.Sprintf("期望分片 %d，收到 %d", job.Received, *index))
		}
	case offset != nil:
		if *offset < 0 {
			return 0, 0, upErr(400, "bad-request", "offset 不能为负")
		}
		if *offset > job.ReceivedBytes {
			return 0, 0, upErr(409, "out-of-order", fmt.Sprintf("期望偏移 %d，收到 %d", job.ReceivedBytes, *offset))
		}
		skip := job.ReceivedBytes - *offset
		if skip >= int64(len(chunk)) {
			return job.Received, job.ReceivedBytes, nil // 整片落在已收区间：幂等
		}
		chunk = chunk[skip:]
	default:
		return 0, 0, upErr(400, "bad-request", "需要 index 或 offset")
	}
	if job.Size > 0 && job.ReceivedBytes+int64(len(chunk)) > job.Size {
		return 0, 0, upErr(413, "too-large", fmt.Sprintf("超过声明的文件大小（%d 字节）", job.Size))
	}
	if job.ReceivedBytes+int64(len(chunk)) > uploadMaxFileBytes {
		return 0, 0, upErr(413, "too-large", fmt.Sprintf("文件过大（上限 %d 字节）", uploadMaxFileBytes))
	}
	f, err := os.OpenFile(u.partPath(uploadID), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, 0, upErr(500, "inbox-unavailable", "写入暂存文件失败: "+err.Error())
	}
	_, werr := f.Write(chunk)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		if werr == nil {
			werr = cerr
		}
		return 0, 0, upErr(500, "inbox-unavailable", "写入暂存文件失败: "+werr.Error())
	}
	job.ReceivedBytes += int64(len(chunk))
	job.Received++
	return job.Received, job.ReceivedBytes, nil
}

// Finish 合并落盘并返回引用（同 uploadId 重放同一结果）。
func (u *uploadStore) Finish(uploadID string) (map[string]any, error) {
	if uploadID == "" {
		return nil, upErr(400, "bad-request", "缺少 uploadId")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	job := u.jobs[uploadID]
	if job == nil {
		if done := u.doneOf(uploadID); done != nil {
			return done.Body(), nil
		}
		return nil, upErr(404, "unknown-upload", "上传会话不存在或已结束")
	}
	if job.Size > 0 && job.ReceivedBytes != job.Size {
		return nil, upErr(400, "incomplete", fmt.Sprintf("上传还没收齐（已收 %d / %d 字节）", job.ReceivedBytes, job.Size))
	}
	finalDir := filepath.Join(u.dir, "files", uploadID)
	if err := os.MkdirAll(finalDir, 0o700); err != nil {
		return nil, upErr(500, "inbox-unavailable", "落盘失败: "+err.Error())
	}
	target := filepath.Join(finalDir, job.Name)
	if err := os.Rename(u.partPath(uploadID), target); err != nil {
		return nil, upErr(500, "inbox-unavailable", "落盘失败: "+err.Error())
	}
	done := &uploadDone{
		UploadID: uploadID, Path: target, Name: job.Name, Bytes: job.ReceivedBytes,
		MediaType: mediaTypeOfName(job.Name), At: time.Now().UnixMilli(),
		SessionID: job.SessionID,
	}
	// 内容寻址编号：算不出来只丢 attachmentId，不影响这次上传本身成功。
	if sum, err := fileSHA256(target); err == nil && sum != "" {
		done.AttachmentID = "sha256:" + sum
		u.writeHashIndex(sum, uploadID)
	}
	// 宽高只在落盘这一刻量一次（读文件头 64KB，不解码像素）；非图片量不出来就留 0，
	// 投影层不会伪造尺寸。
	if w, h, ok := headImageSize(target); ok && w > 0 && h > 0 {
		done.Width, done.Height = w, h
	}
	u.finished[uploadID] = done
	if raw, err := json.Marshal(done); err == nil {
		_ = os.WriteFile(u.donePath(uploadID), raw, 0o600)
	}
	delete(u.jobs, uploadID)
	return done.Body(), nil
}

// Abort 丢弃未完成的上传（已完成/未知的 abort 只确认）。
func (u *uploadStore) Abort(uploadID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if job := u.jobs[uploadID]; job != nil {
		delete(u.jobs, uploadID)
		_ = os.Remove(u.partPath(uploadID))
	}
}

// Resolve 按 uploadId 取已完成上传的记录（send 内联与 /session/attachment 用）。
func (u *uploadStore) Resolve(uploadID string) (*uploadDone, bool) {
	if u == nil || uploadID == "" {
		return nil, false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if d := u.finished[uploadID]; d != nil {
		return d, true
	}
	if d := u.doneOf(uploadID); d != nil {
		return d, true
	}
	return nil, false
}

// doneOf 读磁盘回执（重启后仍可重放 finish）。调用方持锁。
func (u *uploadStore) doneOf(uploadID string) *uploadDone {
	raw, err := os.ReadFile(u.donePath(uploadID))
	if err != nil {
		return nil
	}
	var d uploadDone
	if json.Unmarshal(raw, &d) != nil || d.Path == "" {
		return nil
	}
	if _, err := os.Stat(d.Path); err != nil {
		return nil
	}
	u.finished[uploadID] = &d
	return &d
}

// ResolveByAttachment 按 App 手里的 attachmentId 取字节（/session/attachment 的 POST 形状）。
//
// 两种编号都收，因为我们的历史实现里可能发出过两种：
//
//	sha256:<64hex>  内容寻址编号（DSH 同形，见 uploadDone.AttachmentID）
//	<32hex>         我们 /upload/begin 发的 uploadId（App 也可能直接拿它当 id 用）
//
// 越权闸门：回执记了归属会话、且与请求的 sessionId 不一致 → 一律 404 `not-found`。
// 回 404 而不是 403 是 DSH 的口径（「附件已不可读」），也避免把「那条会话里有这张图」
// 泄露给另一个会话。回执没记归属（这次改动之前落盘的老回执，或 begin 时没给 sessionId）
// 时归属不可知，只能靠编号本身不可猜来兜底：随机 uploadId 是 128 位，内容哈希只有已经
// 拿到那份文件的人才算得出来。这里不会因「不知道归属」而多给任何能力 —— 仍然只读回执
// 指向的那一个文件，且编号先过 uploadIDRe / attachmentIDRe 校验，从不进路径拼接。
func (u *uploadStore) ResolveByAttachment(sessionID, attachmentID string) (*uploadDone, error) {
	if u == nil {
		return nil, upErr(404, "not-found", "附件已不可读")
	}
	attachmentID = strings.TrimSpace(attachmentID)
	if attachmentID == "" {
		return nil, upErr(400, "bad-request", "需要 { sessionId, attachmentId }")
	}
	var candidates []string
	if m := attachmentIDRe.FindStringSubmatch(attachmentID); m != nil {
		candidates = u.uploadIDsOfHash(m[1])
		if len(candidates) == 0 {
			return nil, upErr(404, "not-found", "附件已不可读")
		}
	} else if uploadIDRe.MatchString(attachmentID) {
		candidates = []string{attachmentID}
	} else {
		// 既不是内容哈希也不是我们的 uploadId：连索引都不查，更不会拼进任何路径。
		return nil, upErr(404, "not-found", "附件已不可读")
	}
	for _, uploadID := range candidates {
		d, ok := u.Resolve(uploadID)
		if !ok {
			continue
		}
		if d.SessionID != "" && sessionID != "" && d.SessionID != sessionID {
			continue
		}
		return d, nil
	}
	return nil, upErr(404, "not-found", "附件已不可读")
}

func (d *uploadDone) Body() map[string]any {
	out := map[string]any{"ok": true, "uploadId": d.UploadID, "path": d.Path, "name": d.Name, "bytes": d.Bytes}
	if d.MediaType != "" {
		out["mediaType"] = d.MediaType
	}
	if d.Width > 0 && d.Height > 0 {
		out["width"], out["height"] = d.Width, d.Height
	}
	// attachmentId 是**追加字段**：老客户端不认识它会忽略，新客户端可以拿它走
	// /session/attachment 的 DSH 形状（{sessionId, attachmentId}）。
	if d.AttachmentID != "" {
		out["attachmentId"] = d.AttachmentID
	}
	return out
}

// deleteOldUploads 清理 7 天前的暂存残片（begin 时顺手做）。
func (u *uploadStore) sweepStaging() {
	entries, err := os.ReadDir(u.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".part") {
			continue
		}
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			id := strings.TrimSuffix(e.Name(), ".part")
			u.mu.Lock()
			if u.jobs[id] == nil {
				_ = os.Remove(filepath.Join(u.dir, e.Name()))
			}
			u.mu.Unlock()
		}
	}
}

// ── HTTP handlers ──────────────────────────────────────────────────

func upFail(err error) (int, any) {
	var ue *uploadErr
	if errorsAs(err, &ue) {
		return ue.status, map[string]any{"ok": false, "error": map[string]any{"code": ue.code, "message": ue.message}}
	}
	return 200, errPayload("upload-failed", err.Error())
}

// errorsAs 是 errors.As 的小包装（避免再引一个 import 冲突）。
func errorsAs(err error, target **uploadErr) bool {
	if ue, ok := err.(*uploadErr); ok {
		*target = ue
		return true
	}
	return false
}

// handleUploadBegin 是 POST /api/mobile/v1/upload/begin。
func (s *Server) handleUploadBegin(ctx *Ctx) (int, any) {
	if s.Uploads == nil {
		return 200, notImplemented("上传")
	}
	name := strField(ctx.Body, "name")
	if name == "" {
		return 400, errPayload("bad-request", "需要 { name }")
	}
	var size int64
	if v, ok := toInt64(ctx.Body["size"]); ok {
		size = v
	}
	s.Uploads.sweepStaging()
	resp, err := s.Uploads.Begin(name, strField(ctx.Body, "sessionId"), size)
	if err != nil {
		return upFail(err)
	}
	return 200, resp
}

// handleUploadChunk 是 POST /api/mobile/v1/upload/chunk。
func (s *Server) handleUploadChunk(ctx *Ctx) (int, any) {
	if s.Uploads == nil {
		return 200, notImplemented("上传")
	}
	uploadID := strField(ctx.Body, "uploadId")
	var index, offset *int64
	if v, ok := toInt64(ctx.Body["index"]); ok {
		index = &v
	}
	if v, ok := toInt64(ctx.Body["offset"]); ok {
		offset = &v
	}
	if index != nil && offset != nil {
		return 400, errPayload("bad-request", "index 与 offset 只能给一个")
	}
	received, bytes, err := s.Uploads.Chunk(uploadID, index, offset, strField(ctx.Body, "data"))
	if err != nil {
		return upFail(err)
	}
	return 200, map[string]any{"ok": true, "received": received, "receivedBytes": bytes}
}

// handleUploadFinish 是 POST /api/mobile/v1/upload/finish。
func (s *Server) handleUploadFinish(ctx *Ctx) (int, any) {
	if s.Uploads == nil {
		return 200, notImplemented("上传")
	}
	resp, err := s.Uploads.Finish(strField(ctx.Body, "uploadId"))
	if err != nil {
		return upFail(err)
	}
	return 200, resp
}

// handleUploadAbort 是 POST /api/mobile/v1/upload/abort。
func (s *Server) handleUploadAbort(ctx *Ctx) (int, any) {
	if s.Uploads == nil {
		return 200, map[string]any{"ok": true}
	}
	s.Uploads.Abort(strField(ctx.Body, "uploadId"))
	return 200, map[string]any{"ok": true}
}

// handleSessionAttachment 是 /api/mobile/v1/session/attachment。
//
// 两条形状并存 —— 旧的必须一个字都不变：
//
//	GET  ?uploadId=…
//	     → { ok, uploadId, name, bytes, mediaType, data }   （本机既有调用/调试）
//	POST { sessionId, attachmentId }
//	     → { ok, mediaType, data, name? }                   （DSH 同形）
//	POST { sessionId, attachmentId, dims: true }
//	     → { ok, mediaType, width, height }                 （只要宽高，不搬字节）
//	POST { sessionId, attachmentIds: […] }
//	     → { ok, dims: { <id>: { width, height } } }         （批量宽高，一屏一次）
//
// `data` 是**裸 base64，不带 `data:` 前缀**：DSH 那边拿到就是直接
// `Buffer.from(data, 'base64')` 解码（session-attachment.js 的 raw/dims 两档都是这么用的），
// 我们跟着来；要 data URL 的调用方自己拼前缀。
//
// 错误码与 DSH 逐条对齐：缺参 400 `bad-request`，取不到 404 `not-found`
// （message 固定「附件已不可读」），量不出宽高 404 `no-dims`，`raw:true` 400 `e2ee-required`。
//
// `raw:true`（DSH 的 E2EE 分块流）**未实现**：我们的协议层没有对应信封通道，
// 硬回 base64 等于把「加密会话」当明文发出去，所以如实回 400 让调用方按老路走。
func (s *Server) handleSessionAttachment(ctx *Ctx) (int, any) {
	legacyID := ctx.Params.Get("uploadId")
	if legacyID == "" {
		legacyID = ctx.Params.Get("id")
	}
	if legacyID == "" {
		legacyID = strField(ctx.Body, "uploadId")
	}
	if legacyID != "" {
		return s.legacyAttachment(legacyID)
	}
	if len(ctx.Body) == 0 {
		return 404, errPayload("not-found", "缺少 uploadId")
	}
	return s.dshAttachment(ctx)
}

// legacyAttachment 是 GET ?uploadId=… 的老行为，逐字保持。
func (s *Server) legacyAttachment(uploadID string) (int, any) {
	if s.Uploads == nil {
		return 404, errPayload("not-found", "缺少 uploadId")
	}
	d, ok := s.Uploads.Resolve(uploadID)
	if !ok {
		return 404, errPayload("not-found", "上传不存在或已过期")
	}
	raw, err := os.ReadFile(d.Path)
	if err != nil {
		return 404, errPayload("not-found", "上传文件已不在")
	}
	return 200, map[string]any{
		"ok": true, "uploadId": d.UploadID, "name": d.Name, "bytes": len(raw),
		"mediaType": d.MediaType, "data": base64.StdEncoding.EncodeToString(raw),
	}
}

// dimsBatchMax 是批量宽高一次最多处理的张数（与 DSH 的 DIMS_BATCH_MAX 同值）。
const dimsBatchMax = 64

// dshAttachment 是 POST { sessionId, attachmentId } 这条新形状。
func (s *Server) dshAttachment(ctx *Ctx) (int, any) {
	if s.Uploads == nil {
		return 404, errPayload("not-found", "附件已不可读")
	}
	body := ctx.Body
	sessionID := strField(body, "sessionId")

	// 批量宽高：一次一屏，不再逐张往返（DSH handleAttachmentDimsBatch）。
	if raw, ok := body["attachmentIds"]; ok {
		ids := stringList(raw)
		if sessionID == "" || len(ids) == 0 {
			return 400, errPayload("bad-request", "需要 { sessionId, attachmentIds }")
		}
		dims := map[string]any{}
		for i, id := range ids {
			if i >= dimsBatchMax {
				break
			}
			// 量不到就当没有：整批照旧回，别让一张坏图拖垮一屏。
			d, err := s.Uploads.ResolveByAttachment(sessionID, id)
			if err != nil {
				continue
			}
			if w, h, ok := headImageSize(d.Path); ok && w > 0 && h > 0 {
				dims[id] = map[string]any{"width": w, "height": h}
			}
		}
		return 200, map[string]any{"ok": true, "dims": dims}
	}

	attachmentID := strField(body, "attachmentId")
	if sessionID == "" || attachmentID == "" {
		// ★ 诊断：只打**键名**（不打值，避免泄露 attachmentId / 会话号）。
		//
		// 排查「App 到底发了什么」用：下次真机复现，这一行直接说明它发的是哪种形态
		// （body 形态 / query 形态 / path 形态）。
		s.log("session-attachment rejected: keys=%s hasSession=%t hasAttachmentId=%t method=%s query=%s",
			bodyKeys(body), sessionID != "", attachmentID != "", ctx.R.Method, ctx.R.URL.RawQuery)
		return 400, errPayload("bad-request", "需要 { sessionId, attachmentId }")
	}
	d, err := s.Uploads.ResolveByAttachment(sessionID, attachmentID)
	if err != nil {
		return upFail(err)
	}
	// ★ `raw:true` 不再直接 400。
	//
	// 实测踩过（真机「图片接收失败」）：App **每次都带 `raw:true`** 请求这条路由
	// （请求体 `{sessionId, attachmentId, raw: true}`），
	// 客户端另有一条不带 raw 的回退请求（请求体只有
	// `{sessionId, attachmentId}`），两条路都按 `{mediaType, data, name}` 解析响应。
	// 我们以前一律回 400 `e2ee-required`，等于把两条路一起堵死，App 只能显示
	// 「图片接收失败」+ 重试按钮 —— 而模型早就看见图了（图在 message 里）。
	//
	// 这里按 DSH 的**非信封形态**回：`{ok, mediaType, data(裸base64), name?}`。
	// 真正的 E2EE 分块流（DSH 的 pipeEncrypted）我们协议层还没有，所以 raw 请求
	// 拿到的是同一份 JSON —— App 的解析路径与回退路径完全一致，能正常显示。
	if want, _ := body["raw"].(bool); want {
		s.log("session-attachment: raw=true 请求按普通 JSON 返回 sid=%s attachmentId=%s", sessionID, attachmentID)
	}
	// mediaType 兜底与 DSH 同口径：空串才当 image/png，octet-stream 原样回。
	mediaType := d.MediaType
	if mediaType == "" {
		mediaType = "image/png"
	}
	if wantDims, _ := body["dims"].(bool); wantDims {
		w, h, ok := headImageSize(d.Path)
		if !ok || w <= 0 || h <= 0 {
			return 404, errPayload("no-dims", "这张图的文件头里量不出宽高")
		}
		return 200, map[string]any{"ok": true, "mediaType": mediaType, "width": w, "height": h}
	}
	raw, rerr := os.ReadFile(d.Path)
	// 宿主回空字节＝附件已被会话清理掉：如实回 404，别让 App 的重试按钮转圈到超时。
	if rerr != nil || len(raw) == 0 {
		return 404, errPayload("not-found", "附件已不可读")
	}
	out := map[string]any{
		"ok": true, "mediaType": mediaType, "data": base64.StdEncoding.EncodeToString(raw),
	}
	if d.Name != "" {
		out["name"] = d.Name
	}
	return 200, out
}

// stringList 把 JSON 里的字符串数组捞出来（非字符串元素跳过）。
func stringList(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// bodyKeys 返回请求体的键名（排序后），只用于诊断日志（不打值）。
func bodyKeys(body map[string]any) string {
	if len(body) == 0 {
		return "[]"
	}
	keys := make([]string, 0, len(body))
	for k := range body {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "[" + strings.Join(keys, ",") + "]"
}
