package aihub

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// 配对限流参数（对齐 DSH 的 throttle：满了直接 429 + Retry-After，不排队不硬锁）。
const (
	// PairWindow 是限流窗口。
	PairWindow = time.Minute
	// PairMaxFailures 是窗口内允许的失败次数。
	PairMaxFailures = 5
	// PairRetryAfter 是触发限流后建议的等待秒数。
	PairRetryAfter = 60
	// PairingPolicyDeny 表示拒绝一切新配对。
	PairingPolicyDeny = "deny"
)

// throttle 是简单的失败计数限流器（按客户端 IP）。
type throttle struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	blocked  map[string]time.Time
}

func newThrottle() *throttle {
	return &throttle{failures: map[string][]time.Time{}, blocked: map[string]time.Time{}}
}

// take 尝试取一个配额。返回是否允许与建议等待秒数。
func (t *throttle) take(ip string) (bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if until, ok := t.blocked[ip]; ok {
		if now.Before(until) {
			return false, int(time.Until(until).Seconds()) + 1
		}
		delete(t.blocked, ip)
	}
	return true, 0
}

// noteFail 记一次失败；超阈值则拉黑一个窗口。
func (t *throttle) noteFail(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	keep := t.failures[ip][:0]
	for _, at := range t.failures[ip] {
		if now.Sub(at) < PairWindow {
			keep = append(keep, at)
		}
	}
	keep = append(keep, now)
	t.failures[ip] = keep
	if len(keep) >= PairMaxFailures {
		t.blocked[ip] = now.Add(PairWindow)
		delete(t.failures, ip)
	}
}

// noteSuccess 成功后清零（与 DSH 一致：只有真正放行才回满档）。
func (t *throttle) noteSuccess(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.failures, ip)
	delete(t.blocked, ip)
}

// NewTicket 生成一张配对票据（32 字节随机，base64url 43 字符）。
func NewTicket() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// NewCode 生成 6 位数字配对码。
//
// 对齐 DSH 的 genPairingCode()：`String(randomInt(0,1000000)).padStart(6,'0')`。
//
// **它和 ticket 是两个不同的值**，二维码里两格都要有：
//   - code   是给人看/手输的 6 位数字
//   - ticket 是 32 字节 base64url 的密钥材料，手机拿它派生配对密钥
//
// 实测踩过：早期把 code 填成 ticket，App 直接报「二维码缺少有效配对码」。
func NewCode() (string, error) {
	n, err := randInt(1000000)
	if err != nil {
		return "", err
	}
	return fmt6(n), nil
}

// RotateTicket 换一张新票据并返回它。
//
// 谁截了旧二维码的图，从这一刻起就没有用了——这是 DSH 的作废方式。
func (s *Server) RotateTicket() (string, error) {
	t, err := NewTicket()
	if err != nil {
		return "", err
	}
	code, err := NewCode()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.pairingTicket = t
	s.pairingCode = code
	dir := s.pairingDir
	s.mu.Unlock()
	s.savePairingState(dir)
	return t, nil
}

// Code 返回当前配对码（6 位数字）。
func (s *Server) Code() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pairingCode
}

// Ticket 返回当前票据。
func (s *Server) Ticket() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pairingTicket
}

// SetPairingPolicy 设置配对策略（"allow" / "deny"）。
func (s *Server) SetPairingPolicy(p string) {
	s.mu.Lock()
	s.pairingPolicy = p
	s.mu.Unlock()
}

// PairingPolicy 返回当前策略。
func (s *Server) PairingPolicy() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pairingPolicy
}

// OpenSealedPairRequest 解一份加密的配对请求。
//
// 返回的 deviceKey / keyID 用于写进凭据库（v2 逐请求签名要用）。
func OpenSealedPairRequest(ticket, instanceID, sealed, claimedInstanceID string) (deviceKey, keyID, aadKey []byte, device map[string]string, ok bool) {
	if ticket == "" || instanceID == "" {
		return nil, nil, nil, nil, false
	}
	// 一张二维码只能配它自己那台机器
	if claimed := strings.TrimSpace(claimedInstanceID); claimed != "" && claimed != instanceID {
		return nil, nil, nil, nil, false
	}
	ticketBytes, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		return nil, nil, nil, nil, false
	}
	pairKey := DerivePairKey(ticketBytes, instanceID)
	sealedBytes, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, nil, nil, nil, false
	}
	plain, err := Open(pairKey, sealedBytes, PairAAD(instanceID))
	if err != nil {
		return nil, nil, nil, nil, false
	}
	var parsed struct {
		DeviceKey string            `json:"deviceKey"`
		KeyID     string            `json:"keyId"`
		Device    map[string]string `json:"device"`
	}
	if err := json.Unmarshal(plain, &parsed); err != nil {
		return nil, nil, nil, nil, false
	}
	// 形状不对就是实现错了：这两个值要进凭据库并被拿去验签，不能写坏记录
	if !deviceKeyRe.MatchString(parsed.DeviceKey) {
		return nil, nil, nil, nil, false
	}
	if !keyIDRe.MatchString(parsed.KeyID) {
		return nil, nil, nil, nil, false
	}
	if parsed.Device == nil {
		parsed.Device = map[string]string{}
	}
	return pairKey, nil, nil, parsed.Device, true
}

