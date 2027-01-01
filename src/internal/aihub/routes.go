package aihub

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"kite-agent/internal/perm"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"kite-agent/internal/backup"
	"kite-agent/internal/command"
	"kite-agent/internal/llm"
	"kite-agent/internal/prompt"
	"kite-agent/internal/stats"
)

// 版本信息（由 main 注入，避免 aihub 依赖构建细节）。
var (
	// Version 是宿主版本。
	Version = "dev"
)

// handleStatus 是 GET /api/mobile/v1/status。
//
// 手机用它判断「宿主在不在、有哪些能力」，所以它必须永远可用、
// 且不依赖 Agent 的具体实现。
func (s *Server) handleStatus(ctx *Ctx) (int, any) {
	payload := map[string]any{
		"ok":           true,
		"instanceId":   s.InstanceID,
		"version":      Version,
		"serverTime":   time.Now().UnixMilli(),
		"hostPlatform": "linux",
		"proto":        ProtoVersion,
		"pairing": map[string]any{
			"policy":      s.PairingPolicy(),
			"pairedAt":    s.lastPairingAtMs(),
			"deviceCount": len(s.Credentials.List()),
		},
	}
	if s.Agent != nil {
		if st, err := s.Agent.Status(); err == nil {
			payload["agent"] = st
		}
	}
	return 200, payload
}

// handleHealth 是 GET /api/mobile/v1/health —— **公开端点，不需要设备凭据**。
//
// 形状逐字对齐 DSH（lib/routes/mobile-api.js:1039）：
//
//	{ ok: true, service: 'dsh-mobile-plugin', instanceId, apiVersion }
//
// 为什么必须公开且形状一致：App 在扫码配对**之前**先打这条探活，
// 确认「对端确实是 DSH 宿主、网络可达」。实测踩过：我们原来这条要凭据，
// App 拿到 401 就判定宿主不可用，直接提示「这张二维码已经失效了」，
// 连 /pair 都不会发（服务端日志里只有 health、没有 pair）。
func (s *Server) handleHealth(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":         true,
		"service":    "dsh-mobile-plugin",
		"instanceId": s.InstanceID,
		"apiVersion": "1",
	}
}

// handleSessions 是 GET /api/mobile/v1/sessions。
//
// ★ 响应外层键是 **`items`**，不是 `sessions` —— 这是最贵的一课。
//
// DSH 的真实响应（用 probe 打 DSH 的 /sessions 取基准）：
//
//	{"emptyConfirmed":false,"hasMore":false,"includesChildren":true,"items":[...]}
//
// 实测踩过：早期返回 `{sessions:[...]}`，服务端 200、数据完整、 phone 侧一条都
// 渲染不出来 —— 它读 `items` 拿到 undefined，然后静默降级成「设备卡片点进去是空的」。
// 而列表类响应又会走「外层留 ok/revision/generatedAt，正文进 env」的封包形状，
// 所以 errors 都看不见。
func (s *Server) handleSessions(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	list, err := s.Agent.ListSessions()
	if err != nil {
		return 500, errPayload("internal", err.Error())
	}
	// 归档视图：?archived=1 时只回已归档的
	archivedOnly := ctx.Params.Get("archived") == "1"
	items := make([]any, 0, len(list))
	for _, it := range list {
		isArchived, _ := it["archived"].(bool)
		if archivedOnly && !isArchived {
			continue
		}
		if !archivedOnly && isArchived {
			continue
		}
		items = append(items, it)
	}
	rev := s.contentRevision(toItems(items))
	gen := timeNowMs()
	// 条件刷新（?rev=<上次 revision>）：内容没变就只回一句 unchanged（对齐 DSH
	// sessions.js:108-140 的 unchangedListBody）。fresh=1（写后刷新）与 archived=1
	// （归档子集不是同一份内容）不走；否则 App 每次轮询都拿到整份清单，
	// 列表 effect 反复 setState → Maximum update depth exceeded。
	if wantRev := strings.TrimSpace(ctx.Params.Get("rev")); wantRev != "" && wantRev == rev &&
		ctx.Params.Get("fresh") != "1" && !archivedOnly {
		return 200, map[string]any{"ok": true, "unchanged": true, "revision": rev, "generatedAt": gen}
	}
	return 200, map[string]any{
		"ok":               true,
		"items":            items,
		"emptyConfirmed":   len(items) == 0,
		"hasMore":          false,
		"includesChildren": true,
		// ★ `archived` 必须给（DSH 基准里归档请求会回 `archived:true`）。
		//
		// 实测踩过（App 报「读取已归档会话失败：加载会话列表失败」）：
		// App 打开归档页时用 `?archived=1` 请求，读这个字段判断「当前是归档视图」；
		// 缺了它整页就抛错。同时我们多回的 `removedSessionIds` DSH 并没有，
		// 一并去掉，避免 App 按 DSH 形状解析时踩空。
		"archived": archivedOnly,
		// DSH 还有这两个顶层键（用 probe 取基准）：
		//   removedSessionIds：本轮被移除的会话（归档子集不带；默认视图才有）
		//   sessionSource：会话来源标识。
		//
		// ★ 必须是 "dsh"：App 的 sameListSource/sessionListSource 只认
		//   dsh / desktop:* / legacy:*，别的字符串会被判成「来源变了」，
		//   归档页刷新时直接抛 archive-source-changed / err.request.sessions。
		"sessionSource": "dsh",
		// revision 由**本次返回的 items 内容**决定（见 s.contentRevision）：
		// 内容不变则版本号不变，App 才不会无限重拉。
		"revision":    rev,
		"generatedAt": gen,
	}
}

