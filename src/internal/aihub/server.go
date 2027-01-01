package aihub

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"kite-agent/internal/command"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 设备密钥与标识的形状（对齐 DSH 的 DEVICE_KEY_RE / KEY_ID_RE）。
var (
	deviceKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	keyIDRe     = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// AuthError 是鉴权失败时的明文错误码。
const (
	AuthRevoked     = "device-revoked"
	AuthExpired     = "device-expired"
	AuthUnknown     = "unauthorized"
	AuthCodeMissing = "missing-credential"
)

// Server 是 AI-HUB 移动 API 的宿主。
//
// 一条 HTTP 服务同时承担：
//   - 配对（POST /api/mobile/v1/pair，不鉴权）
//   - 移动 API（其余 /api/mobile/v1/*，v2 信封 + 设备凭据鉴权）
//   - 控制台静态文件与 /api/relay/*（由 main 注册）
type Server struct {
	// InstanceID 是宿主实例号（8 位十六进制），配对与凭据都绑在它上面。
	InstanceID string
	// Credentials 是设备凭据库。
	Credentials *CredentialStore
	// Agent 是宿主能力（会话、状态）。为 nil 时相关端点回 not-implemented。
	Agent AgentAPI
	// Approvals 是工具越权执行的审批桥（approval/requested ↔ /approval/respond）。
	Approvals *approvalBroker
	// Questions 是 ask_user_question 的提问桥（question/requested ↔ /question/respond）。
	Questions *questionBroker
	// Uploads 是分片上传存储（/upload/* ↔ data/uploads/）。
	Uploads *uploadStore
	// Inbox 是会话级待发队列（next-step / next-turn ↔ session/queue）。
	Inbox *Inbox
	// SessionPermissions 是会话级档位写入（nil 时回退到 Permissions）。
	SessionPermissions func(sessionID, value string) error
	// SessionPermission 读某会话的档位（nil 时回退到 CurrentPermission）。
	SessionPermission func(sessionID string) string
	// Routes 是额外的业务路由（main 可注入）。
	Routes map[string]HandlerFunc
	// PublicRoutes 是不需要设备凭据的路径（配对前的探活必须能通）。
	//
	// 对齐 DSH：`/api/mobile/v1/health` 用 registerRoute 注册（不包 guarded），
	// 并在 test/mobile-routes.test.cjs 的 PUBLIC_ROUTES 里登记豁免理由。
	PublicRoutes map[string]bool
	// Streams 是流式（SSE）路由，优先于 Routes 匹配。
	Streams map[string]StreamFunc
	// Bus 是会话事件广播（流式订阅用）。
	Bus *EventBus
	// Commands 是斜杠命令注册表（nil 表示不支持命令）。
	Commands *command.Registry
	// CommandContext 提供命令执行时需要的环境。
	CommandContext func() *command.Context
	// WorkDir 用于 @ 引用展开与文件候选。
	WorkDir string
	// Models 返回模型目录（由 main 注入；nil 表示无模型能力）。
	Models func() (int, any)
	// SessionModel 返回某会话当前用的模型 id（nil 表示无会话模型概念）。
	SessionModel func(sessionID string) string
	// SessionProvider 返回某会话当前用的 provider 名（空表示用全局默认）。
	SessionProvider func(sessionID string) string
	// Permissions 切换权限档位（传 DSH 取值：read-only / workspace-write / danger-full-access）。
	Permissions func(value string) error
	// CurrentPermission 返回当前档位（DSH 取值）。
	CurrentPermission func() string
	// muxKey 是 mux 内部转发的免签名密钥（进程内随机，外部无法猜到）。
	muxKey string
	// Traffic 是进出字节计量器（/api/relay/traffic 的数据源）。
	Traffic *TrafficMeter
	// Head 返回 (known, seq)：会话是否存在、最新消息序号（/session/head）。
	Head func(sessionID string) (bool, int64)
	// ModelProvider 是当前 provider 名（用于 /session/models 的 current）。
	ModelProvider string
	// Rename 重命名会话。
	Rename func(sessionID, title string) error
	// Fork 从某条消息处分叉出新会话，返回新 sessionId（atSeq<=0 表示末尾）。
	Fork func(sessionID string, atSeq int64) (string, error)
	// Step 返回某一步的详情（App 点开步骤清单里的某一行时调用）。
	//
	// 持久位置：工具按 callID、seq / resultSeq；思考按 seq、index。
	// 返回 nil 表示这一步取不到（对应 DSH 的 404 step-not-found）。
	Step func(sessionID, kind, callID string, seq, index, resultSeq int64) map[string]any
	// ToolResults 返回会话的工具结果映射（callId → {isError, output, seq}）。
	//
	// 与 Messages 分开：工具消息**不作为 item 返回**（否则会被 App 渲染成对话气泡），
	// 但它们的内容要进 /session/messages 顶层的 `toolResults`。
	ToolResults func(sessionID string) map[string]any
	// Messages 返回会话的消息列表（DSH 的 blocks 形状；nil 表示无消息能力）。
	Messages func(sessionID string) []any
	// History 返回会话消息（用于流开头的**历史回放**；nil 表示不支持回放）。
	History func(sessionID string) []map[string]any

	mu            sync.Mutex
	pairingTicket string
	pairingCode   string
	pairingPolicy string
	lastPairingAt time.Time
	throttle      *throttle
	nonces        *nonceTable
	// agentSetup 是 AI 一键搭建的引导状态（面板读写）
	agentSetup map[string]any
	// relayCfg 是面板可写的连接配置
	relayCfg RelayConfig
	// localPort 是实际监听端口（面板构造地址用）
	localPort int
	// startedAt 是服务启动时间（traffic/selfCheck 的 since）
	startedAt int64
	// pairingDir 是配对状态落盘目录（为空则不落盘）
	pairingDir string

	logger func(format string, args ...any)
}

// AgentAPI 是宿主对 agent 的能力抽象。
//
// 定义成接口是为了让 aihub 不依赖 session / agent 包（避免环），
// 也让手机适配层可以单独测试。
type AgentAPI interface {
	// Status 返回宿主状态快照（版本、会话数、工具数、模型等）。
	Status() (map[string]any, error)
	// ListSessions 返回会话列表。
	ListSessions() ([]map[string]any, error)
	// CreateSession 建新会话，返回会话 id。
	CreateSession(model, workDir string) (string, error)
	// SendPrompt 往会话里发一条消息并执行一轮，返回结果文本。
	SendPrompt(sessionID, text string) (string, error)
	// SendPromptWithImages 带图片发送（图片是 data URL）。
	// 宿主不支持多模态时应返回 ErrImagesUnsupported，让端点降级。
	SendPromptWithImages(sessionID, text string, images []string) (string, error)
	// SteerPrompt 插话：注入到正在跑的回合，下一个模型回合就能看到。
	// 没有正在跑的回合时返回 ErrNoActiveTurn。
	SteerPrompt(sessionID, text string) error
	// QueuePrompt 排队：当前回合结束后再执行。
	// 没有正在跑的回合时也应能接受（即刻开始新一轮）。
	QueuePrompt(sessionID, text string) error
	// SetSessionModel 切换当前会话的模型与 provider（不写回全局默认）。
	//
	// provider 也要传：不同 provider 可以有同名模型，只记 model 会路由到错的端点。
	SetSessionModel(sessionID, provider, model string) error
	// DeleteSession 彻底删除一个会话（历史清理）。
	DeleteSession(sessionID string) error
	// Interrupt 打断当前回合，返回已生成的部分文本。
	Interrupt(sessionID string) (string, error)
	// IsRunning 报告会话是否正在执行回合。
	IsRunning(sessionID string) bool
	// SessionStats 返回会话统计。
	SessionStats(sessionID string) (map[string]any, error)
}

// ErrNoActiveTurn 表示会话没有在跑的回合。
var ErrNoActiveTurn = errors.New("会话当前没有在执行的回合")

// ErrImagesUnsupported 表示宿主不支持多模态输入。
var ErrImagesUnsupported = errors.New("宿主不支持图片输入")

// HandlerFunc 是一个已解信封的业务处理函数。
//
// ctx 里的 Body / Query 已经是明文，handler 一行业务代码都不用知道信封存在
// ——这与 DSH 的设计一致：信封在守卫层解，业务层拿到的是普通请求。
type HandlerFunc func(ctx *Ctx) (status int, payload any)

// Ctx 是一次已鉴权、已解信封的请求上下文。
type Ctx struct {
	// R 是原始请求
	R *http.Request
	// Server 是宿主
	Server *Server
	// Res 是信封结果（含密钥与设备记录）
	Res *OpenResult
	// Body 是明文请求体（GET 时为 nil）
	Body map[string]any
	// Query 是合并私密参数后的查询串
	Query string
	// Params 是解析后的查询参数
	Params url.Values
}

// Option 配置 Server。
type Option func(*Server)

// WithLogger 设置日志函数。
func WithLogger(f func(format string, args ...any)) Option {
	return func(s *Server) { s.logger = f }
}

// WithCommands 设置斜杠命令注册表与执行环境。
func WithCommands(reg *command.Registry, ctxFn func() *command.Context) Option {
	return func(s *Server) {
		s.Commands = reg
		s.CommandContext = ctxFn
	}
}

// WithPairingState 设置配对票据的持久化目录。
//
// 不设也能跑，但每次重启都会换票——手机扫的总是旧码，会报「二维码已失效」。
func WithPairingState(dir string) Option {
	return func(s *Server) { s.pairingDir = dir }
}

// WithHistory 注入会话历史（流回放用）。
func WithHistory(fn func(sessionID string) []map[string]any) Option {
	return func(s *Server) { s.History = fn }
}

// WithSessionProvider 注入「会话当前 provider」的查询。
//
// 必须单独注入：不同 provider 可以有同名模型，只回 model 会让 App 把
// provider 显示成全局默认值（实测表现为「切了模型但显示还是原来那个」）。
func WithSessionProvider(fn func(sessionID string) string) Option {
	return func(s *Server) { s.SessionProvider = fn }
}

// WithSessionModel 注入「会话当前模型」的查询。
func WithSessionModel(fn func(sessionID string) string) Option {
	return func(s *Server) { s.SessionModel = fn }
}

// WithMessages 注入会话消息列表。
// WithRename 注入会话重命名。
func WithRename(fn func(sessionID, title string) error) Option {
	return func(s *Server) { s.Rename = fn }
}

// WithFork 注入会话分叉。
func WithFork(fn func(sessionID string, atSeq int64) (string, error)) Option {
	return func(s *Server) { s.Fork = fn }
}

// WithStep 注入「取某一步详情」的查询。
func WithStep(fn func(sessionID, kind, callID string, seq, index, resultSeq int64) map[string]any) Option {
	return func(s *Server) { s.Step = fn }
}

// WithToolResults 注入工具结果映射的查询。
func WithToolResults(fn func(sessionID string) map[string]any) Option {
	return func(s *Server) { s.ToolResults = fn }
}

func WithMessages(fn func(sessionID string) []any) Option {
	return func(s *Server) { s.Messages = fn }
}

// WithPermissions 注入权限档位的读写。
func WithPermissions(set func(value string) error, get func() string) Option {
	return func(s *Server) { s.Permissions = set; s.CurrentPermission = get }
}

// WithSessionPermissions 注入**会话级**权限档位的读写（DSH 口径：权限属于会话）。
//
// sessionId 为空时宿主应回退到全局默认。老调用方不传这个 Option 时，
// /session/permissions 仍走 WithPermissions 的全局通道（向后兼容）。
func WithSessionPermissions(
	set func(sessionID, value string) error,
	get func(sessionID string) string,
) Option {
	return func(s *Server) {
		s.SessionPermissions = set
		s.SessionPermission = get
	}
}

// WithHead 注入「会话是否存在 + 最新 seq」。
func WithHead(fn func(sessionID string) (bool, int64)) Option {
	return func(s *Server) { s.Head = fn }
}

// WithModels 注入模型目录。
func WithModels(fn func() (int, any)) Option {
	return func(s *Server) { s.Models = fn }
}

// WithWorkDir 设置 @ 引用展开的工作目录。
func WithWorkDir(dir string) Option {
	return func(s *Server) { s.WorkDir = dir }
}

// WithAgent 设置宿主能力。
func WithAgent(a AgentAPI) Option {
	return func(s *Server) { s.Agent = a }
}

// NewServer 构造移动 API 宿主。
func NewServer(instanceID string, creds *CredentialStore, opts ...Option) (*Server, error) {
	if instanceID == "" {
		return nil, errInstanceID
	}
	s := &Server{
		InstanceID:    instanceID,
		Credentials:   creds,
		Routes:        map[string]HandlerFunc{},
		PublicRoutes:  map[string]bool{},
		pairingPolicy: "allow",
		throttle:      newThrottle(),
		nonces:        newNonceTable(),
		Traffic:       NewTrafficMeter(),
		Inbox:         NewInbox(inboxMaxItems),
	}
	for _, o := range opts {
		o(s)
	}
	if s.logger == nil {
		s.logger = func(string, ...any) {}
	}
	ticket, err := NewTicket()
	if err != nil {
		return nil, err
	}
	code, err := NewCode()
	if err != nil {
		return nil, err
	}
	s.pairingTicket = ticket
	s.pairingCode = code
	// 优先恢复上次持久化的票据：否则每次重启都会换票，
	// 而手机扫的是屏幕上的旧码 —— 实测会报「这张二维码已经失效了」。
	if s.pairingDir != "" {
		s.LoadPairingState(s.pairingDir)
	}
	s.startedAt = time.Now().UnixMilli()
	s.Bus = NewEventBus()
	s.registerCoreRoutes()
	s.registerCoreStreams()
	return s, nil
}

// log 打印日志。
func (s *Server) log(format string, args ...any) { s.logger(format, args...) }

// SetLogger 替换日志函数。
func (s *Server) SetLogger(f func(string, ...any)) {
	if f != nil {
		s.logger = f
	}
}

// TicketQR 返回当前配对票据（给控制台生成二维码用）。
func (s *Server) TicketQR() string { return s.Ticket() }

// Handler 返回 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	return TrafficMiddleware(s.Traffic, s.handler())
}

