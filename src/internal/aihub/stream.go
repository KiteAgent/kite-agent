package aihub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 流式相关常量（对齐 DSH 的 stream.js）。
const (
	// HeartbeatMs 是心跳间隔（DSH 也是 15 秒）。
	HeartbeatMs = 15000
	// SSERetryMs 是断线重连间隔。
	SSERetryMs = 3000
)

// StreamFunc 是一条流式（SSE）处理函数。
//
// 与 HandlerFunc 的区别：它自己写响应，不返回 JSON。
// 信封的帧封装通过 Ctx.SealFrame 拿到（每帧一条独立密文，绑帧序号）。
type StreamFunc func(ctx *Ctx, w http.ResponseWriter) error

// RegisterStream 注册一条流式路由。
func (s *Server) RegisterStream(path string, fn StreamFunc) {
	if s.Streams == nil {
		s.Streams = map[string]StreamFunc{}
	}
	if len(path) < len(APIBase) || path[:len(APIBase)] != APIBase {
		path = APIBase + path
	}
	s.Streams[path] = fn
}

// SealFrame 构造本连接的帧封装器。
//
// 语义对齐 DSH 的 createFrameSealer：
//   - 每帧一条独立密文（自己的 nonce）， so 丢一帧不至于让后面全解不开
//   - AAD 绑「请求的 ts + nonce + 帧序号」
//   - 帧序号从 1 开始递增
func (c *Ctx) SealFrame() func(payload any) any {
	if c == nil || c.Res == nil || c.Res.Device == nil {
		return nil
	}
	path := SignedPath(c.R.URL.Path)
	keys := c.Res.Keys
	ts, nonce := c.Res.TS, c.Res.Nonce
	var mu sync.Mutex
	seq := 0
	return func(payload any) any {
		mu.Lock()
		seq++
		curSeq := seq
		mu.Unlock()

		plain, err := json.Marshal(payload)
		if err != nil {
			return map[string]any{"v": 0, "error": "encode-failed"}
		}
		sealed, err := Seal(keys.Down, plain, SSEAAD(path, ts, nonce, curSeq), nil)
		if err != nil {
			return map[string]any{"v": 0, "error": "seal-failed"}
		}
		return map[string]any{
			"v": ProtoVersion,
			"n": base64.RawURLEncoding.EncodeToString(sealed[:NonceSize]),
			"c": base64.StdEncoding.EncodeToString(sealed[NonceSize:]),
		}
	}
}

// WriteSSEFrame 写一帧 SSE。
//
// 线上格式（对齐 DSH 的 sse-write.js）：
//
//	retry: <ms>
//	data: <JSON 或信封>
//	<空行>
//
// `retry:` 与 `id:` 永远是明文（SSE 协议层字段），只有 `data:` 会被加密。
func WriteSSEFrame(w http.ResponseWriter, payload any, seal func(any) any) error {
	return writeSSEFrameID(w, payload, seal, stableEventID(payload))
}