// handleSessionNew 是 POST /api/mobile/v1/session/new。
func (s *Server) handleSessionNew(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	model := strField(ctx.Body, "model")
	workDir := strField(ctx.Body, "cwd")
	// ★ 拿到的是 workspaceId 时，要**解析成该工作区的主目录**，不能直接当路径用。
	//
	// 实测踩过：早期直接把 workspaceId 当 cwd，于是 `EnsureSession` 用一个 UUID 当目录名
	// 又建了一个工作区（标题就是那串 id）—— 手机上凭空多出一个「b 开头的工作区」。
	if workDir == "" {
		if wsID := strField(ctx.Body, "workspaceId"); wsID != "" {
			if r, ok := s.Agent.(WorkspaceDirResolver); ok {
				workDir = r.WorkspaceDir(wsID)
			}
		}
	}
	id, err := s.Agent.CreateSession(model, workDir)
	if err != nil {
		return 200, errPayload("session-create-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "sessionId": id}
}

// handleSessionSend 是 POST /api/mobile/v1/session/send。
//
// 基础框架阶段同步执行一轮并返回文本。真正的流式（SSE）走 session/stream，
// 那条还没实现。
func (s *Server) handleSessionSend(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	sessionID := strField(ctx.Body, "sessionId")
	// ★ content 是**数组**（DSH 的真实形状）：[{type:"text",text:"…"},{type:"image",…}]
	// 实测踩过：按字符串读会拿到空串，报「content 不能为空」，手机侧表现为「发不出去」。
	text := contentText(ctx.Body)
	if text == "" {
		text = strField(ctx.Body, "text")
	}
	// ★ 诊断：send 请求体的字段与文本长度。
	//
	// 实测踩过：App 发来的 body 里字段名和预期不同（content 位置/形状），
	// 但 HTTP 返回 200（errPayload 也是 200），只有日志能看出是被哪条分支拒绝。
	// ★ App 会带 `clientMessageId`（实测日志：`mobile-1798731585479-2apt9tsd`）。
	//
	// 它是客户端待发送气泡的关联键：DSH 会把它回给 App，App 才能把「本地乐观消息」
	// 与流式推来的 `user/message` 对上（否则排序/「已交给 AI」/插话态都会错）。
	clientMessageID := strField(ctx.Body, "clientMessageId")

	s.log("send req: textLen=%d content=%T", len([]rune(text)), ctx.Body["content"])
	if text == "" {
		return 200, errPayload("bad-request", "需要 content 数组")
	}

	// ── 斜杠命令：以 / 开头且不发给模型（对齐 DSH 的 session-send 派发）──
	if command.IsCommand(text) {
		// 命令事件（对齐 DSH 的 command/run → command/done，App 用它们渲染命令行；
		// 只回 HTTP 响应文本 App 不会显示 —— 这正是「/help 没反应 / 非标准命令
		// 都执行不了」的根因）。
		cmdName, cmdArgs := command.Split(text)
		commandID := "cmd-" + randomID(8)
		pub, _ := s.Agent.(interface {
			PublishCommandEvent(sessionID, eventType string, data map[string]any)
		})
		runData := map[string]any{"commandId": commandID, "name": cmdName, "source": "user"}
		if cmdArgs != "" {
			runData["args"] = cmdArgs
		}
		var persist func(kind, text string) error
		if p, ok := s.Agent.(interface {
			BeginCommand(string, string, string) (func(string, string) error, error)
		}); ok {
			var err error
			persist, err = p.BeginCommand(sessionID, commandID, cmdName)
			if err != nil {
				return 400, errPayload("bad-request", "无法打开命令所属会话")
			}
		} else if pub != nil {
			pub.PublishCommandEvent(sessionID, "command/run", runData)
		}
		finish := func(kind, out string) (int, any) {
			if kind != "success" && kind != "error" {
				kind = "success"
			}
			if persist != nil {
				if err := persist(kind, out); err != nil {
					return 500, errPayload("command-save-failed", "命令结果未能保存")
				}
			} else if pub != nil {
				done := map[string]any{"commandId": commandID, "kind": kind}
				if out != "" {
					done["text"] = out
				}
				pub.PublishCommandEvent(sessionID, "command/done", done)
			}
			return 200, map[string]any{
				"ok": true, "accepted": true, "handledAs": "command",
				"commandResult": kind, "text": out,
			}
		}
		if s.Commands == nil {
			return finish("error", "宿主没有注册斜杠命令")
		}
		cctx := s.commandContext()
		if cmdName == "status" {
			if p, ok := s.Agent.(interface {
				StatusContext(string) (*command.Context, error)
			}); ok {
				var err error
				cctx, err = p.StatusContext(sessionID)
				if err != nil {
					return finish("error", "当前会话状态不可用")
				}
			}
		}
		// 会话级：让 /permission 切的是「这条对话」的档位（DSH 口径）。
		//
		// 实测踩过：只有全局档位时，切一个会话会顺带改掉所有会话。
		cctx.SessionID = sessionID
		if s.SessionPermissions != nil {
			sid := sessionID
			cctx.SetSessionPermission = func(level perm.Level) error {
				return s.SessionPermissions(sid, level.DSHValue())
			}
		}
		if s.SessionPermission != nil {
			sid := sessionID
			cctx.SessionPermission = func() perm.Level {
				if lv, err := perm.FromDSHValue(s.SessionPermission(sid)); err == nil {
					return lv
				}
				return perm.View
			}
		}
		result := s.Commands.Execute(text, cctx)
		if !result.Handled {
			// DSH 会把未注册命令当普通文本发给模型；这里选择明确回提示（手机端
			// 输入法目录之外的命令不会静默吞掉，也不会误发模型）。
			return finish("error", "未知命令：/"+cmdName+"（输入 /help 查看本机可用命令）")
		}
		return finish(result.Kind, result.Text)
	}

	// ── @ 引用展开：把 @path 换成文件内容，模型才真的看得到 ──
	expanded, referenced := prompt.Expand(text, s.workDir())

	// ── 模式：queue（默认，排队）/ steer（插话，立刻注入当前回合）──
	mode := strField(ctx.Body, "mode")
	if mode == "" {
		mode = "queue"
	}
	// ★ 有正在跑的回合时，插话/排队进 **inbox**（next-step / next-turn），
	//   不当普通 user 消息落盘 —— App 靠 `session/queue` 快照把它画成排队条或引导回执。
	//
	// 实测踩过（Boss 反馈「插话位置不对」）：以前 steer 直接写进 Control.steer，
	// 服务端没有 inbox 概念，于是这条消息被 `persist` 当成本轮开头的普通 user 气泡
	// 落盘，即使消息的 turn 与当前轮相同，也会错误投影为普通气泡。
	if s.Agent != nil && s.Agent.IsRunning(sessionID) && (mode == "steer" || mode == "queue") {
		return s.enqueueInbox(sessionID, mode, expanded, clientMessageID)
	}
	switch mode {
	case "steer":
		// steer 的 user 消息留在当前轮里（agent.go TakeSteer），不走「新一轮 user/message」，
		// 因此不占用下一轮的 clientMessageId 槽位。
		// 没在跑 → 没有「当前回合」可插，退回普通发送，保证不丢消息。
		if err := s.Agent.SteerPrompt(sessionID, expanded); err != nil {
			if errors.Is(err, ErrNoActiveTurn) {
				out, serr := s.Agent.SendPrompt(sessionID, expanded)
				if serr != nil {
					return 200, errPayload("prompt-failed", serr.Error())
				}
				return 200, map[string]any{
					"ok": true, "accepted": true, "text": out,
				}
			}
			return 200, errPayload("steer-failed", err.Error())
		}
		return 200, map[string]any{"ok": true, "accepted": true}
	case "queue":
		// 没在跑 → 落到下面的普通发送。
	}

	// 普通发送（当前没有在跑）：clientMessageId 留给 sendTurn 的第一轮取用。
	if clientMessageID != "" {
		if h, ok := s.Agent.(interface{ SetPendingClientMessageID(string, string) }); ok {
			h.SetPendingClientMessageID(sessionID, clientMessageID)
		}
	}

	// ── 附件：data URL 给模型，引用给落盘（会话文件里不存字节）──
	images, imageRefs := s.parseImageParts(ctx.Body)

	// ★ 发送改为**异步**：立即返回 accepted，回合在后台跑，过程通过 /session/stream 推。
	//
	// 实测踩过：同步执行时手机显示「等待网络 host-unreachable」——App 期望边跑边收，
	// 等整个回合跑完（长回复几十秒）它就先超时了。
	// ★ 在启动 goroutine **之前**先标记「这一轮已经开始」。
	//
	// 实测踩过（这轮「正在处理」不结束的根因之一）：标记原来在 sendPrompt 内部，
	// 而 handler 是 `go func(){...}()` 起异步 —— 两者之间有个窗口：
	//   App 拿到 200 立刻订阅流 → 我们回放历史时 IsRunning() 还是 false
	//   → 给最后一轮补发 turn/end → App 认为会话空闲 → 之后真事件到了也不认。
	// 把标记提前到起 goroutine 之前，窗口就没了。
	if m, ok := s.Agent.(interface{ MarkRunning(sessionID string) }); ok {
		m.MarkRunning(sessionID)
	}

	// 带引用发送的可选扩展：宿主（main 包）实现它，就能把引用持久化进会话文件。
	// 没实现时退回只传 data URL —— 行为与以前一致，不会丢图。
	type imageRefSender interface {
		SendPromptWithImagesAndRefs(string, string, []string, []llm.AttachmentRef) (string, error)
	}
	go func(sid, body string, imgs []string, refs []llm.AttachmentRef) {
		var serr error
		switch {
		case len(imgs) > 0 && len(refs) > 0 && s.Agent != nil:
			if h, ok := s.Agent.(imageRefSender); ok {
				_, serr = h.SendPromptWithImagesAndRefs(sid, body, imgs, refs)
				break
			}
			_, serr = s.Agent.SendPromptWithImages(sid, body, imgs)
		case len(imgs) > 0 && s.Agent != nil:
			_, serr = s.Agent.SendPromptWithImages(sid, body, imgs)
		case s.Agent != nil:
			_, serr = s.Agent.SendPrompt(sid, body)
		}
		if serr != nil {
			s.log("prompt %s: %v", sid, serr)
		}
	}(sessionID, expanded, images, imageRefs)

	_ = referenced
	// ★ 响应形状与 DSH 一致：只有 `{ok:true, accepted:true}` 两格。
	//
	// 实测踩过：多回 `mode:"queue"` / `handledAs:"prompt"` 时 App 会把它当成插话/
	// 排队成功的结果，把普通新消息标成「已交给 AI」（那是 steer 的态）。
	resp := map[string]any{"ok": true, "accepted": true}
	// @ 引用展开的清单（只在带了 @ 引用时有值）；App 不读，但导入/导出/调试会用。
	if len(referenced) > 0 {
		resp["referenced"] = referenced
	}
	s.log("send accepted: sid=%s textLen=%d mode=%s", sessionID, len([]rune(expanded)), mode)
	return 200, resp
}

// handleStopSummary 是 GET/POST /api/mobile/v1/session/stop-summary。
//
// 打断后手机要显示「做到了哪」，所以返回已生成的部分文本。
func (s *Server) handleStopSummary(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		sessionID = ctx.Params.Get("sessionId")
	}
	text, err := s.Agent.Interrupt(sessionID)
	if err != nil {
		// 没在跑也算正常：回空摘要，不让 App 报错
		return 200, map[string]any{"ok": true, "text": "", "running": false}
	}
	return 200, map[string]any{"ok": true, "text": text, "running": false}
}

// handlePin 是 POST /api/mobile/v1/workspace/pin-session {sessionId}。
func (s *Server) handlePin(ctx *Ctx) (int, any) { return s.setPinned(ctx, true) }

// handleUnpin 是 POST /api/mobile/v1/workspace/unpin-session {sessionId}。
func (s *Server) handleUnpin(ctx *Ctx) (int, any) { return s.setPinned(ctx, false) }

// setPinned 设置置顶。待 PinAgent 接口就位前用可选接口判定。
func (s *Server) setPinned(ctx *Ctx, pinned bool) (int, any) {
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	if p, ok := s.Agent.(Pinner); ok {
		if err := p.SetPinned(sessionID, pinned); err != nil {
			return 200, errPayload("pin-failed", err.Error())
		}
		state := "已置顶"
		if !pinned {
			state = "已取消置顶"
		}
		return 200, map[string]any{"ok": true, "state": state}
	}
	return 200, notImplemented("宿主未实现置顶")
}

// handleMove 是 POST /api/mobile/v1/workspace/move（会话移动到其他工作区）。
//
// 基础框架阶段：承认这条路由存在，但不做真实移动。
func (s *Server) handleMove(ctx *Ctx) (int, any) {
	if strField(ctx.Body, "sessionId") == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	return 200, notImplemented("会话移动")
}

// Pinner 是可选的置顶能力接口。
//
// 单独拆出来是为了不让 AgentAPI 因为一个次要能力变复杂：
// 宿主没实现时端点回 not-implemented，而不是编译期耦合。
type Pinner interface {
	SetPinned(sessionID string, pinned bool) error
}

// commandContext 构造命令执行环境。
func (s *Server) commandContext() *command.Context {
	if s.CommandContext != nil {
		return s.CommandContext()
	}
	return &command.Context{WorkDir: s.workDir()}
}

// workDir 返回工作目录（配置优先，否则进程当前目录）。
func (s *Server) workDir() string {
	if s.WorkDir != "" {
		return s.WorkDir
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// handleCommands 是 GET /api/mobile/v1/commands。
//
// 返回命令目录，供 App 的输入法做自动补全。形状对齐 DSH：
// { ok: true, items: [{name, description, input?:{hint}}] }
func (s *Server) handleCommands(_ *Ctx) (int, any) {
	if s.Commands == nil {
		return 200, map[string]any{"ok": true, "items": []any{}}
	}
	return 200, map[string]any{"ok": true, "items": s.Commands.Items()}
}

// handleFileReferences 是 GET /api/mobile/v1/file-references?query=…。
//
// 返回 { ok, items: [{path, kind}] }，kind 取 file / directory。
func (s *Server) handleFileReferences(ctx *Ctx) (int, any) {
	query := ctx.Params.Get("query")
	items, err := prompt.ListCandidates(s.workDir(), query, prompt.MaxItems)
	if err != nil {
		return 400, errPayload("bad-request", err.Error())
	}
	if items == nil {
		items = []prompt.Candidate{}
	}
	return 200, map[string]any{"ok": true, "items": items}
}

// handleSessionStop 是 POST /api/mobile/v1/session/stop。
func (s *Server) handleSessionStop(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	partial, err := s.Agent.Interrupt(sessionID)
	if err != nil {
		return 200, errPayload("stop-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "text": partial}
}

// handleSessionStats 是 GET/POST /api/mobile/v1/session/stats。
func (s *Server) handleSessionStats(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		sessionID = ctx.Params.Get("sessionId")
	}
	st, err := s.Agent.SessionStats(sessionID)
	if err != nil {
		return 200, errPayload("stats-failed", err.Error())
	}
	out := map[string]any{"ok": true}
	for k, v := range st {
		out[k] = v
	}
	return 200, out
}

// lastPairingAtMs 返回最近配对时间（毫秒，0 表示从未配对）。
func (s *Server) lastPairingAtMs() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastPairingAt.IsZero() {
		return 0
	}
	return s.lastPairingAt.UnixMilli()
}

// revision 是一个用于镜像判定的版本串。
//
// 基础框架阶段用时间戳：只要列表变了就会变。将来接上真实存储后应改成
// 「数据版本号」，避免时间戳在内容未变时也跳变（那会让镜像白白失效）。
// revision 返回会话/工作区清单的**内容版本号**。
//
// ★ 绝不能返回当前时间戳。
//
// 实测踩过（App 报 `Maximum update depth exceeded`，React 无限重渲染）：
// 之前每次请求都 `time.Now().UnixMilli()`，于是「同样的数据、每次不同的
// revision」——App 的 effect 依赖 revision 变化去重新拉列表，拉完 revision 又变，
// 形成死循环，直接把手机打崩。
//
// 正确做法：内容没变 → revision 不变。用「id + updatedAt」的哈希做版本号，
// 内容和顺序都不变时哈希稳定；任何新增/修改都会改变它，App 才会重拉。
func (s *Server) revision() string {
	return "static"
}

// notImplemented 返回统一的未实现响应。
func notImplemented(what string) map[string]any {
	return map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    "not-implemented",
			"message": "kite-agent 尚未实现：" + what,
		},
	}
}

// errPayload 返回统一的业务错误。
func errPayload(code, msg string) map[string]any {
	return map[string]any{
		"ok":    false,
		"error": map[string]any{"code": code, "message": msg},
	}
}

// strField 从明文请求体取字符串字段。
func strField(body map[string]any, key string) string {
	if body == nil {
		return ""
	}
	v, _ := body[key].(string)
	return v
}

// writeJSON 写 JSON 响应。
//
// ★ 必须带 `Cache-Control: no-store`。
//
// 实测踩过：/api/relay/pairing 这类端点以前没有任何缓存头，浏览器按启发式规则
// 缓存了响应。服务端已经把二维码改成 SVG、设备加上 kind 字段了，手机看到的
// 还是旧数据 —— 表现为「改了半天一点变化都没有」，非常浪费时间。
// 移动端/面板的所有 JSON 都是实时状态，一律不缓存。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// mustJSON 序列化，失败时返回空对象（不 panic）。
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

// itoa64 是 int64 到十进制字符串的轻量转换。
func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// StatsProvider 是可选的统计能力接口。
//
// 单独拆出来是为了不让 AgentAPI 变复杂：宿主没实现统计时端点回 not-implemented。
type StatsProvider interface {
	// Overview 返回指定范围的汇总。
	Overview(rangeKey string) (any, error)
	// StatsSessions 返回会话用量排行。
	StatsSessions(limit int) (any, error)
}

// handleStatsOverview 是 GET /api/mobile/v1/stats/overview?range=7d。
//
// 回包形状对齐 DSH：{ ok, overview, ranges }，其中 ranges 是其余五档。
func (s *Server) handleStatsOverview(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(StatsProvider)
	if !ok {
		return 200, notImplemented("统计")
	}
	rangeKey := ctx.Params.Get("range")
	if !stats.ValidRange(rangeKey) {
		rangeKey = "7d"
	}
	overview, err := p.Overview(rangeKey)
	if err != nil {
		return 200, errPayload("stats-failed", err.Error())
	}
	ranges := map[string]any{}
	for _, r := range stats.RangeList {
		if r == rangeKey {
			continue
		}
		v, err := p.Overview(r)
		if err == nil {
			ranges[r] = v
		}
	}
	return 200, map[string]any{"ok": true, "overview": overview, "ranges": ranges}
}

// handleStatsSessions 是 GET /api/mobile/v1/stats/sessions?limit=20。
func (s *Server) handleStatsSessions(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(StatsProvider)
	if !ok {
		return 200, notImplemented("统计")
	}
	limit := 20
	if v := ctx.Params.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	list, err := p.StatsSessions(limit)
	if err != nil {
		return 200, errPayload("stats-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "sessions": list}
}

// WorkspaceProvider 是可选的工作区能力接口。
//
// 拆成独立接口是为了不让 AgentAPI 承担工作区语义：
// 宿主没接入工作区时这些端点回 not-implemented，而不是编译期耦合。
type WorkspaceProvider interface {
	// WorkspaceItems 返回工作区条目列表。
	WorkspaceItems() (any, error)
	// CreateWorkspace 建工作区，返回新 id。
	CreateWorkspace(title string, dirs []string) (string, error)
	// RenameWorkspace 改标题。
	RenameWorkspace(id, title string) error
	// DeleteWorkspace 删除注册（保留目录与会话日志）。
	DeleteWorkspace(id string) (bool, error)
	// MoveWorkspace 调整顺序。
	MoveWorkspace(id, anchor string) error
	// MoveSession 把会话移到某个工作区（可指定插入锚点）。
	MoveSession(sessionID, workspaceID, anchor string) error
	// PinSession / UnpinSession 置顶与取消。
	PinSession(sessionID string) error
	UnpinSession(sessionID string) error
	// ArchiveSession / UnarchiveSession 归档与取消。
	ArchiveSession(sessionID string) error
	UnarchiveSession(sessionID string) error
	// ClearArchived 清空归档，返回条数。
	ClearArchived() (int, error)
	// AddDirectory 给工作区加目录。
	AddDirectory(workspaceID, dir string) error
	// ListDirectory 列目录。
	ListDirectory(path string) (any, error)
	// DirectoryRoots 返回盘符层候选。
	DirectoryRoots() (any, error)
	// CreateDirectory 建目录。
	CreateDirectory(parent, name string) (string, error)
	// ArchivedSessionIDs 返回归档集合。
	ArchivedSessionIDs() []string
}

// handleWorkspaces 是 GET /api/mobile/v1/workspaces?rev=…&fresh=1。
//
// 形状对齐 DSH：{ok, items, generatedAt, revision, emptyConfirmed}；
// 带 rev 且未变化时只回 {ok, unchanged:true, revision, generatedAt}。
func (s *Server) handleWorkspaces(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 500, errPayload("host-workspace-list-degraded", "宿主未接入工作区")
	}
	items, err := p.WorkspaceItems()
	if err != nil {
		return 500, errPayload("host-workspace-list-degraded", err.Error())
	}
	// 保留实际条目的全部 JSON 字段及数组顺序；不能断言成本包的镜像类型，
	// WorkspaceItems 实际返回的是 []workspace.Item。
	raw, err := json.Marshal(items)
	if err != nil {
		return 500, errPayload("host-workspace-list-degraded", err.Error())
	}
	list := []json.RawMessage{}
	if err := json.Unmarshal(raw, &list); err != nil {
		return 500, errPayload("host-workspace-list-degraded", err.Error())
	}
	if list == nil {
		list = []json.RawMessage{}
	}
	gen := timeNowMs()
	rev := s.contentRevision(list)

	// 条件刷新：rev 命中且不是 fresh → 只回一句
	fresh := ctx.Params.Get("fresh") == "1"
	if !fresh {
		if clientRev := ctx.Params.Get("rev"); clientRev != "" && clientRev == rev {
			return 200, map[string]any{
				"ok": true, "unchanged": true, "revision": rev, "generatedAt": gen,
			}
		}
	}

	return 200, map[string]any{
		"ok":             true,
		"items":          list,
		"generatedAt":    gen,
		"revision":       rev,
		"emptyConfirmed": len(list) == 0,
	}
}

// handleWorkspaceCreate 是 POST /api/mobile/v1/workspace/create {name?, cwd?}。
func (s *Server) handleWorkspaceCreate(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	title := strField(ctx.Body, "name")
	if title == "" {
		title = strField(ctx.Body, "title")
	}
	dir := strField(ctx.Body, "cwd")
	if dir == "" {
		dir = strField(ctx.Body, "path")
	}
	var dirs []string
	if dir != "" {
		dirs = append(dirs, dir)
	}
	if extra, ok := ctx.Body["directories"].([]any); ok {
		for _, v := range extra {
			if sv, ok := v.(string); ok && sv != "" {
				dirs = append(dirs, sv)
			}
		}
	}
	id, err := p.CreateWorkspace(title, dirs)
	if err != nil {
		return 200, errPayload("workspace-create-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "workspaceId": id}
}

// handleWorkspaceRename 是 POST /api/mobile/v1/workspace/rename。
func (s *Server) handleWorkspaceRename(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	id := strField(ctx.Body, "workspaceId")
	if id == "" {
		id = strField(ctx.Body, "id")
	}
	name := strField(ctx.Body, "name")
	if name == "" {
		name = strField(ctx.Body, "title")
	}
	if id == "" || name == "" {
		return 200, errPayload("bad-request", "需要 workspaceId 与 name")
	}
	if err := p.RenameWorkspace(id, name); err != nil {
		return 200, errPayload("workspace-rename-failed", err.Error())
	}
	return 200, map[string]any{"ok": true}
}

// handleWorkspaceDelete 是 POST /api/mobile/v1/workspace/delete。
func (s *Server) handleWorkspaceDelete(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	id := strField(ctx.Body, "workspaceId")
	if id == "" {
		return 200, errPayload("bad-request", "缺少 workspaceId")
	}
	deleted, err := p.DeleteWorkspace(id)
	if err != nil {
		return 200, errPayload("workspace-delete-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "deleted": deleted}
}

// handleWorkspaceMove 是 POST /api/mobile/v1/workspace/move。
func (s *Server) handleWorkspaceMove(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	id := strField(ctx.Body, "workspaceId")
	if id == "" {
		return 200, errPayload("bad-request", "缺少 workspaceId")
	}
	anchor := strField(ctx.Body, "beforeWorkspaceId")
	if anchor == "" {
		anchor = strField(ctx.Body, "anchor")
	}
	if err := p.MoveWorkspace(id, anchor); err != nil {
		return 200, errPayload("workspace-move-failed", err.Error())
	}
	return 200, map[string]any{"ok": true}
}

// handleWorkspaceMoveSession 是 POST /api/mobile/v1/workspace/move-session。
func (s *Server) handleWorkspaceMoveSession(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	sessionID := strField(ctx.Body, "sessionId")
	workspaceID := strField(ctx.Body, "workspaceId")
	if sessionID == "" || workspaceID == "" {
		return 200, errPayload("bad-request", "需要 sessionId 与 workspaceId")
	}
	anchor := strField(ctx.Body, "beforeSessionId")
	if err := p.MoveSession(sessionID, workspaceID, anchor); err != nil {
		return 200, errPayload("workspace-move-session-failed", err.Error())
	}
	return 200, map[string]any{"ok": true}
}

// handleWorkspaceAddDirectory 是 POST /api/mobile/v1/workspace/add-directory。
func (s *Server) handleWorkspaceAddDirectory(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	id := strField(ctx.Body, "workspaceId")
	dir := strField(ctx.Body, "path")
	if dir == "" {
		dir = strField(ctx.Body, "cwd")
	}
	if id == "" || dir == "" {
		return 200, errPayload("bad-request", "需要 workspaceId 与 path")
	}
	if err := p.AddDirectory(id, dir); err != nil {
		return 200, errPayload("workspace-add-directory-failed", err.Error())
	}
	return 200, map[string]any{"ok": true}
}

// handleSessionArchiveAction 统一处理归档 / 取消归档 / 置顶 / 取消置顶。
func (s *Server) handleSessionArchiveAction(ctx *Ctx, fn func(WorkspaceProvider, string) error) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		sessionID = ctx.Params.Get("sessionId")
	}
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	if err := fn(p, sessionID); err != nil {
		return 200, errPayload("workspace-action-failed", err.Error())
	}
	return 200, map[string]any{"ok": true}
}

// archivedClearer 是可选的「真删归档会话」能力。
//
//	ClearArchivedSessions(sessionIDs) → 删除的条数
//
// sessionIDs 为空表示清空整个归档集合；传了则只删其中仍在归档集合里的那些
// （不在归档集合里的一律跳过 —— 绝不误删普通会话）。
type archivedClearer interface {
	ClearArchivedSessions(sessionIDs []string) (int, error)
}

// handleClearArchived 是 POST /api/mobile/v1/workspace/clear-archived。
//
// 契约对齐客户端的归档清理请求（发 `{confirm:true}`）与 DSH
// `lib/mobile/archive-clean.js`：`{confirm:true}` → `{ok:true, deleted:N}`。
//
// 安全模型（2026-12-31 事故后改为「自动备份兜底」，不拒绝 App 的正常路径）：
//   - confirm 必须为 true（App 自己已弹确认框）；App 形态的 `{confirm:true}` 无 sessionIds
//     允许全清；带 sessionIds 时只删归档集合内的（agentAPI 过滤，普通会话绝不误删）。
//   - 真正删文件前由 agentAPI 先打一份 tar.gz 备份（manifest.json + 全部待删 jsonl）；
//     备份失败则拒绝删除并回 backup-failed。
//   - 所有拒绝与执行都打 `clear-archived: refused|deleted count=… ids=…`（agent 侧还会打 backup= 路径）。
func (s *Server) handleClearArchived(ctx *Ctx) (int, any) {
	var ids []string
	switch v := ctx.Body["sessionIds"].(type) {
	case []any:
		for _, x := range v {
			if str, ok := x.(string); ok && str != "" {
				ids = append(ids, str)
			}
		}
	case []string:
		ids = append(ids, v...)
	}
	if len(ids) == 0 {
		if id := strField(ctx.Body, "sessionId"); id != "" {
			ids = []string{id}
		}
	}
	confirmBool, _ := ctx.Body["confirm"].(bool)
	confirmStr, _ := ctx.Body["confirm"].(string)
	if !confirmBool && confirmStr != "clear-all-archived" {
		s.log("clear-archived: refused reason=confirm-required ids=%v", ids)
		return 200, map[string]any{
			"ok": false,
			"error": map[string]any{
				"code":    "confirm-required",
				"message": "清理已归档会话不可恢复，请求需要带 confirm: true",
			},
		}
	}
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("工作区")
	}
	// 优先用真删能力（备份 → 删磁盘 → 移出注册表/归档/置顶 → 账本标记）。
	if c, ok := s.Agent.(archivedClearer); ok {
		n, err := c.ClearArchivedSessions(ids)
		if err != nil {
			if errors.Is(err, backup.ErrBackupFailed) {
				s.log("clear-archived: refused reason=backup-failed ids=%v err=%v", ids, err)
				return 200, errPayload("backup-failed", err.Error())
			}
			s.log("clear-archived: refused reason=agent-failed ids=%v err=%v", ids, err)
			return 200, errPayload("workspace-clear-archived-failed", err.Error())
		}
		s.log("clear-archived: deleted count=%d ids=%v", n, ids)
		return 200, map[string]any{"ok": true, "deleted": n}
	}
	// 兼容旧宿主：只能清注册表（返还旧字段 cleared，避免谎报 deleted）。
	n, err := p.ClearArchived()
	if err != nil {
		return 200, errPayload("workspace-clear-archived-failed", err.Error())
	}
	s.log("clear-archived: deleted count=%d ids=[] (registry-only host)", n)
	return 200, map[string]any{"ok": true, "deleted": n, "cleared": n}
}

// handleDirectoryList 是 GET /api/mobile/v1/directory/list?path=…。
func (s *Server) handleDirectoryList(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("目录浏览")
	}
	path := ctx.Params.Get("path")
	listing, err := p.ListDirectory(path)
	if err != nil {
		return 400, errPayload("bad-request", err.Error())
	}
	return 200, map[string]any{"ok": true, "listing": listing}
}

// handleDirectoryRoots 是 GET /api/mobile/v1/directory/roots。
func (s *Server) handleDirectoryRoots(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("目录浏览")
	}
	roots, err := p.DirectoryRoots()
	if err != nil {
		return 400, errPayload("bad-request", err.Error())
	}
	return 200, map[string]any{"ok": true, "roots": roots}
}

// handleDirectoryCreate 是 POST /api/mobile/v1/directory/create {parent, name}。
func (s *Server) handleDirectoryCreate(ctx *Ctx) (int, any) {
	p, ok := s.Agent.(WorkspaceProvider)
	if !ok {
		return 200, notImplemented("目录浏览")
	}
	parent := strField(ctx.Body, "parent")
	if parent == "" {
		parent = strField(ctx.Body, "path")
	}
	name := strField(ctx.Body, "name")
	if name == "" {
		return 200, errPayload("bad-request", "缺少 name")
	}
	path, err := p.CreateDirectory(parent, name)
	if err != nil {
		return 200, errPayload("directory-create-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "path": path}
}

// tunnelKeyRe 是 Tailcat 公钥的形状（`nodekey:` + 64 位小写十六进制）。
var tunnelKeyRe = regexp.MustCompile(`^nodekey:[0-9a-f]{64}$`)

// timeNowMs 是 time.Now().UnixMilli() 的薄封装，便于测试替换。
func timeNowMs() int64 { return nowMs() }

// parseAttachments 从请求体里取图片附件，统一转成 data URL（**只给模型用**）。
//
// 落盘走 parseImageParts：它同时产出可持久化的引用，会话文件里不存字节。
func (s *Server) parseAttachments(body map[string]any) []string {
	urls, _ := s.parseImageParts(body)
	return urls
}

// parseImageParts 从请求体里取图片，同时产出两份结果：
//
//	urls —— 给模型看的 data URL（进 wire 请求）；
//	refs —— 可持久化的引用（只有带 uploadId 的块给得出来，落进会话文件）。
//
// 两份**顺序一致**，缺哪边就只留哪边（客户端直接塞 base64/data URL 的块没有引用，
// 那种字节不在我们手上，只能内联；历史上这类消息就是没有 ImageRefs）。
func (s *Server) parseImageParts(body map[string]any) (urls []string, refs []llm.AttachmentRef) {
	addBlock := func(v map[string]any) {
		kind, _ := v["type"].(string)
		if kind != "" && kind != "image" {
			return
		}
		if u, ok := v["url"].(string); ok && strings.HasPrefix(u, "data:image/") {
			urls = append(urls, u)
			return
		}
		if uid, ok := v["uploadId"].(string); ok && uid != "" {
			mediaType := strField(v, "mediaType")
			if dataURL := s.uploadDataURL(uid, mediaType); dataURL != "" {
				urls = append(urls, dataURL)
				if ref, ok := s.imageRefOf(uid, mediaType); ok {
					refs = append(refs, ref)
				}
			}
			return
		}
		data, _ := v["data"].(string)
		mime, _ := v["mimeType"].(string)
		if mime == "" {
			mime, _ = v["mediaType"].(string)
		}
		if mime == "" {
			mime = "image/png"
		}
		if data != "" {
			if strings.HasPrefix(data, "data:") {
				urls = append(urls, data)
			} else {
				urls = append(urls, "data:"+mime+";base64,"+data)
			}
		}
	}
	scan := func(raw []any) {
		for _, item := range raw {
			switch v := item.(type) {
			case string:
				if strings.HasPrefix(v, "data:image/") {
					urls = append(urls, v)
				}
			case map[string]any:
				addBlock(v)
			}
		}
	}
	if content, ok := body["content"].([]any); ok {
		scan(content)
	}
	if raw, ok := body["attachments"].([]any); ok {
		scan(raw)
	} else if one, ok := body["attachment"].(map[string]any); ok {
		scan([]any{one})
	}
	return urls, refs
}

// imageRefOf 把 uploadId 折成可持久化的引用（落盘用，**不含字节**）。
//
// ★ 主键用 **attachmentId**（`sha256:<64hex>`），与 DSH 逐字段一致：手机拿它去
//
//	`POST /session/attachment {sessionId, attachmentId}` 现取字节。
//	uploadId 只在我们的兼容解析里当别名，**不写进投影**（多一个字段只会增加歧义）。
//
// 没有 attachmentId（比如老回执，或在算 sha 之前落盘的）就返回 false：那种上传
// 只能内联 data URL 兜底，投影层会按 DSH 的 `data` 出口处理。
func (s *Server) imageRefOf(uploadID, mediaType string) (llm.AttachmentRef, bool) {
	if s.Uploads == nil || uploadID == "" {
		return llm.AttachmentRef{}, false
	}
	d, ok := s.Uploads.Resolve(uploadID)
	if !ok || d.AttachmentID == "" {
		return llm.AttachmentRef{}, false
	}
	if mediaType == "" {
		mediaType = d.MediaType
	}
	return llm.AttachmentRef{
		AttachmentID: d.AttachmentID,
		MediaType:    mediaType,
		Name:         d.Name,
		Width:        d.Width,
		Height:       d.Height,
		Bytes:        d.Bytes,
	}, true
}

// uploadDataURL 把 uploadId 解析成 data URL（已完成的会话上传）。
func (s *Server) uploadDataURL(uploadID, mime string) string {
	if s.Uploads == nil || uploadID == "" {
		return ""
	}
	d, ok := s.Uploads.Resolve(uploadID)
	if !ok {
		return ""
	}
	raw, err := os.ReadFile(d.Path)
	if err != nil || len(raw) == 0 {
		return ""
	}
	if mime == "" {
		mime = d.MediaType
	}
	if mime == "" || mime == "application/octet-stream" {
		mime = "image/png"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
}

// parseAttachmentsLegacy 是旧的独立实现（保留给不经过 Server 的调用；不再使用）。
func parseAttachmentsLegacy(body map[string]any) []string {
	raw, ok := body["attachments"].([]any)
	if !ok || len(raw) == 0 {
		// 也接受单数形式
		if one, ok := body["attachment"].(map[string]any); ok {
			raw = []any{one}
		}
	}
	var out []string
	for _, item := range raw {
		switch v := item.(type) {
		case string:
			if strings.HasPrefix(v, "data:image/") {
				out = append(out, v)
			}
		case map[string]any:
			kind, _ := v["type"].(string)
			if kind != "" && kind != "image" {
				continue
			}
			if u, ok := v["url"].(string); ok && strings.HasPrefix(u, "data:image/") {
				out = append(out, u)
				continue
			}
			data, _ := v["data"].(string)
			mime, _ := v["mimeType"].(string)
			if mime == "" {
				mime = "image/png"
			}
			if data != "" {
				// 已经带 data: 前缀就原样用
				if strings.HasPrefix(data, "data:") {
					out = append(out, data)
				} else {
					out = append(out, "data:"+mime+";base64,"+data)
				}
			}
		}
	}
	return out
}

// handleMonitor 是 GET /api/mobile/v1/monitor。
//
// 形状对齐 DSH（lib/mobile/monitor.js:391）：
//
//	{ ok: true, generatedAt, revision, items: [...] }
//
// 支持 `rev` 条件刷新（命中则回 unchanged）与 `wait` 长轮询（本项目立即回，
// 不做挂起——没有服务端事件源，挂着只会占连接）。
func (s *Server) handleMonitor(ctx *Ctx) (int, any) {
	gen := timeNowMs()
	// 注意：monitor 的条目**必须用 `sessionId` 作主键**（DSH 的 monitorItem 就是这个形状），
	// 而 /sessions 用的是 `id`。实测踩过：这里返回 `id` 时手机按 `sessionId` 查不到，
	// 侧边栏整棵树是空的（服务端全 200，看起来完全正常）。
	items := []any{}
	if s.Agent != nil {
		if list, err := s.Agent.ListSessions(); err == nil && list != nil {
			for _, it := range list {
				row := map[string]any{}
				for k, v := range it {
					row[k] = v
				}
				// ListSessions 的行现在与 DSH 同构（主键是 sessionId，没有 id）。
				sid, _ := it["sessionId"].(string)
				row["sessionId"] = sid
				// pendingCard：DSH 的 monitor 条目有这一格（没有待审批的卡时为 null）。
				// 缺了它 App 的卡片区渲染会读到 undefined。
				if _, ok := row["pendingCard"]; !ok {
					row["pendingCard"] = nil
				}
				if _, ok := row["lastTurn"]; !ok {
					row["lastTurn"] = map[string]any{
						"status": "completed", "sessionId": sid,
					}
				}
				items = append(items, row)
			}
		}
	}
	rev := s.contentRevision(toItems(items))
	if clientRev := ctx.Params.Get("rev"); clientRev != "" && clientRev == rev {
		return 200, map[string]any{"ok": true, "unchanged": true, "revision": rev, "generatedAt": gen}
	}
	return 200, map[string]any{
		"ok": true, "generatedAt": gen, "revision": rev, "items": items,
	}
}

// handleTunnel 是 POST /api/mobile/v1/tunnel（Tailcat 隧道登记）。
//
// 请求体的 publicKey 形如 `nodekey:<64 位十六进制>`。本项目没有接 Tailcat，
// 所以按 DSH 的约定回 **503 + code**：DSH 的注释写明「拿不到地址要回非 2xx + 错误码，
// 否则手机那侧的 unwrap 见到 ok:false 会抛，界面上只剩一句笼统的失败」。
func (s *Server) handleTunnel(ctx *Ctx) (int, any) {
	if strings.ToUpper(ctx.R.Method) != "POST" {
		return 405, map[string]any{"ok": false}
	}
	publicKey := strField(ctx.Body, "publicKey")
	if !tunnelKeyRe.MatchString(publicKey) {
		return 400, map[string]any{"ok": false, "error": map[string]any{"code": "invalid-public-key"}}
	}
	// 没有 tailcat 能力：如实报不可用，让 App 跳过这条通道
	return 503, map[string]any{
		"ok": false,
		"error": map[string]any{
			"code":    "tunnel-unavailable",
			"message": "这台电脑现在给不出隧道地址（kite-agent 未接入 Tailcat）",
		},
	}
}

// handleRendezvous 是 POST /api/mobile/v1/p2p/rendezvous。
//
// P2P 打洞会合：手机把自己的候选报上来，宿主把电脑这半边的候选还回去。
// 本项目没有 p2p 能力，回空候选（App 会跳过这条通道，走 lanUrls / ipv6）。
func (s *Server) handleRendezvous(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":         true,
		"candidates": []any{},
		"peerKey":    "",
		"url":        "",
	}
}

// handleRelayDiagnostics 是 GET /api/mobile/v1/relay/diagnostics。
//
// App 的网络页会拉它做诊断展示。没有 relay 就回一份自洽的空报告。
func (s *Server) handleRelayDiagnostics(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":      true,
		"checks":  []any{},
		"summary": "kite-agent 未接入中转/隧道，仅支持局域网与公网 IPv6 直连",
	}
}

// handlePluginUpdateStatus 是 GET /api/mobile/v1/plugin/update/status。
func (s *Server) handlePluginUpdateStatus(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok": true,
		"update": map[string]any{
			"available": false, "current": Version, "latest": Version,
		},
	}
}

// handlePluginUpdateCheck 是 POST /api/mobile/v1/plugin/update/check。
func (s *Server) handlePluginUpdateCheck(_ *Ctx) (int, any) {
	return 200, map[string]any{"ok": true, "available": false, "latest": Version}
}

// handleSessionDetail 是 GET /api/mobile/v1/session?sessionId=…。
//
// 形状对齐 DSH 的真实响应（用 probe 打 DSH 取基准）：
//
//	{"ok":true,"session":{"blank":true,"cwd":"/workspace","lastMessage":null,
//	 "lastSeq":11,"sessionId":"session-…","title":""}}
//
// 注意它回的是**会话摘要**，不是消息正文（正文由会话页另外拉）。
func (s *Server) handleSessionDetail(ctx *Ctx) (int, any) {
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	sessionID := ctx.Params.Get("sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	st, err := s.Agent.SessionStats(sessionID)
	if err != nil {
		return 200, errPayload("session-not-found", err.Error())
	}
	session := map[string]any{
		"sessionId": sessionID,
		"title":     st["title"],
		"cwd":       st["cwd"],
		"blank":     st["messages"] == 0,
		"lastSeq":   0,
	}
	if blank, ok := st["blank"].(bool); ok {
		session["blank"] = blank
	}
	if n, ok := toInt64(st["lastSeq"]); ok {
		session["lastSeq"] = n
	}
	if lm, ok := st["lastMessage"]; ok {
		session["lastMessage"] = lm
	} else {
		session["lastMessage"] = nil
	}
	return 200, map[string]any{"ok": true, "session": session}
}

// handleSessionRead 是 POST /api/mobile/v1/session/read。
//
// DSH 的真实响应就是 `{"ok":true,"accepted":true}`（标记已读；
// 详细的水位推进由投影层处理，移动端只认这两个字段）。
func (s *Server) handleSessionRead(ctx *Ctx) (int, any) {
	if strField(ctx.Body, "sessionId") == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	return 200, map[string]any{"ok": true, "accepted": true}
}

// handleSessionModels 是 GET /api/mobile/v1/session/models?sessionId=…。
//
// 形状对齐 DSH：
//
//	{"current":{"provider":…,"model":…},
//	 "defaultModel":{"provider":…,"model":…},
//	 "groups":[{"id":provider,"name":provider,"models":[{"id":…,"name":…}]}]}
func (s *Server) handleSessionModels(ctx *Ctx) (int, any) {
	if s.Models == nil {
		return 200, map[string]any{
			"ok": true, "current": nil, "defaultModel": nil, "groups": []any{},
		}
	}
	status, body := s.Models()
	// 会话的 current 要是**该会话当前用的模型**，否则选完再看还是全局默认，
	// 表现就是「选了又跳回去」。
	if sid := ctx.Params.Get("sessionId"); sid != "" && s.SessionModel != nil {
		if m, ok := body.(map[string]any); ok {
			if cur := s.SessionModel(sid); cur != "" {
				provider := s.ModelProvider
				// 会话自己记了 provider 就用它的（全局值是错的：切到 csdn 的模型后
				// 仍会显示默认 provider）。
				if s.SessionProvider != nil {
					if sp := s.SessionProvider(sid); sp != "" {
						provider = sp
					}
				}
				if provider == "" {
					// 兜底：从 groups 里挑一个含该模型的 provider，至少别回空串。
					provider = providerForModel(body, cur)
				}
				m["current"] = map[string]any{"provider": provider, "model": cur}
			}
		}
	}
	return status, body
}

// handleSelectModel 是 POST /api/mobile/v1/session/select-model。
//
// **只改当前会话**（DSH 原话：「手机切模型只改当前会话，App 默认不写回电脑」）。
func (s *Server) handleSelectModel(ctx *Ctx) (int, any) {
	sessionID := strField(ctx.Body, "sessionId")
	provider := strField(ctx.Body, "provider")
	model := strField(ctx.Body, "model")
	if model == "" {
		return 200, errPayload("bad-request", "缺少 model")
	}
	if sessionID != "" && s.Agent != nil {
		if err := s.Agent.SetSessionModel(sessionID, provider, model); err != nil {
			return 200, errPayload("select-model-failed", err.Error())
		}
	}
	// ★ 成功回包用 `selected`（DSH 的真实形状，用 probe 打 DSH 取基准）：
	//   {"ok":true,"selected":{"provider":"…","model":"…"}}
	// 用 current 的话手机侧读不到选中结果，表现就是「选了没反应」。
	return 200, map[string]any{
		"ok":       true,
		"selected": map[string]any{"provider": provider, "model": model},
		"current":  map[string]any{"provider": provider, "model": model},
	}
}

// handleSessionMessages 是 GET /api/mobile/v1/session/messages?sessionId=…&limit=…。
//
// 形状对齐 DSH 的真实响应（用 probe 打 DSH 取基准）：
//
//	{"hasMore":true,"items":[{
//	   "id":"<uuid>","role":"assistant","seq":12410,"turn":169,
//	   "text":"","time":1798606596804,
//	   "blocks":[{"type":"text","text":"…"},{"type":"tool-call","callId":"…","name":"bash","state":"ok"}],
//	   "fileChanges":[],"changesTruncated":true,"modelTrail":[],"producedFiles":[],
//	   "usage":{…},"turnLifecycle":{…}}]}
//
// 要点：
//   - 正文在 `blocks[]` 里，不是 `text` 字段（`text` 只放纯文本摘要）
//   - `blocks[].type` 取 "text" / "tool-call" / "tool-result"
//   - 用户消息也要有 blocks，否则 App 渲染不出用户气泡
func (s *Server) handleSessionMessages(ctx *Ctx) (int, any) {
	sessionID := ctx.Params.Get("sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	// ── 诊断日志（journalctl -u kite-agent | grep session-msg）──
	//
	// 「最后一轮过程空白」的取证：确认 App 到底有没有重拉本端点、带的是哪个
	// afterSeq/limit，以及我们回的每个 item（尤其最后一条 user）的
	// clientMessageId / turnProcess 是否齐全。只打一行，不写文件。
	urlStr := ""
	if ctx.R != nil && ctx.R.URL != nil {
		urlStr = ctx.R.URL.RequestURI()
	}
	s.log("session-msg req sid=%s afterSeq=%q beforeSeq=%q limit=%q archived=%q thin=%q fresh=%q url=%q",
		sessionID, ctx.Params.Get("afterSeq"), ctx.Params.Get("beforeSeq"), ctx.Params.Get("limit"),
		ctx.Params.Get("archived"), ctx.Params.Get("thin"), ctx.Params.Get("fresh"), urlStr)
	if s.Messages == nil {
		return 200, map[string]any{"ok": true, "hasMore": false, "items": []any{}}
	}
	raw := s.Messages(sessionID)
	items := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		if m, ok := it.(map[string]any); ok {
			items = append(items, m)
		}
	}
	// allItems 是过滤前的全量（统计 oldestSeq/lastSeq/hasMore 用；DSH 的这三个
	// 字段来自「整个事件窗口」，不是 afterSeq 过滤后的子集）。
	allItems := items
	// ★ `afterSeq` / `beforeSeq` 分页：App **明确在用**（实测日志：
	//   `/session/messages?sessionId=…&afterSeq=4&limit=200`）
	// 原来我们忽略这两个参数、每次都回全量，App 的增量轮询等于失效 ——
	// 它拿到的永远是同一批，无法判断「有没有新东西」。
	incremental := false
	afterSeqN := int64(0)
	if v := ctx.Params.Get("afterSeq"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			incremental = true
			afterSeqN = n
			filtered := make([]map[string]any, 0, len(items))
			for _, m := range items {
				seq, _ := toInt64(m["seq"])
				keep := seq > n
				// ★ 对齐 DSH session-snapshot.js 的增量过滤：除了 `seq > afterSeq`，
				//   还要保留**这一轮在游标之后才收尾的消息**：
				//
				//     item.turnLifecycle && item.turnLifecycle.seq > afterSeq
				//
				//   原因：App 的本地水位往往已经跟着流里的 user/message（seq=userSeq）
				//   前进到 opener 本身，回合结束再拉 afterSeq=userSeq 时，若只按 seq 过滤，
				//   会把本轮 opener（挂 turnProcess 的那条 user）滤掉 —— 增量响应里只剩
				//   assistant 尾巴，App 手里的 opener（流事件派生，没有 turnProcess）
				//   永远不会被权威条目替换 → **最后一轮的过程在 turn/end 后消失**。
				//   turnLifecycle.seq 是本轮 turn/end 的 seq（> 游标），据此把整轮
				//   （含 opener 与它的 turnProcess）重新带给 App。
				if !keep {
					if lc, ok := m["turnLifecycle"].(map[string]any); ok {
						if lseq, ok := toInt64(lc["seq"]); ok && lseq > n {
							keep = true
						}
					}
				}
				if keep {
					filtered = append(filtered, m)
				}
			}
			items = filtered
		}
	}
	// ★ `limit` 必须实现：App 打开长会话时按「最近 N 条」拉，
	// 忽略它意味着一次把整条会话（可能几百条）全推给手机 —— 首屏会卡死。
	// 截断后还要给出正确的 hasMore，否则 App 认为「到底了」不再往上翻。
	//
	// 增量（afterSeq）请求**不截断**：DSH 的增量页是「游标之后的行」，靠窗口大小兜底，
	// 不按 item 数裁；我们之前按 item 数裁会把刚带回的 opener（挂在 turnProcess 上）
	// 或整轮条目裁掉。
	limited := false
	if v := ctx.Params.Get("limit"); v != "" && !incremental {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			if len(items) > n {
				items = items[len(items)-n:]
				limited = true
			}
		}
	}
	if v := ctx.Params.Get("beforeSeq"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			filtered := make([]map[string]any, 0, len(items))
			for _, m := range items {
				if seq, ok := toInt64(m["seq"]); ok && seq < n {
					filtered = append(filtered, m)
				}
			}
			items = filtered
		}
	}
	// 这里补内联步骤；App 第一次展开空行时还可单独请求 /session/turn-steps。
	// 顶层三格对齐 DSH（probe 取基准）：lastSeq / oldestSeq / toolResults。
	//
	// 语义按 DSH session-snapshot.js：
	//   - lastSeq：增量 = max(seq > afterSeq, afterSeq)（含 turn/end 的 seq）；
	//     全量 = 窗口里最大的事件 seq；
	//   - oldestSeq：窗口里最老的事件 seq（不是过滤后最老 item 的 seq）；
	//   - hasMore：是否还有**更旧**的未返回（截断/更早的消息），**不是**「还有更新」。
	//   - incremental 时把 hasMore 置 false（我们返回的是完整的增量，不缺中间段；
	//     DSH 的 hasMore 是宿主窗口水位，只有 hasMore && oldestSeq > afterSeq 才要求 resync，
	//     我们全量在内存里，永远不会缺段）。
	var lastSeq, oldestSeq, minAllSeq int64
	for _, it := range allItems {
		seq, _ := toInt64(it["seq"])
		if seq > 0 && (minAllSeq == 0 || seq < minAllSeq) {
			minAllSeq = seq
		}
		if seq > lastSeq {
			lastSeq = seq
		}
		// turn/end 的 seq 可能大于最后一条消息的 seq：DSH 的 lastSeq 取事件窗口的最大 seq。
		if lc, ok := it["turnLifecycle"].(map[string]any); ok {
			if lseq, ok := toInt64(lc["seq"]); ok && lseq > lastSeq {
				lastSeq = lseq
			}
		}
	}
	if incremental && lastSeq < afterSeqN {
		lastSeq = afterSeqN
	}
	oldestSeq = minAllSeq
	if !incremental && len(items) > 0 {
		// 全量页：oldestSeq 用返回页里最老的 item（App 按它当 beforeSeq 翻页）。
		oldestSeq = 0
		for _, it := range items {
			if seq, ok := toInt64(it["seq"]); ok && seq > 0 && (oldestSeq == 0 || seq < oldestSeq) {
				oldestSeq = seq
			}
		}
	}
	// ★ `toolResults` 必须是**数组**（DSH 的真实形状，probe 取基准）：
	//
	//	[{"callId":"call_60daf…","state":"ok"},
	//	 {"callId":"call_c1e5…","state":"ok","output":"…"}]
	//
	// 实测踩过：返回对象 `{ "<callId>": {...} }` 时，App 的
	// `applyToolResultPatches` 对它做 `[...toolResults]` 展开，
	// 直接抛 `iterator method is not callable`，整块会话崩成错误卡片
	// （诊断包里的 `kind: region` 崩溃就是它）。
	//
	// 已随 items 下发过 tool-call 块的 callId 只回 `{callId, state}`（省字节）；
	// 没下发过的才带 output（对齐 DSH 的 toolResultPatchesFor）。
	delivered := map[string]bool{}
	for _, it := range items {
		blocks, _ := it["blocks"].([]any)
		for _, b := range blocks {
			if bm, ok := b.(map[string]any); ok && bm["type"] == "tool-call" {
				if id, _ := bm["callId"].(string); id != "" {
					delivered[id] = true
				}
			}
		}
	}
	resultMap := map[string]any{}
	if s.ToolResults != nil {
		resultMap = s.ToolResults(sessionID)
	}
	// 兜底：没有 Agent 提供的映射时，从 blocks 里的 tool-result 折（兼容旧宿主）
	if len(resultMap) == 0 {
		for _, it := range items {
			blocks, _ := it["blocks"].([]any)
			for _, b := range blocks {
				bm, ok := b.(map[string]any)
				if !ok || bm["type"] != "tool-result" {
					continue
				}
				id, _ := bm["id"].(string)
				if id == "" {
					id, _ = bm["callId"].(string)
				}
				if id == "" {
					continue
				}
				entry := map[string]any{"isError": false}
				if text, _ := bm["text"].(string); text != "" {
					entry["output"] = text
				}
				resultMap[id] = entry
			}
		}
	}
	// 组装成 DSH 的数组形状。按 callId 排序保证输出稳定（便于 diff 与测试）。
	ids := make([]string, 0, len(resultMap))
	for id := range resultMap {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	toolResults := make([]any, 0, len(ids))
	for _, id := range ids {
		patch := map[string]any{"callId": id, "state": "ok"}
		if raw, ok := resultMap[id].(map[string]any); ok {
			if isErr, ok := raw["isError"].(bool); ok && isErr {
				patch["state"] = "error"
			}
			// seq 也给出来：turnProcess 的步骤要用它算 resultSeq
			if seq, ok := toInt64(raw["seq"]); ok && seq > 0 {
				patch["seq"] = seq
			}
			// 已经随 tool-call 块下发过的不再重复带 output（DSH 的省字节口径）
			if !delivered[id] {
				if out, _ := raw["output"].(string); out != "" {
					patch["output"] = out
				}
			}
		}
		toolResults = append(toolResults, patch)
	}
	// 顺序很重要：先算 toolResults（步骤要带 resultSeq），再折 turnProcess。
	attachTurnProcess(items, toolResults)
	// hasMore：还有更旧的未返回（被 limit 截断，或页首之前还有更早的消息）。
	// 增量请求永远是完整增量 → false（之前用 `oldestSeq > 1` 会把
	// `afterSeq=110` 的响应判成 hasMore=true、lastSeq 停在 110，App 认为页没拉完）。
	hasMore := false
	if !incremental {
		hasMore = limited || (len(items) > 0 && oldestSeq > minAllSeq)
	}
	// ── 诊断日志：响应摘要（每个 item 的身份 + turnProcess；最后一条 user 单独标注）──
	{
		var b strings.Builder
		for _, it := range items {
			role, _ := it["role"].(string)
			seq, _ := toInt64(it["seq"])
			id, _ := it["id"].(string)
			cid, _ := it["clientMessageId"].(string)
			tpCount, tpStart := int64(0), int64(0)
			hasTP := false
			if tp, ok := it["turnProcess"].(map[string]any); ok {
				hasTP = true
				tpCount, _ = toInt64(tp["count"])
				tpStart, _ = toInt64(tp["startSeq"])
			}
			// 紧凑形态：user#3 cid=mobile-… tp=4/3；assistant#66 cid=- tp=-
			fmt.Fprintf(&b, "%s#%d id=%s cid=%s tp=%s; ", role, seq, id, orDash(cid),
				tpBrief(hasTP, tpCount, tpStart))
		}
		// 最后一条 user（若是最后一轮 opener，App 靠它的 clientMessageId 认领本地行 + turnProcess 显示过程）
		lastUser := ""
		for i := len(items) - 1; i >= 0; i-- {
			if role, _ := items[i]["role"].(string); role != "user" {
				continue
			}
			cid, _ := items[i]["clientMessageId"].(string)
			seq, _ := toInt64(items[i]["seq"])
			tp, hasTP := items[i]["turnProcess"].(map[string]any)
			tpCount, tpStart := int64(0), int64(0)
			if tp != nil {
				tpCount, _ = toInt64(tp["count"])
				tpStart, _ = toInt64(tp["startSeq"])
			}
			id, _ := items[i]["id"].(string)
			turn, _ := toInt64(items[i]["turn"])
			lastUser = fmt.Sprintf("lastUser{seq=%d id=%s clientMessageId=%q turn=%d tpCount=%d tpStartSeq=%d hasCid=%t hasTP=%t}",
				seq, id, cid, turn, tpCount, tpStart, cid != "", hasTP)
			break
		}
		lastSeq2, _ := toInt64(lastSeq)
		s.log("session-msg resp sid=%s items=%d hasMore=%t lastSeq=%d items=[%s] %s",
			sessionID, len(items), hasMore, lastSeq2, b.String(), lastUser)
	}
	return 200, map[string]any{
		"ok":          true,
		"hasMore":     hasMore,
		"items":       items,
		"lastSeq":     lastSeq,
		"oldestSeq":   oldestSeq,
		"toolResults": toolResults,
	}
}