// handler 是真正的路由分发（拆出来便于包中间件）。
func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	// ★ WebSocket mux：App 聊天页的**主通道**（SSE 只是降级）。
	//
	// 必须用**精确路径**注册：ServeMux 按最长前缀匹配，
	// 挂在 "/" 上会被下面的 APIBase 前缀先吃掉（实测踩过，一直 404）。
	// 原来对 /mux 回 404 时，App 长期降级到轮询 session/messages，
	// 表现为「消息隔几秒蹦出来」「正在处理计时对不上」——用户反馈的流问题。
	mux.Handle(APIBase+"mux", s.MuxHandler(muxInner(s)))
	mux.HandleFunc(APIBase+"pair", s.HandlePair)
	// ★ 局域网别名：与 DSH 的 `/__lan_pair` 同理。
	//
	// 契约原文：「web 口（DSH 面板端口）与局域网口都注册了别名 /__lan_pair，
	// 与本文路径共用同一处理和凭据；**手机对非中转地址（手填公网直连指向 web 口）
	// 固定打这个旧入口**」。
	//
	// 实测踩过：手机对局域网地址配对时打的是 /__lan_pair，没注册这个别名就 404，
	// App 直接把那张二维码判成「已经失效了」，服务端日志里连 /pair 都不会出现。
	mux.HandleFunc("/__lan_pair", s.HandlePair)
	mux.HandleFunc(APIBase, s.handleGuarded)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// 非移动 API 路径：交给注入的路由（控制台、/api/relay/*）
		if h, ok := s.Routes[r.URL.Path]; ok {
			s.handlePlain(w, r, h)
			return
		}
		// 页面类路径（/api/relay/panel/*）不该被兜底成 JSON：
		// 直接 404，避免"打开某个页面却拿到一段 JSON"。
		if strings.HasPrefix(r.URL.Path, "/api/relay/panel/") {
			http.NotFound(w, r)
			return
		}
		// /api/relay/* 的兜底：面板调了很多我们没实现的接口，
		// 404 会让页面在加载阶段抛错，回 unsupported 则降级成"该功能不可用"。
		if strings.HasPrefix(r.URL.Path, "/api/relay/") {
			s.handlePlain(w, r, func(_ *Ctx) (int, any) { return relayUnsupported(r.URL.Path) })
			return
		}
		http.NotFound(w, r)
	})
	return mux
}

