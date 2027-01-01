package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/backup"
	"kite-agent/internal/command"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/panel"
	"kite-agent/internal/perm"
	"kite-agent/internal/session"
	"kite-agent/internal/stats"
	"kite-agent/internal/tool"
	"kite-agent/internal/workspace"
)

// serveOptions 是 serve 子命令的参数。
type serveOptions struct {
	Addr       string
	InstanceID string
	DataDir    string
	PairPolicy string
	Permission string
}

// serveCmd 启动 AI-HUB 移动端 API 宿主。
//
// 这是一条独立于 CLI 的运行形态：常驻进程，手机通过 /api/mobile/v1/* 接入。
func serveCmd(cfg *config.Config, store *session.Store, reg *tool.Registry, gate *perm.Gate, todos *agent.TodoStore, cmds *command.Registry, opts serveOptions) error {
	if opts.Addr == "" {
		// 默认监听所有网卡（**双栈**）：IPv4 走局域网，IPv6 走公网直连。
		//
		// 用 "[::]" 而不是 "0.0.0.0"：Linux 上 :: 同时接受 v4-mapped 连接，
		// 这样一个端口同时覆盖局域网 IPv4 与手机蜂窝网络的 IPv6 ——
		// 后者可以在没有任何隧道的情况下直连。
		opts.Addr = "[::]:3081"
	}
	if opts.DataDir == "" {
		opts.DataDir = filepath.Join(filepath.Dir(cfg.SessionDir), "aihub")
	}
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return fmt.Errorf("创建数据目录失败: %w", err)
	}

	// 实例号：首次启动生成，之后固定（凭据与二维码都绑在它上面）
	instanceID := strings.TrimSpace(opts.InstanceID)
	if instanceID == "" {
		instanceID = loadOrCreateInstanceID(filepath.Join(opts.DataDir, "instance-id"))
	}

	creds, err := aihub.OpenCredentialStore(filepath.Join(opts.DataDir, "credentials.json"))
	if err != nil {
		return err
	}
	// 用量账本（字段形状对齐 DSH 的 mobile-stats.json，手机端统计页读它）
	statsStore, err := stats.OpenStore(filepath.Join(opts.DataDir, "mobile-stats.json"))
	if err != nil {
		return err
	}
	wsStore, err := workspace.Open(filepath.Join(opts.DataDir, "workspaces.json"))
	if err != nil {
		return err
	}
	// 首次运行没有任何工作区时，自动建一个指向工作目录的默认工作区。
	//
	// 手机端侧边栏是**按工作区分组**的：一个都没有时整页空白，
	// 用户会以为「配上了但什么都用不了」。
	if len(wsStore.List()) == 0 {
		title := "默认工作区"
		if base := filepath.Base(cfg.WorkDir); base != "" && base != "." && base != "/" {
			title = base
		}
		if w, err := wsStore.Create(title, cfg.WorkDir); err == nil {
			fmt.Fprintf(os.Stderr, "  工作区 首次运行，已创建「%s」→ %s\n", w.Title, w.MainDirectory())
		}
	}
	// 回填：把已有会话按 cwd 归到工作区。
	//
	// 手机端侧边栏是「工作区 → 会话」两层。工作区刚建出来时 sessionIds 是空的，
	// 而手机只显示工作区里的会话 —— 表现就是「配上了但打开是空的」。
	{
		ids, _ := store.ListWith(session.StoreListOptions{IncludeArchived: true})
		attached := 0
		for _, id := range ids {
			if _, ok := wsStore.WorkspaceOf(id); ok {
				continue
			}
			sess, err := store.Open(id)
			if err != nil {
				continue
			}
			cwd := sess.Meta.WorkDir
			sess.Close()
			if wid, err := wsStore.EnsureSession(id, cwd); err == nil && wid != "" {
				attached++
			}
		}
		if attached > 0 {
			fmt.Fprintf(os.Stderr, "  工作区 已回填 %d 个会话到工作区\n", attached)
		}
	}

	api := &agentAPI{
		cfg:         cfg,
		store:       store,
		reg:         reg,
		gate:        gate,
		todos:       todos,
		stats:       statsStore,
		ws:          wsStore,
		controls:    map[string]*agent.Control{},
		active:      map[string]bool{},
		sessionPerm: map[string]perm.Level{},
		backupDir:   filepath.Join(filepath.Dir(cfg.SessionDir), "backups"),
	}
	// 启动时清理过期备份：删除前备份保留 7 天，小时快照保留 24 小时。
	if n, err := backup.Prune(api.backupDir, 7*24*time.Hour); err == nil && n > 0 {
		fmt.Fprintf(os.Stderr, "  备份 已清理过期删除备份 %d 个（保留 7 天）\n", n)
	}
	if n, err := backup.Prune(filepath.Join(api.backupDir, "hourly"), 24*time.Hour); err == nil && n > 0 {
		fmt.Fprintf(os.Stderr, "  备份 已清理过期小时快照 %d 个（保留 24 小时）\n", n)
	}

	srv, err := aihub.NewServer(instanceID, creds,
		aihub.WithAgent(api),
		aihub.WithCommands(cmds, func() *command.Context {
			return &command.Context{WorkDir: cfg.WorkDir, Model: cfg.Model, Provider: cfg.Active, Permission: gate.CurrentLevel().String()}
		}),
		aihub.WithWorkDir(cfg.WorkDir),
		// 配对票据持久化：否则每次重启都会换票，手机扫的总是旧码
		aihub.WithPairingState(opts.DataDir),
		aihub.WithModels(api.ModelCatalog),
		// 权限三档 + 会话头：App 的状态栏与权限选择器靠这两个
		aihub.WithPermissions(api.SetPermission, api.CurrentPermission),
		// 会话级档位：App 在对话里点盾牌切的是「这条对话」
		aihub.WithSessionPermissions(api.SetSessionPermission, func(sessionID string) string {
			return api.SessionPermission(sessionID).DSHValue()
		}),
		aihub.WithHead(api.SessionHead),
		aihub.WithSessionModel(api.SessionModelOf),
		aihub.WithSessionProvider(api.SessionProviderOf),
		aihub.WithMessages(api.Messages),
		aihub.WithToolResults(api.ToolResults),
		aihub.WithStep(api.Step),
		aihub.WithRename(api.RenameSession),
		aihub.WithFork(api.ForkSession),
		aihub.WithHistory(api.History),
		aihub.WithLogger(func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "%s [aihub] %s\n",
				time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
		}),
	)
	if err != nil {
		return err
	}
	// 待发队列（inbox）：Server 拥有它，agentAPI 与它共用同一个实例 ——
	// send 的 mode 分流写进来，steer 被取走 / next-turn 转正时摘掉并广播。
	api.inbox = srv.Inbox
	api.publishQueue = srv.PublishQueue
	// 图片引用的可用性检查（只做 stat，不读字节）。
	api.attachmentAvailable = srv.AttachmentAvailable
	// 审批桥：工具越权执行 → 推 approval/requested 给手机，等 /approval/respond 回结论。
	//
	// 实测踩过（用户反馈「跑命令没弹窗」）：gate.Approver 原来读 stdin，
	// 在 systemd 下 stdin 是 /dev/null，读不到就当成拒绝 —— 手机上表现为
	// 「命令要么被静默拒绝，要么直接放过」，永远不会出现审批卡片。
	srv.Approvals = aihub.NewApprovalBroker(func(sessionID string, frame []byte) {
		srv.PublishRaw(sessionID, frame)
	})
	gate.Approver = func(ctx context.Context, req perm.Request) (bool, error) {
		return srv.Approvals.Request(ctx, req.SessionID, req.Tool, req.Summary)
	}
	// 提问桥：ask_user_question → 推 question/requested 给手机，等 /question/respond 回答案。
	// 帧是顶层帧（不套 session/event），与审批卡同一条 PublishRaw 通道。
	srv.Questions = aihub.NewQuestionBroker(func(sessionID string, frame []byte) {
		srv.PublishRaw(sessionID, frame)
	})
	// 分片上传存储：<数据目录>/uploads（App 的 /upload/* 落盘位置）。
	srv.Uploads = aihub.NewUploadStore(filepath.Join(filepath.Dir(cfg.SessionDir), "uploads"))
	reg.Register(&tool.AskUserQuestionTool{
		Ask: func(ctx context.Context, sessionID string, questions []map[string]any, timeout time.Duration) ([]map[string]any, error) {
			return srv.Questions.Request(ctx, sessionID, questions, timeout)
		},
	})

	// current.provider 必须有值：App 按 provider 匹配选中项，空串会让选择器没有选中态。
	srv.ModelProvider = api.DefaultProvider()
	if opts.PairPolicy != "" {
		srv.SetPairingPolicy(opts.PairPolicy)
	}
	// 事件广播：agent 与流式端点共用一个总线
	api.bus = srv.Bus
	api.logFn = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "%s [event] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
	api.titles = agent.NewTitleGenerator(nil, "", 24, 6) // 仅存策略；客户端与模型跟随本轮

	// 面板依赖的全部 /api/relay/* 接口（本机管理面）
	srv.RegisterRelayRoutes()
	srv.RegisterPanelFallback()
	// ★ 暴露到公网前必须做：这组接口免鉴权（含配对票据），
	// 只允许本机与局域网访问，公网 IPv6 直连会拿到 403
	srv.GuardRelayRoutes()

	ln, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		return fmt.Errorf("监听 %s 失败: %w", opts.Addr, err)
	}

	fmt.Fprintf(os.Stderr, "● AI-HUB 宿主已启动\n")
	fmt.Fprintf(os.Stderr, "  实例号 %s\n", srv.InstanceID)
	fmt.Fprintf(os.Stderr, "  监听   %s\n", opts.Addr)
	fmt.Fprintf(os.Stderr, "  局域网 http://<本机IP>:%s/api/relay/panel/console\n", portOf(ln.Addr().String()))
	fmt.Fprintf(os.Stderr, "  控制台 http://<本机IP>:%s/api/relay/panel/console（DSH 原版页 %d 字节）\n",
		portOf(ln.Addr().String()), panel.Size())
	fmt.Fprintf(os.Stderr, "  回退页 http://<本机IP>:%s/api/relay/panel/console-lite（自研 %d 字节）\n",
		portOf(ln.Addr().String()), panel.LiteSize())
	fmt.Fprintf(os.Stderr, "  票据   %s\n", srv.Ticket())
	fmt.Fprintf(os.Stderr, "  配对   POST /api/mobile/v1/pair\n")
	fmt.Fprintf(os.Stderr, "  状态   GET  /api/relay/status（免鉴权，仅供本机诊断）\n")
	fmt.Fprintf(os.Stderr, "  路由   %d 条 + 流 %d 条\n\n", srv.RouteCount(), srv.StreamCount())

	panelHandler := panel.Handler()
	liteHandler := panel.LiteHandler()

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// 面板路径直接吐 HTML（不走 JSON 路由，因为它不是 JSON 接口）
	mux := http.NewServeMux()
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="8" fill="#3b82f6"/><text x="16" y="22" font-size="16" text-anchor="middle" fill="#fff">K</text></svg>`))
	})
	mux.Handle("/api/relay/panel/console", panelHandler)
	mux.Handle("/api/relay/panel", panelHandler)
	// 极简回退页（自研 14 KB vanilla 版）：DSH 原版在极老浏览器上万一再翻车，
	// 至少还有一个能用的入口。
	mux.Handle("/api/relay/panel/console-lite", liteHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if panel.IsConsolePath(r.URL.Path) {
			panelHandler.ServeHTTP(w, r)
			return
		}
		if panel.IsLitePath(r.URL.Path) {
			liteHandler.ServeHTTP(w, r)
			return
		}
		srv.Handler().ServeHTTP(w, r)
	})
	httpSrv.Handler = mux

	// 记录实际监听端口（面板要拿它构造地址）
	if addr, ok := ln.Addr().(*net.TCPAddr); ok {
		srv.SetLocalPort(addr.Port)
	}

	return httpSrv.Serve(ln)
}

// runServe 是 `kite-agent serve` 的入口。
func runServe(args []string) error {
	fs := flag.NewFlagSet("kite-agent serve", flag.ContinueOnError)
	addr := fs.String("addr", "", "监听地址（默认 [::]:3081，双栈）")
	instance := fs.String("instance", "", "实例号（默认读 data/aihub/instance-id）")
	dataDir := fs.String("data", "", "数据目录（默认 data/aihub）")
	policy := fs.String("pairing", "", "配对策略：allow / deny")
	permFlag := fs.String("perm", "", "权限档位：view / workspace / full")
	cfgPath := fs.String("config", "", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	projectDir, err := findProjectDir()
	if err != nil {
		return err
	}
	cfg, err := loadStartupConfig(*cfgPath, projectDir)
	if err != nil {
		return err
	}
	if *permFlag != "" {
		cfg.Permission = *permFlag
	}
	store, err := session.NewStore(cfg.SessionDir)
	if err != nil {
		return err
	}
	level, err := perm.ParseLevel(cfg.Permission)
	if err != nil {
		return err
	}
	gate := perm.New(level)
	gate.Approver = cliApprover()
	reg := tool.NewRegistry()
	reg.RegisterBuiltins()
	todos := agent.NewTodoStore()
	cmds := buildCommands(cfg, gate, todos)

	return serveCmd(cfg, store, reg, gate, todos, cmds, serveOptions{
		Addr:       *addr,
		InstanceID: *instance,
		DataDir:    *dataDir,
		PairPolicy: *policy,
		Permission: *permFlag,
	})
}

// cliApprover 是控制台的审批回调（移动端审批卡片接口尚未接入）。
func cliApprover() perm.Approver {
	return func(ctx context.Context, req perm.Request) (bool, error) {
		fmt.Fprintf(os.Stderr, "\n【审批】%s → %s\n  档位「%s」，是否允许？[y/N] ", req.Tool, req.Summary, req.Level)
		var ans string
		if _, err := fmt.Fscanln(os.Stdin, &ans); err != nil {
			return false, nil
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		return ans == "y" || ans == "yes", nil
	}
}

// agentAPI 把 aihub.AgentAPI 适配到本项目的 agent 与 session。
type agentAPI struct {
	cfg   *config.Config
	store *session.Store
	reg   *tool.Registry
	gate  *perm.Gate
	todos *agent.TodoStore
	stats *stats.Store
	ws    *workspace.Registry
	bus   *aihub.EventBus
	// backupDir 是删除前会话备份（与小时快照子目录）的根：默认 <数据目录>/backups。
	backupDir string
	// attachmentAvailable 按 attachmentId 判断字节还在不在（与 aihub.Server 同一实现）。
	//
	// 会话文件里只存图片**引用**（llm.AttachmentRef）：投影层不读字节，只用它决定
	// 「给 attachmentId」还是「降级成 unavailableImages」。字节由 App 自己按 id 现取
	// （对齐 DSH history-derive.js:781-793）。
	attachmentAvailable func(attachmentID string) bool
	// inbox 是会话级待发队列（与 aihub.Server.Inbox 同一实例）。
	inbox *aihub.Inbox
	// publishQueue 广播某会话的 session/queue 快照（与 aihub.Server.PublishQueue 同）。
	publishQueue func(sessionID string)

	mu       sync.Mutex
	controls map[string]*agent.Control
	active   map[string]bool
	// titles 是会话标题生成器（首轮必生成，之后每 6 轮跟随话题刷新）
	titles  *agent.TitleGenerator
	titleMu sync.Mutex // 仅保护标题提交，生成请求不持锁
	// seqs 是每个会话的事件序号（DSH 的 session/event 带 seq，App 靠它去重与回放）
	seqs map[string]int64
	// clientMsgID 是「等待本轮 user/message 回带」的客户端关联键队列
	// （handleSessionSend 从请求里取到后按序 push，sendTurn 每轮 pop 一个）。
	//
	// 必须是 FIFO：用户在上一轮没结束时连发两条（mode=queue）会各带一个
	// clientMessageId，两轮要按发送顺序各拿各的，否则第二批会把第一批的号顶掉。
	clientMsgID map[string][]string
	// sessionPerm 是**每个会话各自的权限档位**（对齐 DSH：权限属于会话，
	// 不属于全局）。会话第一次被打开时继承启动时的默认档位。
	sessionPerm map[string]perm.Level
	// logFn 是诊断日志出口（注入 srv 的 logger）
	logFn func(format string, args ...any)
}

// seqOf 为某会话分配下一个事件序号。
func (a *agentAPI) seqOf(sessionID string) int64 { return a.nextSeq(sessionID) }

// nextSeq 分配并返回某会话的下一个事件序号（进程内唯一分配器）。
//
// ★ 为什么不再每次 store.Open 读盘分配：
//
// 之前 seqOf 每次都 `store.Open` 出一个新的 Session 调 NextSeq()+WriteMeta()，
// 而 sendPrompt 手里还攥着另一个 Session 实例的 `Meta.LastSeq`。
// 两个实例各自递增、各自写 meta，后写的会把先写的覆盖成更小的值
// （实测会话文件 lastSeq 从 9 回退到 2）：
// 于是一个回合的尾部事件（assistant/message、turn/end）seq 落到流订阅已投递的
// 水位之下，被 `seq <= lastDelivered` 去重丢弃 —— 手机上永远看不到「正在生成」的收尾。
//
// 现在所有 seq 都从这里出：按会话加锁的内存分配器，首次使用时从磁盘
// `Meta.LastSeq` 播种（含历史消息的最大 seq）。消息落盘前显式带上 Seq，
// 写 meta 前用 syncSeqFloor 把 LastSeq 抬到分配器水位。
func (a *agentAPI) nextSeq(sessionID string) int64 {
	a.mu.Lock()
	if a.seqs == nil {
		a.seqs = map[string]int64{}
	}
	if cur, ok := a.seqs[sessionID]; ok {
		a.seqs[sessionID] = cur + 1
		seq := cur + 1
		a.mu.Unlock()
		return seq
	}
	// 首次使用：先解锁做磁盘 IO 读播种值，再回锁内覆盖
	// （a.mu 不可重入，不能持锁做 loadSeqFloor）
	a.mu.Unlock()
	base := a.loadSeqFloor(sessionID)
	a.mu.Lock()
	if cur, ok := a.seqs[sessionID]; ok {
		a.seqs[sessionID] = cur + 1
		seq := cur + 1
		a.mu.Unlock()
		return seq
	}
	if base < 0 {
		base = 0
	}
	a.seqs[sessionID] = base + 1
	seq := base + 1
	a.mu.Unlock()
	return seq
}

// loadSeqFloor 从会话文件读当前最大已分配序号（Meta.LastSeq 与消息 seq 取大）。
func (a *agentAPI) loadSeqFloor(sessionID string) int64 {
	if a.store == nil {
		return 0
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return 0
	}
	base := sess.LastSeqOf()
	for _, m := range sess.Messages {
		if m.Seq > base {
			base = m.Seq
		}
	}
	for _, te := range sess.Meta.TurnEvents {
		if te.Start > base {
			base = te.Start
		}
		if te.End > base {
			base = te.End
		}
	}
	sess.Close()
	return base
}

// seqFloor 返回某会话当前已分配的最大序号（不递增）。
func (a *agentAPI) seqFloor(sessionID string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seqs[sessionID]
}

// syncSeqFloor 在写 meta 前把 Session 的 LastSeq 抬到分配器水位，
// 避免陈旧的 sess 对象写回更小的 LastSeq 覆盖掉内存分配器。
func (a *agentAPI) syncSeqFloor(sess *session.Session) {
	if sess == nil {
		return
	}
	if n := a.seqFloor(sess.Meta.ID); n > sess.Meta.LastSeq {
		sess.SetLastSeqFloor(n)
	}
}

// publishSessionEvent 推一条 DSH 形状的 session/event 帧。
//
// 帧形状（lib/mobile/events.js 的 lightPayload 与 history-derive.js 的 collectSteps）：
//
//	{"type":"session/event","sessionId":"…",
//	 "event":{"type":"assistant/message","seq":12,"time":…,
//	          "data":{"turn":1,"message":{"role":"assistant","content":[…]}}}}
//
// 关键：**实时帧写的是内层事件**，App 在 history-derive 里按 `e.type ===
// 'assistant/message'` 取 `e.data.message.content` 折步骤。发成裸 chunk
// 或别的包装，App 就收不到「过程」。
func (a *agentAPI) publishSessionEvent(sessionID, eventType string, data map[string]any) {
	a.publishSessionEventSeq(sessionID, eventType, data, 0)
}