// contentText 从 `content` 数组里取出纯文本。
//
// 兼容三种形状：
//   - []any{{type:"text",text:"…"}} —— DSH 的真实形状
//   - string —— 老客户端
//   - []any{"纯字符串"} —— 宽松兜底
func contentText(body map[string]any) string {
	if body == nil {
		return ""
	}
	raw, ok := body["content"]
	if !ok {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, item := range v {
			switch part := item.(type) {
			case string:
				b.WriteString(part)
			case map[string]any:
				if t, ok := part["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		return b.String()
	}
	return ""
}

// handleSessionDelete 是 POST /api/mobile/v1/session/delete（历史清理）。
func (s *Server) handleSessionDelete(ctx *Ctx) (int, any) {
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	// 破坏性加固：删除会话文件不可恢复，必须显式 confirm:true。
	if v, _ := ctx.Body["confirm"].(bool); !v {
		s.log("session-delete: refused reason=confirm-required sid=%q", sessionID)
		return 200, errPayload("confirm-required", "删除会话不可恢复，请求需要带 confirm: true")
	}
	if s.Agent == nil {
		return 200, notImplemented("agent 未接入")
	}
	s.log("session-delete: deleting sid=%s", sessionID)
	if err := s.Agent.DeleteSession(sessionID); err != nil {
		if errors.Is(err, backup.ErrBackupFailed) {
			s.log("session-delete: refused reason=backup-failed sid=%s err=%v", sessionID, err)
			return 200, errPayload("backup-failed", err.Error())
		}
		return 200, errPayload("delete-failed", err.Error())
	}
	s.log("session-delete: deleted sid=%s", sessionID)
	return 200, map[string]any{"ok": true, "deleted": sessionID}
}

// WorkspaceDirResolver 是可选接口：把 workspaceId 解析成主目录。
//
// 单独拆出来是为了不把工作区语义塞进 AgentAPI：宿主没实现时退回用 cwd，
// 而不会把 id 当路径（那正是「凭空多出一个 id 形状工作区」的来源）。
type WorkspaceDirResolver interface {
	WorkspaceDir(workspaceID string) string
}

// providerForModel 从 /session/models 的 groups 里找出含该模型的 provider 名。
func providerForModel(body any, model string) string {
	m, ok := body.(map[string]any)
	if !ok {
		return ""
	}
	groups, _ := m["groups"].([]any)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		for _, mm := range asAnySlice(gm["models"]) {
			if m2, ok := mm.(map[string]any); ok && m2["id"] == model {
				if id, ok := gm["id"].(string); ok {
					return id
				}
			}
		}
	}
	return ""
}

func asAnySlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

// handleSessionPermissions 是 GET/POST /api/mobile/v1/session/permissions。
//
// GET  返回当前档位；POST 切换档位。
//
// 取值是 DSH 移动端认识的三个（read-only / workspace-write / danger-full-access），
// 不是我们内部的 view / workspace / full——用内部名字 App 会认不出当前档。
//
// 形状对齐 DSH 的 /session/stats 里 projections.permissions：
//
//	{"ok":true,"currentValue":"danger-full-access"}
func (s *Server) handleSessionPermissions(ctx *Ctx) (int, any) {
	if s.Permissions == nil {
		return 200, map[string]any{"ok": true, "currentValue": "danger-full-access"}
	}
	// 会话级优先：App 在对话里点盾牌切的是「这条对话」的档位。
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		sessionID = ctx.Params.Get("sessionId")
	}
	if ctx.R.Method == "POST" || ctx.R.Method == "PUT" {
		// 兼容两种请求形状：{value} 与 {permission} / {level}
		raw := strField(ctx.Body, "value")
		if raw == "" {
			raw = strField(ctx.Body, "permission")
		}
		if raw == "" {
			raw = strField(ctx.Body, "level")
		}
		if raw == "" {
			return 200, errPayload("bad-request", "缺少 value（read-only / workspace-write / danger-full-access）")
		}
		if s.SessionPermissions != nil && sessionID != "" {
			if err := s.SessionPermissions(sessionID, raw); err != nil {
				return 200, errPayload("permission-rejected", err.Error())
			}
		} else if s.Permissions != nil {
			if err := s.Permissions(raw); err != nil {
				return 200, errPayload("permission-rejected", err.Error())
			}
		}
	}
	cur := ""
	if s.SessionPermission != nil && sessionID != "" {
		cur = s.SessionPermission(sessionID)
	}
	if cur == "" {
		cur = s.CurrentPermission()
	}
	return 200, map[string]any{"ok": true, "currentValue": cur}
}

// handleSessionHead 是 GET /api/mobile/v1/session/head?sessionId=…。
//
// 形状对齐 DSH（用 probe 打 DSH 取基准）：
//
//	{"known":true,"ok":true,"seq":10}
//
// App 打开会话时先问这个，用来判断「这条会话我认得吗、要不要回放」。
func (s *Server) handleSessionHead(ctx *Ctx) (int, any) {
	sessionID := ctx.Params.Get("sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	if s.Head == nil {
		return 200, map[string]any{"ok": true, "known": true, "seq": 0}
	}
	known, seq := s.Head(sessionID)
	return 200, map[string]any{"ok": true, "known": known, "seq": seq}
}

// handleAgentPresets 是 GET /api/mobile/v1/agent-presets。
//
// 形状对齐 DSH（用 probe 打 DSH 取基准）：
//
//	{"authorable":false,"hasDocument":false,"ok":true,
//	 "presets":[{"id":"standard","isDefault":true,"trust":"system"}],
//	 "revision":"29fad94c697774ef"}
//
// 我们只有内置的 standard 一档：用户明确说过「agent 预设做一个标准模式得了」，
// 所以 authorable 固定 false（不允许在手机侧新建预设）。
func (s *Server) handleAgentPresets(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":          true,
		"authorable":  false,
		"hasDocument": false,
		"revision":    "kite-standard-1",
		"presets": []any{
			map[string]any{"id": "standard", "isDefault": true, "trust": "system"},
		},
	}
}

