package aihub

// WebSocket mux：App 聊天页的**主通道**。
//
// 依据：DSH 的 lib/mobile/mux.js 文件头原文：
//
//	对话页长连接（mux）：一条 WebSocket 上的双向多路复用服务（宿主侧）。
//	App 握住一条持久 WS，把「发送」「实时事件」及其它文本类请求变成按 id 并行的逻辑流；
//	宿主按 id 转成本地回环 HTTP 打到既有移动 API。
//	…… 连不上仍走 HTTPS+SSE。
//
// **为什么必须实现**：mux 是首选，SSE 只是降级。我们原来对 /mux 回 404，
// App 于是长期降级到「轮询 session/messages」—— 表现就是消息隔几秒蹦出来、
// 「正在处理」的计时对不上。用户反馈的「流不对 / 时间不对」根因在此。
//
// 帧契约（lib/mobile/mux.js 的 onFrame 分发）：
//
//	客户端 → 宿主：{"t":"req","id":<number>,"method":"POST","path":"/api/mobile/v1/…","headers":{…},"text":"…","end":true}
//	宿主 → 客户端：
//	  {"t":"resp","id":N,"status":200,"headers":{…}}       首帧（可能内联 text）
//	  {"t":"chunk","id":N,"text":"…"}                       正文分片
//	  {"t":"end","id":N}                                    收尾（老 App 靠它）
//	  {"t":"err","id":N,"message":"…"}                      失败
//
// 只支持文本帧（契约如此），二进制请求（文件/附件）仍走 HTTP。

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wsMagicGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// 与 DSH 对齐：单帧上限 8 MiB，单连接并行流上限 64
	muxMaxMessageBytes = 8 * 1024 * 1024
	muxMaxStreams      = 64
)

// IsMuxRequest 判断是否是对 /mux 的 WebSocket 升级请求。
func IsMuxRequest(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// MuxHandler 接管 /api/mobile/v1/mux 的 WebSocket 升级。
//
// inner 是转发目标：收到 mux 的 req 帧后，用它以本地回环的方式再打一次
// 既有的移动 API（复用全部鉴权/E2EE/权限逻辑，与 DSH 同构）。
func (s *Server) MuxHandler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsMuxRequest(r) {
			// 非升级请求：明确告诉调用方「这条只走 WebSocket」，
			// 别回 404 —— 那会让 App 以为宿主没有 mux 能力。
			writeJSON(w, http.StatusUpgradeRequired, map[string]any{
				"ok": false, "error": map[string]any{
					"code": "upgrade-required", "message": "这条通道只接受 WebSocket 升级",
				},
			})
			return
		}
		s.serveMuxWS(w, r, inner)
	})
}

// wsConn 是最小可用的 WebSocket 连接（只处理文本帧）。
type wsConn struct {
	conn io.ReadWriteCloser
	wmu  sync.Mutex
}