// publishSessionEventSeq 推一条 session/event，可显式指定 seq。
//
// ★ seq 必须与 `/session/messages` 的 `seq` **同一套编号**。
//
// 实测踩过（这轮「消息不更新 / 正在处理不结束」的根因）：
// 原来流事件用 `nextSeq()` 从 1 累积（跑到 32），而消息的 seq 是 1..6。
// App 拿到流的 seq=32 后，轮询时传 `?afterSeq=32`，我们按 `seq > 32` 过滤
// 恒为空 —— App 永远拿不到新消息，也就永远不知道回合结束了。
//
// 现在：`turn/start` 与最后一条 `assistant/message` 复用消息序号，
// `assistant/chunk` 这类草稿用「最后一条序号 + 0.5」占位（草稿本来就可丢）。
func (a *agentAPI) publishSessionEventSeq(sessionID, eventType string, data map[string]any, seq int64) {
	if a.bus == nil {
		return
	}
	// 诊断日志：**有没有订阅者**是排查「手机收不到流」的第一现场。
	//
	// 实测踩过：服务端事件发得满满的、日志里全是 turn/end，但 App 侧一动不动 ——
	// 原因是 App 在上一轮结束后把流断了，新事件发给了 0 个订阅者。
	// 没有这条日志时完全看不出这个区别（发布成功 ≠ 有人收到）。
	nSub := 0
	if a.bus.HasSubscribers(sessionID) {
		nSub = 1
	}
	a.logf("event %s %s subscribers=%d", sessionID, eventType, nSub)
	if seq <= 0 {
		seq = a.seqOf(sessionID)
	}
	frame := map[string]any{
		"type":      "session/event",
		"sessionId": sessionID,
		"event": map[string]any{
			"type": eventType,
			"seq":  seq,
			"time": nowMs(),
			"data": data,
		},
	}
	body, err := json.Marshal(frame)
	if err != nil {
		return
	}
	a.bus.Publish(sessionID, body)
	a.bus.Publish("*", body)
}

// controlOf 取（或建）某会话的控制句柄。
func (a *agentAPI) controlOf(sessionID string) *agent.Control {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.controls == nil {
		a.controls = map[string]*agent.Control{}
	}
	c, ok := a.controls[sessionID]
	if !ok {
		c = agent.NewControl()
		a.controls[sessionID] = c
	}
	return c
}

// controlIf 只在存在时取。
func (a *agentAPI) controlIf(sessionID string) (*agent.Control, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.controls[sessionID]
	return c, ok
}

// Status 返回宿主状态。
func (a *agentAPI) Status() (map[string]any, error) {
	ids, _ := a.store.ListWith(session.StoreListOptions{})
	return map[string]any{
		"ready":    true,
		"model":    a.cfg.Model,
		"provider": a.cfg.Active,
		"workDir":  a.cfg.WorkDir,
		"tools":    len(a.reg.Names()),
		"sessions": len(ids),
		"baseURL":  a.cfg.BaseURL,
	}, nil
}

// ListSessions 返回会话列表（不含已归档）。
//
// 行的字段对齐 DSH 的真实响应（用 probe 直接打 DSH 的 /sessions 取基准）：
// sessionId / title / cwd / updatedAt / running / completed / blank / lastMessage / lastTurn。
func (a *agentAPI) ListSessions() ([]map[string]any, error) {
	ids, err := a.store.ListWith(session.StoreListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		sess, err := a.store.Open(id)
		if err != nil {
			continue
		}
		title := sess.Meta.Title
		if title == "" {
			title = "新会话"
		}
		// 折出 lastMessage
		var lastMessage any = nil
		for i := len(sess.Messages) - 1; i >= 0; i-- {
			if sess.Messages[i].Role == llm.RoleUser && sess.Messages[i].Content != "" {
				lastMessage = map[string]any{
					"role": "user",
					"text": truncateRunes(sess.Messages[i].Content, 200),
					"at":   sess.Meta.UpdatedAt.UnixMilli(),
				}
				break
			}
		}
		// ★ item 形状与 DSH 对齐（probe 打 DSH 的 /sessions 取基准）：
		//   {archived, blank, completed, cwd, lastMessage, lastTurn, running,
		//    sessionId, title, updatedAt}
		//
		// App 打开「已归档会话」时报「读取已归档会话失败：加载会话列表失败」，
		// 就是列表响应形状对不上：只给这 10 个键，别把内部字段（id / createdAt /
		// messages / model / turns / workspaceId / workspaceName）漏给 App。
		row := map[string]any{
			"sessionId": sess.Meta.ID,
			"title":     title,
			"cwd":       sess.Meta.WorkDir,
			"updatedAt": sess.Meta.UpdatedAt.UnixMilli(),
			"archived":  a.isArchived(sess.Meta.ID),
			"blank":     len(sess.Messages) == 0 && len(sess.Commands) == 0,
			"completed": sess.Meta.Turns > 0,
			// 真实反映「这个会话现在有没有回合在跑」。
			//
			// 原来硬编码 false，App 判断「是否还在处理」时就少了一个信号源
			// （它同时看 monitor.running 与流里的 turn/end）。
			"running":     a.IsRunning(sess.Meta.ID),
			"lastMessage": lastMessage,
			"lastTurn": map[string]any{
				"status": "completed",
				"turn":   sess.Meta.Turns,
				// endedAt / readAt 是 DSH 会话行的两格（probe 取基准）。
				// 我们不做已读跟踪，readAt 与 endedAt 同值即可。
				"endedAt": sess.Meta.UpdatedAt.UnixMilli(),
				"readAt":  sess.Meta.UpdatedAt.UnixMilli(),
			},
		}
		out = append(out, row)
		sess.Close()
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i]["updatedAt"].(int64) > out[j]["updatedAt"].(int64)
	})
	return out, nil
}

// CreateSession 建新会话。
func (a *agentAPI) CreateSession(model, workDir string) (string, error) {
	if workDir == "" {
		workDir = a.cfg.WorkDir
	}
	if model == "" {
		model = a.cfg.Model
	}
	id := session.NewID()
	if _, err := a.store.Create(id, model, workDir); err != nil {
		return "", err
	}
	if a.ws != nil {
		if _, err := a.ws.EnsureSession(id, workDir); err != nil {
			fmt.Fprintf(os.Stderr, "（工作区归属失败：%v）\n", err)
		}
	}
	return id, nil
}

// SendPrompt 在一轮对话里执行并返回最终文本。
func (a *agentAPI) SendPrompt(sessionID, text string) (string, error) {
	return a.sendPrompt(sessionID, text, nil, nil)
}

// SendPromptWithImages 带图片发送。
func (a *agentAPI) SendPromptWithImages(sessionID, text string, images []string) (string, error) {
	if len(images) == 0 {
		return a.sendPrompt(sessionID, text, nil, nil)
	}
	return a.sendPrompt(sessionID, text, images, nil)
}

// SendPromptWithImagesAndRefs 带图发送：data URL 给模型，引用落盘。
//
// refs 缺失或为空时退回只带 data URL（那种消息历史上就没有引用，投影层按内联处理）。
func (a *agentAPI) SendPromptWithImagesAndRefs(sessionID, text string, images []string, refs []llm.AttachmentRef) (string, error) {
	if len(images) == 0 {
		return a.sendPrompt(sessionID, text, nil, nil)
	}
	return a.sendPrompt(sessionID, text, images, refs)
}

// sendPrompt 是带可选图片的统一实现。
func (a *agentAPI) sendPrompt(sessionID, text string, images []string, refs []llm.AttachmentRef) (string, error) {
	if sessionID == "" {
		return "", errors.New("缺少 sessionId")
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return "", fmt.Errorf("会话不存在: %w", err)
	}
	defer sess.Close()

	a.mu.Lock()
	a.active[sessionID] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.active, sessionID)
		a.mu.Unlock()
	}()

	ctl := a.controlOf(sessionID)
	ctl.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 会话 id 进 ctx：工具执行到 perm.Gate 时能拿到它，审批卡片才知道推给哪条流。
	ctx = perm.WithSession(ctx, sessionID)
	ctl.SetCancel(cancel)

	// ★ 排队消息（mode=queue）必须**开启新一轮**，不能塞进当前轮。
	//
	// DSH 核心（dsh-agent-loop）：followup → inbox next-turn，先 turn/end 收掉当前轮，
	// 再 phase.turn+1 发新的 turn/start，把排队的 user 消息当新一轮的开头；
	// steer → inbox next-step，留在当前轮内（见 agent.go 的 TakeSteer）。
	//
	// 我们以前在 runner.Run 里 TakeQueue() 后直接 append user + continue，
	// 于是「回答-用户-回答」被劈成两半，用户气泡还被 App 当成插话（已交给 AI）。
	out := ""
	for first := true; ; first = false {
		msgText, msgImages, msgRefs := text, images, refs
		if !first {
			next := ctl.TakeQueueItem()
			if next.Text == "" {
				break
			}
			// 排队转正：本轮结束 → 开新一轮。同时从 inbox 摘掉并广播，
			// App 的排队条才会立刻少一条。
			a.dequeue(sessionID, next.ID)
			// 排队转正的那条消息没有图片（图片只能随首次发送带进来）。
			msgText, msgImages, msgRefs = next.Text, nil, nil
		}
		o, terr := a.sendTurn(ctx, sess, ctl, sessionID, msgText, msgImages, msgRefs)
		if terr != nil {
			return out, terr
		}
		out = o
		if ctx.Err() != nil {
			break
		}
	}
	return out, nil
}

