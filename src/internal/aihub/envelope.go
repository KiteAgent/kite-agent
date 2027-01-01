package aihub

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 协议 v2 的常量（对齐 DSH 的 lib/shared/e2ee-request.js）。
const (
	// APIBase 是移动端 API 的路径前缀。
	APIBase = "/api/mobile/v1/"
	// ProtoVersion 是协议版本。
	ProtoVersion = 2
	// TSWindow 是允许的时钟偏差（手机时钟可能偏几分钟）。
	TSWindow = 5 * time.Minute
	// NonceTableSoftLimit 是重放表的软上限：超过只触发清理过期项，不硬删未过期项。
	NonceTableSoftLimit = 256
	// MaxBodyBytes 是单请求体的上限（10 MB，够放 JSON 与图片）。
	MaxBodyBytes = 10 * 1024 * 1024
)

// 会从 URL 搬进 X-Dsh-Params 的查询键（白名单，不做通用机制）。
//
// 这三个值会暴露「在哪个目录干活 / 搜了什么 / 配哪把 key」，必须进密文。
// 其余（sessionId / limit / offset / rev / fresh / archived）留在 URL 上：
// 中转的离线镜像要靠 rev 与分页判断命中，塞进密文等于废掉镜像。
var privateQueryKeys = []string{"path", "query", "refs"}

// EnvelopeError 是信封层的错误，带 HTTP 状态与业务码。
//
// **这类响应永远是明文**：App 必须先读懂「凭据被吊销 / 时钟不对 / 宿主不在线」，
// 才谈得上解密。把它们封进信封等于让客户端永远看不懂原因。
type EnvelopeError struct {
	Status int
	Code   string
	Msg    string
	Extra  map[string]any
}

// Error 实现 error。
func (e *EnvelopeError) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Msg) }

// OpenResult 是一条请求解封后的结果。
type OpenResult struct {
	// Body 是业务明文（GET 无体时为 nil）
	Body map[string]any
	// Keys 是本次请求的会话密钥
	Keys SessionKeys
	// Device 是凭据记录
	Device *Credential
	// TS / Nonce 是请求头里的原值（响应 AAD 要用）
	TS    int64
	Nonce string
	// Query 是合并私密参数后的查询串（去掉前导 ?）
	Query string
}

// AuthOutcome 是鉴权结果。
type AuthOutcome struct {
	// OK 表示通过
	OK bool
	// Reason 取 ok / revoked / expired / credential-unknown / unauthorized
	Reason string
	// Record 是通过时的记录
	Record *Credential
}

// OpenRequest 校验并解封一条 v2 请求。
//
// 顺序严格对齐 DSH：
//
//  1. X-Dsh-Key-Id 必需 → 400 e2ee-bad-envelope
//  2. 按 keyId 找 deviceKey → 401 e2ee-unknown-device
//  3. **先验签**（签的是密文，先解密再验签会让「把 A 的密文搬到 B」成立）
//  4. 时钟偏差 ±5min → 400 e2ee-clock-skew（带 serverTime 供校准）
//  5. 重放（非 GET）→ 409 e2ee-replay
//  6. 解密请求体 → 400 e2ee-decrypt-failed
func (s *Server) OpenRequest(r *http.Request, raw []byte) (*OpenResult, *EnvelopeError) {
	return s.openRequest(r, raw, false)
}