// handleGuarded 是鉴权 + 解信封的统一入口。
func (s *Server) handleGuarded(w http.ResponseWriter, r *http.Request) {
	path := SignedPath(r.URL.Path)
	// 请求日志：排查"手机连不过来"时唯一可靠的现场。
	//
	// 带上 query：排查「流为什么收不到」时，`resumeSeq` / `sessionId` 是关键字段，
	// 只打 path 等于把最重要的信息丢了（实测踩过，白查两轮）。
	if r.URL.RawQuery != "" {
		s.log("%s %s?%s from %s", r.Method, path, r.URL.RawQuery, r.RemoteAddr)
	} else {
		s.log("%s %s from %s", r.Method, path, r.RemoteAddr)
	}
	// 流式路由必须在普通路由**之前**判定：它只注册在 Streams 里，
	// 若先查 Routes 就会直接 404（实测踩过，表现为手机侧永远收不到过程事件）。
	if s.Streams != nil {
		if sf, ok := s.Streams[path]; ok {
			s.handleStreamed(w, r, sf, path)
			return
		}
	}

	handler, ok := s.Routes[path]
	if !ok {
		// 未注册的移动 API：回明文 404，App 能直接读懂
		writeJSON(w, 404, map[string]any{
			"ok":    false,
			"error": map[string]any{"code": "not-found", "message": "未注册的移动端接口：" + path},
		})
		return
	}

	// 公开路由（配对前的探活）：**完全跳过守卫与信封**。
	//
	// 对齐 DSH：`/health` 用 registerRoute 注册，连 envelope 都不走——
	// App 的探活请求只有方法+路径，没有 X-Dsh-* 头也没有请求体。
	// 若还去解信封，会回 400 e2ee-bad-envelope，App 同样判定宿主不可用。
	if s.PublicRoutes[path] {
		ctx := &Ctx{R: r, Server: s, Params: urlValues(r.URL.RawQuery)}
		status, payload := handler(ctx)
		writeJSON(w, status, payload)
		s.log("%s %s from %s -> %d (public)", r.Method, path, r.RemoteAddr, status)
		return
	}

	// ── 鉴权（明文失败，让 App 能读懂原因）──
	outcome := s.authOutcome(r)
	if !outcome.OK {
		code := AuthUnknown
		msg := "缺少或无效的移动凭据"
		switch outcome.Reason {
		case "revoked":
			code, msg = AuthRevoked, "这台设备已被解除绑定，请重新扫码"
		case "expired":
			code, msg = AuthExpired, "授权已过期，请重新扫码"
		case "credential-unknown":
			code, msg = AuthUnknown, "本机没有签发过这枚凭据，请重新扫码"
		}
		writeJSON(w, 401, map[string]any{"ok": false, "error": map[string]any{"code": code, "message": msg}})
		return
	}

	raw, envErr := readBody(w, r)
	if envErr != nil {
		writeJSON(w, envErr.Status, map[string]any{"ok": false, "error": map[string]any{"code": envErr.Code, "message": envErr.Msg}})
		return
	}

	// ── 解信封 ──
	//
	// mux 内部转发走快速通道：跳过签名校验，只保留设备鉴权。
	//
	// 为什么需要：签名绑定了「App → mux」那一跳的路径/query/body 摘要，
	// 我们在 mux 里重新构造请求后必然对不上（实测回 400「签名不匹配」）。
	// 门槛是「来自本机回环 + 密钥匹配」，外部请求带这个头无效。
	var res *OpenResult
	var err *EnvelopeError
	if s.isMuxInternal(r) {
		// mux 帧里的 body 可能是明文 JSON（自研测试/老客户端），
		// 也可能是 v2 信封（App 真实行为，实测 body={"c":"…","v":2}）。
		// 按内容判定，不要靠写死的头。
		if looksLikeEnvelope(raw) {
			res, err = s.OpenRequestNoSig(r, raw)
		} else {
			res, err = s.openPlainRequest(r, raw)
		}
	} else {
		res, err = s.OpenRequest(r, raw)
	}
	if err != nil {
		// 信封错误永远明文（App 必须先读懂原因）
		body := map[string]any{"ok": false, "error": map[string]any{"code": err.Code, "message": err.Msg}}
		for k, v := range err.Extra {
			body[k] = v
		}
		writeJSON(w, err.Status, body)
		return
	}

	ctx := &Ctx{R: r, Server: s, Res: res, Body: res.Body, Query: res.Query}
	if res.Query != "" {
		if p, err := url.ParseQuery(res.Query); err == nil {
			ctx.Params = p
		}
	}
	if ctx.Params == nil {
		ctx.Params = url.Values{}
	}

	// ── 业务 ──
	status, payload := handler(ctx)

	// 记录状态码：排查「App 拿到什么」时必需
	s.log("%s %s from %s -> %d", r.Method, path, r.RemoteAddr, status)

	// ── 封包 ──
	out := s.SealResponse(r, res, status, payload)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)

	// 鉴权通过后顺手记最近交互（不影响响应）
	s.Credentials.Touch(outcome.Record)
}