// userMessageEvent 返回 `user/message` 事件 data 的 DSH 形状。
//
// ★ data 本身就是 message 对象（不是 `{turn,message}` 包装）：
//
//	{id, role:'user', content:[{type:'text',text}], source:{kind:'user', rpcId}, turn?}
//
// App 的 `messageFromEvent` 直接按 `data.role / data.content / data.source / data.id`
// 取值；`source.rpcId` 以 `mobile:` 开头时它把后缀当 clientMessageId，用来认领本地
// 待发送气泡（认领后才不会一直停在「已交给 AI」）。
func userMessageEvent(id, text string, turn int, clientMessageID string, refs []llm.AttachmentRef) map[string]any {
	src := map[string]any{"kind": "user"}
	if clientMessageID != "" {
		src["rpcId"] = "mobile:" + clientMessageID
		src["clientMessageId"] = clientMessageID
	}
	// content 里**必须带图片块**，否则带图消息的权威行只有文字（甚至空文字）。
	//
	// ★ 实时帧的图片块是**嵌套**的（实测 DSH 51887 的 user/message 帧）：
	//
	//	{"type":"image","attachment":{"attachmentId","mediaType","width","height","bytes","name"}}
	//
	// 与历史 item 的**扁平**形状不同（`/session/messages` 里是
	// `{type:'image', attachmentId, mediaType, width, height, bytes, name}`）。
	// 两处都要各自对齐，不能混用：App 的实时归并按 `block.attachment` 取图，
	// 历史渲染按扁平字段取图。
	//
	// **不带 data**：DSH 的实时帧也没有。带内联 base64 会把整张图塞进每一条
	// 实时帧（还带进去重/缓冲路径），且与 DSH 的形状不一致。
	content := []any{}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, ref := range refs {
		if ref.AttachmentID == "" || ref.MediaType == "" {
			continue
		}
		att := map[string]any{
			"attachmentId": ref.AttachmentID,
			"mediaType":    ref.MediaType,
		}
		if ref.Name != "" {
			att["name"] = ref.Name
		}
		if ref.Bytes > 0 {
			att["bytes"] = ref.Bytes
		}
		if ref.Width > 0 && ref.Height > 0 {
			att["width"], att["height"] = ref.Width, ref.Height
		}
		block := map[string]any{
			"type":       "image",
			"attachment": att,
		}
		content = append(content, block)
	}
	if len(content) == 0 {
		// 兜底：绝不能发空 content（App 会当成「没有正文」的可疑行）。
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	return map[string]any{
		"id":      id,
		"role":    "user",
		"content": content,
		"source":  src,
		"turn":    turn,
	}
}

// assistantMessageEvent 返回 `assistant/message` 事件 data 的 DSH 形状：
// `{turn, step, message:{id, role:'assistant', content, source:{kind:'model', provider, model}}}`。
//
// message.id 必须有：App 用它当消息身份（`String(message.id)`），缺了会变成字符串
// "undefined"，同一轮里多个模型步会互相覆盖（工具之后的步骤不刷新）。
func assistantMessageEvent(id string, turn, step int, content []any, provider, model string) map[string]any {
	return map[string]any{
		"turn": turn,
		"step": step,
		"message": map[string]any{
			"id":      id,
			"role":    "assistant",
			"content": content,
			"source": map[string]any{
				"kind":     "model",
				"provider": provider,
				"model":    model,
			},
		},
	}
}

// sendTurn 跑一整轮：turn/start → user/message → agent 循环 → assistant/message → turn/end。
//
// 排队消息（mode=queue）由 sendPrompt 取走后作为**下一轮**调进来：它拿到
// sess.Meta.Turns+1 的新 turn 号、自己的 turn/start 与新 user/message，
// 不会把上一轮的 assistant 消息劈成两半（DSH：followup = next-turn）。
// steer（mode=steer）不经过这里，由 agent.go 在每个模型步前 TakeSteer() 注入当前轮。
func (a *agentAPI) sendTurn(ctx context.Context, sess *session.Session, ctl *agent.Control, sessionID, text string, images []string, refs []llm.AttachmentRef) (string, error) {
	// 本轮序号：turn/start、user/message、assistant/*、turn/end 全用同一个值。
	turn := sess.Meta.Turns + 1
	// publishChunk 推一条 `assistant/chunk`。
	//
	// ★ 形状必须是 session/event 包裹 + `data.chunk`：
	//   {"type":"session/event","sessionId":…,"event":{
	//     "type":"assistant/chunk","seq":N,
	//     "data":{"turn":1,"chunk":{"type":"reasoning-delta","index":0,"text":"…"}}}}
	//
	// 实测踩过：推 {"type":"assistant/chunk","text":"…"} 时 App 读 `data.chunk`
	// 拿到 undefined，直接 return —— 实时思考与工具步骤全丢，只剩最后一条
	// assistant/message。`chunk.type` 认的是 text-delta / reasoning-delta /
	// tool-call-delta / block-end（见 lib/mobile/live-steps.js）。
	publishChunk := func(chunk map[string]any) {
		a.publishSessionEvent(sessionID, "assistant/chunk", map[string]any{
			"turn":  turn,
			"chunk": chunk,
		})
	}
	_ = publishChunk

	// ★ turn/start / turn/end 必须是 `session/event` 包裹、且 `data.turn` 是数字。
	//
	// 实测踩过：推裸帧 {"type":"turn/start"} 时 App 完全收不到 —— 它的入口是
	// `ctx.on('session/event', (session, event) => …)`，只认包了 session/event 的帧。
	// 后果是「发送中…」一直转：completion.js 的 observeCompletionEvent 第一张就要求
	// `typeof event.data.turn === 'number'`，拿不到就整轮当没发生。
	turnEndReason := "completed"
	// turn/start 用**自己的** seq，并持久化：回放时要原样重放这一号，
	// 不能复用用户消息的号（App 按 seq 去重，复用会把 turn/end 一起吃掉）。
	turnStartedAtMs := nowMs()
	turnStartSeq := a.seqOf(sessionID)
	// 发布新轮第一张事件前使旧轮的无 seq 重试引用失效。
	pages := a.bus.BeginTurnSteps(sessionID, int64(turn))
	a.publishSessionEventSeq(sessionID, "turn/start", map[string]any{"turn": turn}, turnStartSeq)
	if sess != nil {
		_ = sess.SetTurnStartSeq(int64(turn), turnStartSeq, turnStartedAtMs)
	}
	defer func() {
		// reason.kind 影响 App 的收尾文案与「是否自动续跑」：
		// interrupted / forked 会被判为「被撇下」，不当成正常完成。
		if ctx.Err() != nil {
			turnEndReason = "interrupted"
		}
		turnEndSeq := a.seqOf(sessionID)
		a.publishSessionEventSeq(sessionID, "turn/end", map[string]any{
			"turn":   turn,
			"reason": map[string]any{"kind": turnEndReason},
		}, turnEndSeq)
		if sess != nil {
			// reason 一起落盘：历史接口要按它把 turnLifecycle.state 映射成
			// aborted/error/max-tokens/completed（App 白名单）。
			_ = sess.SetTurnEnd(int64(turn), turnEndSeq, nowMs(), turnEndReason)
		}
		// 把分配器水位落盘：这一回合分配出去的 seq（含 turn/end）都要在磁盘上留痕，
		// 否则重启后从更小的 Meta.LastSeq 重新发号，会与 App 手里的 lastSeq 冲突。
		a.syncSeqFloor(sess)
		_ = sess.WriteMeta()
	}()

	// 发布 turn/end 前释放活动详情，仅短期保留精确引用。
	defer pages.Close()

	// 用户消息的 seq 先预留：**发布的事件与落盘的消息必须是同一个号**。
	//
	// 实测踩过：事件发了 seq=3，落盘时又分配 seq=9，于是流里的 seq 与
	// `/session/messages` 的 seq 对不上，App 用流的 lastSeq 续传会漏/重。
	var userSeq int64
	// 客户端关联键：本轮 user 消息要带着它落盘，`/session/messages` 的 item 才会回带
	// `clientMessageId`（DSH 的 history-derive 由 source.rpcId 的 `mobile:` 前缀算出）。
	// 每轮只取一次：事件与落盘消息共用同一个值。
	clientMessageID := a.takeClientMessageID(sessionID)
	// 图片随用户消息进历史（下一轮模型就能看到）。
	//
	// ★ 落盘只存**引用**（Attachments，几十字节）：会话文件里塞 base64 会让
	//   `/session/messages` 每次都把图片字节解析进内存。Image 的 data URL 只在
	//   本次调用里用于拼 wire 请求，不落盘（llm.Message.Images 是 json:"-"）。
	// 用户原话留给 user/message 事件用（带图时下面会把 text 清空，避免模型看到两遍）。
	userText := text
	if len(images) > 0 {
		userSeq = a.seqOf(sessionID)
		if err := sess.Append(llm.Message{
			Role: llm.RoleUser, Content: text, Images: images, Attachments: refs,
			Seq: userSeq, ClientMessageID: clientMessageID,
		}); err != nil {
			return "", err
		}
		text = ""
	}

	// ★ 推 user/message：让 App 立刻看到自己的气泡（不等整轮结束）。
	//
	// 必须**先于** request/header：带图时 userSeq 在 Append 那一步已经预留，
	// 若先发 request/header，它会现场抢走中间那个号（预留的 userSeq 更小），
	// 于是 user/message 到达时 seq 已经**小于**流的水位，被 stream.go 的去重
	// （`seq <= lastDelivered` 直接 continue）整条丢掉 —— App 拿不到自己的
	// 权威行，带图消息就永远停在「正在处理」（纯文本路径不预留号，所以不卡）。
	//
	// 顺序：turn/start → user/message → request/header → 正文。seq 严格单调。
	if userSeq == 0 {
		userSeq = a.seqOf(sessionID)
	}
	userMsg := userMessageEvent(fmt.Sprintf("user-%d", userSeq), userText, turn, clientMessageID, refs)
	a.publishSessionEventSeq(sessionID, "user/message", userMsg, userSeq)
	// ★ 诊断：带图消息的 user/message 到底带了几张图、有没有引用。
	//
	// 「真机发图卡死」排查用：一行就能分清「服务端没发图」还是「App 没认」。
	if len(refs) > 0 || len(images) > 0 {
		imgKeys, hasData := "", false
		blockKeys := ""
		if parts, ok := userMsg["content"].([]any); ok {
			names := make([]string, 0, len(parts))
			for _, raw := range parts {
				part, _ := raw.(map[string]any)
				if part == nil {
					continue
				}
				t, _ := part["type"].(string)
				names = append(names, t)
				if t != "image" {
					continue
				}
				imgKeys = mapKeysOf(part)
				if _, ok := part["data"]; ok {
					hasData = true
				}
			}
			blockKeys = "[" + strings.Join(names, ",") + "]"
		}
		fmt.Fprintf(os.Stderr, "%s user/message 已发 sid=%s textLen=%d blocks=%s imgKeys=%s hasData=%t refs=%d\n",
			time.Now().Format("15:04:05"), sessionID, len([]rune(userText)), blockKeys, imgKeys, hasData, len(refs))
	}

	runner := a.newRunner(sessionID)
	runner.Control = ctl
	// ★ 用**本会话**的权限档位跑这一轮（不是全局默认）。
	//
	// 工具执行时 perm.Gate 的 Approver 仍是同一个（审批卡片按会话推），
	// 只把 Level 换成本会话的。
	if a.gate != nil {
		runner.Gate = a.gate.WithLevel(a.SessionPermission(sessionID))
	}

	// request/header：告诉 App 这一轮用的是哪个 provider + 模型。
	//
	// 形状（lib/mobile/request-model.cjs 的 requestModelOf）：
	//   data.header.config.{provider,model} 都是字符串才认，否则整个 return null。
	// App 的 turn-facts 用它记「这一轮实际用了什么模型」，缺了 modelTrail 就是空的。
	providerName := sess.Meta.Provider
	if providerName == "" {
		providerName = a.cfg.Active
	}
	modelName := sess.Meta.Model
	if modelName == "" {
		modelName = a.cfg.Model
	}
	a.publishSessionEvent(sessionID, "request/header", map[string]any{
		"turn": turn,
		"step": 0,
		"header": map[string]any{
			"config": map[string]any{
				"provider": providerName,
				"model":    modelName,
			},
		},
	})

	// 按**模型步**累积（stepAcc），而不是整轮攒一份。
	//
	// 实测踩过（用户反馈「工具调用完成后的思考内容和调用前一样」）：
	// 整轮把推理拼成一个 reasoning block 后，收尾只推一条 assistant/message，
	// App 折叠步骤时每一步拿到的都是同一份正文 —— 于是第二步的思考内容
	// 看起来和第一步一模一样。
	//
	// DSH 的会话日志是**每个模型步一条 assistant 消息**，我们落盘也是这样；
	// 流式必须同源，所以每个步各推一条 assistant/message。
	type stepAcc struct {
		ordinal   int
		reasoning strings.Builder
		text      strings.Builder
		blocks    []any
	}
	var (
		stepAccs  = map[int]*stepAcc{}
		stepOrder []int
	)
	stepOf := func(step int) *stepAcc {
		if step <= 0 {
			step = 1
		}
		acc, ok := stepAccs[step]
		if !ok {
			acc = &stepAcc{}
			stepAccs[step] = acc
			stepOrder = append(stepOrder, step)
		}
		return acc
	}

	res, messages, err := runner.Run(ctx, sess.Messages, text, func(e agent.Event) {
		switch e.Type {
		case "reasoning":
			// 思考增量：一边累积（回合结束随 assistant/message 推完整正文，
			// 历史回放靠它），一边实时推 reasoning-delta（App 的 live-steps 会把它
			// 折成「思考过程」里正在跑的一步）。
			//
			// index 必须是数字：live-steps 用 `Number.isSafeInteger(chunk.index)` 判，
			// 缺了整帧会被丢掉。同一轮的所有思考共用 index 0 即可。
			stepOf(e.Steps).reasoning.WriteString(e.Text)
			stepOf(e.Steps).ordinal = pages.Thinking(e.Text)
			publishChunk(map[string]any{
				"type": "reasoning-delta", "index": 0, "text": e.Text,
			})
		case "text":
			ctl.SetPartial(ctl.Partial() + e.Text)
			stepOf(e.Steps).text.WriteString(e.Text)
			// text-delta 也是标准 chunk 类型（正文的实时打字效果）。
			// 注意 live-steps 不消费 text-delta，正文最终仍以 assistant/message 为准。
			publishChunk(map[string]any{
				"type": "text-delta", "index": 1, "text": e.Text,
			})
		case "tool_start":
			// 记下这个 tool-call 块：回合结束时随 assistant/message 一起推，
			// App 靠 content 里的 id 去和 tool-result 配对，缺一块就整条过程为空。
			stepOf(e.Steps).blocks = append(stepOf(e.Steps).blocks, map[string]any{
				"type": "tool-call", "id": e.ToolCall.ID, "callId": e.ToolCall.ID,
				"name": e.ToolCall.Name, "arguments": e.ToolCall.Arguments, "state": "ok",
			})
			// ★ 事件名是 `tool/call`（不是 tool/start），data 里是 callId + name + arguments。
			//
			// 实测踩过：推 tool/start 时 App 的 live-steps 完全不认（它只 match
			// `event.type === 'tool/call'`），于是实时过程里看不到这一步正在跑。
			// 注意键名是 **callId**（tool/call 用 callId），与 assistant/message 里
			// 的块用 id 不一样——两处别混。
			pages.ToolCall(e.ToolCall.ID, e.ToolCall.Name, e.ToolCall.Arguments, thinkStepSummary(stepOf(e.Steps).reasoning.String()))
			a.publishSessionEvent(sessionID, "tool/call", map[string]any{
				"turn":      turn,
				"step":      e.Steps,
				"callId":    e.ToolCall.ID,
				"name":      e.ToolCall.Name,
				"arguments": e.ToolCall.Arguments,
			})
		case "tool_denied":
			pages.ToolResult(e.ToolCall.ID, true)
		case "steered":
			// 插话被本轮取走了：从 inbox 的 next-step 摘掉并广播最新快照。
			//
			// 实测踩过（Boss 反馈「插话位置不对」）：这里原来没有分支，agent.go 发的
			// `steered` 被静默丢弃，inbox 里的行永远不出队，App 只能把它当普通用户气泡。
			a.dequeue(sessionID, e.SteerID)
		case "tool_end":
			// ★ 不往 assistant content 里塞 `tool-result` 块：DSH 的 blocks 只有
			//   text / image / tool-call（lib/mobile/history-derive.js parseBlocks），
			//   工具结果走 tool/result 事件 + 顶层 toolResults 补丁，不占 block。
			// ★ 事件名是 `tool/result`，data 里放 toolCallId + message（与 DSH 同形状）。
			//
			// App 取 callId 的顺序是 `data.toolCallId ?? message.toolCallId ??
			// message.source.callId`，所以 toolCallId 必须给；message 用
			// `{content:[{type:"text",text}]}` 的信封，它才会渲染输出。
			// ★ read_image 等工具产出的图片：DSH 的 tool/result 内容块里带
			//   `{type:"image", mediaType, data}`（wire-cut 只保留图片与状态），
			//   App 的图片组件按 imageEntryOf 认 mediaType + data/attachmentId。
			content := []any{map[string]any{
				"type": "text", "text": truncateRunes(e.ToolResult, 4000),
			}}
			for _, img := range e.ToolImages {
				if img.DataURL == "" {
					continue
				}
				part := map[string]any{
					"type": "image", "mediaType": img.MediaType, "data": rawBase64Of(img.DataURL),
				}
				if img.Name != "" {
					part["name"] = img.Name
				}
				content = append(content, part)
			}
			pages.ToolResult(e.ToolCall.ID, toolFailed(e.ToolResult), e.ToolResult)
			a.publishSessionEvent(sessionID, "tool/result", map[string]any{
				"turn":       turn,
				"step":       e.Steps,
				"toolCallId": e.ToolCall.ID,
				"message": map[string]any{
					// 手机 reduceFrame 的 toolResultStateFromEvent 只认
					// message.source.callId；缺这一格会把整条结果（含图片）丢掉。
					"source":  map[string]any{"kind": "tool", "callId": e.ToolCall.ID},
					"content": content,
				},
			})
		}
	})
	// 把本轮的 clientMessageId 落到新增的 user 消息上（图片路径在发车前已经 Append 并带上，
	// 普通路径在这里补）。落盘后 `/session/messages` 的 item 才能回带该字段。
	if clientMessageID != "" {
		have := len(sess.Messages)
		for i := have; i < len(messages); i++ {
			if messages[i].Role == llm.RoleUser {
				if messages[i].ClientMessageID == "" {
					messages[i].ClientMessageID = clientMessageID
				}
				break
			}
		}
	}
	firstNew := len(sess.Messages)
	if perr := a.persist(sess, messages, userSeq, turnStartedAtMs); perr != nil {
		return "", perr
	}
	// Runner 每次成功的模型调用都追加一条 assistant。只绑定本次实际写入的位置。
	modelStep := 0
	for i := firstNew; i < len(sess.Messages); i++ {
		m := &sess.Messages[i]
		if m.Role != llm.RoleAssistant {
			continue
		}
		modelStep++
		if acc := stepAccs[modelStep]; acc != nil && acc.ordinal > 0 && m.Reasoning != "" && acc.reasoning.String() == m.Reasoning {
			pages.BindStep(acc.ordinal, "", m.Seq, -1)
		}
		for _, tc := range m.ToolCalls {
			if j := pairedResult(sess, i, tc.ID); j >= 0 && tc.ID != "" {
				pages.BindStep(0, tc.ID, m.Seq, sess.Messages[j].Seq)
			}
		}
	}
	// ★ 轮号必须先于错误分支递增：失败回合也要占掉这个号。
	//
	// 以前 SetTurns 在 `if err != nil { return }` 之后，失败回合不落 Meta.Turns，
	// 下一轮就复用同一个 turn 号并把 TurnEvents 覆盖掉 —— 之后所有轮次的历史
	// turn 与 TurnEvents 全错位（每一段都显示整段会话时长）。
	_ = sess.SetTurns(sess.Meta.Turns + 1)
	if err != nil {
		// ★ 失败也必须让手机看见：否则消息发出去石沉大海，用户只会以为「没反应」。
		//
		// 实测踩过：切到欠费/不可用的 provider 时，send 回了 200（异步），
		// 后台静默失败，App 侧表现为一条永远没有回复的消息。
		errSeq := a.seqOf(sessionID)
		a.publishSessionEventSeq(sessionID, "assistant/message",
			assistantMessageEvent(fmt.Sprintf("assistant-%d", errSeq), turn, 1,
				[]any{map[string]any{"type": "text", "text": friendlyModelError(err)}},
				providerName, modelName), errSeq)
		turnEndReason = "error"
		return "", err
	}
	a.syncSeqFloor(sess)
	// ★ 累加本轮耗时：tok/s = decodeTokens / (decodeMs/1000)，
	//   首 token 延迟 = ttftMs / ttftSteps。这些是 App 状态栏那几格的唯一数据源。
	//
	// 实测踩过（用户反馈「140 tok/s 的显示」不对）：以前只把 token 数记进
	// stats，耗时字段一个字都没写，sessionStats 里 decodeMs/llmMs/ttftMs 全是 0，
	// App 算出来的速度只能是 0。
	sess.Meta.DecodeMs += res.DecodeMs
	sess.Meta.TtftMs += res.TtftMs
	sess.Meta.TtftSteps += int64(res.Steps)
	sess.Meta.LlmMs += res.LlmMs
	sess.Meta.ToolMs += res.ToolMs
	sess.Meta.Steps += int64(res.Steps)
	if res.Usage.CompletionTokens > 0 {
		sess.Meta.DecodeTokens += int64(res.Usage.CompletionTokens)
	}
	// ★ 回合收尾：推一条完整的 assistant/message，这是 App 构建「过程」折叠的数据源。
	//
	// 实测踩过：只发 assistant/chunk 的话消息正文能显示，但「已完成，用时 N 秒」
	// 展开后是空的 —— App 的 collectSteps 只吃 assistant/message 里的 content[]。
	// 这一轮新落盘的助手消息（每个模型步一条），按顺序取回它们的 seq，
	// 让流式事件与 /session/messages 严格同号。
	asstSeqs := []int64{}
	if n := len(sess.Messages); n > 0 {
		for i := n - 1; i >= 0 && len(asstSeqs) < len(stepOrder); i-- {
			if sess.Messages[i].Role == llm.RoleAssistant {
				asstSeqs = append([]int64{sess.Messages[i].Seq}, asstSeqs...)
			}
		}
	}
	// turnReasoning 按顺序累积每一步的思考，给「这一步没产出推理」的模型步兜底。
	// 与 Messages() 的口径一致：数据仍是模型真实产出，不编造。
	turnReasoning := ""
	for i, step := range stepOrder {
		acc := stepAccs[step]
		reasoningText := acc.reasoning.String()
		if reasoningText != "" {
			if turnReasoning == "" {
				turnReasoning = reasoningText
			} else {
				turnReasoning += "\n\n" + reasoningText
			}
		} else {
			reasoningText = turnReasoning
		}
		content := buildAssistantContent(reasoningText, acc.text.String(), acc.blocks)
		if len(content) == 0 {
			continue
		}
		seq := int64(0)
		if i < len(asstSeqs) {
			seq = asstSeqs[i]
		}
		msgID := fmt.Sprintf("assistant-%d", seq)
		if seq <= 0 {
			msgID = fmt.Sprintf("assistant-%d-%d", turn, step)
		}
		a.publishSessionEventSeq(sessionID, "assistant/message",
			assistantMessageEvent(msgID, turn, step, content, providerName, modelName), seq)
	}
	// 标题另占 seq；必须在已编号的 assistant 全部发完后再发布。
	a.maybeUpdateTitle(ctx, sess, runner, providerName)

	// 记账：把本轮的用量折进账本
	if a.stats != nil {
		u := res.Usage
		usage := stats.Usage{
			UncachedInputTokens: int64(u.PromptTokens) - int64(u.CachedTokens()),
			CacheReadTokens:     int64(u.CachedTokens()),
			OutputTokens:        int64(u.CompletionTokens),
			Turns:               1,
			Steps:               int64(res.Steps),
			LlmMs:               res.LlmMs,
			ToolMs:              res.ToolMs,
		}
		if usage.UncachedInputTokens < 0 {
			usage.UncachedInputTokens = 0
		}
		_ = a.stats.Record(stats.Event{
			SessionID: sessionID,
			Title:     sess.Meta.Title,
			Workspace: filepath.Base(sess.Meta.WorkDir),
			Provider:  a.cfg.Active,
			Model:     a.cfg.Model,
			Usage:     usage,
			Requests:  int64(res.Steps),
		})
	}
	return res.Text, nil
}

// Interrupt 打断当前回合，返回已生成的部分文本。
func (a *agentAPI) Interrupt(sessionID string) (string, error) {
	ctl, ok := a.controlIf(sessionID)
	if !ok || !ctl.Interrupt() {
		return "", aihub.ErrNoActiveTurn
	}
	return ctl.Partial(), nil
}

// SteerPrompt 插话：注入到正在跑的回合。
func (a *agentAPI) SteerPrompt(sessionID, text string) error {
	ctl, ok := a.controlIf(sessionID)
	if !ok {
		return aihub.ErrNoActiveTurn
	}
	ctl.Steer(text)
	return nil
}

// SteerPromptWithID 插话并带上待发行 id（消费后据此从 inbox 出队并广播）。
func (a *agentAPI) SteerPromptWithID(sessionID, id, clientMessageID, text string) error {
	ctl, ok := a.controlIf(sessionID)
	if !ok {
		return aihub.ErrNoActiveTurn
	}
	ctl.SteerWithID(id, clientMessageID, text)
	return nil
}

// QueuePrompt 排队：当前回合结束后再执行。
func (a *agentAPI) QueuePrompt(sessionID, text string) error {
	ctl, ok := a.controlIf(sessionID)
	if !ok {
		return aihub.ErrNoActiveTurn
	}
	ctl.Queue(text)
	return nil
}

// QueuePromptWithID 排队并带上待发行 id（转正后据此出队并广播）。
func (a *agentAPI) QueuePromptWithID(sessionID, id, clientMessageID, text string) error {
	ctl, ok := a.controlIf(sessionID)
	if !ok {
		return aihub.ErrNoActiveTurn
	}
	ctl.QueueWithID(id, clientMessageID, text)
	return nil
}

// dequeue 把一条已消费的待发行从 inbox 摘掉，并广播最新快照。
//
// 不摘的后果：队列条会一直挂着那条「已交给 AI」的消息，用户看着像没发出去。
func (a *agentAPI) dequeue(sessionID, id string) {
	if a.inbox == nil || id == "" {
		return
	}
	if _, ok := a.inbox.Remove(sessionID, id); ok && a.publishQueue != nil {
		a.publishQueue(sessionID)
	}
}

// IsRunning 报告会话是否正在执行回合。
func (a *agentAPI) IsRunning(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active[sessionID]
}

// SetPinned 设置会话置顶。
func (a *agentAPI) SetPinned(sessionID string, pinned bool) error {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return fmt.Errorf("会话不存在: %w", err)
	}
	defer sess.Close()
	return sess.SetPinned(pinned)
}