// serveMuxWS 完成握手并开始收发帧。
func (s *Server) serveMuxWS(w http.ResponseWriter, r *http.Request, inner http.Handler) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "mux: 不支持的连接类型", http.StatusInternalServerError)
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	// ── 握手 ──
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		fmt.Fprintf(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
		return
	}
	sum := sha1.Sum([]byte(key + wsMagicGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: %s\r\n\r\n", accept)

	ws := &wsConn{conn: conn}
	s.log("mux: 客户端已连接 from %s", r.RemoteAddr)

	// 每个逻辑流一个 goroutine，按 id 并行；转发复用 inner handler。
	var wg sync.WaitGroup
	active := make(map[int64]bool)
	var amu sync.Mutex
	// pending：已收到 req 但 body 还没收齐的流。DSH 的协议里 req / body / bodyEnd
	// 是三个独立帧，必须按 id 攒起来（见 lib/mobile/mux.js 的 onFrame 分发）。
	pending := make(map[int64]*muxStream)
	var pendingMu sync.Mutex

	for {
		opcode, payload, err := ws.readFrame(brw.Reader)
		if err != nil {
			return
		}
		switch opcode {
		case 0x8: // close
			ws.writeFrame(0x8, nil)
			return
		case 0x9: // ping
			ws.writeFrame(0xA, payload)
			continue
		case 0x1: // text
		default:
			continue
		}
		if len(payload) > muxMaxMessageBytes {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal(payload, &frame); err != nil {
			continue
		}
		frameType, _ := frame["t"].(string)
		id, ok := toInt64(frame["id"])
		if !ok {
			// ping 帧可能没有 id
			if frameType == "ping" {
				reply := map[string]any{"t": "pong"}
				if at, ok := toInt64(frame["at"]); ok {
					reply["at"] = at
				}
				ws.send(reply)
			}
			continue
		}

		switch frameType {
		case "req":
			// ★ 诊断日志：App 通过 mux 发的每个请求。
			//
			// 实测踩过：只记 HTTP 请求时完全看不到 mux 通道上的调用，
			// 于是「App 有没有切权限」这个问题根本没法回答 —— 它可能一直走 mux。
			if m, _ := frame["method"].(string); m != "" {
				if p, _ := frame["path"].(string); p != "" {
					s.log("mux req: %s %s", m, p)
				}
			}
			amu.Lock()
			if active[id] || len(active) >= muxMaxStreams {
				amu.Unlock()
				ws.send(map[string]any{"t": "err", "id": id, "message": "too many streams"})
				continue
			}
			active[id] = true
			amu.Unlock()

			// `end:true` 表示请求体到此结束（DSH: `if (frame.end === true) req.end()`），
			// 同时它是「内联响应」的资格位（inlineEligible）。
			//
			// ★ 请求体在 req 帧里的字段名是 **`body`**，不是 `text`：
			//   DSH startRequest: `if (frame.body !== undefined && frame.body !== null) req.write(Buffer.from(frame.body,'utf8'))`
			//   而 `text` 是 body 帧的字段名：`case 'body': entry.req.write(Buffer.from(frame.text,'utf8'))`
			//
			// 实测踩过：我们一直从 `text` 读，App 用 `body` 且 `end:true` →
			// 读到空 body，`session/send` 报「需要 content 数组」。
			inline, _ := frame["end"].(bool)
			st := newMuxStream(id, frame, inline)
			inlineLen := 0
			if b, _ := frame["body"].(string); b != "" {
				st.writeBody(b)
				inlineLen = len(b)
			}
			s.log("mux req id=%d end=%v body=%dB", id, inline, inlineLen)
			pendingMu.Lock()
			pending[id] = st
			pendingMu.Unlock()

			wg.Add(1)
			go func(st *muxStream) {
				defer wg.Done()
				defer func() {
					amu.Lock()
					delete(active, st.id)
					amu.Unlock()
					pendingMu.Lock()
					delete(pending, st.id)
					pendingMu.Unlock()
				}()
				s.serveMuxStream(ws, inner, st)
			}(st)

		case "body":
			// 请求体分片：追加到对应流。
			//
			// 实测踩过：只处理 req 帧时，App 用 body 帧传内容 ——
			// 我们读不到，`session/send` 就报「需要 content 数组」。
			pendingMu.Lock()
			st := pending[id]
			pendingMu.Unlock()
			if st != nil {
				if t, _ := frame["text"].(string); t != "" {
					s.log("mux body id=%d len=%dB", id, len(t))
					st.writeBody(t)
				}
			}

		case "bodyEnd":
			// body 收齐，放行。若 req 已声明 end:true，这里幂等忽略。
			pendingMu.Lock()
			st := pending[id]
			pendingMu.Unlock()
			if st != nil {
				s.log("mux bodyEnd id=%d", id)
				st.closeBody()
			}

		case "cancel":
			pendingMu.Lock()
			st := pending[id]
			pendingMu.Unlock()
			if st != nil {
				st.closeBody() // 关闭 body 并放行，避免 pump 协程悬空
			}

		default:
			// 未知帧忽略（前向兼容）
		}
	}
}

// serveMuxStream 把一个 req 帧转成一次本地 HTTP 调用。
//
// ★ 与 DSH 完全同构（lib/mobile/mux.js 的 startRequest）：
//
//	req     → **立即**发起上游请求，body 用 io.Pipe 流式喂
//	body    → 边收边写进 pipe（不攒）
//	bodyEnd → 关闭 pipe
//
// 实测踩过两种错法：
//  1. 等 handler 返回才响应 —— SSE 永不返回，流直接挂死
//  2. 等 body 收齐才发请求 —— App 若不发 bodyEnd 就一直卡住
//
// 所以这里两边都改：请求立即发出，body 流式喂入，响应流式回传。
func (s *Server) serveMuxStream(ws *wsConn, inner http.Handler, st *muxStream) {
	id := st.id
	frame := st.frame

	method, _ := frame["method"].(string)
	if method == "" {
		method = "GET"
	}
	path, _ := frame["path"].(string)
	if path == "" {
		ws.send(map[string]any{"t": "err", "id": id, "message": "path required"})
		st.markReady()
		return
	}

	// body 用 pipe 流式喂：body 帧到达就写进去，bodyEnd 时关闭。
	pr, pw := io.Pipe()
	st.attachPipe(pw)

	req, err := http.NewRequest(strings.ToUpper(method), path, pr)
	if err != nil {
		pw.CloseWithError(err)
		ws.send(map[string]any{"t": "err", "id": id, "message": err.Error()})
		st.markReady()
		return
	}
	// 只挡 hop-by-hop 与**签名本身**。
	//
	// `x-dsh-ts` / `x-dsh-nonce` **必须保留**：响应信封的 AAD 是
	// `v2|down|<METHOD>|<PATH>|<ts>|<nonce>`，App 用它自己发请求时那一对来解密。
	// 凭据头也必须保留，否则 handleGuarded 的 authOutcome 认不出设备（会回 401）。
	if hs, ok := frame["headers"].(map[string]any); ok {
		for k, v := range hs {
			lk := strings.ToLower(k)
			switch lk {
			case "host", "connection", "transfer-encoding", "x-dsh-sig":
				continue
			}
			if vs, ok := v.(string); ok {
				req.Header.Set(k, vs)
			}
		}
	}
	// 上游用 chunked（与 DSH 一致：headers['transfer-encoding'] = 'chunked'）
	req.ContentLength = -1
	req.RemoteAddr = "127.0.0.1:0"
	req.Header.Set(muxBypassHeader, s.muxSecret())
	// ★ body 可能是 v2 信封，也可能是明文 JSON —— 由 handleGuarded 按内容判定：
	//
	// 实测踩过：原先这里写死 `muxPlainHeader: 1` + 删 `X-Dsh-Proto`，
	// 但 App 通过 mux 发的 body 其实是**加密信封**（`{"c":"…","v":2}`），
	// 于是被当明文 JSON 解析，`content` 取不到 → 报「需要 content 数组」。
	req.Header.Del(muxPlainHeader)

	// 客户端支持内联响应（DSH: inlineEligible = frame.end === true）
	inlineEligible, _ := frame["end"].(bool)
	sw := newMuxStreamWriter(ws, id, inlineEligible)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		inner.ServeHTTP(sw, req)
	}()
	<-done
	sw.finish()
}

// muxStreamWriter 是响应写入器，支持 DSH 的两种模式。
//
// ★ 对齐 lib/mobile/mux.js 的 res.on('data')/res.on('end') 逻辑：
//
//	内联模式：inlineEligible（req 帧带 end:true）且正文 ≤ 8KB
//	           → 攒起来，一条 `{"t":"resp",…,"text":"正文"}` 发完，**不发 end**
//	流式模式：否则
//	           → resp 头帧 + chunk×N + end 帧
//
// 实测踩过：只做流式时，新 App（end:true）期望内联响应，收不到就会一直等。
type muxStreamWriter struct {
	ws     *wsConn
	id     int64
	header http.Header
	status int

	// inlineEligible：req 帧的 end:true，表示客户端支持内联响应
	inlineEligible bool
	// inline：攒正文中（内联模式）。nil 表示已经切到流式
	inline []byte
	// sent 表示 resp 头帧是否已发出（流式模式用）
	sent   bool
	mu     sync.Mutex
	closed bool
}

// inlineResponseMaxBytes 与 DSH 的 INLINE_RESPONSE_MAX_BYTES 一致。
const inlineResponseMaxBytes = 8 * 1024

func newMuxStreamWriter(ws *wsConn, id int64, inlineEligible bool) *muxStreamWriter {
	w := &muxStreamWriter{ws: ws, id: id, header: http.Header{}, status: http.StatusOK,
		inlineEligible: inlineEligible}
	if inlineEligible {
		w.inline = []byte{}
	}
	return w
}

func (m *muxStreamWriter) Header() http.Header { return m.header }

// WriteHeader 只在第一次调用时生效（标准库语义）。
func (m *muxStreamWriter) WriteHeader(status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sent || m.closed {
		return
	}
	m.status = status
}

// Write 写入响应正文。
//
// 内联模式下攒着（≤8KB），超过就转流式；流式模式下立刻作为 chunk 发出。
func (m *muxStreamWriter) Write(b []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, fmt.Errorf("mux: 流已关闭")
	}
	// 内联模式：攒
	if m.inline != nil {
		m.inline = append(m.inline, b...)
		if len(m.inline) > inlineResponseMaxBytes {
			// 超阈值 → 转流式：先补发头帧，再把攒的发出去
			buffered := m.inline
			m.inline = nil
			m.sendRespLocked()
			if len(buffered) > 0 {
				m.ws.send(map[string]any{"t": "chunk", "id": m.id, "text": string(buffered)})
			}
		}
		return len(b), nil
	}
	// 流式模式
	if !m.sent {
		m.sendRespLocked()
	}
	if len(b) > 0 {
		m.ws.send(map[string]any{"t": "chunk", "id": m.id, "text": string(b)})
	}
	return len(b), nil
}