// handlePlain 处理非移动 API 的普通路由（控制台、/api/relay/*）。
func (s *Server) handlePlain(w http.ResponseWriter, r *http.Request, h HandlerFunc) {
	// 面板请求的现场日志：/api/relay/* 走这条路，以前不打日志，
	// 排查「面板为什么拿不到二维码」时完全看不到现场。
	s.log("%s %s from %s", r.Method, r.URL.RequestURI(), r.RemoteAddr)
	ctx := &Ctx{R: r, Server: s, Params: r.URL.Query()}
	status, payload := h(ctx)
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, payload)
}

// authOutcome 判定请求的鉴权结果。
//
// 对齐 DSH 的顺序：
//
//  1. X-Dsh-Device-Credential 头
//  2. Authorization: Bearer
//  3. 查库；查得到以记录为准（吊销 / 过期立即拒），查不到就是 credential-unknown
//
// 通过时若剩余有效期不到一半，顺手续期（滑动过期）。
func (s *Server) authOutcome(r *http.Request) AuthOutcome {
	presented := strings.TrimSpace(r.Header.Get("X-Dsh-Device-Credential"))
	if presented == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(h), "bearer ") {
			presented = strings.TrimSpace(h[len("bearer "):])
		}
	}
	if presented == "" {
		return AuthOutcome{Reason: "unauthorized"}
	}
	rec := s.Credentials.Lookup(presented, s.InstanceID)
	if rec == nil {
		return AuthOutcome{Reason: "credential-unknown"}
	}
	if rec.RevokedAt != 0 {
		return AuthOutcome{Reason: "revoked"}
	}
	now := time.Now()
	if rec.ExpiresAt != 0 && rec.ExpiresAt <= now.UnixMilli() {
		return AuthOutcome{Reason: "expired"}
	}
	_ = s.Credentials.Renew(rec)
	return AuthOutcome{OK: true, Reason: "ok", Record: rec}
}