// isArchived 判断会话是否已归档（读工作区注册表）。
func (a *agentAPI) isArchived(sessionID string) bool {
	if a.ws == nil {
		return false
	}
	return a.ws.IsArchived(sessionID)
}

// Messages 把会话消息转成 DSH 的 blocks 形状，供 App 渲染历史。
//
// 形状来源：用 probe 直接打 DSH 的 /session/messages 取基准。
// 要点是正文在 `blocks[]` 里；`text` 只放纯文本摘要；`seq` 是序号。
func (a *agentAPI) Messages(sessionID string) []any {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return []any{}
	}
	defer sess.Close()
	out, _ := a.projectMessages(sess, 0)
	for _, c := range sess.Commands {
		out = append(out, map[string]any{"id": c.ID, "kind": "command", "name": c.Name, "status": "done", "resultKind": c.ResultKind, "text": c.Text, "seq": c.Seq, "time": c.Time})
	}
	if len(sess.Commands) > 0 {
		sort.SliceStable(out, func(i, j int) bool {
			x, _ := asInt64(out[i].(map[string]any)["seq"])
			y, _ := asInt64(out[j].(map[string]any)["seq"])
			return x < y
		})
	}
	// ★ 诊断：这次下发的 user item 里有多少张图、有几张带 attachmentId。
	//
	// 「真机发图卡死」排查用 —— 一行就能分清「服务端没发图」还是「App 没认」：
	//   images=0 refs=0            → 服务端这条消息压根没有图（历史行丢了字节）
	//   images>0 hasAttachmentId   → 走懒加载（App 该按 id 去 /session/attachment 取）
	//   images>0 无 attachmentId   → 内联兜底（老数据）
	if imgs, withRef := countProjectedImages(out); imgs > 0 {
		fmt.Fprintf(os.Stderr, "%s session/messages sid=%s images=%d withAttachmentId=%d\n",
			time.Now().Format("15:04:05"), sessionID, imgs, withRef)
	}
	// 老会话的消息没有全局 Seq：把 LastSeq 抬到消息条数，保证后续分配不撞号。
	a.syncSeqFloor(sess)
	if n := int64(len(sess.Messages)); n > sess.Meta.LastSeq {
		sess.SetLastSeqFloor(n)
		_ = sess.WriteMeta()
	}
	return out
}

// TurnStepHistory 单次打开、只读投影；不用 Messages 的旧数据水位回填，
// 也不再打开一份 ToolResults 快照。只有边界没有消息的轮也是已知空轮。
func (a *agentAPI) TurnStepHistory(sessionID string, turn int64) ([]any, []any, bool) {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return nil, nil, false
	}
	defer sess.Close()
	if sess.Meta.ID != sessionID {
		return nil, nil, false
	}
	items, results := a.projectMessages(sess, turn)
	start, end := sess.TurnSeqOf(turn)
	return items, results, len(items) > 0 || start > 0 || end > 0
}

// countProjectedImages 统计投影结果里 user 条目的图片数与带 attachmentId 的数量
// （诊断用，见 Messages()）。
func countProjectedImages(items []any) (total, withRef int) {
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m == nil || m["role"] != "user" {
			continue
		}
		list, _ := m["images"].([]any)
		for _, raw := range list {
			img, _ := raw.(map[string]any)
			if img == nil {
				continue
			}
			total++
			if id, _ := img["attachmentId"].(string); id != "" {
				withRef++
			}
		}
	}
	return total, withRef
}

// projectMessages 是 projectMessagesWith 的便捷入口：不做引用可用性检查（引用一律
// 按「还在」处理）。单测与不需要降级的调用方用它。
func projectMessages(sess *session.Session, onlyTurn int64) ([]any, []any) {
	return projectMessagesWith(nil, sess, onlyTurn)
}

// projectMessages 是带附件可用性检查的版本（投影层**不读字节**，只判存在）。
func (a *agentAPI) projectMessages(sess *session.Session, onlyTurn int64) ([]any, []any) {
	if a == nil {
		return projectMessagesWith(nil, sess, onlyTurn)
	}
	return projectMessagesWith(a.attachmentAvailable, sess, onlyTurn)
}