// handleTurnOutline 是 GET /api/mobile/v1/session/turn-outline?sessionId=…。
//
// 形状对齐 DSH：
//
//	{"asOfSeq":6687,"available":true,"hasMore":false,"nextCursor":40,
//	 "ok":true,"total":40,"turns":[{"prompt":"…","response":"…","seq":5,"turn":1}]}
//
// 我们的会话里没有独立的 turn 索引，按「user 消息 → 紧随的 assistant 消息」配对出来。
func (s *Server) handleTurnOutline(ctx *Ctx) (int, any) {
	sessionID := ctx.Params.Get("sessionId")
	if sessionID == "" {
		return 200, errPayload("bad-request", "缺少 sessionId")
	}
	if s.History == nil {
		return 200, map[string]any{
			"ok": true, "available": true, "hasMore": false,
			"nextCursor": nil, "total": 0, "turns": []any{}, "asOfSeq": 0,
		}
	}
	items := s.History(sessionID)
	turns := []any{}
	var prompt any
	var promptSeq int64
	seq := int64(0)
	for _, it := range items {
		if it["kind"] == "command" {
			continue
		}
		seq++
		role, _ := it["role"].(string)
		text := firstBlockText(it)
		switch role {
		case "user":
			if text != "" {
				prompt = text
				promptSeq = seq
			}
		case "assistant":
			// 只有工具调用、没有正文的 assistant 消息不算这一轮的回复：
			// 它后面往往还跟着 tool 结果和真正的那条 assistant 正文。
			if prompt == nil || text == "" {
				continue
			}
			turns = append(turns, map[string]any{
				"prompt":   prompt,
				"response": truncateRunes(text, 400),
				"seq":      promptSeq,
				"turn":     len(turns) + 1,
			})
			prompt = nil
		}
	}
	return 200, map[string]any{
		"ok":         true,
		"available":  true,
		"hasMore":    false,
		"nextCursor": len(turns),
		"total":      len(turns),
		"turns":      turns,
		"asOfSeq":    seq,
	}
}

