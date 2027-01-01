// Package agent 实现消息循环：把用户输入交给模型，执行它请求的工具，把结果回填，
// 直到模型不再请求工具为止。
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// Event 是循环过程中对外广播的事件。
//
// 通过事件而不是回调函数 expose，是为了让 CLI 打印、HTTP SSE 推送共用同一套逻辑。
type Event struct {
	// Type 取 "text" / "reasoning" / "tool_start" / "tool_end" / "tool_denied" /
	// "turn_end" / "compacted" / "steered" / "error"
	Type string
	// Text 是增量文本（Type=="text"）
	Text string
	// ToolCall 是本次工具调用（Type 为 tool_start/tool_end/tool_denied）
	ToolCall *llm.ToolCall
	// ToolResult 是工具结果（Type=="tool_end"）
	ToolResult string
	// ToolImages 是本次工具调用产出的图片（read_image 等）
	ToolImages []tool.ImageResult
	// Err 是错误（Type=="error"）
	Err error
	// Note 是给用户的附加说明（如压缩结果）
	Note string
	// Steps 是已执行的模型回合数
	Steps int
	// SteerID 是这条插话在 inbox 里的行 id（Type=="steered"）。
	//
	// 消费方（服务端）靠它把对应行从 `next-step` 移除并广播最新快照；
	// 少了它，队列条会一直显示「已交给 AI」的那条消息。
	SteerID string
	// SteerClientMessageID 是插话行的客户端关联键（Type=="steered"）。
	SteerClientMessageID string
}

// Runner 跑 agent 循环。
type Runner struct {
	Client       *llm.Client
	Registry     *tool.Registry
	Model        string
	SystemPrompt string
	// MaxSteps 是单轮对话里最多允许的模型回合数，防止死循环。
	MaxSteps int
	// WorkDir 是工具的工作目录
	WorkDir string
	// MaxOutput 是单次工具输出的字节上限
	MaxOutput int
	// Gate 是权限闸门；为 nil 表示不限制（等价 Full）
	Gate *perm.Gate
	// Todos 是会话级任务清单；为 nil 表示不启用 todo 工具
	Todos *TodoStore
	// Compactor 是上下文压缩器；为 nil 表示不压缩
	Compactor *Compactor
	// ReasoningEffort 是本轮请求的推理强度（low/medium/high），空串表示不传。
	//
	// 对齐 DSH 的 `reasoningEffort`：显式要求模型思考。不传时模型对简单问题
	// 会跳过思考（reasoning_content 为空），手机上表现为「这条没有思考过程」。
	ReasoningEffort string
	// Depth 是当前代理深度（0 表示主代理）
	Depth int
	// MaxDepth 是子代理允许的最大深度；0 表示不派生
	MaxDepth int
	// EnableSubagent 控制是否注册 task 工具
	EnableSubagent bool
	// Control 是本轮的控制句柄（插话 / 排队 / 打断）。nil 表示不支持。
	Control *Control
	// SessionID 是当前会话 id（ask_user_question 等需要推卡到会话流的工具用）。
	SessionID string
	// OnCompact 在压缩完成时被调用，参数是压缩信息。
	// 由调用方（CLI/HTTP）负责把摘要落盘——循环本身不碰存储。
	OnCompact func(info *CompactInfo)
}

// DefaultMaxSteps 是 MaxSteps 为 0 时使用的上限。
const DefaultMaxSteps = 50

// DefaultMaxOutput 是 MaxOutput 为 0 时使用的输出上限（128 KB）。
const DefaultMaxOutput = 128 * 1024

// RunResult 是一轮对话的结果。
type RunResult struct {
	// Text 是最后一轮的文本回复
	Text string
	// Steps 是消耗的模型回合数
	Steps int
	// Usage 是累计 token 用量
	Usage llm.Usage
	// Compacted 表示本轮是否发生过上下文压缩
	Compacted bool
	// LlmMs 是模型调用累计耗时（统计用）
	LlmMs int64
	// ToolMs 是工具执行累计耗时（统计用）
	ToolMs int64
	// TtftMs 是首 token 延迟累计（统计用）
	TtftMs int64
	// DecodeMs 是解码耗时累计（统计用）
	DecodeMs int64
	// DecodeTokens 是解码阶段产出的 token 数（统计用）。
	//
	// tok/s = DecodeTokens / DecodeMs * 1000，与 DSH 的 sessionStats 同口径。
	DecodeTokens int64
}