// projectMessagesWith 是真正的投影实现。
//
// available 可空；非空时用来判断图片引用的字节还在不在 —— 不在就降级成
// `unavailableImages`（DSH history-derive.js:793-805 的口径：给 attachmentId 让
// 手机重试），而不是丢整条消息或回 500。
func projectMessagesWith(available func(string) bool, sess *session.Session, onlyTurn int64) ([]any, []any) {
	var results []any
	out := make([]any, 0, len(sess.Messages))
	// ── 轮号边界：以 turn/start 的 seq 为准（对齐 DSH 的 turnOfSeq） ──────────
	//
	// ★ 不能只靠「遇 user 消息就开一轮」数轮号：
	//   - 排队 / 插话（QueuePrompt / SteerPrompt）会在**同一轮**里追加 user 消息，
	//     数 user 消息会让后面的轮号整体 +1；
	//   - 失败回合以前不递增 Meta.Turns，轮号会被复用、TurnEvents 被覆盖。
	// 轮号一错位，lifecycleOf(turn) 就查不到这一轮的 startedAt/endedAt，
	// App 只能拿会话创建/更新时间兜底 → 每一段都显示整段会话时长（「5 分 44 秒」）。
	//
	// 形状（probe 打 DSH 取基准）：
	//   {"endedAt":1798725272422,"seq":13834,"state":"completed","turn":87}
	turnEnd := map[int64]int64{}
	turnStart := map[int64]int64{}
	turnEndedAt := map[int64]int64{}
	turnStartedAt := map[int64]int64{}
	turnEndReason := map[int64]string{}
	type turnBoundary struct{ turn, start int64 }
	boundaries := make([]turnBoundary, 0, len(sess.Meta.TurnEvents))
	for _, te := range sess.Meta.TurnEvents {
		if te.Start > 0 {
			turnStart[te.Turn] = te.Start
			boundaries = append(boundaries, turnBoundary{te.Turn, te.Start})
		}
		if te.End > 0 {
			turnEnd[te.Turn] = te.End
		}
		if te.StartedAt > 0 {
			turnStartedAt[te.Turn] = te.StartedAt
		}
		if te.EndedAt > 0 {
			turnEndedAt[te.Turn] = te.EndedAt
		}
		if te.EndReason != "" {
			turnEndReason[te.Turn] = te.EndReason
		}
	}
	sort.Slice(boundaries, func(i, j int) bool { return boundaries[i].start < boundaries[j].start })
	// turnOfSeq：取「<= seq 的最大 turn/start」的轮号；没有落在这条消息之前的轮则返回 0。
	turnOfSeq := func(seq int64) int64 {
		if seq <= 0 {
			return 0
		}
		var best int64
		for _, b := range boundaries {
			if b.start > seq {
				break
			}
			best = b.turn
		}
		return best
	}

	// 每条消息属于哪一轮：优先用 turn/start 的 seq 边界；
	// 老消息（没有 seq、或 seq 早于第一条 turn/start）退回「遇 user 开新一轮」。
	msgTurn := make([]int64, len(sess.Messages))
	turnOf := int64(1)
	for i, m := range sess.Messages {
		// ★ 插话行（Placement=steering）**不开新一轮**：它是在本轮中途注入的，
		//   进 next-step 而不是 next-turn。数成新一轮会让它跑到本轮开头前面去
		//   —— 插话因此可能被错误投影到当前轮开头。
		if m.Role == llm.RoleUser && i > 0 && m.Placement != "steering" {
			turnOf++
		}
		if t := turnOfSeq(m.Seq); t > 0 {
			msgTurn[i] = t
		} else {
			msgTurn[i] = turnOf
		}
	}

	// callId → 工具产出图片（read_image）：历史 item 的 images 与 DSH 同口径，
	// 挂在**含 tool-call 的 assistant 条目**上（history-derive pushMessage 的 toolImages）。
	toolImages := map[string][]string{}
	for i := range sess.Messages {
		m := &sess.Messages[i]
		if onlyTurn == 0 && m.Role == llm.RoleTool && m.ToolCallID != "" && len(m.ToolImages) > 0 {
			toolImages[m.ToolCallID] = append(toolImages[m.ToolCallID], m.ToolImages...)
		}
	}

	// turnLifecycle：只写这一轮**自己**的起止时刻。缺了就不写，交给 App 用
	// opener / 最后一条 assistant 的 time 兜底 —— 绝不回退到会话创建/更新时间，
	// 否则每一轮都会显示整段会话的时长。
	lifecycleOf := func(t int64) map[string]any {
		lc := map[string]any{"turn": t, "state": "running"}
		if st := turnStart[t]; st > 0 {
			lc["startSeq"] = st
		}
		if v := turnStartedAt[t]; v > 0 {
			lc["startedAt"] = v
		}
		if en := turnEnd[t]; en > 0 {
			lc["seq"] = en
			lc["state"] = appTurnEndState(turnEndReason[t])
			if v := turnEndedAt[t]; v > 0 {
				lc["endedAt"] = v
			}
		}
		return lc
	}

	for i, m := range sess.Messages {
		if onlyTurn != 0 && msgTurn[i] != onlyTurn {
			continue
		}
		turn := int(msgTurn[i])
		blocks := []any{}
		switch m.Role {
		case llm.RoleUser:
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
		case llm.RoleAssistant:
			// ★ 思考**不进** blocks：DSH 的 cutAssistantBlock 会把 `type:'reasoning'`
			//   整块裁掉（lib/mobile/wire-cut.js:100），思考只通过 turnProcess.steps 出现
			//   （在轮次卡的「已完成，用时 N 秒」里）。我们以前两处都发：blocks 里一份、
			//   turnProcess 里一份，App 两处都渲染，思考就浮到轮次最上面去了。
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				// ★ 主键是 `id`，不是 `callId`。
				//
				// DSH 的 history-derive 里是 `const callId = raw.id != null ? String(raw.id) : undefined`，
				// 然后拿它去 toolResults 里匹配结果。用 callId 时匹配恒为 undefined，
				// 于是「已完成，用时 N 秒」那条折叠里一个步骤都没有（过程完全看不了）。
				blk := map[string]any{
					"type": "tool-call", "id": tc.ID, "callId": tc.ID,
					"name": tc.Name, "arguments": tc.Arguments,
					// App 读的是 `argsRaw`（原始 JSON 串，点开工具步骤时解析）；
					// `arguments` 留给我们自己的摘要用。
					"argsRaw": tc.Arguments,
				}
				// 按同一 assistant 的连续结果组匹配；全会话 callId 可能复用。
				if j := pairedResult(sess, i, tc.ID); j >= 0 && msgTurn[j] == msgTurn[i] {
					result := &sess.Messages[j]
					state := "ok"
					if toolFailed(result.Content) {
						state = "error"
					}
					blk["state"], blk["resultSeq"] = state, msgSeq(result, j)
				}
				blocks = append(blocks, blk)
			}
		case llm.RoleTool:
			// ★ 工具结果**不作为一条消息返回**。
			//
			// 实测踩过（用户反馈「复制工作那部分变成了一次对话」）：返回 role:"tool"
			// 的消息后，App 把它当成普通气泡渲染，复制出来就是整段工具输出。
			//
			// DSH 的真实形状（用 probe 打 /session/messages 统计）：
			//   role 只有 user / assistant；block 只有 text / tool-call。
			// 工具结果走 `tool/result` **事件**，不进历史消息列表。
			continue
		default:
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
		}
		if len(blocks) == 0 && !(onlyTurn != 0 && m.Role == llm.RoleUser) {
			continue
		}
		// 正文：**完整不截断**。App 的气泡正文就是 item.text（blocks 只被它取 tool-call 与图片），
		// 以前截到 300 字，长回答在手机上会被切成「…」。
		text := m.Content
		// 消息真实时间（毫秒）：新消息在 session.Append 时写入；老消息用会话创建时间兜底。
		timeMs := m.TimeMs
		if timeMs == 0 {
			timeMs = sess.Meta.CreatedAt.UnixMilli() + int64(i)
		}
		seq := msgSeq(&m, i)
		// ★ id 必须与流事件里的 message.id **同一套**。
		//
		// DSH 的消息 id 就是 msg.id（UUID），历史项、实时 assistant/message、user/message
		// 全是同一个值；App 用 String(message.id) 当消息身份做「权威历史 ↔ 流帧」的合并
		// 与去重。以前历史项用 `会话id-0001`、流事件用 `user-3`/`assistant-30`，对不上，
		// App 会把同一条消息当成两条（或保留没有 turnProcess 的那条流帧副本），于是
		// 「过程」折叠条展开了也没有步骤。现在统一按角色 + seq 生成。
		id := fmt.Sprintf("user-%d", seq)
		if m.Role == llm.RoleAssistant {
			id = fmt.Sprintf("assistant-%d", seq)
		}
		item := map[string]any{
			"id":   id,
			"role": string(m.Role),
			// 用消息自己的全局序号（与流事件同一套）。
			//
			// 老会话的消息没有 Seq（历史数据），兜底用 i+1，
			// 并在返回前把 Meta.LastSeq 抬到不低于它，保证后续分配不撞号。
			"seq":  seq,
			"turn": turn,
			"text": text,
			"time": timeMs,
			// ★ user 消息也带 turnLifecycle 与 turnProcess（DSH 口径）。
			//
			// 实测踩过（用户反馈「回答排在你好上面」）：user 的 turn 一直是 null，
			// App 按轮分组排序时把它排到了 assistant 后面，整段对话顺序颠倒。
			// turnProcess 不在这里挂：由 internal/aihub 的 attachTurnProcess 按 turn 折好
			// 整个步骤清单，挂到每轮**第一条 user** 上（startSeq = 它自己的 seq）。
			// 注意 user 行的 turn 要保留：App 的 user 分支用 `item.turn === lastUser.turn`
			// 判断同轮（同轮排队/插话不 flush；不同轮才 flush + 开新 opener）。
			"turnLifecycle":    lifecycleOf(int64(turn)),
			"blocks":           blocks,
			"fileChanges":      []any{},
			"changesTruncated": false,
			"modelTrail":       []any{},
			"producedFiles":    []any{},
			"usage":            map[string]any{"cacheReadTokens": 0, "cacheWriteTokens": 0, "outputTokens": 0, "uncachedInputTokens": 0},
		}
		// ★ clientMessageId：App 的本地乐观气泡只有 clientMessageId；权威历史条目必须
		//   回带同一个值，App 的 `claimRow` 才能把本地行认领成这条权威条目（从而拿到
		//   turnProcess）。DSH 的 history-derive 由 user 消息 source.rpcId 的 `mobile:`
		//   前缀算出 item.clientMessageId，这里直接取落盘的 ClientMessageID。
		//   少了它，**刚结束那一轮**的 opener 仍停在本地行上 → 过程区空白（历史轮次正常）。
		if m.Role == llm.RoleUser && m.ClientMessageID != "" {
			item["clientMessageId"] = m.ClientMessageID
			// 投递身份：DSH 的 history-derive 从 source.rpcId 的 `mobile:` 前缀折出
			// clientMessageId，App 用它把本地乐观行认领成权威条目（排队/插话行同理）。
			item["source"] = map[string]any{
				"kind": "user", "rpcId": "mobile:" + m.ClientMessageID,
				"clientMessageId": m.ClientMessageID,
			}
		}
		// ★ 插话行（Placement=steering）：必须显式标记，App 才不会把它当成本轮开头的
		//   普通用户气泡画在错误位置（Boss 反馈「插话位置不对」的根因之一）。
		if m.Role == llm.RoleUser && m.Placement != "" {
			item["placement"] = m.Placement
		}
		// ── 图片（对齐 DSH history-derive.js:779-820）──
		//
		// 用户的图与 read_image 工具图在 DSH 里是**同一种形状**（它把两者合进同一个
		// images 数组），所以这里也统一按引用产出。
		//
		// ★ `attachmentId` 与 `data` **互斥**（DSH :791）：有引用就绝不带 data ——
		//   两个都给等于把懒加载的好处又丢了，`session/messages` 又得背图片字节。
		if m.Role == llm.RoleUser {
			images := []any{}
			unavailable := []any{}
			for _, ref := range m.Attachments {
				if ref.AttachmentID == "" || ref.MediaType == "" {
					continue // 认不出 mediaType 的按 DSH 口径丢掉（imageEntryOf 返回 null）
				}
				entry := map[string]any{"mediaType": ref.MediaType, "attachmentId": ref.AttachmentID}
				if ref.Name != "" {
					entry["name"] = ref.Name
				}
				// 宽高必须成对给：手机靠它在挂载那一帧就占好位置（DSH imageDimsOf 注释）。
				if ref.Width > 0 && ref.Height > 0 {
					entry["width"], entry["height"] = ref.Width, ref.Height
				}
				if ref.Bytes > 0 {
					entry["bytes"] = ref.Bytes
				}
				// 字节不在了：降级成重试元数据（不丢整条、不报错、不回 500）。
				if available != nil && !available(ref.AttachmentID) {
					retry := map[string]any{"attachmentId": ref.AttachmentID, "mediaType": ref.MediaType}
					if ref.Name != "" {
						retry["name"] = ref.Name
					}
					unavailable = append(unavailable, retry)
					continue
				}
				images = append(images, entry)
			}
			if len(images) > 0 {
				item["images"] = images
			}
			if len(unavailable) > 0 {
				item["unavailableImages"] = unavailable
			}
			// 内联兜底：只有 data URL、没有引用的**历史行**才走这条（DSH :791 的
			// 「无 attachmentId 才给 data」出口）。这条兜底不能删 —— 老日志里就有
			// 直接带字节的块。
			if len(m.Attachments) == 0 && len(m.Images) > 0 {
				inline := []any{}
				for _, dataURL := range m.Images {
					entry := imageEntryFromDataURL(dataURL)
					if raw, _ := entry["data"].(string); raw != "" {
						inline = append(inline, entry)
					}
				}
				if len(inline) > 0 {
					item["images"] = inline
				}
			}
		}
		// read_image 等工具产出的图片：挂到含该 tool-call 的 assistant 条目的 images
		// （DSH history-derive 的 toolImages 同口径；App 把 item.images 画在气泡上方）。
		if m.Role == llm.RoleAssistant {
			images := []any{}
			for _, tc := range m.ToolCalls {
				for _, dataURL := range toolImages[tc.ID] {
					images = append(images, imageEntryFromDataURL(dataURL))
				}
			}
			if len(images) > 0 {
				item["images"] = images
			}
		}
		out = append(out, item)
	}
	// ── 思考步骤（think steps）按轮折好，挂到该轮 opener（第一条 user）的 turnProcess ──
	//
	// DSH 的 collectSteps 从 assistant/message 的原始 content 里收 reasoning 块，
	// 与 tool 步合成一份 turnProcess（挂 opener）。我们 blocks 已按 DSH 裁掉 reasoning，
	// 所以这里的 think 步直接从 sess.Messages[*].Reasoning 取；tool 步由
	// internal/aihub 的 attachTurnProcess 合并进来（它拿得到 blocks 与 toolResults）。
	openerIdx := map[int64]int{}
	for idx, it := range out {
		row := it.(map[string]any)
		t, _ := asInt64(row["turn"])
		if row["role"] == "user" {
			if _, ok := openerIdx[t]; !ok {
				openerIdx[t] = idx
			}
		}
	}
	type thinkStep struct {
		turn int64
		step map[string]any
	}
	thinkByTurn := map[int64][]any{}
	for i := range sess.Messages {
		if onlyTurn != 0 && msgTurn[i] != onlyTurn {
			continue
		}
		m := &sess.Messages[i]
		if m.Role != llm.RoleAssistant || m.Reasoning == "" {
			continue
		}
		t := msgTurn[i]
		thinkByTurn[t] = append(thinkByTurn[t], map[string]any{
			"kind": "think", "index": 0, "seq": msgSeq(m, i),
			"summary": thinkStepSummary(m.Reasoning),
		})
	}
	for t, steps := range thinkByTurn {
		idx, ok := openerIdx[t]
		if !ok && onlyTurn != 0 && t == onlyTurn {
			// 仅步骤页：压缩后若还保有该轮思考，可用临时载体参与折叠，不写回消息。
			idx, ok = len(out), true
			out = append(out, map[string]any{"role": "user", "turn": t})
		}
		if !ok || len(steps) == 0 {
			continue
		}
		row := out[idx].(map[string]any)
		openerSeq, _ := asInt64(row["seq"])
		tp := map[string]any{
			"count":    len(steps),
			"startSeq": openerSeq,
			"steps":    steps,
		}
		// 已有（例如将来 attachTurnProcess 合并过）就合并，避免覆盖。
		if prev, ok := row["turnProcess"].(map[string]any); ok {
			if ps, ok := prev["steps"].([]any); ok {
				all := append(append([]any{}, ps...), steps...)
				tp["count"] = len(all)
				tp["steps"] = all
			}
		}
		row["turnProcess"] = tp
	}
	return out, results
}

// asInt64 是包内小工具：Messages() 的 map 里数字有 int / int64 两种具体类型。
func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// History 返回会话消息（供流开头回放历史用）。
//
// 与 Messages 的区别：它返回 map（带 role/blocks/turn），
// 便于折成 session/event 帧推给手机；这也是「同步历史流」的数据源。
func (a *agentAPI) History(sessionID string) []map[string]any {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return nil
	}
	defer sess.Close()
	raw, _ := projectMessages(sess, 0)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	// 回放需要 run 和 done 两个真实位置；/messages 只返回合并后的 done 行。
	for _, c := range sess.Commands {
		out = append(out, map[string]any{"kind": "command", "type": "command/run", "seq": c.RunSeq, "time": c.RunTime, "data": map[string]any{"commandId": c.ID, "name": c.Name, "source": "user"}}, map[string]any{"kind": "command", "type": "command/done", "seq": c.Seq, "time": c.Time, "data": map[string]any{"commandId": c.ID, "kind": c.ResultKind, "text": c.Text}})
	}
	return out
}

// SetSessionModel 只改当前会话的模型（不写回全局默认）。
//
// 对齐 DSH：手机切模型只影响当前会话，App 默认不写回电脑。
func (a *agentAPI) SetSessionModel(sessionID, provider, model string) error {
	if model == "" {
		return errors.New("模型不能为空")
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return fmt.Errorf("会话不存在: %w", err)
	}
	defer sess.Close()
	// provider 也要记：不同 provider 可以有同名模型，只有 model 会路由到错的端点。
	if provider != "" {
		if err := sess.SetProvider(provider); err != nil {
			return err
		}
	}
	return sess.SetModel(model)
}

// ModelCatalog 构造 /session/models 的响应。
func (a *agentAPI) ModelCatalog() (int, any) {
	groups := []any{}
	models := []any{}
	providers := a.cfg.ProviderNames()
	if len(providers) == 0 {
		providers = []string{a.cfg.Active}
	}
	for _, name := range providers {
		p, ok := a.cfg.Providers[name]
		if !ok {
			continue
		}
		ids := p.ModelIDs()
		if len(ids) == 0 {
			ids = []string{a.cfg.Model}
		}
		ms := []any{}
		for _, id := range ids {
			if id == "" {
				continue
			}
			ms = append(ms, map[string]any{"id": id, "name": id})
			models = append(models, id)
		}
		groups = append(groups, map[string]any{
			"id": name, "name": name, "models": ms,
		})
	}
	// routable / routableProviders 不是装饰字段：App 靠它们判断「哪些 provider 可以选」，
	// 缺了这两个键，模型选择器会认为没有可路由的 provider，于是选中项点不动。
	routable := []string{}
	for _, g := range groups {
		routable = append(routable, g.(map[string]any)["id"].(string))
	}
	return 200, map[string]any{
		"ok": true,
		"current": map[string]any{
			"provider": a.cfg.Active, "model": a.cfg.Model,
		},
		"defaultModel": map[string]any{
			"provider": a.cfg.Active, "model": a.cfg.Model,
		},
		"routable":          len(routable) > 0,
		"routableProviders": routable,
		"groups":            groups,
	}
}

// DefaultProvider 返回当前生效的 provider 名。
//
// 供 Server.ModelProvider 注入——那个字段以前从没赋值，导致 /session/models
// 的 current.provider 是空串，App 找不到选中项（表现就是「选模型不行」）。
func (a *agentAPI) DefaultProvider() string {
	if a.cfg == nil {
		return ""
	}
	return a.cfg.Active
}

// SessionProviderOf 返回某会话当前用的 provider 名（空表示用全局默认）。
func (a *agentAPI) SessionProviderOf(sessionID string) string {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return ""
	}
	defer sess.Close()
	return sess.Meta.Provider
}

// SessionModelOf 返回某会话当前用的模型 id。
func (a *agentAPI) SessionModelOf(sessionID string) string {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return ""
	}
	defer sess.Close()
	if sess.Meta.Model != "" {
		return sess.Meta.Model
	}
	return a.cfg.Model
}