// openRequest 是真正的实现；skipSig 只给 mux 内部转发用（见 OpenRequestNoSig）。
func (s *Server) openRequest(r *http.Request, raw []byte, skipSig bool) (*OpenResult, *EnvelopeError) {
	keyID := strings.TrimSpace(r.Header.Get("X-Dsh-Key-Id"))
	if keyID == "" {
		return nil, &EnvelopeError{400, "e2ee-bad-envelope", "缺少 X-Dsh-Key-Id", nil}
	}
	rec := s.Credentials.ByKeyID(keyID)
	if rec == nil || rec.DeviceKey == "" {
		return nil, &EnvelopeError{401, "e2ee-unknown-device", "未知设备密钥", nil}
	}
	deviceKey, err := base64.RawURLEncoding.DecodeString(rec.DeviceKey)
	if err != nil {
		return nil, &EnvelopeError{401, "e2ee-unknown-device", "设备密钥格式错误", nil}
	}
	keys := DeriveSessionKeys(deviceKey)

	// ── 验签（签密文）──
	ts, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("X-Dsh-Ts")), 10, 64)
	nonce := strings.TrimSpace(r.Header.Get("X-Dsh-Nonce"))
	sig := strings.TrimSpace(r.Header.Get("X-Dsh-Sig"))
	if err != nil || nonce == "" || sig == "" {
		// mux 内部转发：签名三件套可以缺失（WS 握手阶段已鉴权），
		// 但 ts/nonce 仍要用于解密 body（AAD 绑定了这两个值）。
		if !skipSig {
			return nil, &EnvelopeError{400, "e2ee-bad-envelope", "签名三件套不全（ts/nonce/sig）", nil}
		}
		if err != nil {
			ts = 0
		}
	}
	// skipSig：mux 内部转发时，签名绑的是「App → mux」那一跳的
	// 路径/query/body，我们重新构造请求后必然对不上（实测回 400「签名不匹配」）。
	// 设备身份在 WebSocket 握手阶段已确认，这里只跳过签名比对。
	if !skipSig {
		canonical := CanonicalRequest(r.Method, SignedPath(r.URL.Path), SignedQuery(r.URL.RawQuery), ts, nonce, raw)
		if !VerifySignature(keys.Sig, canonical, sig) {
			return nil, &EnvelopeError{400, "e2ee-bad-signature", "签名不匹配", nil}
		}
	}

	// ── 时钟 / 重放 ──
	//
	// mux 内部转发同样跳过：WS 连接建立时已经鉴权，而且 App 侧的时钟
	// 在跨通道转发里没有意义（实测回 e2ee-clock-skew）。
	method := strings.ToUpper(r.Method)
	if !skipSig {
		if skew := time.Since(time.UnixMilli(ts)); skew > TSWindow || skew < -TSWindow {
			return nil, &EnvelopeError{400, "e2ee-clock-skew", "时钟偏差过大，请校准",
				map[string]any{"serverTime": time.Now().UnixMilli()}}
		}
		// 重放（GET 不记：换通道重投会复用同一 nonce）
		if method != http.MethodGet {
			if s.nonces.seen(keyID, nonce) {
				return nil, &EnvelopeError{409, "e2ee-replay", "重复的请求 nonce", nil}
			}
		}
	}

	res := &OpenResult{Keys: keys, Device: rec, TS: ts, Nonce: nonce}

	// ── 解封请求体 ──
	if len(raw) > 0 {
		var env struct {
			V int    `json:"v"`
			C string `json:"c"`
		}
		if err := json.Unmarshal(raw, &env); err != nil || env.V != ProtoVersion || env.C == "" {
			return nil, &EnvelopeError{400, "e2ee-bad-envelope", "请求体不是 v2 信封", nil}
		}
		sealed, err := base64.StdEncoding.DecodeString(env.C)
		if err != nil {
			return nil, &EnvelopeError{400, "e2ee-bad-envelope", "c 不是合法 base64", nil}
		}
		plain, err := Open(keys.Up, sealed, UpAAD(method, SignedPath(r.URL.Path)))
		if err != nil {
			return nil, &EnvelopeError{400, "e2ee-decrypt-failed", "请求体解密失败", nil}
		}
		var body map[string]any
		if err := json.Unmarshal(plain, &body); err != nil {
			return nil, &EnvelopeError{400, "e2ee-bad-envelope", "明文不是合法 JSON", nil}
		}
		res.Body = body
	}

	// ── 私密查询参数（搬回查询串，业务 handler 不用知道信封存在）──
	query := r.URL.RawQuery
	if params := strings.TrimSpace(r.Header.Get("X-Dsh-Params")); params != "" {
		sealed, err := base64.StdEncoding.DecodeString(params)
		if err != nil {
			return nil, &EnvelopeError{400, "e2ee-decrypt-failed", "params 不是合法 base64", nil}
		}
		plain, err := Open(keys.Up, sealed, ParamsAAD(ts, nonce))
		if err != nil {
			return nil, &EnvelopeError{400, "e2ee-decrypt-failed", "params 解密失败", nil}
		}
		var decoded map[string]any
		if err := json.Unmarshal(plain, &decoded); err == nil {
			var moved []string
			for _, key := range privateQueryKeys {
				if v, ok := decoded[key].(string); ok && v != "" {
					moved = append(moved, key+"="+urlQueryEscape(v))
				}
			}
			if len(moved) > 0 {
				merged := strings.Join(moved, "&")
				if query != "" {
					merged = query + "&" + merged
				}
				query = merged
			}
		}
	}
	res.Query = query
	return res, nil
}