// writeSSEFrameID 写一帧 SSE；id 为 SSE 的 `id:` 字段。
//
// ★ 这里**不补** DSH 那种 2048 字节的 `: ` 注释 padding。
//
// DSH 补它是为了让自家 React Native 的 XHR 越过内部进度阈值（onprogress 才吐
// 小 chunk）；而 AI-HUB App 是用原生模块 `NativeModules.DSHStream` 直接解析 SSE
// 的（反编译确认 JS 层没有任何 SSE 文本解析），不依赖 padding。每条记录白送
// 2KB 在长回复下是纯浪费。
//
// ★ payload 就是 `data:` 的 JSON —— 对 session/stream 来说是**内层事件**
// （`{type,seq,time,data}`），不是 session/event 外壳。外壳只存在于上游
// mux/bus 帧里，写 SSE 前必须拆掉（见 handleSessionStream）。
func writeSSEFrameID(w http.ResponseWriter, payload any, seal func(any) any, id string) error {
	wire := payload
	if seal != nil {
		wire = seal(payload)
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "retry: %d\n", SSERetryMs)
	if id != "" {
		fmt.Fprintf(&b, "id: %s\n", id)
	}
	fmt.Fprintf(&b, "data: %s\n\n", body)
	if _, err := w.Write([]byte(b.String())); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// StartSSE 设置 SSE 响应头并返回写入器。
func StartSSE(w http.ResponseWriter) error {
	return StartSSEWithProto(w, false)
}

// StartSSEWithProto 设置 SSE 响应头，并按需声明「帧是加密信封」。
//
// ★ `X-Dsh-Proto: 2` 是**必须**的：App 靠这个响应头判断「这条流的每帧都要走信封解密」。
//
// 实测踩过（用户反馈「手机 SSE 还是不显示」）：缺这个头时 App 把密文信封当明文
// JSON 解析，全程静默失败——消息正文能靠 /session/messages 显示，但过程/思考
// 一个都出不来。DSH 的原话是「`X-Dsh-Proto: 2` 只能在头发出去之前声明，写过头再
// setHeader 是无效的，客户端就永远不知道帧是信封」。
//
// 其余几个头也是对齐 DSH 的：`content-encoding: identity` 明确告诉中间层别动，
// 否则某些反代会对 event-stream 做 gzip，手机侧解不出来。
func StartSSEWithProto(w http.ResponseWriter, proto2 bool) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Dsh-Heartbeat-Ms", fmt.Sprintf("%d", HeartbeatMs))
	h.Set("Content-Encoding", "identity")
	if proto2 {
		h.Set("X-Dsh-Proto", "2")
	}
	w.WriteHeader(http.StatusOK)
	// DSH 的首帧是 SSE 注释 `: connected`，不是 data 帧。
	// 它的作用是「连接已建立」的信号；缺了它 App 会一直等第一条 data。
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// EventBus 是会话级事件广播。
//
// 一个会话同时只能有一个回合在跑，但可以有多个订阅者（手机 + 网页 + 探测工具）。
type EventBus struct {
	mu          sync.Mutex
	subs        map[string]map[chan []byte]struct{}
	activeSteps sync.Map                   // sessionID → *TurnStepWriter；只在 sendTurn 期间存在
	recentSteps map[string]*recentStepRefs // 受 mu 保护；仅短期保留上一轮的精确位置
}

// NewEventBus 构造广播器。
func NewEventBus() *EventBus {
	return &EventBus{subs: map[string]map[chan []byte]struct{}{}}
}

// Subscribe 订阅某个会话的事件。返回取消函数。
func (b *EventBus) Subscribe(sessionID string) (<-chan []byte, func()) {
	ch := make(chan []byte, 256)
	b.mu.Lock()
	set, ok := b.subs[sessionID]
	if !ok {
		set = map[chan []byte]struct{}{}
		b.subs[sessionID] = set
	}
	set[ch] = struct{}{}
	b.mu.Unlock()

	cancel := func() {
		b.mu.Lock()
		if set, ok := b.subs[sessionID]; ok {
			delete(set, ch)
			if len(set) == 0 {
				delete(b.subs, sessionID)
			}
		}
		b.mu.Unlock()
	}
	return ch, cancel
}

// Publish 向某个会话广播一帧。
//
// 非阻塞：订阅者跟不上就丢帧（草稿增量可丢，控制帧不该丢——
// 但简化实现里统一丢弃，靠心跳保活）。
func (b *EventBus) Publish(sessionID string, frame []byte) {
	b.mu.Lock()
	defer b.mu.Unlock() // 与断线取消订阅互斥；下方只做非阻塞发送。
	set := b.subs[sessionID]
	for ch := range set {
		select {
		case ch <- frame:
		default:
			// 缓冲满：丢这一帧，不让生产者阻塞
		}
	}
}

// HasSubscribers 报告是否有订阅者。
func (b *EventBus) HasSubscribers(sessionID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs[sessionID]) > 0
}

// StreamKeepAlive 在阻塞等待时定期发心跳。
//
// 用法：把 ctx.Done 与心跳合并，避免连接被中间设备掐断。
func StreamKeepAlive(stop <-chan struct{}, write func() error) {
	t := time.NewTicker(HeartbeatMs * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if write != nil {
				_ = write()
			}
		}
	}
}

// stepSummary 给一步工具调用生成一行摘要（对齐 DSH 的 toolStepSummary）。
//
// 摘要参数齐了才有意义：「读到哪算哪的一行『读文件』等于没写」，所以取不到
// 关键参数时退回工具名。
func stepSummary(name string, args any) string {
	raw := ""
	switch v := args.(type) {
	case string:
		raw = v
	case map[string]any:
		if b, err := json.Marshal(v); err == nil {
			raw = string(b)
		}
	}
	var m map[string]any
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	// 与 DSH 的 toolStepSummary 同口径：
	//   文件类（read/write/edit/glob/grep/list）→ 看路径
	//   命令类（shell/bash）→ 看 description / command
	// 顺序反了会出现「读文件却显示一句散文」。
	switch name {
	case "read", "write", "edit", "apply_patch", "glob", "grep", "list":
		if s := pick("file_path", "path", "pattern"); s != "" {
			return truncateStepText(s)
		}
	default:
		if s := pick("description", "command", "cmd"); s != "" {
			return truncateStepText(s)
		}
	}
	if s := pick("file_path", "path", "pattern", "url", "query", "description", "command"); s != "" {
		return truncateStepText(s)
	}
	if name == "" {
		return "工具调用"
	}
	return name
}

// firstLine 取第一行并截断（思考步骤的摘要）。
func firstLine(s string, limit int) string {
	// 先整体 TrimSpace 再切行：推理正文常以 `\n` 开头
	// （实测模型输出的第一段就是 "\nThe user..."），不 trim 会在索引 0 处截成空串。
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r", " "))
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return ""
		}
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			if line := strings.TrimSpace(s[:i]); line != "" {
				return truncateStepTextLimit(line, limit)
			}
			s = s[i+1:]
			continue
		}
		return truncateStepTextLimit(s, limit)
	}
}

// truncateStepText 把摘要压到一行（DSH 同样是单行摘要，正文不进这一步）。
func truncateStepText(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.TrimSpace(s)
	return truncateStepTextLimit(s, 80)
}

// truncateStepTextLimit 按 r 数截断并加省略号。
func truncateStepTextLimit(s string, limit int) string {
	r := []rune(s)
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}