// Flush 满足 http.Flusher：SSE 的 StartSSE 会调用它。
//
// 这里不额外做事（Write 已经是即时的），但**必须实现这个接口**，
// 否则 SSE handler 里 `w.(http.Flusher)` 断言失败会直接报错。
// Flush 满足 http.Flusher（SSE 依赖它）。
//
// 内联模式下**不**提前发头帧——要等 finish 时把正文合并进 resp。
// 但如果是 SSE（长连接），攒着会导致永远不输出，所以 inline==nil 时才发。
func (m *muxStreamWriter) Flush() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.sent {
		return
	}
	if m.inline == nil {
		m.sendRespLocked()
	}
}

// headersLocked 把 header 摊平成 map（调用方须持锁）。
func (m *muxStreamWriter) headersLocked() map[string]any {
	hdr := map[string]any{}
	for k, vs := range m.header {
		if len(vs) > 0 {
			hdr[k] = vs[0]
		}
	}
	return hdr
}

// sendRespLocked 发出 resp 头帧（调用方须持锁）。
func (m *muxStreamWriter) sendRespLocked() {
	m.ws.send(map[string]any{"t": "resp", "id": m.id, "status": m.status, "headers": m.headersLocked()})
	m.sent = true
}

// finish 收尾。
//
// 内联模式：一条 `{"t":"resp",…,"text":正文}`，**不发 end**（DSH 的语义：
// 「一条 resp 带完整正文，隐含结束」）。
// 流式模式：发 end。
func (m *muxStreamWriter) finish() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	if m.inline != nil {
		// 内联模式
		hdr := m.headersLocked()
		m.ws.send(map[string]any{
			"t": "resp", "id": m.id, "status": m.status, "headers": hdr,
			"text": string(m.inline),
		})
		m.inline = nil
		return
	}
	if !m.sent {
		m.sendRespLocked()
	}
	m.ws.send(map[string]any{"t": "end", "id": m.id})
}