// PresentedCredential 暴露凭据提取逻辑（供测试与诊断）。
func PresentedCredential(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get("X-Dsh-Device-Credential"))
	if v != "" {
		return v
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[len("bearer "):])
	}
	return ""
}

// registerCoreRoutes 注册核心端点（P1：手机上能对话的最小集）。
func (s *Server) registerCoreRoutes() {
	// 状态与心跳
	s.Routes[APIBase+"status"] = s.handleStatus
	s.Routes[APIBase+"health"] = s.handleHealth
	// /health 是**公开**的：App 在配对之前先探活，拿不到 200 就直接判定
	// 「这张二维码已经失效了」。实测踩过这个坑。
	s.PublicRoutes[APIBase+"health"] = true

	// 会话
	s.Routes[APIBase+"sessions"] = s.handleSessions
	s.Routes[APIBase+"session/new"] = s.handleSessionNew
	s.Routes[APIBase+"session/send"] = s.handleSessionSend
	s.Routes[APIBase+"session/stop"] = s.handleSessionStop
	s.Routes[APIBase+"session/stats"] = s.handleSessionStats

	// 诊断与插件更新检查：App 会探测，404 会让它把宿主判成"不完整"
	s.Routes[APIBase+"relay/diagnostics"] = s.handleRelayDiagnostics
	s.Routes[APIBase+"plugin/update/status"] = s.handlePluginUpdateStatus
	s.Routes[APIBase+"plugin/update/check"] = s.handlePluginUpdateCheck

	// 监控视图（App 首页/侧边栏的状态汇总，带 rev 长轮询）
	s.Routes[APIBase+"monitor"] = s.handleMonitor
	// 隧道登记（Tailcat）：本项目没接 tailcat，如实回 503 让 App 降级
	s.Routes[APIBase+"tunnel"] = s.handleTunnel
	// P2P 会合：没有 p2p 能力时回空候选，App 会跳过这条通道
	s.Routes[APIBase+"p2p/rendezvous"] = s.handleRendezvous

	// 连接信息：App 配对后与切网时靠它刷新地址（心跳同源）
	s.Routes[APIBase+"connection-info"] = s.handleConnectionInfo

	// 打断后的摘要
	s.Routes[APIBase+"session/stop-summary"] = s.handleStopSummary

	// 置顶 / 归档（对齐 DSH 的 workspace/*）
	s.Routes[APIBase+"workspace/pin-session"] = func(c *Ctx) (int, any) {
		return s.handleSessionArchiveAction(c, func(p WorkspaceProvider, id string) error { return p.PinSession(id) })
	}
	s.Routes[APIBase+"workspace/unpin-session"] = func(c *Ctx) (int, any) {
		return s.handleSessionArchiveAction(c, func(p WorkspaceProvider, id string) error { return p.UnpinSession(id) })
	}
	s.Routes[APIBase+"workspace/archive-session"] = func(c *Ctx) (int, any) {
		return s.handleSessionArchiveAction(c, func(p WorkspaceProvider, id string) error { return p.ArchiveSession(id) })
	}
	s.Routes[APIBase+"workspace/unarchive-session"] = func(c *Ctx) (int, any) {
		return s.handleSessionArchiveAction(c, func(p WorkspaceProvider, id string) error { return p.UnarchiveSession(id) })
	}

	// 工作区与目录浏览（照 DSH 的 workspace/* 与 directory/*）
	s.Routes[APIBase+"workspaces"] = s.handleWorkspaces
	s.Routes[APIBase+"workspace/create"] = s.handleWorkspaceCreate
	s.Routes[APIBase+"workspace/rename"] = s.handleWorkspaceRename
	s.Routes[APIBase+"workspace/delete"] = s.handleWorkspaceDelete
	s.Routes[APIBase+"workspace/move"] = s.handleWorkspaceMove
	s.Routes[APIBase+"workspace/move-session"] = s.handleWorkspaceMoveSession
	s.Routes[APIBase+"workspace/add-directory"] = s.handleWorkspaceAddDirectory
	s.Routes[APIBase+"workspace/clear-archived"] = s.handleClearArchived
	s.Routes[APIBase+"directory/list"] = s.handleDirectoryList
	s.Routes[APIBase+"directory/roots"] = s.handleDirectoryRoots
	s.Routes[APIBase+"directory/create"] = s.handleDirectoryCreate

	// 统计总览（手机统计页）
	s.Routes[APIBase+"stats/overview"] = s.handleStatsOverview
	s.Routes[APIBase+"stats/sessions"] = s.handleStatsSessions

	// 会话详情 / 已读 / 模型目录 / 选模型
	s.Routes[APIBase+"session"] = s.handleSessionDetail
	s.Routes[APIBase+"session/read"] = s.handleSessionRead
	// 消息正文：App 打开会话时靠它渲染历史
	s.Routes[APIBase+"session/messages"] = s.handleSessionMessages
	s.Routes[APIBase+"session/models"] = s.handleSessionModels
	// 权限三档：App 的状态栏 / 设置里切 view / workspace / full
	s.Routes[APIBase+"session/permissions"] = s.handleSessionPermissions
	// 审批结论回传（App 点「允许一次 / 拒绝」时打这条）
	s.Routes[APIBase+"approval/respond"] = s.handleApprovalRespond
	// 提问卡回答回传（App 点提交/跳过时打这条）
	s.Routes[APIBase+"question/respond"] = s.handleQuestionRespond
	// 分片上传（App 传图/文件）：begin → chunk → finish → abort
	s.Routes[APIBase+"upload/begin"] = s.handleUploadBegin
	s.Routes[APIBase+"upload/chunk"] = s.handleUploadChunk
	s.Routes[APIBase+"upload/finish"] = s.handleUploadFinish
	s.Routes[APIBase+"upload/abort"] = s.handleUploadAbort
	// 上传/附件字节只读接口（调试与验证）
	s.Routes[APIBase+"session/attachment"] = s.handleSessionAttachment
	// 会话头：App 打开会话时先问「这条会话我知道吗、最新 seq 是多少」
	s.Routes[APIBase+"session/head"] = s.handleSessionHead
	// Agent 预设（我们只有内置的 standard 一档，但 App 的会话头要读这份名单）
	s.Routes[APIBase+"agent-presets"] = s.handleAgentPresets
	// 轮次大纲：会话详情页的「本轮都聊了啥」
	s.Routes[APIBase+"session/turn-outline"] = s.handleTurnOutline
	// 单轮步骤：没存档时按 DSH 的口径回 turn-not-found
	s.Routes[APIBase+"session/turn-steps"] = s.handleTurnSteps
	// 以下是「打开会话就会问」的高频端点：回 not-implemented 会让 App 刷错误提示，
	// 回 200 + 空集合才是正确降级（对齐 DSH 的空状态）。
	s.Routes[APIBase+"schedule/list"] = s.handleScheduleList
	s.Routes[APIBase+"host-notice"] = s.handleHostNotice
	s.Routes[APIBase+"skills"] = s.handleSkills
	s.Routes[APIBase+"extension/cards"] = s.handleExtensionCards
	s.Routes[APIBase+"plugin/self"] = s.handlePluginSelf
	s.Routes[APIBase+"host-settings"] = s.handleHostSettings
	// 写设置：App 切「默认权限预设」走的就是这条
	s.Routes[APIBase+"host-settings/mutate"] = s.handleHostSettingsMutate

	// 以下都是「打开会话就会问」的端点：回 404 会让 App 降级重试，回空状态才是正确姿势。
	s.Routes[APIBase+"git/worktree/state"] = s.handleGitWorktreeState
	s.Routes[APIBase+"subagents"] = s.handleSubagents
	s.Routes[APIBase+"voice/speak-capabilities"] = s.handleVoiceSpeakCapabilities

	// 聊天链路补齐：重命名 / 分支 / 队列编辑 / 文件读取（@ 引用展开时要读正文）
	s.Routes[APIBase+"session/rename"] = s.handleSessionRename
	s.Routes[APIBase+"session/fork"] = s.handleSessionFork
	s.Routes[APIBase+"session/queue/update"] = s.handleSessionQueueUpdate
	s.Routes[APIBase+"session/artifacts"] = s.handleSessionArtifacts

	// 单步详情：App 点开步骤清单里的某一行时取参数/输出/思考全文
	s.Routes[APIBase+"session/step"] = s.handleSessionStep
	s.Routes[APIBase+"session/select-model"] = s.handleSelectModel

	// 历史清理（删除会话）
	s.Routes[APIBase+"session/delete"] = s.handleSessionDelete

	// 命令目录与文件引用（输入法 / 自动补全的数据源）
	s.Routes[APIBase+"commands"] = s.handleCommands
	s.Routes[APIBase+"file-references"] = s.handleFileReferences

	// 以下端点手机 App 会打，但基础框架阶段先明确回 not-implemented，
	// 而不是 404 —— 404 会让 App 以为「路由不存在」，not-implemented 是「有这功能但没做」。
	s.Routes[APIBase+"session/children"] = s.handleSessionChildren
	for _, p := range []string{
		"session/search",
	} {
		s.Routes[APIBase+p] = s.handleNotImplemented
	}
}