// PairRequest 是一次配对的输入。
type PairRequest struct {
	Sealed            string `json:"sealed"`
	InstanceID        string `json:"instanceId"`
	TicketID          string `json:"ticketId"`
	Proto             int    `json:"proto"`
	DeviceKeyOverride string `json:"-"`
}

// HandlePair 处理 POST /api/mobile/v1/pair。
//
// 语义对齐 DSH 的 pairing.js：
//
//   - 先过限流闸门（满了 429 + Retry-After）
//   - 形状判定：有 sealed → v2；无 sealed 但有 proto → 旧二维码已过期；两者都无 → 六位码已停用
//   - 解不开一律 401「配对码错误」，不回细节（不给探测空间）
//   - 策略 deny 直接拒
//   - 配对一律发全权档
//   - **回包写出之后**才作废资格（先作废会让手机拿不到凭据又不能重试）
func (s *Server) HandlePair(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	// 配对请求日志：能看到手机有没有到、以及它自报的实例号对不对
	s.log("POST /api/mobile/v1/pair from %s", r.RemoteAddr)
	if ok, retry := s.throttle.take(ip); !ok {
		w.Header().Set("Retry-After", itoa(retry))
		writeJSON(w, 429, map[string]any{"ok": false, "error": "尝试过于频繁，请稍后再试"})
		return
	}

	raw, envErr := readBody(w, r)
	if envErr != nil {
		writeJSON(w, envErr.Status, map[string]any{"ok": false, "error": envErr.Msg})
		return
	}
	var req PairRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.Sealed == "" && req.Proto == 0 {
		if req.Sealed == "" && req.Proto == 0 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "请求体不是合法 JSON"})
			return
		}
	}

	// ── 形状判定 ──
	if req.Sealed == "" {
		if req.Proto != 0 {
			writeJSON(w, 400, map[string]any{
				"ok": false, "code": "legacy-pairing-retired",
				"error": "这张二维码已过期，请重新扫一下电脑面板上当前的二维码",
			})
			return
		}
		writeJSON(w, 400, map[string]any{
			"ok": false, "code": "pairing-code-retired",
			"error": "六位配对码已停用，请用电脑面板上当前的二维码重新扫",
		})
		return
	}

	pairKey, _, _, device, ok := OpenSealedPairRequest(s.Ticket(), s.InstanceID, req.Sealed, req.InstanceID)
	if !ok {
		s.throttle.noteFail(ip)
		// 记下判别位，便于事后区分「票不对」和「实例号不对」
		s.log("pair 解不开：ticket=%t claimed=%t", s.Ticket() != "", req.InstanceID != "")
		// 解不开与「配对码错误」同形：不回细节
		writeJSON(w, 401, map[string]any{"ok": false, "error": "配对码错误"})
		return
	}

	// ── 策略 ──
	if s.PairingPolicy() == PairingPolicyDeny {
		s.throttle.noteFail(ip)
		writeJSON(w, 401, map[string]any{"ok": false, "error": "配对码错误"})
		return
	}

	// 取回这对密钥材料：OpenSealedPairRequest 只回 ok，这里重解一次拿 deviceKey/keyID
	deviceKey, keyID, ok := s.openPairKeyMaterial(req.Sealed)
	if !ok {
		s.throttle.noteFail(ip)
		writeJSON(w, 401, map[string]any{"ok": false, "error": "配对码错误"})
		return
	}

	s.throttle.noteSuccess(ip)

	// ── 签发（配对一律全权档）──
	credential, rec, err := s.Credentials.Issue(s.InstanceID, device, DefaultCredentialTTL, deviceKey, keyID)
	if err != nil {
		s.log("pair issue failed: %v", err)
		writeJSON(w, 500, map[string]any{"ok": false, "error": "internal error"})
		return
	}

	now := time.Now()
	payload := map[string]any{
		"ok":                  true,
		"proto":               ProtoVersion,
		"instanceId":          s.InstanceID,
		"token":               credential,
		"cookie":              "dsh_lan=" + credential,
		"deviceId":            rec.DeviceID,
		"deviceCredential":    credential,
		"credentialExpiresAt": rec.ExpiresAt,
		"serverTime":          now.UnixMilli(),
		"hostPlatform":        "linux",
	}

	// 回包必须加密：里面有能直接冒用的长期凭据
	sealed, err := Seal(pairKey, mustJSON(payload), PairAAD(s.InstanceID), nil)
	if err != nil {
		writeJSON(w, 500, map[string]any{"ok": false, "error": "internal error"})
		return
	}
	resp := map[string]any{
		"ok":     true,
		"proto":  ProtoVersion,
		"sealed": base64.StdEncoding.EncodeToString(sealed),
	}
	writeJSON(w, 200, resp)

	// ── 回包写出之后才作废资格 ──
	s.mu.Lock()
	s.lastPairingAt = now
	s.mu.Unlock()
	if _, err := s.RotateTicket(); err != nil {
		s.log("rotate ticket failed: %v", err)
	}
}