// SessionStats 返回会话统计。
func (a *agentAPI) SessionStats(sessionID string) (map[string]any, error) {
	if sessionID == "" {
		return map[string]any{"sessions": 0}, nil
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	var lastMessage any = nil
	for i := len(sess.Messages) - 1; i >= 0; i-- {
		if sess.Messages[i].Role == llm.RoleUser && sess.Messages[i].Content != "" {
			lastMessage = map[string]any{
				"role": "user",
				"text": truncateRunes(sess.Messages[i].Content, 200),
				"at":   sess.Meta.UpdatedAt.UnixMilli(),
			}
			break
		}
	}
	// ★ 形状对齐 DSH 的 /session/stats：正文全部在 `projections` 下。
	//
	// 实测踩过：原来返回的是扁平字段（turns/tokens/cwd…），App 读
	// `projections.permissions.currentValue` 与 `projections.tokenUsage` 全拿到
	// undefined——表现就是「三种权限切不了」和「底部状态栏空着」。
	usage := agent.CountUsage(sess.Messages)
	c, tokens, sysTokens, toolTokens := a.statusSnapshot(sess)
	provider, model, pressure := c.Provider, c.Model, c.Tokens
	window := c.Window
	if window <= 0 {
		window = config.DefaultContextWindow
	}
	projected := pressure + tokens/20
	projections := map[string]any{
		// 权限：App 用 currentValue 显示并切换三档。取值必须是 DSH 的那三个
		// （read-only / workspace-write / danger-full-access），
		// 用我们内部的 view/workspace/full 手机侧不认识。
		// 权限：App 用 currentValue 显示并切换三档。
		//
		// ★ 取**本会话**的档位（不是全局默认）：用户反馈「你的权限不是分对话的？」
		"permissions": map[string]any{
			"currentValue": a.SessionPermission(sessionID).DSHValue(),
		},
		"tokenUsage": map[string]any{
			"cacheReadTokens":     usage.CacheRead,
			"cacheWriteTokens":    usage.CacheWrite,
			"outputTokens":        usage.Output,
			"uncachedInputTokens": usage.Input,
		},
		// 状态栏的上下文占用：messageTokens 是已用，systemTokens/toolsTokens 是固定开销。
		"contextBreakdown": map[string]any{
			"messageTokens": tokens,
			"systemTokens":  sysTokens,
			"toolsTokens":   toolTokens,
		},
		// 字段名对齐 DSH：contextWindow / pressureTokens / projectedTokens
		"contextPressure": map[string]any{
			"contextWindow":   window,
			"pressureTokens":  pressure,
			"projectedTokens": projected,
		},
		// ★ 全部取自会话 Meta 的累计值（每轮结束时写入）。
		//
		// 实测踩过：这里原来写死 0、steps 还用了 turns，导致 App 的
		// tok/s 与首 token 延迟永远显示 0。
		"sessionStats": map[string]any{
			"turns":        sess.Meta.Turns,
			"steps":        sess.Meta.Steps,
			"ttftMs":       sess.Meta.TtftMs,
			"ttftSteps":    sess.Meta.TtftSteps,
			"llmMs":        sess.Meta.LlmMs,
			"toolMs":       sess.Meta.ToolMs,
			"decodeMs":     sess.Meta.DecodeMs,
			"decodeTokens": sess.Meta.DecodeTokens,
		},
		"modelSelection": map[string]any{
			// lastUsed 与 next 同形：App 的模型选择器读它做「上次用的哪个」对比
			"lastUsed": map[string]any{"provider": provider, "model": model},
			"next":     map[string]any{"provider": provider, "model": model},
		},
		"workingDirectory":      sess.Meta.WorkDir,
		"workingDirectoryHost":  nil,
		"agentPreset":           "standard",
		"agentPresetSelectable": true,
		"agentTeam":             map[string]any{"enabled": false, "tasks": []any{}},
		"actionCards":           map[string]any{"decisions": map[string]any{}, "proposals": map[string]any{}},
		"sessionListMetadata": map[string]any{
			"blank":        len(sess.Messages) == 0 && len(sess.Commands) == 0,
			"lastPromptAt": sess.Meta.UpdatedAt.UnixMilli(),
		},
		"plan":                     map[string]any{"active": false, "pending": false},
		"planMode":                 map[string]any{"active": false, "pending": false},
		"conversationContinuation": nil,
		"goal":                     nil,
		"subagent":                 nil,
		"subagentCatalog":          []any{},
		"subagentTiming":           map[string]any{"settledMs": 0},
		// 图片能力（DSH 的 imageLimits）：缺失时 App 的图片选择器不画
		"imageLimits": map[string]any{
			"maxImageBytes":        52428800,
			"maxMessageImageBytes": 209715200,
			"maxImageDimension":    65535,
			"maxImagePixels":       64000000,
			"maxImagesPerMessage":  20,
			"mediaTypes": []any{
				"image/png", "image/jpeg", "image/webp", "image/gif", "image/heic", "image/heif",
			},
		},
		"turnOutline":   a.turnOutlineOf(sess),
		"userQuestions": map[string]any{"active": []any{}, "settled": []any{}},
		"inbox": map[string]any{
			"next-step": []any{},
			"next-turn": []any{},
		},
		"title": nullIfEmpty(sess.Meta.Title),
		"todos": nil,
	}
	return map[string]any{
		"ok":          true,
		"sessionId":   sessionID,
		"title":       displaySessionTitle(sess.Meta.Title),
		"turns":       sess.Meta.Turns,
		"messages":    len(sess.Messages),
		"tokens":      tokens,
		"model":       model,
		"provider":    provider,
		"cwd":         sess.Meta.WorkDir,
		"blank":       len(sess.Messages) == 0 && len(sess.Commands) == 0,
		"lastSeq":     sess.LastSeqOf(),
		"lastMessage": lastMessage,
		"projections": projections,
	}, nil
}

// persist 把新增消息落盘。
// persist 把本轮新产生的消息追加到会话文件。
//
// userSeq 是本轮用户消息**已经发布到流上的** seq：第一条 user 消息必须复用它，
// 否则「事件 seq」与「消息 seq」是两套号，App 拿流的 lastSeq 续传会对不上。
//
// userTimeMs 是本轮 turn/start 的时刻：user 消息在回合结束时才落盘，这里把它
// 写成「这一轮开始」的真实时间，避免 opener 的 item.time 落在回合末尾。
func (a *agentAPI) persist(sess *session.Session, messages []llm.Message, userSeq, userTimeMs int64) error {
	have := len(sess.Messages)
	offset := 0
	if len(messages) > 0 && messages[0].Role == llm.RoleSystem {
		offset = 1
	}
	body := messages[offset:]
	if len(body) < have {
		return nil
	}
	usedUserSeq := false
	for _, m := range body[have:] {
		switch {
		case m.Seq != 0:
			// 已有号（图片路径提前分配）
		case !usedUserSeq && userSeq > 0 && m.Role == llm.RoleUser:
			m.Seq = userSeq
			usedUserSeq = true
			if userTimeMs > 0 && m.TimeMs == 0 {
				m.TimeMs = userTimeMs
			}
		default:
			m.Seq = a.seqOf(sess.Meta.ID)
		}
		if err := sess.Append(m); err != nil {
			return err
		}
	}
	return nil
}

// newRunner 为移动端请求构造 Runner。
//
// 按会话记录的 (provider, model) 选端点与密钥——不同 provider 可以有同名模型
// （不同 provider 可提供同一个模型），只有 model 不够。
func (a *agentAPI) newRunner(sessionID string) *agent.Runner {
	providerName, model := a.cfg.Active, a.cfg.Model
	if sessionID != "" {
		if sess, err := a.store.Open(sessionID); err == nil {
			if sess.Meta.Provider != "" {
				providerName = sess.Meta.Provider
			}
			if sess.Meta.Model != "" {
				model = sess.Meta.Model
			}
			sess.Close()
		}
	}
	baseURL, apiKey := a.cfg.BaseURL, a.cfg.APIKey
	reasoningEffort := ""
	if p, ok := a.cfg.Providers[providerName]; ok {
		reasoningEffort = p.ReasoningEffort
		if p.BaseURL != "" {
			baseURL = p.BaseURL
		}
		if p.APIKeyEnv != "" {
			if k := os.Getenv(p.APIKeyEnv); k != "" {
				apiKey = k
			}
		}
	}
	client := llm.New(baseURL, apiKey)
	return &agent.Runner{
		Client:          client,
		Registry:        a.reg,
		Model:           model,
		ReasoningEffort: reasoningEffort,
		SystemPrompt:    agent.DefaultSystemPrompt,
		MaxSteps:        a.cfg.MaxSteps,
		WorkDir:         a.cfg.WorkDir,
		MaxOutput:       a.cfg.MaxOutput,
		Gate:            a.gate,
		Todos:           a.todos,
		MaxDepth:        a.cfg.MaxSubagentDepth,
		Compactor:       agent.NewCompactor(client, model, a.cfg.ContextWindow(), a.cfg.CompactionKeepLast),
		SessionID:       sessionID,
	}
}

// ── 工作区能力（aihub.WorkspaceProvider） ──────────────────────────

func (a *agentAPI) WorkspaceItems() (any, error) {
	if a.ws == nil {
		return nil, fmt.Errorf("未接入工作区")
	}
	return a.ws.Items(), nil
}

func (a *agentAPI) CreateWorkspace(title string, dirs []string) (string, error) {
	w, err := a.ws.Create(title, dirs...)
	if err != nil {
		return "", err
	}
	return w.ID, nil
}

// WorkspaceDir 把 workspaceId 解析成主目录（给 session/new 用）。
//
// 找不到时返回空串——调用方应回退到全局工作目录，而不是把 id 当路径。
func (a *agentAPI) WorkspaceDir(workspaceID string) string {
	if a.ws == nil {
		return ""
	}
	if w, ok := a.ws.Get(workspaceID); ok {
		return w.MainDirectory()
	}
	return ""
}

func (a *agentAPI) RenameWorkspace(id, title string) error { return a.ws.Rename(id, title) }

func (a *agentAPI) DeleteWorkspace(id string) (bool, error) { return a.ws.Delete(id) }

func (a *agentAPI) MoveWorkspace(id, anchor string) error { return a.ws.MoveWorkspace(id, anchor) }

func (a *agentAPI) MoveSession(sessionID, workspaceID, anchor string) error {
	return a.ws.MoveSession(sessionID, workspaceID, anchor)
}

func (a *agentAPI) PinSession(id string) error   { return a.ws.Pin(id) }
func (a *agentAPI) UnpinSession(id string) error { return a.ws.Unpin(id) }

func (a *agentAPI) ArchiveSession(id string) error {
	if ctl, ok := a.controlIf(id); ok {
		ctl.Interrupt()
	}
	return a.ws.Archive(id)
}

func (a *agentAPI) UnarchiveSession(id string) error { return a.ws.Unarchive(id) }

func (a *agentAPI) ClearArchived() (int, error) { return a.ws.ClearArchived() }

// BeginCommand 终态落盘后再发 done；命令独立于模型的回合、压缩和标题。
func (a *agentAPI) BeginCommand(sessionID, id, name string) (func(string, string) error, error) {
	if sessionID == "" || strings.ContainsAny(sessionID, "/\\\x00") || len(name) > 128 {
		return nil, errors.New("无效命令")
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return nil, err
	}
	sess.Close()
	if sess.Meta.ID != sessionID {
		return nil, errors.New("会话不匹配")
	}
	c := session.CommandRecord{ID: id, Name: name, RunSeq: a.seqOf(sessionID), RunTime: nowMs()}
	a.publishSessionEventSeq(sessionID, "command/run", map[string]any{"commandId": id, "name": name, "source": "user"}, c.RunSeq)
	return func(kind, text string) error {
		c.Seq, c.Time, c.ResultKind, c.Text = a.seqOf(sessionID), nowMs(), kind, text
		defer sess.Close()
		err := sess.AppendCommand(c)
		if err != nil {
			kind, text = "error", "命令结果未能保存"
		}
		a.publishSessionEventSeq(sessionID, "command/done", map[string]any{"commandId": id, "kind": kind, "text": text}, c.Seq)
		return err
	}, nil
}

// ClearArchivedSessions 是真正删除归档会话（App 的「清理已归档对话」）。
//
// 旧实现只调 ws.ClearArchived()：只清 archived 集合，**磁盘上的会话文件还在** ——
// 于是「删除已归档对话」之后那些会话又变回普通会话（列表里重新出现），根本没删。
//
// 删除口径（对齐 DSH lib/mobile/archive-clean.js 的范围规则）：
//   - 范围只取**归档集合**（a.ws.Archived()）；sessionIDs 为空 = 清空全部归档；
//   - 传了 sessionIDs 也只删其中仍在归档集合里的（普通会话绝不误删）；
//   - 每条先打日志，再删会话文件 → 从工作区/归档/置顶移除 → 账本 MarkGone（账目保留）。
//   - 正在跑的会话先 Interrupt。
//
// sessionDir 返回会话文件目录（备份源）。
func (a *agentAPI) sessionDir() string {
	if a.cfg != nil && a.cfg.SessionDir != "" {
		return a.cfg.SessionDir
	}
	if a.store != nil {
		return a.store.Dir()
	}
	return ""
}

// backupsDir 返回备份根目录（a.backupDir 未显式设置时按数据目录推断）。
func (a *agentAPI) backupsDir() string {
	if a.backupDir != "" {
		return a.backupDir
	}
	if a.cfg != nil && a.cfg.SessionDir != "" {
		return filepath.Join(filepath.Dir(a.cfg.SessionDir), "backups")
	}
	if a.store != nil {
		return filepath.Join(filepath.Dir(a.store.Dir()), "backups")
	}
	return ""
}

func (a *agentAPI) ClearArchivedSessions(sessionIDs []string) (int, error) {
	if a.ws == nil {
		return 0, fmt.Errorf("工作区未接入")
	}
	if a.store == nil {
		return 0, fmt.Errorf("会话存储未接入")
	}
	archived := a.ws.Archived()
	allowed := make(map[string]bool, len(archived))
	for _, id := range archived {
		allowed[id] = true
	}
	targets := archived
	if len(sessionIDs) > 0 {
		targets = nil
		for _, id := range sessionIDs {
			if allowed[id] {
				targets = append(targets, id)
			} else {
				a.logf("clear-archived: skip %s（不在归档集合，拒绝删除）", id)
			}
		}
	}
	if len(targets) == 0 {
		a.logf("clear-archived: deleted count=0 ids=[] (nothing archived)")
		return 0, nil
	}
	// ★ 删除前必须先成功备份（manifest + 全部待删 jsonl）；备份失败拒绝删除。
	bak, berr := backup.Sessions(a.sessionDir(), a.backupsDir(), targets, "clear-archived")
	if berr != nil {
		a.logf("clear-archived: refused reason=backup-failed count=%d ids=%v err=%v", len(targets), targets, berr)
		return 0, berr
	}
	a.logf("clear-archived: backup=%s count=%d ids=%v", bak, len(targets), targets)
	deleted := 0
	for _, id := range targets {
		a.logf("clear-archived: deleting sid=%s", id)
		if ctl, ok := a.controlIf(id); ok {
			ctl.Interrupt()
		}
		if _, err := os.Stat(a.store.Path(id)); err == nil {
			if derr := a.store.Delete(id); derr != nil {
				// 文件没删掉（权限/占用）：保留归档集合，留待下次重试，不谎报删除。
				a.logf("clear-archived: delete file %s: %v", id, derr)
				continue
			}
		}
		if err := a.ws.Unarchive(id); err != nil {
			a.logf("clear-archived: unarchive %s: %v", id, err)
		}
		if err := a.ws.Unpin(id); err != nil {
			a.logf("clear-archived: unpin %s: %v", id, err)
		}
		if err := a.ws.Detach(id); err != nil {
			a.logf("clear-archived: detach %s: %v", id, err)
		}
		if a.stats != nil {
			_ = a.stats.MarkGone(id)
		}
		deleted++
	}
	a.logf("clear-archived: done deleted=%d targets=%d", deleted, len(targets))
	return deleted, nil
}

// DeleteSession 是历史对话清理：删日志 + 从工作区摘掉 + 账本标记已删。
func (a *agentAPI) DeleteSession(sessionID string) error {
	if _, err := a.store.Open(sessionID); err != nil {
		return err
	}
	// ★ 删文件前先备份（失败就拒绝删除）。
	bak, berr := backup.Sessions(a.sessionDir(), a.backupsDir(), []string{sessionID}, "session-delete")
	if berr != nil {
		a.logf("session-delete: refused reason=backup-failed sid=%s err=%v", sessionID, berr)
		return berr
	}
	a.logf("session-delete: backup=%s sid=%s", bak, sessionID)
	if err := a.store.Delete(sessionID); err != nil {
		return err
	}
	if a.ws != nil {
		_ = a.ws.Detach(sessionID)
		// 单条删除也要把归档/置顶清掉，否则归档列表里会留一条指向已删文件的幽灵行。
		_ = a.ws.Unarchive(sessionID)
		_ = a.ws.Unpin(sessionID)
	}
	if a.stats != nil {
		_ = a.stats.MarkGone(sessionID)
	}
	return nil
}

func (a *agentAPI) AddDirectory(workspaceID, dir string) error {
	return a.ws.AddDirectory(workspaceID, dir)
}

func (a *agentAPI) ListDirectory(path string) (any, error) { return workspace.ListDirectory(path) }

func (a *agentAPI) DirectoryRoots() (any, error) { return workspace.Roots() }

func (a *agentAPI) CreateDirectory(parent, name string) (string, error) {
	return workspace.CreateDirectory(parent, name)
}

func (a *agentAPI) ArchivedSessionIDs() []string { return a.ws.Archived() }

// ── 统计能力（aihub.StatsProvider） ────────────────────────────────

// Overview 实现 StatsProvider：返回指定范围的汇总。
func (a *agentAPI) Overview(rangeKey string) (any, error) {
	if a.stats == nil {
		return nil, fmt.Errorf("未启用统计")
	}
	return a.stats.Overview(rangeKey, time.Now()), nil
}

// StatsSessions 实现 StatsProvider：返回会话用量排行。
func (a *agentAPI) StatsSessions(limit int) (any, error) {
	if a.stats == nil {
		return nil, fmt.Errorf("未启用统计")
	}
	return a.stats.Sessions(limit), nil
}

// ── 斜杠命令 ─────────────────────────────────────────────────────

// buildCommands 注册斜杠命令（CLI 与移动端共用的一套）。
func buildCommands(cfg *config.Config, gate *perm.Gate, todos *agent.TodoStore) *command.Registry {
	reg := command.NewRegistry()

	reg.Register(&command.Command{
		Name: "help", Description: "列出可用命令",
		Run: func(_ *command.Context, _ string) (string, error) { return reg.HelpText(), nil },
	})
	reg.Register(&command.Command{
		Name: "status", Description: "查看当前模型、权限与上下文占用",
		Run: func(c *command.Context, _ string) (string, error) {
			var b strings.Builder
			show := func(v string) string {
				if v == "" {
					return "未知"
				}
				return v
			}
			fmt.Fprintf(&b, "模型      %s（provider %s）\n", show(c.Model), show(c.Provider))
			fmt.Fprintf(&b, "权限      %s\n", show(c.Permission))
			fmt.Fprintf(&b, "工作目录  %s\n", show(c.WorkDir))
			if c.ToolNames == nil {
				b.WriteString("工具      未知\n")
			} else {
				fmt.Fprintf(&b, "工具      %d 个：%s\n", len(c.ToolNames), strings.Join(c.ToolNames, ", "))
			}
			if c.Tokens <= 0 {
				b.WriteString("上下文    未知")
			} else {
				fmt.Fprintf(&b, "上下文    估算 %d tokens（已保存消息、系统提示和工具定义）", c.Tokens)
				if c.Window > 0 {
					fmt.Fprintf(&b, " / %d（%.1f%%）", c.Window, float64(c.Tokens)*100/float64(c.Window))
				} else {
					b.WriteString("；窗口未知")
				}
			}
			b.WriteString("\n")
			if c.Title != "" {
				fmt.Fprintf(&b, "标题      %s\n", c.Title)
			}
			fmt.Fprintf(&b, "轮数      %d\n", c.Turns)
			return strings.TrimRight(b.String(), "\n"), nil
		},
	})
	reg.Register(&command.Command{
		Name: "model", Description: "查看或切换模型", Hint: "模型 id",
		Run: func(c *command.Context, args string) (string, error) {
			if args == "" {
				return "当前模型：" + c.Model, nil
			}
			if err := cfg.UseModel(args); err != nil {
				return "", err
			}
			return "已切换模型：" + args, nil
		},
	})
	reg.Register(&command.Command{
		Name: "permission", Description: "查看或切换权限档位", Hint: "read-only | workspace-write | danger-full-access",
		Run: permCommand(gate),
	})
	// 同时注册 `perm`：CLI 老习惯用这个短名，App 发的是 `permission`。
	//
	// ★ 实测踩过（用户反馈「权限切换不行」）：App 的 `changePermission` 发的是
	//   `/permission <tier>`（反编译 LAUNCHER_INSTANT_COMMANDS 硬编码），
	//   而我们只注册了 `perm` → 查不到命令 → 回「未知命令」，切换完全没反应。
	reg.Register(&command.Command{
		Name: "perm", Description: "查看或切换权限档位（同 /permission）", Hint: "read-only | workspace-write | danger-full-access",
		Run: permCommand(gate),
	})
	// ── DSH 标准命令（对齐 dsh-mobile-plugin /commands 的六条：compact/export/
	// feedback/goal/permission/plan）。能实现的照做；宿主还没有对应能力的明确回提示，
	// 而不是「未知命令」。 ──
	reg.Register(&command.Command{
		Name: "compact", Description: "Compact older conversation history",
		Run: func(_ *command.Context, _ string) (string, error) {
			return "", fmt.Errorf("本宿主暂不支持手动 /compact：上下文会在接近上限时自动压缩")
		},
	})
	reg.Register(&command.Command{
		Name: "export", Description: "Download this Session log as a ZIP archive",
		Run: func(_ *command.Context, _ string) (string, error) {
			return "", fmt.Errorf("本宿主暂不支持 /export：会话日志在宿主数据目录的 sessions/ 下")
		},
	})
	reg.Register(&command.Command{
		Name: "feedback", Description: "Record feedback about this session", Hint: "<text>",
		Run: func(_ *command.Context, _ string) (string, error) {
			return "", fmt.Errorf("本宿主暂不支持 /feedback：请直接向开发者反馈")
		},
	})
	reg.Register(&command.Command{
		Name: "goal", Description: "Set or view the goal for a long-running task", Hint: "[<objective>|clear|edit <objective>|pause|resume]",
		Run: func(_ *command.Context, _ string) (string, error) {
			return "", fmt.Errorf("本宿主暂不支持 /goal（长任务目标）")
		},
	})
	reg.Register(&command.Command{
		Name: "plan", Description: "Enter or leave plan mode", Hint: "[off|message]",
		Run: func(_ *command.Context, _ string) (string, error) {
			return "", fmt.Errorf("本宿主暂不支持 /plan（计划模式）")
		},
	})
	reg.Register(&command.Command{
		Name: "todos", Description: "查看任务清单",
		Run: func(_ *command.Context, _ string) (string, error) {
			items := todos.List()
			if len(items) == 0 {
				return "（任务清单为空）", nil
			}
			var b strings.Builder
			for i, it := range items {
				mark := " "
				switch it.Status {
				case "done":
					mark = "✓"
				case "in_progress":
					mark = "▶"
				}
				fmt.Fprintf(&b, "%s %d. %s\n", mark, i+1, it.Content)
			}
			fmt.Fprintf(&b, "（%s）", todos.Summary())
			return strings.TrimRight(b.String(), "\n"), nil
		},
	})
	return reg
}

// StatusContext 与 stats 读取同一口径，不注册新工具，也不构造模型请求。
func (a *agentAPI) StatusContext(id string) (*command.Context, error) {
	s, err := a.store.Open(id)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	c, _, _, _ := a.statusSnapshot(s)
	return c, nil
}

func (a *agentAPI) statusSnapshot(s *session.Session) (*command.Context, int, int, int) {
	c := &command.Context{SessionID: s.Meta.ID, WorkDir: s.Meta.WorkDir, Model: s.Meta.Model, Provider: s.Meta.Provider, Turns: s.Meta.Turns, Title: s.Meta.Title}
	if c.Model == "" {
		c.Model = a.cfg.Model
	}
	if c.Provider == "" {
		c.Provider = a.cfg.Active
	}
	if c.WorkDir == "" {
		c.WorkDir = a.cfg.WorkDir
	}
	c.Window = a.cfg.Providers[c.Provider].ContextWindow
	level := a.SessionPermission(s.Meta.ID)
	c.Permission = level.String()
	c.ToolNames = agent.ToolNames(a.reg)
	tokens := agent.CountMessages(s.Messages)
	sys := agent.CountSystemPrompt(agent.BuildSystemPrompt(agent.DefaultSystemPrompt, agent.ModeInfo{Level: level, Model: c.Model, WorkDir: a.cfg.WorkDir, Tools: c.ToolNames}))
	tools := agent.CountTools(a.reg)
	c.Tokens = tokens + sys + tools
	return c, tokens, sys, tools
}

// ── 小工具 ───────────────────────────────────────────────────────

// loadOrCreateInstanceID 读取或生成实例号（8 位十六进制）。
func loadOrCreateInstanceID(path string) string {
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); id != "" {
			return id
		}
	}
	id := randomHex(4)
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, []byte(id+"\n"), 0o600)
	return id
}