// Run 执行一轮对话：把 user 消息追加进 history，循环调用模型直到不再请求工具。
//
// 返回的 history 包含新增的全部消息（assistant / tool），调用方负责持久化。
// 注意返回的 history **不含** system 提示与摘要注入，那些是运行时行为。
func (r *Runner) Run(ctx context.Context, history []llm.Message, userText string, emit func(Event)) (*RunResult, []llm.Message, error) {
	if emit == nil {
		emit = func(Event) {}
	}
	maxSteps := r.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}
	maxOut := r.MaxOutput
	if maxOut <= 0 {
		maxOut = DefaultMaxOutput
	}
	env := &tool.Env{WorkDir: r.WorkDir, MaxOutput: maxOut, SessionID: r.SessionID}

	// 复制历史，避免修改调用方的切片
	msgs := make([]llm.Message, len(history), len(history)+maxSteps*2+2)
	copy(msgs, history)
	if userText != "" {
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: userText})
	}

	// 系统提示放在最前面
	var systemMsg llm.Message
	// 每次调用都重新组装：权限档位可能在 /perm 后变化，
	// 模型必须看到**当前**模式而不是启动时的。
	if sys := r.ComposedSystemPrompt(); sys != "" {
		systemMsg = llm.Message{Role: llm.RoleSystem, Content: sys}
	}

	specs := r.Registry.Specs()
	res := &RunResult{}

	for step := 1; step <= maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return nil, msgs, err
		}
		res.Steps = step

		// 插话：本轮每个模型回合开始前取一次，让模型立刻看到
		if r.Control != nil {
			for _, it := range r.Control.TakeSteerItems() {
				// Placement=steering：落盘后 App 认得这是插话行，不是本轮开头的普通气泡。
				msgs = append(msgs, llm.Message{
					Role:            llm.RoleUser,
					Content:         it.Text,
					ClientMessageID: it.ClientMessageID,
					Placement:       "steering",
				})
				emit(Event{
					Type: "steered", Text: it.Text, Steps: step,
					SteerID: it.ID, SteerClientMessageID: it.ClientMessageID,
				})
			}
		}

		// 组装本次请求：system + 必要时压缩后的历史
		req := make([]llm.Message, 0, len(msgs)+1)
		if systemMsg.Content != "" {
			req = append(req, systemMsg)
		}
		body := msgs
		enableSys := systemMsg.Content != ""
		if r.Compactor != nil && r.Compactor.NeedsCompact(withSystem(systemMsg, msgs, enableSys)) {
			before := CountMessages(withSystem(systemMsg, msgs, enableSys))
			compacted, info, err := r.Compactor.Compact(ctx, withSystem(systemMsg, msgs, enableSys))
			if err != nil {
				// 压缩失败不阻断对话，记录后继续用原历史
				emit(Event{Type: "error", Err: fmt.Errorf("上下文压缩失败，继续使用原历史: %w", err), Steps: step})
			} else {
				// 去掉 system 后再用（system 已在 req 里）
				body = stripSystem(compacted)
				res.Compacted = true
				after := CountMessages(withSystem(systemMsg, body, enableSys))
				emit(Event{Type: "compacted", Note: r.Compactor.CompressionNote(before, after), Steps: step})
				// 落盘摘要：重启后不必重新压缩
				if info != nil && r.OnCompact != nil {
					r.OnCompact(info)
				}
			}
		}
		req = append(req, body...)

		llmStart := time.Now()
		result, err := r.Client.Chat(ctx, llm.ChatRequest{
			Model:    r.Model,
			Messages: req,
			Tools:    specs,
			Stream:   true,
		}, func(e llm.Event) {
			// 思考增量与正文增量分开转发：移动端把 reasoning 折成「思考过程」，
			// 正文才是气泡内容，混在一起会两边都显示错。
			switch e.Kind {
			case "reasoning":
				emit(Event{Type: "reasoning", Text: e.Text, Steps: step})
			case "text":
				emit(Event{Type: "text", Text: e.Text, Steps: step})
			}
		})
		res.LlmMs += time.Since(llmStart).Milliseconds()
		// ★ 必须先判错再解引用 result。
		//
		// 实测踩过（2027-01-01，服务每发一条消息就崩）：原来把
		// `res.TtftMs += result.TtftMs` 等三行写在 `if err != nil` **之前**，
		// 而模型调用失败时 Chat 返回的是 `(nil, err)` —— 于是 nil 解引用，
		// panic 直接把整个进程带死（systemd 5 秒后拉起，用户侧表现为
		// 「发消息卡住、切走再回来才看到结果」）。
		// 额度耗尽、端点不可达、401/429 都会走到这条路径，属于高频故障，
		// 绝不能让它变成进程级崩溃。
		if err != nil {
			emit(Event{Type: "error", Err: err, Steps: step})
			return nil, msgs, err
		}
		if result == nil {
			err = fmt.Errorf("模型返回空结果（没有内容也没有错误）")
			emit(Event{Type: "error", Err: err, Steps: step})
			return nil, msgs, err
		}
		res.TtftMs += result.TtftMs
		res.DecodeMs += result.DecodeMs
		res.DecodeTokens += int64(result.Usage.CompletionTokens)
		addUsage(&res.Usage, result.Usage)

		// 记录模型的这一轮输出（含工具调用）
		asst := llm.Message{
			Role:      llm.RoleAssistant,
			Content:   result.Content,
			ToolCalls: result.ToolCalls,
			// 思考内容随消息持久化，历史回看时渲染成 thinking block
			Reasoning: result.Reasoning,
			// usage 也随消息持久化：移动端状态栏的 tokenUsage 靠它汇总
			Usage: result.Usage,
		}
		msgs = append(msgs, asst)

		if len(result.ToolCalls) == 0 {
			res.Text = result.Content
			if r.Control != nil {
				r.Control.SetPartial(result.Content)
			}
			// ★ 排队消息不在这一轮里消费（对齐 DSH：followup → inbox next-turn）。
			//
			// 以前这里 TakeQueue() 后直接 append 一条 user 消息 + continue，
			// 同一条 turn 里就出现了「assistant → user → assistant」，App 会把它
			// 渲染成回答被用户消息劈成两半，用户气泡还带「已交给 AI」（插话态）。
			// 现在这里直接结束本轮，由 serve.go 的 sendPrompt 在 turn/end 之后
			// 取走队列，用新的 turn 号（turn+1）重新开始。
			// steer 不受影响：仍由上面的 TakeSteer() 注入当前轮的下一个模型步。
			// 与 DSH 同口径：本轮收口时若还有未消费的插话（nextStep 非空），
			// 不要 break —— 继续跑当前轮的下一个模型步把插话吃掉。
			if r.Control != nil && r.Control.HasSteer() {
				continue
			}
			emit(Event{Type: "turn_end", Steps: step})
			return res, msgs, nil
		}

		// 逐个执行工具
		for _, tc := range result.ToolCalls {
			tc := tc
			env.Images = nil // 每次工具调用单独收集图片
			emit(Event{Type: "tool_start", ToolCall: &tc, Steps: step})

			t, ok := r.Registry.Get(tc.Name)
			if !ok {
				msg := fmt.Sprintf("未知工具 %q（可用：%s）", tc.Name, strings.Join(r.Registry.Names(), ", "))
				emit(Event{Type: "tool_end", ToolCall: &tc, ToolResult: msg, Steps: step})
				msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, Name: tc.Name, Content: msg})
				continue
			}

			// 权限闸门
			if r.Gate != nil {
				if err := r.Gate.Check(ctx, t.Name(), t.Risk(), summarize(t.Name(), tc.Arguments)); err != nil {
					emit(Event{Type: "tool_denied", ToolCall: &tc, ToolResult: err.Error(), Steps: step})
					msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: tc.ID, Name: tc.Name, Content: "被权限系统拒绝：" + err.Error()})
					continue
				}
			}

			toolStart := time.Now()
			out, err := r.execTool(ctx, env, tc)
			res.ToolMs += time.Since(toolStart).Milliseconds()
			if err != nil {
				// 工具错误不中止整轮：把错误作为结果回填给模型，让它自己决定怎么补救
				out = "工具执行失败: " + err.Error()
			}
			images := append([]tool.ImageResult(nil), env.Images...)
			emit(Event{Type: "tool_end", ToolCall: &tc, ToolResult: out, ToolImages: images, Steps: step})

			// 图片随工具消息落盘（data URL），历史接口据此把图片挂回助手条目。
			imgURLs := make([]string, 0, len(images))
			for _, im := range images {
				if im.DataURL != "" {
					imgURLs = append(imgURLs, im.DataURL)
				}
			}
			msgs = append(msgs, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Name,
				Content:    out,
				ToolImages: imgURLs,
			})
		}
	}

	err := fmt.Errorf("达到最大回合数 %d，提前结束", maxSteps)
	emit(Event{Type: "error", Err: err, Steps: maxSteps})
	return res, msgs, err
}