// RegisterRoute 注册一个业务路由（路径必须以 /api/mobile/v1/ 开头）。
func (s *Server) RegisterRoute(path string, h HandlerFunc) {
	if !strings.HasPrefix(path, APIBase) {
		path = APIBase + strings.TrimPrefix(path, "/")
	}
	s.Routes[path] = h
}

// handleNotImplemented 回明确的「未实现」而不是 404。
func (s *Server) handleNotImplemented(ctx *Ctx) (int, any) {
	return 200, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    "not-implemented",
			"message": "kite-agent 尚未实现该接口：" + SignedPath(ctx.R.URL.Path),
		},
	}
}

// errInstanceID 是实例号为空时的错误。
var errInstanceID = &serverError{"实例号不能为空"}

type serverError struct{ msg string }

func (e *serverError) Error() string { return e.msg }

// nowMs 是统一的时间源。
func nowMs() int64 { return time.Now().UnixMilli() }

// handleStreamed 处理流式（SSE）路由。
//
// 与普通路由同样要过鉴权与解信封，但响应由处理函数自己写（不能被 JSON 包）。
func (s *Server) handleStreamed(w http.ResponseWriter, r *http.Request, fn StreamFunc, path string) {
	outcome := s.authOutcome(r)
	if !outcome.OK {
		code := AuthUnknown
		msg := "缺少或无效的移动凭据"
		switch outcome.Reason {
		case "revoked":
			code, msg = AuthRevoked, "这台设备已被解除绑定，请重新扫码"
		case "expired":
			code, msg = AuthExpired, "授权已过期，请重新扫码"
		case "credential-unknown":
			code, msg = AuthUnknown, "本机没有签发过这枚凭据，请重新扫码"
		}
		writeJSON(w, 401, map[string]any{"ok": false, "error": map[string]any{"code": code, "message": msg}})
		return
	}

	raw, envErr := readBody(w, r)
	if envErr != nil {
		writeJSON(w, envErr.Status, map[string]any{"ok": false, "error": map[string]any{"code": envErr.Code, "message": envErr.Msg}})
		return
	}
	// 与 handleGuarded 同一套免签判定：
	// mux 内部转发的请求签名对不上（签名绑的是 App→mux 那一跳的字节），
	// 走快速通道；mux 帧里的 body 又是明文，用 openPlainRequest。
	//
	// 实测踩过：只在这一处漏了判定，表现是「通过 mux 订阅 SSE 报签名三件套不全」。
	var res *OpenResult
	var err *EnvelopeError
	if s.isMuxInternal(r) {
		if looksLikeEnvelope(raw) {
			res, err = s.OpenRequestNoSig(r, raw)
		} else {
			res, err = s.openPlainRequest(r, raw)
		}
	} else {
		res, err = s.OpenRequest(r, raw)
	}
	if err != nil {
		body := map[string]any{"ok": false, "error": map[string]any{"code": err.Code, "message": err.Msg}}
		for k, v := range err.Extra {
			body[k] = v
		}
		writeJSON(w, err.Status, body)
		return
	}

	params := urlValues(res.Query)
	ctx := &Ctx{R: r, Server: s, Res: res, Body: res.Body, Query: res.Query, Params: params}

	if err := fn(ctx, w); err != nil && err != contextCanceled() {
		s.log("stream %s: %v", path, err)
	}
}