// send 把一帧写成 JSON 文本帧。
func (ws *wsConn) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_ = ws.writeFrame(0x1, b)
}

// writeFrame 写一帧（服务端 → 客户端**不掩码**）。
func (ws *wsConn) writeFrame(opcode byte, payload []byte) error {
	ws.wmu.Lock()
	defer ws.wmu.Unlock()

	var header []byte
	header = append(header, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(n))
	case n <= 0xFFFF:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		header = append(header, 127)
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], uint64(n))
		header = append(header, buf[:]...)
	}
	if _, err := ws.conn.Write(header); err != nil {
		return err
	}
	if n > 0 {
		_, err := ws.conn.Write(payload)
		return err
	}
	return nil
}

// readFrame 读一帧。客户端 → 服务端的帧**必须带掩码**。
func (ws *wsConn) readFrame(r io.Reader) (byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	opcode := head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > muxMaxMessageBytes {
		return 0, nil, fmt.Errorf("mux: 帧过大 %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

// muxRecorder 收集 inner handler 的响应。
type muxRecorder struct {
	header http.Header
	status int
	body   []byte
}

func newMuxRecorder() *muxRecorder {
	return &muxRecorder{header: http.Header{}, status: http.StatusOK}
}

func (m *muxRecorder) Header() http.Header { return m.header }

func (m *muxRecorder) Write(b []byte) (int, error) {
	m.body = append(m.body, b...)
	return len(b), nil
}

func (m *muxRecorder) WriteHeader(status int) { m.status = status }

// Flush 让 recorder 满足 http.Flusher（SSE 类响应在 mux 里也会走到）。
func (m *muxRecorder) Flush() {}

// muxInner 构造 mux 逻辑流的转发目标。
//
// 关键：**复用 handleGuarded**，这样鉴权、E2EE、权限、信封全部沿用，
// 与 DSH「按 id 转成本地回环 HTTP 打到既有移动 API」同构。
//
// 用 httptest 的 ResponseRecorder 会引入测试依赖，所以直接用内存 recorder
// （见 muxRecorder）—— 它实现了 ResponseWriter，够用。
func muxInner(s *Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleGuarded(w, r)
	})
}

// muxBypassHeader 是 mux 内部转发的免签名标记。
//
// 只在「连接来自本机回环」时生效（见 handleGuarded 的判定），
// 外部请求带这个头无效 —— 否则等于给了绕过签名的后门。
const muxBypassHeader = "X-Kite-Mux-Internal"

// muxSecret 返回本次运行的随机密钥（进程内有效）。
//
// 为什么要随机：光靠「来自 127.0.0.1」不够 —— 本机任何进程都能伪造。
// 用一个进程启动时生成的随机值，外部无法猜到。
func (s *Server) muxSecret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.muxKey == "" {
		s.muxKey = randomHex(32)
	}
	return s.muxKey
}