// firstBlockText 取一条消息 items[] 里的纯文本（优先 text 块）。
func firstBlockText(item map[string]any) string {
	if t, ok := item["text"].(string); ok && t != "" {
		return t
	}
	blocks, _ := item["blocks"].([]any)
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		if bm["type"] == "text" {
			if t, ok := bm["text"].(string); ok && t != "" {
				return t
			}
		}
	}
	return ""
}

// truncateRunes 按字符数截断（中文按 1 个算，不按字节）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// handleSessionStep 是 GET /api/mobile/v1/session/step。
//
// 形状对齐 DSH 的 lib/mobile/session-step.js：
//
//	GET …/session/step?sessionId=…&kind=tool&callId=…&seq=…&resultSeq=…
//	→ {"ok":true,"step":{
//	     "kind":"tool","name":"read","state":"ok",
//	     "argsRaw":"{\"path\":\"…\"}","output":"…","diffs":[…],"truncated":true}}
//
//	GET …/session/step?sessionId=…&kind=think&index=0&seq=…
//	→ {"ok":true,"step":{"kind":"think","state":"ok","text":"…"}}
//
// 无持久位置时只认当前轮或短暂留存的精确映射，禁止按序号猜旧消息。
func (s *Server) handleSessionStep(ctx *Ctx) (int, any) {
	q := ctx.Params
	sessionID, kind, callID := q.Get("sessionId"), q.Get("kind"), q.Get("callId")
	if strings.TrimSpace(sessionID) == "" || strings.ContainsAny(sessionID, "/\\\x00") || sessionID == "." || sessionID == ".." || q.Has("parentSessionId") || q.Has("mode") {
		return 400, errPayload("bad-request", "无效的会话地址")
	}
	if kind == "" {
		kind = "tool"
	}
	if (kind != "think" && kind != "tool") || (kind == "tool" && (callID == "" || len(callID) > maxCallID)) || (kind == "think" && (!q.Has("index") || q.Has("resultSeq"))) {
		return 400, errPayload("bad-request", "需要有效的步骤标识")
	}
	var seq, index, resultSeq int64 = -1, -1, -1
	for k, dest := range map[string]*int64{"seq": &seq, "index": &index, "resultSeq": &resultSeq} {
		if !q.Has(k) {
			continue
		}
		n, err := strconv.ParseUint(q.Get(k), 10, 53)
		if err != nil || (k != "index" && n == 0) || len(q[k]) != 1 {
			return 400, errPayload("bad-request", "无效的步骤位置")
		}
		*dest = int64(n)
	}
	var step map[string]any
	var recent *recentStepRefs
	if seq < 0 && resultSeq < 0 {
		var ref stepRef
		step, ref, recent = s.Bus.lookupStep(sessionID, kind, callID, index)
		if recent != nil {
			seq, index, resultSeq = ref.seq, ref.index, ref.resultSeq
		}
	}
	if step == nil && s.Step != nil && (seq > 0 || resultSeq > 0) {
		step = s.Step(sessionID, kind, callID, seq, index, resultSeq)
		if recent != nil && !s.Bus.currentRefs(sessionID, recent) {
			step = nil
		}
	}
	if step == nil {
		return 404, map[string]any{
			"ok": false, "error": map[string]any{
				"code": "step-not-found", "message": "这一步的过程已经不在电脑上了",
			},
		}
	}
	return 200, map[string]any{"ok": true, "step": step}
}