// urlValues 解析查询串（空串返回空表）。
func urlValues(q string) urlValuesT {
	v, err := parseQuery(q)
	if err != nil || v == nil {
		return emptyValues()
	}
	return v
}

// urlValuesT 是 url.Values 的别名，避免在 server.go 里重复导入。
type urlValuesT = map[string][]string

// emptyValues 返回空查询表。
func emptyValues() urlValuesT { return urlValuesT{} }

// parseQuery 解析查询串。
func parseQuery(q string) (urlValuesT, error) {
	if q == "" {
		return urlValuesT{}, nil
	}
	v, err := url.ParseQuery(q)
	if err != nil {
		return nil, err
	}
	out := urlValuesT{}
	for k, vals := range v {
		out[k] = vals
	}
	return out, nil
}

// contextCanceled 返回 context.Canceled（用于忽略客户端断开的错误日志）。
func contextCanceled() error { return context.Canceled }

// RouteCount 返回已注册的业务路由数（启动日志用）。
func (s *Server) RouteCount() int { return len(s.Routes) }

// StreamCount 返回已注册的流式路由数（启动日志用）。
func (s *Server) StreamCount() int { return len(s.Streams) }

// looksLikeEnvelope 判断原始请求体是不是 v2 信封：{"v":2,"c":"…"}。
//
// mux 转发的 body 两种形状都可能出现（App 加密、自研工具发明文），
// 用内容判定比信任某个内部头可靠。
func looksLikeEnvelope(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		V int    `json:"v"`
		C string `json:"c"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false
	}
	return env.V == ProtoVersion && env.C != ""
}

// PublishRaw 把一帧原始 JSON 投进会话事件总线。
//
// 用途：审批卡（approval/requested / approval/resolved）等**顶层控制帧** ——
// 它们不是 session/event，不能走 agentAPI.publishSessionEvent（那会套外壳，
// App 的 deliverFrame 认不出）。session/stream 会把它们原样转发。
func (s *Server) PublishRaw(sessionID string, frame []byte) {
	if s == nil || s.Bus == nil {
		return
	}
	s.Bus.Publish(sessionID, frame)
	s.Bus.Publish("*", frame)
}

// PublishQueue 广播某会话的 `session/queue` 快照（入队/出队/编辑/删除后都要发）。
//
// 这是**顶层控制帧**（不是 session/event）：App 的 deliverFrame 直接按
// `type === 'session/queue'` 收，套外壳反而认不出。
func (s *Server) PublishQueue(sessionID string) {
	if s == nil || s.Bus == nil || sessionID == "" {
		return
	}
	frame, err := json.Marshal(map[string]any{
		"type": "session/queue", "sessionId": sessionID, "items": s.QueueItems(sessionID),
	})
	if err != nil {
		return
	}
	s.Bus.Publish(sessionID, frame)
	s.Bus.Publish("*", frame)
}

// QueueItems 返回某会话的待发快照（`Inbox` 未启用时回空数组，绝不回 nil ——
// App 的 `Array.isArray(items)` 失败会整帧静默丢弃，排队条一次都不显示）。
func (s *Server) QueueItems(sessionID string) []map[string]any {
	if s == nil || s.Inbox == nil {
		return []map[string]any{}
	}
	return s.Inbox.Items(sessionID)
}

// UploadBytes 按 uploadId 读回已完成上传的字节与媒体类型（**只读**访问器）。
//
// 用途：会话里只持久化图片**引用**（见 llm.ImageRef），历史回看时由 main 包按引用
// 读回字节。`uploadStore` 是未导出类型，这里只暴露「按 id 读一个已完成文件」这
// 一项能力 —— 不能列目录、不能写、不能删。
//
// 文件已被清理 / 编号不认识 / 读到空文件都回 ok=false，调用方据此**跳过该图**
// （不报错、不回 500）。
func (s *Server) UploadBytes(uploadID string) ([]byte, string, bool) {
	if s == nil || s.Uploads == nil || uploadID == "" {
		return nil, "", false
	}
	d, ok := s.Uploads.Resolve(uploadID)
	if !ok {
		return nil, "", false
	}
	raw, err := os.ReadFile(d.Path)
	if err != nil || len(raw) == 0 {
		return nil, "", false
	}
	return raw, d.MediaType, true
}

// AttachmentAvailable 报告按 attachmentId 还能不能取到字节。
//
// **只做元数据检查**（文件是否还在），一个字节都不读：投影层靠它决定
// 「给引用」还是「降级成 unavailableImages」——一张图没了不能让整页消息 500。
func (s *Server) AttachmentAvailable(attachmentID string) bool {
	if s == nil || s.Uploads == nil || attachmentID == "" {
		return false
	}
	d, err := s.Uploads.ResolveByAttachment("", attachmentID)
	if err != nil {
		return false
	}
	st, statErr := os.Stat(d.Path)
	return statErr == nil && !st.IsDir() && st.Size() > 0
}

// ClientMessageID 是本轮发送里客户端给的关联键（可选）。
//
// App 的每条待发送消息都带 `clientMessageId`（实测形如 `mobile-1798731585479-2apt9tsd`），
// 服务端必须在 `user/message` 事件里原样回带，App 才能把本地乐观气泡与流式事件对上；
// 对不上时会出现「回复排在消息上面」「一直显示已交给 AI」这类错乱。
type ClientMessageID string

// revisionFn 是可选的清单版本号提供者（用于 /workspaces 等别的清单）。
type revisionFn func() string

// contentRevision 把一组 item 折成稳定的版本号。
//
// 对完整有序清单的 JSON 做稳定哈希；支持 map 条目及其他 JSON 列表类型。
// 内容不变 → 哈希不变；字段或数组顺序变化 → 哈希变化。
//
// 为什么不用时间戳：App 会把 revision 当作「要不要重新拉」的判据，
// 时间戳每次都变会让它无限重拉（实测触发 React maximum update depth）。
func (s *Server) contentRevision(items any) string {
	// 对齐 DSH shared/list-revision.js 的 stableRevision：对**整份清单**做 sha1
	// （不是只对 id+updatedAt），任何字段变了 revision 才会变；Go 的
	// encoding/json 对 map 键排序，序列化是确定性的。
	// 16 个十六进制字符（与 DSH 同长，便于日志比对）。
	raw, err := json.Marshal(items)
	if err != nil {
		return ""
	}
	sum := sha1.Sum(raw)
	return hex.EncodeToString(sum[:])[:16]
}