// openPairKeyMaterial 解开配对请求里的密钥材料（deviceKey / keyId）。
func (s *Server) openPairKeyMaterial(sealedB64 string) (deviceKey, keyID string, ok bool) {
	ticket := s.Ticket()
	ticketBytes, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		return "", "", false
	}
	pairKey := DerivePairKey(ticketBytes, s.InstanceID)
	sealed, err := base64.StdEncoding.DecodeString(sealedB64)
	if err != nil {
		return "", "", false
	}
	plain, err := Open(pairKey, sealed, PairAAD(s.InstanceID))
	if err != nil {
		return "", "", false
	}
	var parsed struct {
		DeviceKey string `json:"deviceKey"`
		KeyID     string `json:"keyId"`
	}
	if err := json.Unmarshal(plain, &parsed); err != nil {
		return "", "", false
	}
	if !deviceKeyRe.MatchString(parsed.DeviceKey) || !keyIDRe.MatchString(parsed.KeyID) {
		return "", "", false
	}
	return parsed.DeviceKey, parsed.KeyID, true
}

// clientIP 取客户端 IP（优先 X-Forwarded-For 的第一段）。
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func itoa(n int) string {
	if n <= 0 {
		return "1"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// randInt 生成 [0,n) 的密码学随机整数。
func randInt(n int64) (int64, error) {
	if n <= 0 {
		return 0, nil
	}
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0, err
	}
	return v.Int64(), nil
}

// fmt6 把整数补零成 6 位字符串。
func fmt6(n int64) string {
	s := itoa64(n)
	for len(s) < 6 {
		s = "0" + s
	}
	return s
}

// 这几个包级别名集中了文件与 JSON 操作，便于测试替换。
var (
	osReadFile        = os.ReadFile
	osWriteFile       = os.WriteFile
	jsonUnmarshal     = json.Unmarshal
	jsonMarshalIndent = func(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }
)

// pairingStateFile 是配对票据/配对码的持久化文件（相对于数据目录）。
const pairingStateFile = "pairing.json"

// pairingState 是落盘结构。
type pairingState struct {
	Ticket    string `json:"ticket"`
	Code      string `json:"code"`
	UpdatedAt int64  `json:"updatedAt"`
}

// LoadPairingState 从文件恢复票据与配对码。
//
// **为什么必须持久化**：票据每次进程启动都会重新生成，而手机扫的是屏幕上的旧码。
// 实测踩过：调试期间反复重启 kite-agent，手机每次扫码都报「这张二维码已经失效了，
// 请在电脑上重新生成再扫一次」——实际上服务是好的，只是票被换了。
//
// 只有文件不存在或损坏时才新建。
func (s *Server) LoadPairingState(dir string) {
	if dir == "" {
		return
	}
	path := dir + "/" + pairingStateFile
	raw, err := osReadFile(path)
	if err != nil {
		s.savePairingState(dir)
		return
	}
	var st pairingState
	if jsonUnmarshal(raw, &st) != nil || st.Ticket == "" || st.Code == "" {
		s.savePairingState(dir)
		return
	}
	// 形状校验：票据必须是 43 字符 base64url，配对码必须 6 位数字
	if len(st.Ticket) != 43 || len(st.Code) != 6 {
		s.savePairingState(dir)
		return
	}
	s.mu.Lock()
	s.pairingTicket = st.Ticket
	s.pairingCode = st.Code
	s.mu.Unlock()
}

// savePairingState 把当前票据与配对码落盘（0600）。
func (s *Server) savePairingState(dir string) {
	if dir == "" {
		return
	}
	s.mu.Lock()
	st := pairingState{Ticket: s.pairingTicket, Code: s.pairingCode, UpdatedAt: nowMs()}
	s.mu.Unlock()
	body, err := jsonMarshalIndent(st)
	if err != nil {
		return
	}
	_ = osWriteFile(dir+"/"+pairingStateFile, body, 0o600)
}