// liveStepStore 是一条流上的「过程清单」状态。
//
// DSH 的 live-steps.js 把这些步骤折叠成 `{key, step}` 列表，通过
// `session/live-steps` 帧推给手机；App 的 `applyLiveSteps` 直接渲染。
//
// 步骤只带「一行摘要 + 状态 + 位置」，正文一个字节都不在这里 ——
// 点开某一步才走 `/session/step`（那条端点我们还没实现，先保证清单正确）。
type liveStepStore struct {
	// order 保序（步骤按出现顺序），steps 按 key 覆盖。
	order []string
	steps map[string]map[string]any
}

func newLiveStepStore() *liveStepStore {
	return &liveStepStore{steps: map[string]map[string]any{}}
}

// put 覆盖（或新增）一步，返回这一步的 `{key, step}`。
func (l *liveStepStore) put(key string, step map[string]any) map[string]any {
	if _, ok := l.steps[key]; !ok {
		l.order = append(l.order, key)
	}
	l.steps[key] = step
	return map[string]any{"key": key, "step": step}
}

// all 返回全部步骤（开流时的整份快照）。
func (l *liveStepStore) all() []any {
	out := make([]any, 0, len(l.order))
	for _, k := range l.order {
		out = append(out, map[string]any{"key": k, "step": l.steps[k]})
	}
	return out
}

// settleAll 把还在跑的步骤收成成功（回合收尾时宿主不会再补结果）。
func (l *liveStepStore) settleAll() []any {
	out := []any{}
	for _, k := range l.order {
		if st, _ := l.steps[k]["state"].(string); st == "running" {
			l.steps[k]["state"] = "ok"
			out = append(out, map[string]any{"key": k, "step": l.steps[k]})
		}
	}
	return out
}

// TurnSeqProvider 是可选的「轮次生命周期序号」能力。
//
// 回放时必须重放每一轮 turn/start 与 turn/end **自己的** seq。
//
// 实测踩过：复用 user/message / assistant/message 的序号时，App 的 reduceFrame
// 按 seq 去重，turn/end 被当成重复帧丢掉 —— 表现为「点进已完成的对话一直转圈」。
type TurnSeqProvider interface {
	TurnSeqOf(sessionID string, turn int64) (start, end int64, ok bool)
	// AllocTurnEndSeq 为「没有记录的轮次」补一个 turn/end 序号并持久化。
	//
	// 为什么需要：老会话（修复前写的）没有 turnEvents，回放时 turn/end 只能
	// 复用助手消息的号 —— App 的 `frameDedupKeys` 含 `'seq:'+seq`，同号会被
	// 当重复帧丢掉，于是 turn/start 生效而 turn/end 丢失 → 一直转圈。
	AllocTurnEndSeq(sessionID string, turn int64) int64
}

// registerCoreStreams 注册核心流式端点。
func (s *Server) registerCoreStreams() {
	// 会话事件流：手机上"正在生成"的实时输出
	s.RegisterStream("session/stream", s.handleSessionStream)
	// 设备级事件流：所有会话 + 心跳
	s.RegisterStream("events/stream", s.handleEventsStream)
}

