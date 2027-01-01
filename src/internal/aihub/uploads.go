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
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

func (d *uploadDone) Body() map[string]any {
	return map[string]any{"ok": true, "uploadId": d.UploadID, "path": d.Path, "name": d.Name, "bytes": d.Bytes}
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

// handleSessionAttachment 是 GET /api/mobile/v1/session/attachment?uploadId=…。
//
// 把已完成上传/图片引用的字节以 base64 返回（App 的正常路径是把 uploadId 放进
// session/send 的 image 块由服务端内联；这条是给验证与调试取字节的只读接口）。
func (s *Server) handleSessionAttachment(ctx *Ctx) (int, any) {
	uploadID := ctx.Params.Get("uploadId")
	if uploadID == "" {
		uploadID = ctx.Params.Get("id")
	}
	if s.Uploads == nil || uploadID == "" {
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