// handleScheduleList 是 GET /api/mobile/v1/schedule/list。
//
// 形状对齐 DSH（probe 取基准）：
//
//	{"ok":true,"records":[],"serverNow":1798706011989}
//
// 我们不实现定时任务，但**必须回 200 + 空数组**：
// 实测诊断包里这条每分钟打一次、每次 404，App 据此刷错误提示。
func (s *Server) handleScheduleList(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":        true,
		"records":   []any{},
		"serverNow": time.Now().UnixMilli(),
	}
}

// handleHostNotice 是 GET /api/mobile/v1/host-notice。
//
// DSH 在没有提示时回 `{"ok":true,"notice":null}`（原话：「当成『没有提示』，
// App 不画，也不把这当成一次故障」）。我们永远没有提示。
func (s *Server) handleHostNotice(_ *Ctx) (int, any) {
	return 200, map[string]any{"ok": true, "notice": nil}
}

// handleSkills 是 GET /api/mobile/v1/skills?sessionId=…。
//
// 形状对齐 DSH：`{"ok":true,"skills":[{"name","description","modelInvocable"}]}`
func (s *Server) handleSkills(_ *Ctx) (int, any) {
	return 200, map[string]any{"ok": true, "skills": []any{}}
}

// handleExtensionCards 是 GET /api/mobile/v1/extension/cards?sessionId=…。
//
// 形状对齐 DSH：`{"ok":true,"cards":[]}`
func (s *Server) handleExtensionCards(_ *Ctx) (int, any) {
	return 200, map[string]any{"ok": true, "cards": []any{}}
}