// randomHex 生成 n 字节随机数的十六进制串。
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b)
}

// portOf 从 "host:port" 里取端口。
func portOf(addr string) string {
	if i := strings.LastIndexByte(addr, ':'); i >= 0 {
		return addr[i+1:]
	}
	return addr
}

// nowMs 是当前毫秒时间戳。
func nowMs() int64 { return time.Now().UnixMilli() }

// truncateRunes 按 rune 截断（中文安全）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// buildAssistantContent 拼装 assistant/message 的 content 数组。
//
// 顺序与 DSH 一致：reasoning（折叠进「过程」）→ tool-call/tool-result（也是过程的一部分）
// → text（正文）。分开放是为了让 App 把前两类折进步骤、正文单独渲染。
func buildAssistantContent(reasoning, text string, blocks []any) []any {
	out := []any{}
	// ★ 思考块**不下发**到 assistant/message：DSH 的 stream.js 在转发前调用
	//   cutAssistantContent（lib/mobile/wire-cut.js:99 → cutAssistantBlock 对
	//   `type:'reasoning'` 直接返回 null），思考只通过 session/live-steps 与
	//   turnProcess.steps 出现。我们以前在 blocks 与 turnProcess 两处都发，
	//   于是 App 两处都画，思考块浮到轮次顶部。
	_ = reasoning
	out = append(out, blocks...)
	if text != "" {
		out = append(out, map[string]any{"type": "text", "text": text})
	}
	return out
}

func displaySessionTitle(title string) string {
	if title == "" {
		return "新会话"
	}
	return title
}

func (a *agentAPI) maybeUpdateTitle(parent context.Context, sess *session.Session, runner *agent.Runner, provider string) {
	if a.titles == nil || sess == nil {
		return
	}
	g := *a.titles
	g.Client, g.Model = runner.Client, runner.Model
	if sess.Meta.Title != "" && sess.Meta.TitleSource != "provider" {
		return
	}
	if !g.NeedsGenerate(sess.Meta.Title != "", sess.Meta.Turns) {
		return
	}
	// 生成前也检查一次，避免已手动命名的旧会话对象再发模型请求。
	latest, err := a.store.Open(sess.Meta.ID)
	if err != nil {
		return
	}
	latest.Close()
	if latest.Meta.TitleSeq != sess.Meta.TitleSeq || latest.Meta.Title != sess.Meta.Title || latest.Meta.Turns != sess.Meta.Turns {
		sess.Meta.Title, sess.Meta.TitleSeq, sess.Meta.TitleSource = latest.Meta.Title, latest.Meta.TitleSeq, latest.Meta.TitleSource
		return
	}
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	title, err := g.Generate(ctx, sess.Messages)
	if err != nil {
		a.logf("标题生成失败，保留原标题")
		return
	}
	if title == "" || ctx.Err() != nil {
		return
	}
	seqs := []int64{}
	for _, m := range sess.Messages[max(0, len(sess.Messages)-16):] {
		if m.Role == llm.RoleUser && m.Seq > 0 {
			seqs = append(seqs, m.Seq)
		}
	}
	if err := a.commitTitle(sess.Meta.ID, title, sess, map[string]any{"kind": "provider", "provider": provider, "model": runner.Model}, seqs); err != nil {
		a.logf("标题保存失败")
	}
}

// nullIfEmpty 把空串映射成 JSON null（DSH 的可空字段用 null，不是 ""）。
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SetPermission 切换权限档位（接受 DSH 取值与内部别名）。
//
// 只允许三档之间切换：移动端没有审批队列，也不该被切到「越权」的档位。
// SetPermission 切换**全局默认**档位（设置页的「默认权限预设」走这条）。
func (a *agentAPI) SetPermission(value string) error {
	level, err := a.parsePermission(value)
	if err != nil {
		return err
	}
	return a.gate.SetLevel(level)
}

// SetSessionPermission 切换**某个会话**的档位。
//
// ★ 权限属于会话，不属于全局：App 在对话里点盾牌切的是「这条对话」的档位。
//
//	实测踩过（用户反馈「你的权限不是分对话的？」）：原来只有一份全局 Level，
//	切了之后所有会话一起变，进入另一个对话时档位已经不是它自己的了。
func (a *agentAPI) SetSessionPermission(sessionID, value string) error {
	level, err := a.parsePermission(value)
	if err != nil {
		return err
	}
	if sessionID == "" {
		return a.gate.SetLevel(level)
	}
	a.mu.Lock()
	if a.sessionPerm == nil {
		a.sessionPerm = map[string]perm.Level{}
	}
	a.sessionPerm[sessionID] = level
	a.mu.Unlock()
	return nil
}

// SessionPermission 返回某个会话的档位（没设过就继承全局默认）。
func (a *agentAPI) SessionPermission(sessionID string) perm.Level {
	if a.gate == nil {
		return perm.Full
	}
	a.mu.Lock()
	level, ok := a.sessionPerm[sessionID]
	a.mu.Unlock()
	if ok {
		return level
	}
	return a.gate.CurrentLevel()
}

// CurrentPermission 返回全局默认档位的 DSH 取值。
func (a *agentAPI) CurrentPermission() string {
	if a.gate == nil {
		return "danger-full-access"
	}
	return a.gate.CurrentLevel().DSHValue()
}

// parsePermission 解析档位：先认 DSH 取值，再退内部别名。
func (a *agentAPI) parsePermission(value string) (perm.Level, error) {
	v := strings.TrimSpace(value)
	if level, err := perm.FromDSHValue(v); err == nil {
		return level, nil
	}
	return perm.ParseLevel(v)
}

// SessionHead 返回 (known, seq)：会话是否存在、最新消息序号。
//
// 形状对齐 DSH 的 /session/head（{"known":true,"ok":true,"seq":10}）。
func (a *agentAPI) SessionHead(sessionID string) (bool, int64) {
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return false, 0
	}
	defer sess.Close()
	var head int64
	for i := range sess.Messages {
		m := &sess.Messages[i]
		if m.Role != llm.RoleTool && (m.Content != "" || len(m.ToolCalls) > 0) {
			head = max(head, msgSeq(m, i))
		}
	}
	for _, c := range sess.Commands {
		head = max(head, c.Seq)
	}
	// 会话存在即 known；空会话 seq=0 不能当作不存在。
	return true, head
}

// friendlyModelError 把模型调用错误翻译成手机上能看懂的话。
//
// 原始错误常常是一整段 HTTP body（含 traceId 之类的噪音），直接糊在气泡里没法读。
func friendlyModelError(err error) string {
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "401"), strings.Contains(lower, "unauthorized"),
		strings.Contains(lower, "invalid api key"), strings.Contains(lower, "api key"):
		return "模型调用失败：API Key 无效或未配置。\n\n原始错误：" + truncateRunes(msg, 300)
	case strings.Contains(lower, "429"), strings.Contains(lower, "rate limit"),
		strings.Contains(lower, "quota"), strings.Contains(lower, "insufficient_quota"):
		return "模型调用失败：额度用尽或触发限流。\n\n原始错误：" + truncateRunes(msg, 300)
	case strings.Contains(lower, "404"), strings.Contains(lower, "not found"):
		return "模型调用失败：模型 id 或端点不存在。\n\n原始错误：" + truncateRunes(msg, 300)
	case strings.Contains(lower, "timeout"), strings.Contains(lower, "deadline"):
		return "模型调用失败：请求超时。\n\n原始错误：" + truncateRunes(msg, 300)
	case strings.Contains(lower, "connection refused"), strings.Contains(lower, "no such host"),
		strings.Contains(lower, "dial tcp"):
		return "模型调用失败：连不上模型端点（检查网络或 baseUrl）。\n\n原始错误：" + truncateRunes(msg, 300)
	default:
		return "模型调用失败。\n\n原始错误：" + truncateRunes(msg, 300)
	}
}

// ToolResults 返回会话的工具结果映射。
//
// 形状对齐 DSH 的 /session/messages 顶层 `toolResults`：
//
//	{"<callId>": {"isError": false, "output": "…", "seq": 5}}
//
// 工具消息不作为 item 返回（会变成对话气泡），但它们的内容要进这一格，
// App 用它把 tool-call 卡从「进行中」补成终态、点开能看输出。
func (a *agentAPI) ToolResults(sessionID string) map[string]any {
	out := map[string]any{}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return out
	}
	defer sess.Close()
	// 顶层补丁只带 callId，跨轮重名时无法标明目标；仅保留块上精确位置。
	calls := map[string]int{}
	for _, m := range sess.Messages {
		for _, tc := range m.ToolCalls {
			calls[tc.ID]++
		}
	}
	for i, m := range sess.Messages {
		if m.Role != llm.RoleTool {
			continue
		}
		callID := m.ToolCallID
		if callID == "" {
			callID = m.Name
		}
		if callID == "" || calls[callID] > 1 {
			continue
		}
		// seq 必须是消息的**全局序号**（与 step 的 resultSeq、流的 seq 同一套）；
		// 以前用 i+1（数组下标），在有流事件占号后会和消息 seq 对不上。
		isErr := toolFailed(m.Content)
		entry := map[string]any{"isError": isErr, "seq": msgSeq(&sess.Messages[i], i)}
		if m.Content != "" {
			entry["output"] = truncateRunes(m.Content, 4000)
		}
		out[callID] = entry
	}
	return out
}