// execTool 执行单个工具调用。
func (r *Runner) execTool(ctx context.Context, env *tool.Env, tc llm.ToolCall) (string, error) {
	t, ok := r.Registry.Get(tc.Name)
	if !ok {
		return "", fmt.Errorf("未知工具 %q", tc.Name)
	}
	args := tc.Arguments
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	// 先验一下 JSON，坏参数要立刻报错，不要让工具拿到半截垃圾
	if !json.Valid([]byte(args)) {
		return "", fmt.Errorf("工具 %s 的参数不是合法 JSON: %s", tc.Name, truncateStr(args, 200))
	}

	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	out, err := t.Run(cctx, json.RawMessage(args), env)
	if err != nil {
		return "", fmt.Errorf("工具 %s 失败: %w", tc.Name, err)
	}
	return tool.Truncate(out, env.MaxOutput), nil
}

// ComposedSystemPrompt 组装最终系统提示：基础提示 + 当前运行模式。
//
// 单独成方法是为了让 /perm 之后的切换立刻生效——每次 Run 都重新组装，
// 而不是在构造 Runner 时固化。
func (r *Runner) ComposedSystemPrompt() string {
	if r.SystemPrompt == "" {
		return ""
	}
	return BuildSystemPrompt(r.SystemPrompt, r.Mode())
}