// randomHex 返回 n 字节的十六进制随机串。
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// isMuxInternal 判断请求是否来自 mux 内部转发。
//
// 两个条件都要满足：
//  1. 来源是回环地址（127.0.0.1 / ::1）
//  2. 头里的密钥与本次运行的随机密钥一致
//
// 缺任何一个都不算 —— 否则本机任意进程都能伪造内部请求绕过签名。
func (s *Server) isMuxInternal(r *http.Request) bool {
	if r == nil {
		return false
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	host = strings.Trim(host, "[]")
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return false
	}
	got := r.Header.Get(muxBypassHeader)
	want := s.muxSecret()
	return got != "" && want != "" && constTimeEqual(got, want)
}

// constTimeEqual 是常量时间字符串比较（避免时序侧信道）。
func constTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// muxPlainHeader 标记「这个请求的 body 是明文 JSON，不是 v2 信封」。
//
// 只在 mux 内部转发的请求上设置，且与 muxBypassHeader 一起校验。
const muxPlainHeader = "X-Kite-Mux-Plain"

// openPlainRequest 处理「已鉴权 + 明文 body」的请求（mux 内部转发专用）。
//
// 与 DSH 的 guarded 同构：那边用 `isProto2(req)` 判断要不要解信封，
// 没有 `X-Dsh-Proto: 2` 的请求按明文处理。我们这里用内部标记表达同一件事。
func (s *Server) openPlainRequest(r *http.Request, raw []byte) (*OpenResult, *EnvelopeError) {
	keyID := strings.TrimSpace(r.Header.Get("X-Dsh-Key-Id"))
	rec := s.Credentials.ByKeyID(keyID)
	if rec == nil || rec.DeviceKey == "" {
		return nil, &EnvelopeError{401, "e2ee-unknown-device", "未知设备密钥", nil}
	}
	deviceKey, err := base64.RawURLEncoding.DecodeString(rec.DeviceKey)
	if err != nil {
		return nil, &EnvelopeError{401, "e2ee-unknown-device", "设备密钥格式错误", nil}
	}
	// ★ ts / nonce 必须取自**请求头**，不能自己造。
	//
	// 响应信封的 AAD 是 `v2|down|<METHOD>|<PATH>|<ts>|<nonce>`，
	// App 解密时用的是**它自己发请求时那一对** ts/nonce。
	// 我们自己 `time.Now()` 造一对，App 侧算出的 AAD 就对不上 ——
	// 表现就是崩溃提示 `aes-gcm: invalid tag`（实测踩过）。
	var ts int64
	if v := strings.TrimSpace(r.Header.Get("X-Dsh-Ts")); v != "" {
		if n, e := strconv.ParseInt(v, 10, 64); e == nil {
			ts = n
		}
	}
	nonce := strings.TrimSpace(r.Header.Get("X-Dsh-Nonce"))
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}
	if nonce == "" {
		nonce = randomHex(8)
	}
	res := &OpenResult{
		Keys:   DeriveSessionKeys(deviceKey),
		Device: rec,
		TS:     ts,
		Nonce:  nonce,
		Query:  r.URL.RawQuery,
	}
	if len(raw) > 0 {
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, &EnvelopeError{400, "bad-request", "请求体不是合法 JSON", nil}
		}
		res.Body = body
	}
	return res, nil
}