// handlePluginSelf 是 GET /api/mobile/v1/plugin/self。
//
// 形状对齐 DSH（probe 取基准）：报告「当前跑的是哪个版本」。
// 我们不是插件，所以用主程序版本占位，autoUpdate 关掉（kite-agent 不自我更新）。
func (s *Server) handlePluginSelf(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok": true,
		"plugin": map[string]any{
			"installedVersion":           Version,
			"autoUpdate":                 false,
			"autoIntervalMs":             0,
			"appliedAt":                  "",
			"firstInstallPendingRestart": false,
			"lastApply":                  nil,
		},
	}
}

// handleHostSettings 是 GET /api/mobile/v1/host-settings。
//
// ★ 这是 App 里「默认权限预设」那一行的**数据源**（不是 /session/permissions）。
//
// 形状对齐 DSH（probe 取基准）：
//
//	{"ok":true,"hasDocument":true,"writable":["permission"],
//	 "namespaces":[
//	   {"ns":"permission","revision":0,"applies":"live",
//	    "fields":[{"key":"defaultPreset","type":"string"}],
//	    "value":{"presets":{"read-only":{"name":"read-only"},
//	                        "workspace-write":{"name":"workspace-write"},
//	                        "danger-full-access":{"name":"danger-full-access"}}},
//	    "secrets":[],"base":{},"user":{}}],
//	 "webProviders":[]}
//
// 实测踩过：只回 `{"ok":true,"settings":{}}` 时 App 找不到 permission 命名空间，
// 「默认权限预设」整行不画 —— 表现就是「无法切换权限」。
func (s *Server) handleHostSettings(_ *Ctx) (int, any) {
	// 当前档位不走 host-settings（DSH 的 value 里没有这格），
	// App 读 /session/stats 的 projections.permissions.currentValue。
	return 200, map[string]any{
		"ok":          true,
		"hasDocument": true,
		// ★ DSH 这里是**布尔** true，不是数组。实测对比发现，
		// 给数组时 App 的 writable.includes(ns) 逻辑可能不成立。
		"writable": true,
		"namespaces": []any{
			map[string]any{
				"ns":       "permission",
				"revision": 0,
				"applies":  "live",
				"fields": []any{
					map[string]any{"key": "defaultPreset", "type": "string"},
				},
				// ★ `value` 里**只放 `presets`**，不要放 `defaultPreset`。
				//
				// DSH 的 `defaultPreset` 是 volatile 字段：`settings.describe` 下发时
				// 只投影 volatile，实测它回的 `value` 就只有 `presets`。
				// App 的 `mapPointerTarget` 按 `fields[].key` + `value` 构造编辑指针，
				// value 里多出来的键会让它把「当前值」也算成可编辑项，选择器状态就乱了。
				"value": map[string]any{
					"presets": map[string]any{
						"read-only":          map[string]any{"name": "read-only"},
						"workspace-write":    map[string]any{"name": "workspace-write"},
						"danger-full-access": map[string]any{"name": "danger-full-access"},
					},
				},

				"secrets": []any{},
				"base":    map[string]any{},
				"user":    map[string]any{},
			},
		},
		"webProviders": []any{},
	}
}

// handleHostSettingsMutate 是 POST /api/mobile/v1/host-settings/mutate。
//
// App 切换「默认权限预设」时发的就是这个（`settings.mutate` 的形状）：
//
//	{"ns":"permission","ops":[{"op":"set","path":["defaultPreset"],"value":"read-only"}]}
//
// 我们只接受 permission 命名空间下的 defaultPreset —— 别的字段一律忽略
// （回 ok:true 但不动状态），避免 App 因为一个不支持的字段就整页报错。
func (s *Server) handleHostSettingsMutate(ctx *Ctx) (int, any) {
	ns := strField(ctx.Body, "ns")
	if ns == "" {
		ns = "permission"
	}
	if ns != "permission" {
		return 200, map[string]any{"ok": true, "applied": []any{}, "ignored": []any{ns}}
	}
	ops, _ := ctx.Body["ops"].([]any)
	applied := []any{}
	for _, raw := range ops {
		op, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strField(op, "op") != "set" {
			continue
		}
		path, _ := op["path"].([]any)
		if len(path) == 0 {
			continue
		}
		key, _ := path[0].(string)
		if key != "defaultPreset" {
			continue
		}
		value, _ := op["value"].(string)
		if value == "" {
			continue
		}
		if s.Permissions != nil {
			if err := s.Permissions(value); err != nil {
				return 200, errPayload("permission-rejected", err.Error())
			}
		}
		applied = append(applied, map[string]any{
			"op": "set", "path": path, "value": value,
		})
	}
	current := ""
	if s.CurrentPermission != nil {
		current = s.CurrentPermission()
	}
	return 200, map[string]any{
		"ok":           true,
		"applied":      applied,
		"revision":     1,
		"currentValue": current,
	}
}

// handleGitWorktreeState 是 GET /api/mobile/v1/git/worktree/state。
//
// 形状对齐 DSH（probe 取基准）：
//
//	{"ok":true,"capabilities":{"archiveCleanup":false,"available":false,
//	 "create":false,"owner":"unavailable","restore":false},"worktree":null}
//
// 我们不做 worktree（kite-agent 没有多工作树概念），但**必须回 200 + available:false**：
// 404 会让 App 判定宿主不支持并反复重试。
func (s *Server) handleGitWorktreeState(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok": true,
		"capabilities": map[string]any{
			"archiveCleanup": false,
			"available":      false,
			"create":         false,
			"owner":          "unavailable",
			"restore":        false,
		},
		"worktree": nil,
	}
}

// handleSubagents 是 GET /api/mobile/v1/subagents?sessionId=…。
//
// 形状对齐 DSH：
//
//	{"ok":true,"entries":[],"capabilities":{"queue":true,"steer":null,
//	 "delivery":null,"images":null},"parentAvailable":true,
//	 "rootAvailable":true,"rootSessionId":"…"}
//
// 子代理能力我们有（agent 内部支持），但**移动端不展示子代理面板**：
// entries 恒空，让用户在手机上看到的是「这一轮没有子代理」而不是报错。
func (s *Server) handleSubagents(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":      true,
		"entries": []any{},
		"capabilities": map[string]any{
			"queue":    true,
			"steer":    nil,
			"delivery": nil,
			"images":   nil,
		},
		"parentAvailable": true,
		"rootAvailable":   true,
		"rootSessionId":   "",
	}
}