// Mode 返回当前运行模式信息。
func (r *Runner) Mode() ModeInfo {
	info := ModeInfo{
		WorkDir: r.WorkDir,
		Model:   r.Model,
		Depth:   r.Depth,
		Tools:   ToolNames(r.Registry),
	}
	if r.Gate != nil {
		info.Level = r.Gate.Level
	} else {
		info.Level = perm.Full
	}
	return info
}

// summarize 为权限审批生成人话摘要。
func summarize(toolName, args string) string {
	var a struct {
		Command string `json:"command"`
		Path    string `json:"path"`
		Pattern string `json:"pattern"`
		Task    string `json:"task"`
	}
	_ = json.Unmarshal([]byte(args), &a)
	switch toolName {
	case "shell":
		if a.Command != "" {
			return "命令: " + truncateStr(a.Command, 120)
		}
	case "task":
		if a.Task != "" {
			return "子任务: " + truncateStr(a.Task, 120)
		}
	}
	if a.Path != "" {
		return "路径: " + a.Path
	}
	if a.Pattern != "" {
		return "模式: " + a.Pattern
	}
	return truncateStr(args, 120)
}

// withSystem 把 system 提示拼到最前面（若启用）。
func withSystem(sys llm.Message, msgs []llm.Message, enabled bool) []llm.Message {
	if !enabled {
		return msgs
	}
	out := make([]llm.Message, 0, len(msgs)+1)
	out = append(out, sys)
	return append(out, msgs...)
}

// stripSystem 去掉最前面的 system 消息。
func stripSystem(msgs []llm.Message) []llm.Message {
	if len(msgs) > 0 && msgs[0].Role == llm.RoleSystem {
		return msgs[1:]
	}
	return msgs
}

func addUsage(dst *llm.Usage, src llm.Usage) {
	dst.PromptTokens += src.PromptTokens
	dst.CompletionTokens += src.CompletionTokens
	dst.TotalTokens += src.TotalTokens
}

// DefaultSystemPrompt 是默认系统提示。
const DefaultSystemPrompt = `你是 kite-agent，一个运行在用户机器上的编程助手。

## 与环境的关系

你的工作目录由运行时给出；它和 git 仓库根、项目根都不一定是同一个路径。
不要从路径推断工作目录，用 ` + "`pwd`" + ` 确认。当前环境是容器内，
宿主机路径与容器路径的映射由运行时上下文给出，不要自己猜。

## 怎么做事

- 先用工具了解情况，再下结论；不要凭猜测回答，也不要凭记忆断言某个文件长什么样。
- 读文件用 read，找文件用 glob，搜内容用 grep，看目录用 list。这四样能解决大部分「先看清再动手」。
- 改单个位置用 edit；**一次要动多个文件或一个文件的多处**，用 apply_patch——
  它会在全部 hunk 校验通过后才落盘，不会出现「改了一半」的中间状态。
- 执行命令前想清楚后果。破坏性操作（删除、覆盖、迁移数据）要先列清单并说明，
  不要直接把命令跑下去。
- 工具返回的错误是信息，不是失败。读错误内容，判断是参数问题、环境问题还是
  代码问题，换方法再试；同一个错误连续三次说明思路不对，退一步重新定位。
- 命令的输出会被截断到尾部；需要完整输出时去读它报出的落盘路径。

## 怎么组织长任务

- 需要多步骤完成时，用 todo_write 把计划写进任务清单，每完成一步就更新状态。
- 遇到与当前任务无关的大块调研，用 task 派子代理，避免把噪音留在主对话里。
- 上下文快用完时，先把关键结论写进项目的 docs/，再考虑开新会话。

## 怎么回答

- 回答用中文，简洁直接；代码用 markdown 代码块。
- 先说结论，再给依据。改动类回答要说明「改了什么、为什么、怎么验证的、已知限制」。
- 不确定就说不确定，不要把推测写成事实。
- 引用文件时给出路径；引用命令时给出实际跑过的命令。`