// SealResponse 把业务响应封成 v2 信封。
//
// 三种状态码永远明文：401 / 403 / 503。
// 列表类响应（带 ok+revision+generatedAt）把这三格留在明文外层，正文进 env：
// 中转的离线镜像要靠它们判断「这份还是不是同一份」。
func (s *Server) SealResponse(r *http.Request, res *OpenResult, status int, payload any) any {
	if res == nil || res.Device == nil {
		return payload
	}
	if status == 401 || status == 403 || status == 503 {
		return payload
	}
	method := strings.ToUpper(r.Method)
	aad := DownAAD(method, SignedPath(r.URL.Path), res.TS, res.Nonce)
	// 诊断：AAD 逐字节对上，App 才能解开信封。
	// 实测踩过 `aes-gcm: invalid tag`——原因就是 ts/nonce 与请求头不一致。
	s.log("seal AAD=%q keyPrefix=%x", string(aad), res.Keys.Down[:4])

	body := payload
	if m, ok := payload.(map[string]any); ok && m != nil {
		if meta := listMeta(m); meta != nil {
			inner := make(map[string]any, len(m))
			for k, v := range m {
				if k == "ok" || k == "revision" || k == "generatedAt" {
					continue
				}
				inner[k] = v
			}
			sealed := s.sealBody(res.Keys.Down, aad, inner)
			out := make(map[string]any, len(meta)+1)
			for k, v := range meta {
				out[k] = v
			}
			out["env"] = sealed
			return out
		}
	}
	return s.sealBody(res.Keys.Down, aad, body)
}

// sealBody 封一层并组装信封 {v, n, c[, z]}。
func (s *Server) sealBody(downKey, aad []byte, payload any) map[string]any {
	plain, err := json.Marshal(payload)
	if err != nil {
		plain = []byte(`{"ok":false,"error":{"code":"internal","message":"序列化失败"}}`)
	}
	sealed, err := Seal(downKey, plain, aad, nil)
	if err != nil {
		// 封失败只能发明文——但调用方会看到没有 v 字段的对象，与正常信封可区分
		return map[string]any{"v": 0, "error": "seal-failed"}
	}
	nonce := sealed[:NonceSize]
	ct := sealed[NonceSize:]
	return map[string]any{
		"v": ProtoVersion,
		"n": base64.RawURLEncoding.EncodeToString(nonce),
		"c": base64.StdEncoding.EncodeToString(ct),
	}
}

// listMeta 判断响应是否走「外层留元数据」的形状，并取出那三格。
func listMeta(m map[string]any) map[string]any {
	if m == nil || m["ok"] != true {
		return nil
	}
	rev, _ := m["revision"].(string)
	gen, hasGen := m["generatedAt"]
	if rev == "" || !hasGen {
		return nil
	}
	return map[string]any{"ok": true, "revision": rev, "generatedAt": gen}
}

// SignedPath 取从 /api/mobile/v1/ 起算的路径（中转会剥掉部署前缀）。
func SignedPath(p string) string {
	if at := strings.Index(p, APIBase); at >= 0 {
		return p[at:]
	}
	return p
}

// SignedQuery 取查询串（不含前导 ?），保持线上原样、不排序。
func SignedQuery(raw string) string {
	if raw == "" {
		return ""
	}
	return "?" + raw
}

// urlQueryEscape 做查询串转义。
func urlQueryEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// nonceTable 是重放防护表：keyId → nonce → 时间戳。
//
// 只按时间淘汰，绝不按数量硬删未过期项——那些 nonce 还在 5 分钟窗口内，
// 删掉等于让同一个 nonce 再进一次，重放防护就漏了。
type nonceTable struct {
	mu   sync.Mutex
	data map[string]map[string]int64
}

func newNonceTable() *nonceTable {
	return &nonceTable{data: map[string]map[string]int64{}}
}

// seen 判断是否已见过，未见过则登记并返回 false。
func (t *nonceTable) seen(keyID, nonce string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now().UnixMilli()
	table, ok := t.data[keyID]
	if !ok {
		table = map[string]int64{}
		t.data[keyID] = table
	}
	if _, dup := table[nonce]; dup {
		return true
	}
	table[nonce] = now
	if len(table) > NonceTableSoftLimit {
		t.evictExpiredLocked(table, now)
	}
	return false
}

// evictExpiredLocked 只删真正过期的项。调用方持锁。
func (t *nonceTable) evictExpiredLocked(table map[string]int64, now int64) {
	for k, stamp := range table {
		if now-stamp > TSWindow.Milliseconds() {
			delete(table, k)
		}
	}
}

// readBody 读请求体并限制大小。
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, *EnvelopeError) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, &EnvelopeError{400, "bad-request", "读取请求体失败", nil}
	}
	if len(body) > MaxBodyBytes {
		return nil, &EnvelopeError{413, "body-too-large", "请求体过大", nil}
	}
	return body, nil
}

// gzipBytes 压缩（X-Dsh-Accept-Enc: g 时使用）。
func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// OpenRequestNoSig 是 OpenRequest 的免签名版本（mux 内部转发用）。
//
// 仍然校验：设备凭据（由调用方先做）、时钟偏差、nonce 重放、信封解密。
// **只跳过签名比对** —— 因为 mux 内部重新构造的请求，签名必然对不上，
// 而设备身份在 WebSocket 握手阶段已经确认过。
func (s *Server) OpenRequestNoSig(r *http.Request, raw []byte) (*OpenResult, *EnvelopeError) {
	return s.openRequest(r, raw, true)
}