// muxStream 是一个逻辑流的全部状态。
//
// DSH 的 mux 协议里，一个请求由三个帧组成：
//
//	{"t":"req",     "id":N, "method":"POST", "path":"…", "headers":{…}, "end":false}
//	{"t":"body",    "id":N, "text":"…"}    ← 可以有多片
//	{"t":"bodyEnd", "id":N}                ← body 收齐
//
// 旧的实现只处理 req 帧，导致 App 用 body 帧传内容时我们读到空 body，
// `session/send` 直接报「需要 content 数组」（实测踩过）。
type muxStream struct {
	id    int64
	frame map[string]any
	// inline 为 true 表示 req 帧自带 end:true：请求体在 frame.body 里且已结束，无后续 body 帧
	inline bool

	ready chan struct{}
	once  sync.Once

	mu         sync.Mutex
	cond       *sync.Cond
	queue      []string // 待写入 pipe 的 body 分片（有序）
	bodyClosed bool
	attached   bool

	// pipe：请求体的写端；pump 协程独占写入，避免同步写阻塞 frame 读取循环。
	pipe *io.PipeWriter
}

// newMuxStream 构造流并初始化 ready 通道与条件变量。
func newMuxStream(id int64, frame map[string]any, inline bool) *muxStream {
	m := &muxStream{id: id, frame: frame, inline: inline, ready: make(chan struct{})}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// markReady 放行（幂等）。
func (m *muxStream) markReady() {
	if m == nil {
		return
	}
	m.once.Do(func() { close(m.ready) })
}

// attachPipe 绑定 pipe 写端（serveMuxStream 里调用），并启动 pump 协程。
//
// ★ 为什么用 pump 而不是在 attachPipe 里同步写：
//
// io.Pipe 的写会阻塞到有 reader 读。attachPipe 发生在 `inner.ServeHTTP`
// **之前**（此时还没有 reader），同步写 pre 会死锁 → 表现为
// 「mux req 收到 body 了，但 handler 永远不被调用、客户端收不到任何帧」。
//
// 实测踩过：inline 模式下 body 在 req 帧里，attachPipe 写 pre 直接卡死。
//
// 现在 attachPipe 只负责登记 pipe 并把后续 chunk 通过 cond 唤醒 pump，
// 由 pump 按 FIFO 顺序写，closeBody 后再关闭 pipe。
func (m *muxStream) attachPipe(pw *io.PipeWriter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.pipe = pw
	m.attached = true
	if m.inline {
		m.bodyClosed = true // req 帧已给全请求体
	}
	m.cond.Broadcast()
	m.mu.Unlock()
	go m.pump(pw)
}

// pump 按顺序把 queue 里的 body 分片写进 pipe，bodyClosed 后关闭 pipe。
func (m *muxStream) pump(pw *io.PipeWriter) {
	for {
		m.mu.Lock()
		for len(m.queue) == 0 && !m.bodyClosed {
			m.cond.Wait()
		}
		if len(m.queue) > 0 {
			chunk := m.queue[0]
			m.queue = m.queue[1:]
			m.mu.Unlock()
			if _, err := io.WriteString(pw, chunk); err != nil {
				return // reader 已关闭（请求结束/客户端取消）
			}
			continue
		}
		m.mu.Unlock()
		_ = pw.Close()
		return
	}
}

// writeBody 追加一片 body（body 帧 / req 帧的 body 字段）。
//
// 只入队，不直接写 pipe：写 pipe 可能阻塞（无 reader 时），
// 而帧读取循环必须保持可读，否则后续 bodyEnd 永远收不到。
func (m *muxStream) writeBody(text string) {
	if m == nil || text == "" {
		return
	}
	m.mu.Lock()
	m.queue = append(m.queue, text)
	m.cond.Signal()
	m.mu.Unlock()
}

// closeBody 结束请求体（bodyEnd 帧 / 内联结束）。
func (m *muxStream) closeBody() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.bodyClosed = true
	m.cond.Broadcast()
	m.mu.Unlock()
	m.markReady()
}