// handleSessionStream 是 GET /api/mobile/v1/session/stream?sessionId=…[&resumeSeq=N]。
//
// 行为（顺序对齐 DSH 的 stream.js）：
//
//  1. **先订阅实时**，再回放历史 —— 反过来的话，两步之间发生的事件既不在快照里
//     也不在实时流里，只能等下次重连补（DSH 注释原话）。
//  2. 回放 `seq > resumeSeq` 的历史（断线续传靠这个），按 seq 升序。
//  3. 转实时帧，并用 `seq <= lastDeliveredSeq` 去重（回放与实时会重叠）。
//  4. 没有回合在跑时保持连接、只发心跳（App 用它判断「流是活的」）。
func (s *Server) handleSessionStream(ctx *Ctx, w http.ResponseWriter) error {
	sessionID := ctx.Params.Get("sessionId")
	if sessionID == "" {
		return fmt.Errorf("缺少 sessionId")
	}

	// 断线续传游标（对齐 DSH 的 parseResumeSeq）：
	//   1) Last-Event-ID 头（形如 `<sessionId>:<seq>`）
	//   2) ?lastSeq=N
	//   3) ?resumeSeq=N（我们原有的兼容参数）
	resumeSeq := int64(0)
	pick := func(n int64) {
		if n > resumeSeq {
			resumeSeq = n
		}
	}
	if v := ctx.Params.Get("resumeSeq"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			pick(n)
		}
	}
	if v := ctx.Params.Get("lastSeq"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			pick(n)
		}
	}
	if h := strings.TrimSpace(ctx.R.Header.Get("Last-Event-ID")); h != "" {
		if i := strings.LastIndex(h, ":"); i >= 0 {
			if n, err := strconv.ParseInt(strings.TrimSpace(h[i+1:]), 10, 64); err == nil {
				pick(n)
			}
		}
	}

	seal := ctx.SealFrame()
	// ★ 诊断日志：**这一条流到底加不加密**决定 App 能不能解开帧。
	hasKeys := ctx.Res != nil && len(ctx.Res.Keys.Down) > 0
	frameBatch := ctx.Params.Get("frameBatch") == "1"
	s.log("stream %s: seal=%v keys.down=%v frameBatch=%v resumeSeq=%d",
		sessionID, seal != nil, hasKeys, frameBatch, resumeSeq)

	// 帧要加密时必须先声明 x-dsh-proto: 2，再写头（见 StartSSEWithProto 注释）。
	if err := StartSSEWithProto(w, seal != nil); err != nil {
		return err
	}

	// ── 合帧（对齐 DSH lib/shared/sse-write.js）──
	//
	//  1. 只并 `assistant/chunk`（isBatchablePayload 只认这一个类型）。
	//     其它帧（turn/*、assistant/message、心跳…）先把攒着的增量 flush 掉再直发，
	//     否则「正在处理」的收尾信号会被拖累到下一拍甚至下一轮心跳。
	//  2. 窗口 40ms（BATCH_WINDOW_MS）或攒够 8 条（BATCH_MAX_EVENTS）就 flush。
	//  3. 合帧体是 `{type:'batch', events:[内层事件…]}`，一条 SSE 记录。
	var (
		pending    []any
		batchTimer *time.Timer
		batchCh    <-chan time.Time
	)
	flushBatch := func() error {
		if batchTimer != nil {
			batchTimer.Stop()
			batchTimer = nil
			batchCh = nil
		}
		if len(pending) == 0 {
			return nil
		}
		events := pending
		pending = nil
		return writeSSEFrameID(w, map[string]any{"type": "batch", "events": events}, seal, "")
	}

	// writeEvent 写一条**内层事件**：
	//
	//	{"type":"assistant/chunk","seq":12,"time":…,"data":{…}}
	//
	// ★ `data:` 里是内层事件，不是 `{type:'session/event', sessionId, event}` 外壳！
	//   外壳只是上游 mux/bus 帧的形状；DSH 的 stream.js 在转发前就把 p.event 拆出来写
	//   （`pushOrdered(event, …)` / replaySince 里 `writeSse(res, event, {payload}, …)`），
	//   App 的 reduceFrame 直接按 `frame.type === 'assistant/chunk'` 分流。
	//   `id:` 仍然是 `<sessionId>:<seq>`（App 用它回填 Last-Event-ID 续传）。
	writeEvent := func(ev map[string]any) error {
		seq := int64(0)
		if v, ok := toInt64(ev["seq"]); ok {
			seq = v
		}
		id := ""
		if seq > 0 {
			id = fmt.Sprintf("%s:%d", sessionID, seq)
		}
		return writeSSEFrameID(w, ev, seal, id)
	}

	// route 按 DSH 口径把一帧内层事件发出去（合帧 / 直发）。
	route := func(ev map[string]any) error {
		t, _ := ev["type"].(string)
		// 对齐 DSH（stream.js）：`reasoning-delta` 实时帧**不上线路**，
		// 完整推理随收尾的 assistant/message 一起给。
		//
		// 实测影响：一条短回复能产出几十个 reasoning 增量，逐帧下发既占带宽
		// 又让 App 的草稿缓冲一直在换内容；DSH 的选择是「推理不出本机」。
		if t == "assistant/chunk" {
			if d, ok := ev["data"].(map[string]any); ok {
				if c, ok := d["chunk"].(map[string]any); ok {
					if ct, _ := c["type"].(string); ct == "reasoning-delta" {
						return nil
					}
				}
			}
		}
		if frameBatch && t == "assistant/chunk" {
			pending = append(pending, ev)
			if len(pending) >= 8 {
				return flushBatch()
			}
			if batchTimer == nil {
				batchTimer = time.NewTimer(40 * time.Millisecond)
				batchCh = batchTimer.C
			}
			return nil
		}
		if err := flushBatch(); err != nil {
			return err
		}
		return writeEvent(ev)
	}
	// 收尾一定把攒着的增量放出去（否则最后几十毫秒的正文会丢）。
	defer func() { _ = flushBatch() }()

	// ── 过程清单（`session/live-steps`）──
	//
	// ★ 没有这些帧，手机上的「过程」区就是空的：App 的 `applyLiveSteps`
	//   只吃这一种帧（`{type:'session/live-steps', steps:[{key,step}], full, turn}`），
	//   工具调用/思考步骤**不**从 `tool/call` 事件直接渲染。
	steps := newLiveStepStore()
	curTurn := int64(0)
	// 思考状态：**按轮**保存，新一轮开始必须整份清掉。
	//
	// 实测踩过（用户反馈「思考内容一样」）：chunk.index 每轮都从 0 开始，
	// 而 ordinal 映射一直累加，于是第二轮的 think:1 是「上一轮正文 + 这一轮正文」
	// 的拼接，看起来两轮思考一模一样。
	thinkOrdinals := map[int64]int64{}
	thinkTexts := map[int64]string{}
	var thinkCount int64
	// resetTurn 清空这一轮的过程清单与思考累积（DSH 的 `resetLiveSteps` 同口径）。
	resetTurn := func() {
		steps = newLiveStepStore()
		thinkOrdinals = map[int64]int64{}
		thinkTexts = map[int64]string{}
		thinkCount = 0
	}
	emitSteps := func(full bool, changed []any) error {
		if len(changed) == 0 && !full {
			return nil
		}
		// 诊断日志（journalctl -u kite-agent | grep session-livesteps）：对照「实时有、结束丢」。
		// 每次 live-steps 帧打一行：full、turn、步骤 key/kind/state 与条数。
		{
			var b strings.Builder
			for _, v := range changed {
				m, _ := v.(map[string]any)
				st, _ := m["step"].(map[string]any)
				key, _ := m["key"].(string)
				kind, _ := st["kind"].(string)
				state, _ := st["state"].(string)
				fmt.Fprintf(&b, "%s(%s/%s) ", key, kind, state)
			}
			s.log("session-livesteps frame sid=%s full=%t turn=%d n=%d steps=[%s]",
				sessionID, full, curTurn, len(changed), strings.TrimSpace(b.String()))
		}
		return writeEvent(map[string]any{
			"type": "session/live-steps", "sessionId": sessionID,
			"full": full, "turn": curTurn, "steps": changed,
		})
	}

	// 1) 先订阅实时（顺序见函数头注释）
	ch, cancel := s.Bus.Subscribe(sessionID)
	defer cancel()

	// 2) 回放历史：把每条消息折成 DSH 的内层事件。
	var lastDelivered int64
	var history []map[string]any
	if s.History != nil {
		var replay []map[string]any
		for _, item := range s.History(sessionID) {
			if item["kind"] == "command" {
				if (item["type"] == "command/run" || item["type"] == "command/done") && eventSeq(item) > resumeSeq {
					replay = append(replay, map[string]any{"type": item["type"], "seq": item["seq"], "time": item["time"], "data": item["data"]})
				}
				continue
			}
			history = append(history, item)
		}
		running := false
		if s.Agent != nil && s.Agent.IsRunning(sessionID) {
			running = true
		}
		// 先按轮分组成像：优先用历史 item 上的 `turn`（Messages() 按 turn/start 的 seq
		// 边界推导，与 TurnEvents 一致）；老数据没 turn 时才退回「遇 user 开一轮」。
		//
		// ★ 不能一律按 user 消息数轮号：排队/插话会在同一轮里追加 user 消息，
		//   按 user 数会多出一个不存在的轮号，turnSeqOf 会去给那个假轮号补 turn/end，
		//   污染 TurnEvents，之后历史里的轮次全错位。
		type turnGroup struct {
			turn int64
			idx  []int
		}
		groups := []*turnGroup{}
		curTurn := int64(0)
		lastTurn := int64(0)
		for i, m := range history {
			role, _ := m["role"].(string)
			t, hasTurn := toInt64(m["turn"])
			switch {
			case hasTurn && t > 0 && t != lastTurn:
				lastTurn = t
				curTurn = t
				groups = append(groups, &turnGroup{turn: t})
			case !hasTurn && role == "user":
				curTurn++
				lastTurn = curTurn
				groups = append(groups, &turnGroup{turn: curTurn})
			}
			if len(groups) == 0 {
				groups = append(groups, &turnGroup{turn: 1})
				curTurn = 1
			}
			groups[len(groups)-1].idx = append(groups[len(groups)-1].idx, i)
		}

		// msgSeqOf 取历史消息的真实全局 seq（落在那 1..N 上），
		// 拿不到才退回 index+1（老数据没有 Seq 字段）。
		msgSeqOf := func(m map[string]any, i int) int64 {
			if v, ok := toInt64(m["seq"]); ok && v > 0 {
				return v
			}
			return int64(i + 1)
		}

		// turnSeqOf 取某一轮 turn/start、turn/end 各自的序号。
		//
		// 拿不到（老会话没有记录）才退回消息序号 —— 那种情况下 App 可能把
		// turn/end 当重复帧丢掉，但至少不会比原来更差。
		turnSeqOf := func(turn int64, first, last int64) (int64, int64) {
			if p, ok := s.Agent.(TurnSeqProvider); ok {
				if st, en, found := p.TurnSeqOf(sessionID, turn); found {
					if st == 0 {
						st = first
					}
					if en > 0 {
						return st, en
					}
					// 只有 start 有记录（上一轮中途重启）：现场补一个 end 号，
					// 必须**大于**助手消息号，否则会被 seq 去重吃掉。
					return st, p.AllocTurnEndSeq(sessionID, turn)
				}
				// 完全没有记录（老会话）：end 现场补号；start 沿用消息号
				// （可能与 user/message 同号被丢，但 App 有 REST 历史兜底，
				// 关键是 turn/end 必须到达）。
				return first, p.AllocTurnEndSeq(sessionID, turn)
			}
			return first, last
		}

		writeReplay := func(ev map[string]any, seq int64) error {
			if seq <= resumeSeq {
				return nil
			}
			replay = append(replay, ev)
			return nil
		}
		emitTurn := func(evType string, seq, turn int64, data map[string]any) error {
			d := map[string]any{"turn": turn}
			for k, v := range data {
				d[k] = v
			}
			ev := map[string]any{
				"type": evType, "seq": seq, "time": nowMs(), "data": d,
			}
			return writeReplay(ev, seq)
		}

		for gi, g := range groups {
			// 这一轮的开头（补发 turn/start：App 的 completion.js 靠它建本轮状态）
			firstSeq := msgSeqOf(history[g.idx[0]], g.idx[0])
			lastSeq := msgSeqOf(history[g.idx[len(g.idx)-1]], g.idx[len(g.idx)-1])
			startSeq, endSeq := turnSeqOf(g.turn, firstSeq, lastSeq)
			if err := emitTurn("turn/start", startSeq, g.turn, nil); err != nil {
				return err
			}
			for _, i := range g.idx {
				seq := msgSeqOf(history[i], i)
				if seq <= resumeSeq {
					continue
				}
				ev, err := historyEvent(sessionID, history[i], seq, g.turn)
				if err != nil {
					continue
				}
				if err := writeReplay(ev, seq); err != nil {
					return err
				}
			}
			// 收尾：这一轮后面还有别的轮，或会话当前没在跑 → 它已经结束
			finished := gi < len(groups)-1 || !running
			if finished {
				if err := emitTurn("turn/end", endSeq, g.turn, map[string]any{
					"reason": map[string]any{"kind": "completed"},
				}); err != nil {
					return err
				}
			}
		}
		// 命令可出现在任何两条模型事件之间，不给命令创建虚假 turn。
		sort.SliceStable(replay, func(i, j int) bool { return eventSeq(replay[i]) < eventSeq(replay[j]) })
		for _, ev := range replay {
			if err := route(ev); err != nil {
				return err
			}
			lastDelivered = eventSeq(ev)
		}
	}

	// 回放攒的批先 flush 掉，别等下一轮实时事件
	if err := flushBatch(); err != nil {
		return err
	}

	// 开流先补一份过程快照：这一轮之前跑过的步骤靠它铺出来
	// （DSH 同一口径：「一步都没有时就一个字都不发」，空快照只在告诉手机
	// 「你手上那份作废」，那种情况由新一轮开始时清）。
	if s.History != nil {
		if n := len(history); n > 0 {
			last := history[n-1]
			if t, ok := toInt64(last["turn"]); ok {
				curTurn = t
			}
			if blocks, ok := last["blocks"].([]any); ok {
				for _, b := range blocks {
					bm, _ := b.(map[string]any)
					if bm == nil {
						continue
					}
					bt, _ := bm["type"].(string)
					switch bt {
					case "tool-call":
						callID, _ := bm["id"].(string)
						if callID == "" {
							callID, _ = bm["callId"].(string)
						}
						name, _ := bm["name"].(string)
						if callID == "" {
							continue
						}
						steps.put("tool:"+callID, map[string]any{
							"kind": "tool", "callId": callID, "name": name,
							"summary": stepSummary(name, bm["arguments"]),
							"state":   "ok",
						})
					case "tool-result":
						callID, _ := bm["id"].(string)
						if callID == "" {
							callID, _ = bm["callId"].(string)
						}
						if key := "tool:" + callID; steps.steps[key] != nil {
							steps.steps[key]["state"] = "ok"
						}
					}
				}
			}
		}
	}
	if all := steps.all(); len(all) > 0 {
		if err := emitSteps(true, all); err != nil {
			return err
		}
	}

	// 3) 先回一帧「已订阅」+ 心跳，让 App 立刻知道流通了
	//    这两个是顶层控制帧，直接写（不进 batch）。
	if err := writeEvent(map[string]any{
		"type": "session/queue", "sessionId": sessionID, "items": []any{},
	}); err != nil {
		return err
	}
	if err := writeEvent(map[string]any{
		"type": "session/heartbeat", "sessionId": sessionID, "at": time.Now().UnixMilli(),
	}); err != nil {
		return err
	}

	ticker := time.NewTicker(HeartbeatMs * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.R.Context().Done():
			return nil
		case frame := <-ch:
			var outer map[string]any
			if err := json.Unmarshal(frame, &outer); err != nil {
				continue
			}
			// 上游 bus 帧是 `session/event` 外壳；拆出内层 event 再写 SSE。
			ev := outer
			if t, _ := outer["type"].(string); t == "session/event" {
				if inner, ok := outer["event"].(map[string]any); ok {
					ev = inner
				}
			}
			// 去重：回放已经给过的 seq 不再发
			if seq := eventSeq(ev); seq > 0 {
				if seq <= lastDelivered {
					continue
				}
				lastDelivered = seq
			}
			// 过程清单：工具步开/收、回合收尾。
			//
			// 必须在**事件本身之前**发（App 按「到此刻为止」的旁白处理，
			// 顺序不影响判断，但先发能让步骤马上出现）。
			if d, ok := ev["data"].(map[string]any); ok {
				if t, ok := toInt64(d["turn"]); ok && t > 0 {
					if t != curTurn {
						// 换轮：清空上一轮的步骤与思考累积
						resetTurn()
					}
					curTurn = t
				}
			}
			if t, _ := ev["type"].(string); t == "turn/start" {
				// turn/start 本身就代表新一轮开始（上面的轮号判断在首轮
				// 或轮号相同时兜不住），这里再清一次，保证步骤不串轮。
				resetTurn()
			}
			var changed []any
			switch t, _ := ev["type"].(string); t {
			case "tool/call":
				// 工具调用开始 = 一个思考块的边界：先把当前思考落定
				// （摘要取累积文本首行），再清空块序号映射，
				// 否则同轮后续的推理会并到同一个 think:N 上。
				for ordinal, txt := range thinkTexts {
					key := fmt.Sprintf("think:%d", ordinal)
					if steps.steps[key] == nil {
						continue
					}
					steps.steps[key]["summary"] = firstLine(txt, 80)
					steps.steps[key]["state"] = "ok"
					changed = append(changed, map[string]any{"key": key, "step": steps.steps[key]})
				}
				thinkOrdinals = map[int64]int64{}
				thinkTexts = map[int64]string{}
				callID, _ := ev["data"].(map[string]any)["callId"].(string)
				if callID == "" {
					callID, _ = ev["data"].(map[string]any)["id"].(string)
				}
				if callID != "" {
					name, _ := ev["data"].(map[string]any)["name"].(string)
					changed = append(changed, steps.put("tool:"+callID, map[string]any{
						"kind": "tool", "callId": callID, "name": name,
						"summary": stepSummary(name, ev["data"].(map[string]any)["arguments"]),
						"state":   "running",
					}))
				}
			case "tool/result":
				d, _ := ev["data"].(map[string]any)
				callID, _ := d["toolCallId"].(string)
				if callID == "" {
					callID, _ = d["callId"].(string)
				}
				if key := "tool:" + callID; steps.steps[key] != nil {
					state := "ok"
					if _, isErr := d["error"]; isErr {
						state = "error"
					}
					steps.steps[key]["state"] = state
					changed = append(changed, map[string]any{"key": key, "step": steps.steps[key]})
				}
			case "assistant/chunk":
				// 思考也算一步（`think:<ordinal>`）：从第一段推理就出现，
				// 摘要在收尾时补上（DSH 的 settleThought 同口径）。
				//
				// 注意实时流**不转发** reasoning-delta（对齐 DSH「推理不出本机」），
				// 但步骤清单仍要能看到「正在分析」，所以在这里折步骤。
				d, _ := ev["data"].(map[string]any)
				ck, _ := d["chunk"].(map[string]any)
				if ck != nil {
					if ct, _ := ck["type"].(string); ct == "reasoning-delta" {
						idx, _ := toInt64(ck["index"])
						ordinal := thinkOrdinals[idx]
						if ordinal == 0 {
							thinkCount++
							ordinal = thinkCount
							thinkOrdinals[idx] = ordinal
							thinkTexts[ordinal] = ""
							changed = append(changed, steps.put(fmt.Sprintf("think:%d", ordinal), map[string]any{
								"kind": "think", "index": ordinal,
								"summary": "", "state": "running",
							}))
						}
						if txt, ok := ck["text"].(string); ok {
							thinkTexts[ordinal] += txt
						}
					}
				}
			case "turn/end":
				// 思考步骤落定：摘要取第一行（正文不进这一步）
				for ordinal, txt := range thinkTexts {
					key := fmt.Sprintf("think:%d", ordinal)
					if steps.steps[key] == nil {
						continue
					}
					steps.steps[key]["summary"] = firstLine(txt, 80)
					steps.steps[key]["state"] = "ok"
				}
				// 把仍在跑的步骤收成终态；异常/未标注状态也归一到 ok。
				steps.settleAll()
				for _, st := range steps.steps {
					state, _ := st["state"].(string)
					if state != "ok" && state != "error" && state != "stopped" {
						st["state"] = "ok"
					}
				}
				// ★ turn/end **之前**发一帧 full:true 的完整终态清单（若本轮有步骤）：
				// App 在 runningProcessId 非空→空的瞬间会把 liveStepsSnapshot 拍成
				// carriedSteps（useChatTurnProcess t4）；只有当它的 live store 已经
				// 收到完整的终态列表，carriedSteps 才有值、completed 行在
				// row.steps 为空时才有兜底数据。full:true = 整份替换该轮清单。
				// 顺序必须是：assistant/message → live-steps(full:true) → turn/end。
				if final := steps.all(); len(final) > 0 {
					if err := emitSteps(true, final); err != nil {
						return err
					}
				}
				changed = nil // 已用 full 快照替代增量帧
			}
			if len(changed) > 0 {
				if err := emitSteps(false, changed); err != nil {
					return err
				}
			}
			if err := route(ev); err != nil {
				return err
			}
		case <-batchCh:
			// 40ms 窗口到：把攒着的 assistant/chunk 发出去
			batchTimer = nil
			batchCh = nil
			if err := flushBatch(); err != nil {
				return err
			}
		case <-ticker.C:
			if err := writeEvent(map[string]any{
				"type": "session/heartbeat", "sessionId": sessionID, "at": time.Now().UnixMilli(),
			}); err != nil {
				return err
			}
		}
	}
}