// Step 返回某一步的详情（App 点开步骤清单里的某一行时取）。
//
// 形状对齐 DSH 的 lib/mobile/session-step.js 的 historyStep()：
//
//	tool : {"kind":"tool","name":"read","state":"ok","argsRaw":"{…}","output":"…"}
//	think: {"kind":"think","state":"ok","text":"…"}
//
// 返回 nil 表示取不到（调用方回 404 step-not-found）。
func (a *agentAPI) Step(sessionID, kind, callID string, seq, index, resultSeq int64) map[string]any {
	if seq <= 0 && resultSeq <= 0 {
		return nil
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return nil
	}
	defer sess.Close()
	if sess.Meta.ID != sessionID {
		return nil
	}
	pos, result := -1, -1
	for i := range sess.Messages {
		n := msgSeq(&sess.Messages[i], i)
		if n == seq {
			if pos != -1 {
				return nil
			}
			pos = i
		}
		if n == resultSeq {
			if result != -1 {
				return nil
			}
			result = i
		}
	}
	if seq > 0 && pos < 0 || resultSeq > 0 && result < 0 {
		return nil
	}
	if kind == "think" {
		if pos < 0 || index != 0 || sess.Messages[pos].Role != llm.RoleAssistant {
			return nil
		}
		return aihub.ThoughtDetail(false, sess.Messages[pos].Reasoning)
	}
	if kind != "tool" || callID == "" {
		return nil
	}
	if pos < 0 {
		pos = result - 1
		for pos >= 0 && sess.Messages[pos].Role == llm.RoleTool {
			pos--
		}
	}
	if pos < 0 || sess.Messages[pos].Role != llm.RoleAssistant {
		return nil
	}
	var call *llm.ToolCall
	for i := range sess.Messages[pos].ToolCalls {
		tc := &sess.Messages[pos].ToolCalls[i]
		if tc.ID == callID {
			if call != nil {
				return nil
			}
			call = tc
		}
	}
	if call == nil {
		return nil
	}
	j := pairedResult(sess, pos, callID)
	if j == -2 || result >= 0 && j != result {
		return nil
	}
	state, output := "running", ""
	if j >= 0 {
		output = sess.Messages[j].Content
		state = "ok"
		if toolFailed(output) {
			state = "error"
		}
	}
	return aihub.ToolStepDetail(call.Name, call.Arguments, output, state, false)
}

func toolFailed(s string) bool {
	return strings.HasPrefix(s, "工具执行失败") || strings.HasPrefix(s, "被权限系统拒绝") || strings.HasPrefix(s, "未知工具")
}

// 同一模型步的结果紧随调用；-1 表示缺失，-2 表示歧义，不能跨消息猜配。
func pairedResult(s *session.Session, pos int, id string) int {
	match := -1
	for j := pos + 1; j < len(s.Messages) && s.Messages[j].Role == llm.RoleTool; j++ {
		if s.Messages[j].ToolCallID != id {
			continue
		}
		if match >= 0 {
			return -2
		}
		match = j
	}
	if match >= 0 {
		from, to := msgSeq(&s.Messages[pos], pos), msgSeq(&s.Messages[match], match)
		if to <= from {
			return -2
		}
		for _, b := range s.Meta.TurnEvents {
			if b.Start > from && b.Start <= to || b.End >= from && b.End < to {
				return -2
			}
		}
	}
	return match
}

// logf 是 agentAPI 的诊断日志入口（写到同一个 stderr）。
func (a *agentAPI) logf(format string, args ...any) {
	if a.logFn != nil {
		a.logFn(format, args...)
	}
}

// MarkRunning 在回合真正开始前就把会话标成「运行中」。
//
// 为什么需要它：`sendPrompt` 里的 `active[sessionID] = true` 发生在异步 goroutine 内部，
// 而 `session/send` 是立刻返回 200 的 —— 这中间有个窗口，App 会在这时订阅流，
// 我们回放历史时 `IsRunning()` 还是 false，于是给最后一轮补发 `turn/end`，
// App 据此认为会话空闲。提前标记可以消掉这个窗口。
func (a *agentAPI) MarkRunning(sessionID string) {
	a.mu.Lock()
	a.active[sessionID] = true
	a.mu.Unlock()
}

// msgSeq 返回一条消息的全局序号。
//
// 老会话的消息是在引入 `llm.Message.Seq` 之前写的，没有这个字段，
// 兜底用「索引 + 1」；同时把下限报给调用方，避免后续分配撞号。
func msgSeq(m *llm.Message, i int) int64 {
	if m != nil && m.Seq > 0 {
		return m.Seq
	}
	return int64(i + 1)
}

// turnOutlineOf 把会话折成 DSH 的 turnOutline 投影。
//
// 形状（probe 取基准）：
//
//	[{"prompt":"…","response":"…","seq":5,"turn":1}]
//
// 与 /session/turn-outline 同源，这里内联一份给 stats 用（App 打开会话时先读 stats）。
func (a *agentAPI) turnOutlineOf(sess *session.Session) []any {
	out := []any{}
	// 用 blocks 里的 text 块取正文。
	//
	// 实测踩过：直接读 `m.Content` 一直是空 —— 我们的文本可能在 blocks（由
	// Messages() 折出来的）里，而 llm.Message.Content 在带工具调用的轮次里
	// 是空的（正文单独一条 assistant 消息）。
	textOf := func(i int) string {
		m := &sess.Messages[i]
		if m.Content != "" {
			return m.Content
		}
		if m.Reasoning != "" && m.Role == llm.RoleAssistant {
			// 只有思考没有正文的，不算这一轮的回复
			return ""
		}
		return ""
	}
	var prompt any
	var promptSeq int64
	for i := range sess.Messages {
		m := &sess.Messages[i]
		seq := msgSeq(m, i)
		switch m.Role {
		case llm.RoleUser:
			if t := textOf(i); t != "" {
				prompt = truncateRunes(t, 400)
				promptSeq = seq
			}
		case llm.RoleAssistant:
			t := textOf(i)
			if prompt == nil || t == "" {
				continue
			}
			out = append(out, map[string]any{
				"prompt":   prompt,
				"response": truncateRunes(t, 400),
				"seq":      promptSeq,
				"turn":     len(out) + 1,
			})
			prompt = nil
		}
	}
	return out
}

// TurnSeqOf 返回某轮 turn/start 与 turn/end 的序号（给流式回放用）。
//
// 实现 aihub.TurnSeqProvider：回放必须重放这两个**自己的**序号，
// 否则 App 会按 seq 把 turn/end 当重复帧丢掉（表现为「点进对话一直转圈」）。
func (a *agentAPI) TurnSeqOf(sessionID string, turn int64) (int64, int64, bool) {
	if a.store == nil {
		return 0, 0, false
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return 0, 0, false
	}
	start, end := sess.TurnSeqOf(turn)
	sess.Close()
	if start == 0 && end == 0 {
		return 0, 0, false
	}
	return start, end, true
}

// AllocTurnEndSeq 为某一轮补一个 turn/end 序号（分配 + 持久化）。
//
// 只在「回放时发现这一轮没有 turn/end 记录」时调用，见 aihub.TurnSeqProvider。
// 分配的号来自统一分配器，必然大于已落盘消息的号，因此不会被 App 的
// `seq > receivedSeq` 门限或 `'seq:'+seq` 去重键吃掉。
func (a *agentAPI) AllocTurnEndSeq(sessionID string, turn int64) int64 {
	seq := a.seqOf(sessionID)
	if a.store == nil {
		return seq
	}
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return seq
	}
	defer sess.Close()
	a.syncSeqFloor(sess)
	if err := sess.SetTurnEndSeq(turn, seq, nowMs()); err != nil {
		a.logf("turn-end 序号落盘失败 %s/%d: %v", sessionID, turn, err)
	}
	return seq
}

// RenameSession 重命名会话。
func (a *agentAPI) RenameSession(sessionID, title string) error {
	return a.commitTitle(sessionID, strings.TrimSpace(title), nil, map[string]any{"kind": "user"}, []int64{})
}

func (a *agentAPI) commitTitle(sessionID, title string, origin *session.Session, source map[string]any, seqs []int64) error {
	a.titleMu.Lock()
	defer a.titleMu.Unlock()
	sess, err := a.store.Open(sessionID)
	if err != nil {
		return fmt.Errorf("会话不存在: %w", err)
	}
	defer sess.Close()
	if sess.Meta.ID != sessionID {
		return errors.New("会话不匹配")
	}
	if origin != nil {
		if origin.Meta.TitleSeq != sess.Meta.TitleSeq || origin.Meta.Turns != sess.Meta.Turns || origin.Meta.Title != sess.Meta.Title || sess.Meta.TitleSource == "user" || title == sess.Meta.Title {
			origin.Meta.Title, origin.Meta.TitleSource, origin.Meta.TitleSeq = sess.Meta.Title, sess.Meta.TitleSource, sess.Meta.TitleSeq
			return nil
		}
	}
	seq := a.seqOf(sessionID)
	if err := sess.SetTitleEvent(title, source["kind"].(string), seq); err != nil {
		return err
	}
	if origin != nil {
		origin.Meta.Title, origin.Meta.TitleSource, origin.Meta.TitleSeq = title, "provider", seq
	}
	a.publishSessionEventSeq(sessionID, "session/title", map[string]any{"title": title, "source": source, "messageSeqs": seqs}, seq)
	return nil
}

// ForkSession 从某条消息处分叉出新会话。
//
// atSeq 是「保留到第几条消息」：<=0 表示整条复制（对齐 DSH 的「从头分叉」）。
func (a *agentAPI) ForkSession(sessionID string, atSeq int64) (string, error) {
	src, err := a.store.Open(sessionID)
	if err != nil {
		return "", fmt.Errorf("源会话不存在: %w", err)
	}
	upTo := len(src.Messages)
	src.Close()
	if atSeq > 0 && int(atSeq) < upTo {
		upTo = int(atSeq)
	}
	newID := session.NewID()
	forked, err := a.store.Fork(sessionID, upTo, newID)
	if err != nil {
		return "", err
	}
	forked.Close()
	return newID, nil
}

// permCommand 构造 /permission 与 /perm 共用的命令实现。
//
// 解析顺序与 `agentAPI.SetPermission` 一致：先认 DSH 取值
// （read-only / workspace-write / danger-full-access），再退旧别名
// （view / workspace / full）。顺序反了会导致 App 发的值切不动。
func permCommand(gate *perm.Gate) func(*command.Context, string) (string, error) {
	return func(c *command.Context, args string) (string, error) {
		cur := gate.CurrentLevel()
		if c != nil && c.SessionID != "" {
			// 走会话级：由注入的 setter 处理（见 buildCommandsFor）。
			if c.SetSessionPermission != nil {
				cur = c.SessionPermission()
			}
		}
		if strings.TrimSpace(args) == "" {
			return "当前权限：" + cur.String(), nil
		}
		level, err := perm.FromDSHValue(strings.TrimSpace(args))
		if err != nil {
			level, err = perm.ParseLevel(strings.TrimSpace(args))
		}
		if err != nil {
			return "", err
		}
		if c != nil && c.SessionID != "" && c.SetSessionPermission != nil {
			if err := c.SetSessionPermission(level); err != nil {
				return "", err
			}
			return "已切换本会话权限：" + level.String(), nil
		}
		if err := gate.SetLevel(level); err != nil {
			return "", err
		}
		return "已切换默认权限：" + level.String(), nil
	}
}

// appTurnEndState 把 turn/end 的 reason.kind 映射成 App 认的轮次状态。
//
// App 的白名单是 completed / aborted / error / max-tokens / unconfirmed
// （lib/mobile/turn-lifecycle.js 的 turnEndState）：不在名单里的状态会被忽略，
// 那一轮就当「没结束」。kite-agent 的流里用 interrupted 表示用户打断，
// 这里必须翻成 aborted。
func appTurnEndState(reason string) string {
	switch reason {
	case "interrupted", "aborted":
		return "aborted"
	case "error":
		return "error"
	case "max-tokens":
		return "max-tokens"
	case "unconfirmed":
		return "unconfirmed"
	default:
		return "completed"
	}
}

// thinkStepSummary 是 turnProcess 里 think 步骤的一行摘要。
//
// 对齐 DSH lib/mobile/step-index.js 的 reasoningStepSummary：
//
//	reasoningStepSummary = clampSummary(firstLine(reasoningText(text)))
//
// 三个细节都要跟：先剥 `<signature>…</signature>` 签名块（只剩签名的推理不算一步）；
// firstLine 去掉 `**` 粗体标记；clampSummary 把连续空白压成单空格、上限 72 字符
// （超长留 71 + `…`）。摘要长度/形状不一致不会让步骤消失，但用户看到的行会不一样。
func thinkStepSummary(text string) string {
	if strings.HasPrefix(text, "<signature>") {
		const closing = "</signature>"
		if i := strings.Index(text, closing); i >= 0 {
			text = text[i+len(closing):]
			text = strings.TrimLeft(text, "\r\n")
		} else {
			return ""
		}
	}
	line := ""
	for _, part := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(part) != "" {
			line = part
			break
		}
	}
	line = strings.TrimSpace(strings.ReplaceAll(line, "**", ""))
	value := strings.Join(strings.Fields(line), " ")
	const max = 72
	r := []rune(value)
	if len(r) <= max {
		return value
	}
	return string(r[:max-1]) + "…"
}

// firstLine 取推理正文的第一行（保留给旧的调用点；新代码用 thinkStepSummary）。
func firstLine(s string, limit int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r", " "))
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return ""
		}
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			if line := strings.TrimSpace(s[:i]); line != "" {
				r := []rune(line)
				if len(r) > limit {
					return string(r[:limit]) + "…"
				}
				return line
			}
			s = s[i+1:]
			continue
		}
		r := []rune(s)
		if len(r) > limit {
			return string(r[:limit]) + "…"
		}
		return s
	}
}

// SetPendingClientMessageID 暂存本轮请求里的 clientMessageId（发送端点调用）。
// 同一会话连发多条时按序排队，sendTurn 每轮取一个（见 takeClientMessageID）。
func (a *agentAPI) SetPendingClientMessageID(sessionID, clientID string) {
	if sessionID == "" || clientID == "" {
		return
	}
	a.mu.Lock()
	if a.clientMsgID == nil {
		a.clientMsgID = map[string][]string{}
	}
	a.clientMsgID[sessionID] = append(a.clientMsgID[sessionID], clientID)
	a.mu.Unlock()
}

// takeClientMessageID 取走并清除暂存的关联键（每轮只消费一次）。
func (a *agentAPI) takeClientMessageID(sessionID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.clientMsgID[sessionID]
	if len(q) == 0 {
		return ""
	}
	cid := q[0]
	if len(q) == 1 {
		delete(a.clientMsgID, sessionID)
	} else {
		a.clientMsgID[sessionID] = q[1:]
	}
	return cid
}

// imageEntryFromDataURL 把 data URL 折成 App 认的图片条目（mediaType + **裸 base64**）。
//
// ★ App 自己拼 data URI（`'data:' + mediaType + ';base64,' + data`），
//
//	所以条目里的 data 必须是裸 base64；之前我们塞完整 data URL，App 会拼成
//	`data:image/png;base64,data:image/png;base64,...` → 缩略图/大图都显示不出来。
func imageEntryFromDataURL(dataURL string) map[string]any {
	mediaType := "image/png"
	data := dataURL
	if strings.HasPrefix(dataURL, "data:") {
		if i := strings.Index(dataURL, ";base64,"); i > len("data:") {
			mediaType = dataURL[len("data:"):i]
			data = dataURL[i+len(";base64,"):]
		}
	}
	return map[string]any{"mediaType": mediaType, "data": data}
}

// rawBase64Of 从 data URL 里取裸 base64（已是裸串则原样返回）。
func rawBase64Of(s string) string {
	if strings.HasPrefix(s, "data:") {
		if i := strings.Index(s, ";base64,"); i >= 0 {
			return s[i+len(";base64,"):]
		}
	}
	return s
}

// mapKeysOf 返回一个 map 的键名（排序后，逗号分隔），只用于诊断日志（不打值）。
func mapKeysOf(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