// handleVoiceSpeakCapabilities 是 GET /api/mobile/v1/voice/speak-capabilities。
//
// 形状对齐 DSH：`{"ok":true,"available":false,"reason":"…"}`
func (s *Server) handleVoiceSpeakCapabilities(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":        true,
		"available": false,
		"reason":    "kite-agent 未接入朗读插件",
	}
}

// handleSessionChildren 是 GET /api/mobile/v1/session/children?sessionId=…。
//
// 子会话（子代理）列表。我们不在移动端展开子代理，回空集合。
func (s *Server) handleSessionChildren(_ *Ctx) (int, any) {
	return 200, map[string]any{
		"ok":        true,
		"children":  []any{},
		"sessionId": "",
	}
}

// handleSessionRename 是 POST /api/mobile/v1/session/rename。
//
// 形状对齐 DSH（lib/mobile/session-send.js 的 handleRename）：
//
//	请求 {"sessionId":"…","title":"新标题"}
//	响应 {"ok":true, …}
//
// 缺 title 或空串回 400，与 DSH 一致。
func (s *Server) handleSessionRename(ctx *Ctx) (int, any) {
	sessionID := strField(ctx.Body, "sessionId")
	title := strField(ctx.Body, "title")
	if sessionID == "" || title == "" {
		return 400, errPayload("bad-request", "需要 { sessionId, title }")
	}
	if s.Rename == nil {
		return 200, map[string]any{"ok": true}
	}
	if err := s.Rename(sessionID, title); err != nil {
		return 200, errPayload("rename-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "title": title}
}

// handleSessionFork 是 POST /api/mobile/v1/session/fork。
//
// 形状对齐 DSH：
//
//	请求 {"sessionId":"…","atSeq":N?,"increaseTitle":bool?}
//	响应 {"ok":true,"sessionId":"<新会话>"}
//
// 在 App 里就是消息旁边那个「分叉」按钮：从这条消息处另起一条会话，
// 原会话不受影响。
func (s *Server) handleSessionFork(ctx *Ctx) (int, any) {
	sessionID := strField(ctx.Body, "sessionId")
	if sessionID == "" {
		return 400, errPayload("bad-request", "需要 { sessionId, atSeq? }")
	}
	var atSeq int64
	if v, ok := ctx.Body["atSeq"]; ok {
		if n, ok := toInt64(v); ok && n > 0 {
			atSeq = n
		}
	}
	if s.Fork == nil {
		return 200, errPayload("fork-unsupported", "宿主未实现分叉")
	}
	newID, err := s.Fork(sessionID, atSeq)
	if err != nil {
		return 200, errPayload("fork-failed", err.Error())
	}
	return 200, map[string]any{"ok": true, "sessionId": newID}
}

// handleSessionQueueUpdate 是 POST /api/mobile/v1/session/queue/update。
//
// 形状对齐 DSH sessions.js handleQueueUpdate：
//
//	请求 {"sessionId":"…","itemId":"…","action":{"kind":"…"}}
//	响应 {"ok":true, …}
//
//	action.kind: edit（带 content）/ remove / steer（仅运行中可插话）
//
// 错误码对齐 DSH：缺参 `bad-request`，按 id 找不到 `not-found`。
func (s *Server) handleSessionQueueUpdate(ctx *Ctx) (int, any) {
	sessionID := strField(ctx.Body, "sessionId")
	itemID := strField(ctx.Body, "itemId")
	action, _ := ctx.Body["action"].(map[string]any)
	kind := ""
	if action != nil {
		kind, _ = action["kind"].(string)
	}
	if sessionID == "" || itemID == "" || kind == "" {
		return 400, errPayload("bad-request", "需要 { sessionId, itemId, action }")
	}
	if s.Inbox == nil {
		return 200, errPayload("queue-unavailable", "宿主未启用待发队列")
	}
	switch kind {
	case "edit":
		content, _ := action["content"].([]any)
		if len(content) == 0 {
			return 400, errPayload("bad-request", "edit 需要 action.content")
		}
		if _, err := s.Inbox.Edit(sessionID, itemID, content); err != nil {
			return 400, errPayload("not-found", err.Error())
		}
	case "remove":
		if _, ok := s.Inbox.Remove(sessionID, itemID); !ok {
			return 400, errPayload("not-found", ErrInboxItemNotFound.Error())
		}
	case "steer":
		// 只有**排队中**（next-turn）的行可以改成插话；已经在当前轮里的没有意义。
		it, ok := s.Inbox.Get(sessionID, itemID)
		if !ok || it.Kind != inboxKindQueue {
			return 400, errPayload("not-found", ErrInboxItemNotFound.Error())
		}
		// 插话必须有正在跑的回合，否则无处可插（DSH 同口径）。
		if s.Agent == nil || !s.Agent.IsRunning(sessionID) {
			return 400, errPayload("not-running", "当前没有正在跑的回合，无法插话；请直接发送")
		}
		// ★ 行**保留**在队列里，只把位置改成 steering（DSH 的 App 侧
		//   applyQueuePatch 对 steer 就是 `placement = 'steering'`）；真正出队发生在
		//   这一轮把插话取走、`steered` 事件回来之后。
		if _, err := s.Inbox.SetKind(sessionID, itemID, inboxKindSteer); err != nil {
			return 400, errPayload("not-found", err.Error())
		}
		if err := s.steerToAgent(sessionID, it.ID, it.ClientMessageID, it.Text); err != nil {
			return 400, errPayload("steer-failed", err.Error())
		}
	default:
		return 400, errPayload("bad-request", "action.kind 只支持 edit / remove / steer")
	}
	s.PublishQueue(sessionID)
	return 200, map[string]any{"ok": true, "items": s.QueueItems(sessionID)}
}

// enqueueInbox 把一条消息放进待发队列，并把同一份交给 agent 去消费。
//
// 两边都必须有：inbox 是 App 看到的快照，Control 是模型真正取走的那份。
// 少任何一边都会出现「队列条显示着但模型没看到」或「模型跑了但队列条不消失」。
func (s *Server) enqueueInbox(sessionID, mode, text, clientMessageID string) (int, any) {
	if s.Inbox == nil {
		return 200, errPayload("queue-unavailable", "宿主未启用待发队列")
	}
	kind := inboxKindQueue
	if mode == "steer" {
		kind = inboxKindSteer
	}
	it := inboxItemFrom(kind, "inbox-"+randomID(10), text, clientMessageID)
	if err := s.Inbox.Add(sessionID, it); err != nil {
		return 400, errPayload("queue-full", err.Error())
	}
	if kind == inboxKindSteer {
		if err := s.steerToAgent(sessionID, it.ID, it.ClientMessageID, it.Text); err != nil {
			// 交付失败就把行摘掉：留着只会让队列条指向一条永远不消费的消息。
			_, _ = s.Inbox.Remove(sessionID, it.ID)
			s.PublishQueue(sessionID)
			return 200, errPayload("steer-failed", err.Error())
		}
	} else {
		s.queueToAgent(sessionID, it.ID, it.ClientMessageID, it.Text)
	}
	s.PublishQueue(sessionID)
	return 200, map[string]any{
		"ok": true, "accepted": true, "queued": true,
		"itemId": it.ID, "placement": it.Placement(),
		"items": s.QueueItems(sessionID),
	}
}

// steerToAgent 把插话交给正在跑的回合（带 id，供消费后出队）。
func (s *Server) steerToAgent(sessionID, id, clientMessageID, text string) error {
	if h, ok := s.Agent.(interface {
		SteerPromptWithID(string, string, string, string) error
	}); ok {
		return h.SteerPromptWithID(sessionID, id, clientMessageID, text)
	}
	return s.Agent.SteerPrompt(sessionID, text)
}

// queueToAgent 把排队消息交给回合循环（带 id，供转正时出队）。
func (s *Server) queueToAgent(sessionID, id, clientMessageID, text string) {
	if h, ok := s.Agent.(interface {
		QueuePromptWithID(string, string, string, string) error
	}); ok {
		_ = h.QueuePromptWithID(sessionID, id, clientMessageID, text)
		return
	}
	_ = s.Agent.QueuePrompt(sessionID, text)
}

// handleSessionArtifacts 是 GET /api/mobile/v1/session/artifacts?sessionId=…。
//
// 形状对齐 DSH：`{"ok":true,"artifacts":[]}`
// 我们不在会话里产出独立制品，回空列表。
func (s *Server) handleSessionArtifacts(_ *Ctx) (int, any) {
	return 200, map[string]any{"ok": true, "artifacts": []any{}}
}

// handleApprovalRespond 是 POST /api/mobile/v1/approval/respond。
//
// 对齐客户端请求 `{sessionId, rpcId, approvalId, outcome, reason?}` 与
// DSH approvals.js:737-780：
//
//	请求：{sessionId, rpcId, approvalId, outcome:"allowed-once"|"rejected", reason?}
//	成功：{ok:true, accepted:true}   失败：bad-request / not-pending
//
// reason 会被记下：resolved 帧回显，并进入工具结果（模型看到拒绝原因）。
func (s *Server) handleApprovalRespond(ctx *Ctx) (int, any) {
	rpcID := strField(ctx.Body, "rpcId")
	approvalID := strField(ctx.Body, "approvalId")
	sessionID := strField(ctx.Body, "sessionId")
	rawOutcome := strField(ctx.Body, "outcome")
	if rawOutcome == "" {
		rawOutcome = strField(ctx.Body, "decision")
	}
	reason := strings.TrimSpace(strField(ctx.Body, "reason"))
	if len([]rune(reason)) > 500 {
		reason = string([]rune(reason)[:500])
	}
	// 诊断：请求体截断 600B（排查「带 reason 的拒绝失败」；日志只看得到 200 不够）。
	rawBody, _ := json.Marshal(ctx.Body)
	if len(rawBody) > 600 {
		rawBody = rawBody[:600]
	}
	s.log("approval-respond req rpcId=%q approvalId=%q sessionId=%q outcome=%q reasonLen=%d body=%s",
		rpcID, approvalID, sessionID, rawOutcome, len([]rune(reason)), string(rawBody))
	if rpcID == "" {
		// 兼容只用 approvalId 的客户端
		rpcID = approvalID
	}
	if rpcID == "" {
		return 400, errPayload("bad-request", "需要 { rpcId, sessionId, approvalId, outcome }")
	}
	outcome := rawOutcome
	switch outcome {
	case "allowed-once", "allowed", "allow", "approved", "approve":
		outcome = "allowed-once"
	case "rejected", "rejected-once", "reject", "deny", "denied":
		outcome = "rejected"
	default:
		s.log("approval-respond refused reason=bad-outcome rpcId=%q outcome=%q", rpcID, rawOutcome)
		return 400, errPayload("bad-request", "outcome 必须是 allowed-once 或 rejected")
	}
	if s.Approvals == nil {
		return 200, errPayload("no-approver", "本机没有可用的审批通道")
	}
	if err := s.Approvals.Resolve(rpcID, sessionID, approvalID, outcome, reason); err != nil {
		s.log("approval-respond refused reason=not-pending rpcId=%q approvalId=%q err=%v", rpcID, approvalID, err)
		if errors.Is(err, errApprovalNotPending) {
			return 409, map[string]any{"ok": false, "error": map[string]any{
				"code": "not-pending", "message": "这条审批已经不在等待结论，请回桌面端处理。",
			}}
		}
		return 200, errPayload("approval-unknown", err.Error())
	}
	s.log("approval-respond ok rpcId=%q outcome=%s reasonLen=%d", rpcID, outcome, len([]rune(reason)))
	return 200, map[string]any{"ok": true, "accepted": true}
}

// orDash 是诊断日志的小工具：空串打成 "-"。
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// tpBrief 把 turnProcess 压成 "count/startSeq" 或 "-"（诊断日志用）。
func tpBrief(has bool, count, startSeq int64) string {
	if !has {
		return "-"
	}
	return fmt.Sprintf("%d/%d", count, startSeq)
}

// toItems 把 []any 里的 map 抽出来（/sessions 的 items 是 []any）。
func toItems(raw []any) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