// eventSeq 取一条帧里的 seq（session/event 包在内层 event 上）。
func eventSeq(payload map[string]any) int64 {
	if ev, ok := payload["event"].(map[string]any); ok {
		switch v := ev["seq"].(type) {
		case int64:
			return v
		case float64:
			return int64(v)
		}
	}
	switch v := payload["seq"].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// historyEvent 把一条历史消息折成 DSH 形状的内层事件。
//
// ★ 返回的是 `data:` 该写的内层事件（不带 session/event 外壳，不带 sessionId）：
//
//	{"type":"user/message"|"assistant/message","seq":N,"time":…,
//	 "data":{"turn":T,"message":{"role":…,"content":[…]}}}
func historyEvent(sessionID string, m map[string]any, seq, turn int64) (map[string]any, error) {
	role, _ := m["role"].(string)
	if role == "" {
		role = "user"
	}
	blocks, _ := m["blocks"].([]any)
	if blocks == nil {
		blocks = []any{}
	}
	inner := "user/message"
	if role == "assistant" {
		inner = "assistant/message"
	} else if role == "tool" {
		// 工具结果不单独成事件，并进上一条 assistant 的 content 更贴近 DSH；
		// 这里退化为 assistant/message，避免 App 侧出现无归属的消息。
		inner = "assistant/message"
	}
	if turn <= 0 {
		turn = 1
	}
	_ = sessionID
	// message 必带 id：App 用 String(message.id) 当消息身份，缺了会全是 "undefined"
	// （同一条消息在列表/折叠/步骤里互相覆盖）。id 按 seq 生成，回放与实时一致。
	msgID := fmt.Sprintf("user-%d", seq)
	source := map[string]any{"kind": "user"}
	if inner == "assistant/message" {
		msgID = fmt.Sprintf("assistant-%d", seq)
		source = map[string]any{"kind": "model"}
	} else if cid, _ := m["clientMessageId"].(string); cid != "" {
		// 回放的 user/message 也要让 App 能认出 clientMessageId：DSH 的消息 source.rpcId
		// 是 `mobile:<clientMessageId>`，App 的 clientMessageIdFromSource 从它剥出来。
		// 历史 item 的 clientMessageId 由 Messages() 带；事件与 item 必须是同一个值。
		source["rpcId"] = "mobile:" + cid
	}
	return map[string]any{
		"type": inner,
		"seq":  seq,
		"time": nowMs(),
		"data": map[string]any{
			"turn": turn,
			"message": map[string]any{
				"id":      msgID,
				"role":    role,
				"content": blocks,
				"source":  source,
			},
		},
	}, nil
}

// handleEventsStream 是 GET /api/mobile/v1/events/stream。
//
// 设备级事件流：转发所有会话的事件 + 心跳。
func (s *Server) handleEventsStream(ctx *Ctx, w http.ResponseWriter) error {
	seal := ctx.SealFrame()
	// 帧要加密时必须先声明 x-dsh-proto: 2，再写头（见 StartSSEWithProto 注释）。
	if err := StartSSEWithProto(w, seal != nil); err != nil {
		return err
	}

	// ★ 设备级流的帧形状（对齐 DSH lib/mobile/events.js 的 writeFrame）：
	//
	//	{"type":"device/event","version":1,"payload": <内层帧>}
	//
	// `payload` 里的 session/event 是**轻量版**（只留 type/seq/time），
	// 高频 chunk 直接不发（否则一个会话生成时每台配对的手机都会被灌爆）。
	// App 的 asDeviceEventEnvelope 只认 `type === 'device/event'` 且 payload 是对象。
	writeFrame := func(devicePayload map[string]any) error {
		return writeSSEFrameID(w, map[string]any{
			"type": "device/event", "version": 1, "payload": devicePayload,
		}, seal, "")
	}

	if err := writeFrame(map[string]any{
		"type": "device/heartbeat", "at": time.Now().UnixMilli(),
	}); err != nil {
		return err
	}

	// 简化：订阅通配频道（agentAPI 同时发到 "*"）
	ch, cancel := s.Bus.Subscribe("*")
	defer cancel()

	ticker := time.NewTicker(HeartbeatMs * time.Millisecond)
	defer ticker.Stop()

	// 设备级清单只关心这几类内层事件（对齐 events.js 的 LIST_EVENT_INNER）。
	listInner := map[string]bool{
		"turn/start": true, "turn/end": true, "session/title": true, "session/disposed": true,
	}

	for {
		select {
		case <-ctx.R.Context().Done():
			return nil
		case frame := <-ch:
			var payload map[string]any
			if err := json.Unmarshal(frame, &payload); err != nil {
				continue
			}
			if t, _ := payload["type"].(string); t == "session/event" {
				ev, _ := payload["event"].(map[string]any)
				if ev == nil {
					continue
				}
				innerType, _ := ev["type"].(string)
				if !listInner[innerType] {
					continue // 高频正文/工具帧不走设备流
				}
				// 轻量版：只留身份与时间，正文让手机按需拉 /session/messages
				light := map[string]any{
					"type": ev["type"], "seq": ev["seq"], "time": ev["time"],
				}
				payload = map[string]any{
					"type": "session/event", "sessionId": payload["sessionId"], "event": light,
				}
			}
			if err := writeFrame(payload); err != nil {
				return err
			}
		case <-ticker.C:
			if err := writeFrame(map[string]any{
				"type": "device/heartbeat", "at": time.Now().UnixMilli(),
			}); err != nil {
				return err
			}
		}
	}
}

// stableEventID 生成 SSE 记录的 `id:` 字段。
//
// 与 DSH 的 stableEventId 同规则：`session/event` 用 `<sessionId>:<seq>`；
// 其它帧用 payload 里现成的 id，没有就退回类型名（稳定，不引入随机数）。
func stableEventID(payload any) string {
	m, ok := payload.(map[string]any)
	if !ok {
		return ""
	}
	if m["type"] == "session/event" {
		ev, _ := m["event"].(map[string]any)
		if ev != nil {
			if seq, ok := toInt64(ev["seq"]); ok {
				if sid, ok := m["sessionId"].(string); ok && sid != "" {
					return fmt.Sprintf("%s:%d", sid, seq)
				}
			}
		}
	}
	for _, key := range []string{"eventId", "rpcId", "id", "approvalId"} {
		if v, ok := m[key].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// toInt64 尽量把 JSON 数字转成 int64。
func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}
