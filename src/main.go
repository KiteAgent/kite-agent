// Command kite-agent 是一个轻量 agent harness。
//
// 能力：对话、工具调用、三档权限、模型切换、子代理、任务清单、上下文压缩、
// JSONL 会话持久化与恢复。AI-HUB 协议层见 internal/aihub。
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kite-agent/internal/agent"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
	"kite-agent/internal/plugin"
	"kite-agent/internal/session"
	"kite-agent/internal/tool"
)

// version 由构建脚本通过 -ldflags 注入。
var version = "dev"

// app 是一轮运行的上下文。
type app struct {
	cfg     *config.Config
	store   *session.Store
	sess    *session.Session
	gate    *perm.Gate
	todos   *agent.TodoStore
	toolReg *tool.Registry
	runner  *agent.Runner
	plugins *plugin.Manager
	titles  *agent.TitleGenerator
	// 累计统计（跨回合）
	steps    int
	prompt   int
	complete int
	cached   int
	reason   int
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	// 子命令：serve（常驻 AI-HUB 宿主）
	if len(args) > 0 && args[0] == "serve" {
		return runServe(args[1:])
	}
	// 子命令：cli（显式进入交互模式）
	if len(args) > 0 && args[0] == "cli" {
		return run(args[1:])
	}
	// 默认模式就是 AI-HUB 宿主：无参数时直接起服务。
	// 这是"移动端优先"的取舍——手机 App 是主入口，终端只是调试用。
	if isServeInvocation(args) {
		return runServe(args)
	}
	fs := flag.NewFlagSet("kite-agent", flag.ContinueOnError)
	showVersion := fs.Bool("version", false, "打印版本")
	fs.Usage = usage

	prompt := fs.String("p", "", "要发送的内容（给定时为单轮模式）")
	model := fs.String("model", "", "覆盖模型 id")
	provider := fs.String("provider", "", "覆盖 provider")
	workDir := fs.String("workdir", "", "工具工作目录")
	sessionID := fs.String("session", "", "恢复/指定会话 id")
	newSession := fs.Bool("new", false, "总是新建会话")
	listSessions := fs.Bool("sessions", false, "列出会话并退出")
	deleteIDs := fs.String("delete", "", "删除会话（逗号分隔多个 id）")
	searchQ := fs.String("search", "", "搜索会话（标题与内容）")
	archiveIDs := fs.String("archive", "", "归档会话（逗号分隔多个 id）")
	unarchiveIDs := fs.String("unarchive", "", "取消归档会话（逗号分隔多个 id）")
	listAll := fs.Bool("all", false, "列出会话时包含已归档的")
	forkSpec := fs.String("fork", "", "从会话分叉：<源id>[:消息序号]，省略序号表示全部")
	pinIDs := fs.String("pin", "", "置顶会话（逗号分隔多个 id）")
	unpinIDs := fs.String("unpin", "", "取消置顶会话（逗号分隔多个 id）")
	cfgPath := fs.String("config", "", "配置文件路径")
	systemFile := fs.String("system", "", "系统提示文件路径")
	permFlag := fs.String("perm", "", "权限档位：view / workspace / full")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Printf("kite-agent %s\n", version)
		return nil
	}

	projectDir, err := findProjectDir()
	if err != nil {
		return err
	}
	cfg, err := loadStartupConfig(*cfgPath, projectDir)
	if err != nil {
		return err
	}
	if *provider != "" {
		if err := cfg.UseProvider(*provider); err != nil {
			return err
		}
	}
	if *model != "" {
		if err := cfg.UseModel(*model); err != nil {
			return err
		}
	}
	if *workDir != "" {
		cfg.WorkDir = *workDir
	}
	if *systemFile != "" {
		cfg.SystemPromptFile = *systemFile
	}
	if *permFlag != "" {
		cfg.Permission = *permFlag
	}

	store, err := session.NewStore(cfg.SessionDir)
	if err != nil {
		return err
	}

	if *listSessions {
		return listSessionsCmd(store, *listAll)
	}
	if *deleteIDs != "" {
		return deleteCmd(store, *deleteIDs, true)
	}
	if *searchQ != "" {
		return searchCmd(store, *searchQ, *listAll)
	}
	if *archiveIDs != "" {
		return archiveCmd(store, *archiveIDs, true)
	}
	if *unarchiveIDs != "" {
		return archiveCmd(store, *unarchiveIDs, false)
	}
	if *forkSpec != "" {
		return forkCmd(store, *forkSpec)
	}
	if *pinIDs != "" {
		return pinCmd(store, *pinIDs, true)
	}
	if *unpinIDs != "" {
		return pinCmd(store, *unpinIDs, false)
	}

	// 打开或新建会话
	var sess *session.Session
	if *sessionID != "" && !*newSession {
		sess, err = store.Open(*sessionID)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "↻ 恢复会话 %s（%d 条历史）\n", sess.Meta.ID, len(sess.Messages))
	} else {
		id := session.NewID()
		if *sessionID != "" {
			id = *sessionID
		}
		sess, err = store.Create(id, cfg.Model, cfg.WorkDir)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "● 新会话 %s\n", sess.Meta.ID)
	}
	defer sess.Close()

	// 会话里记的模型优先（恢复会话时沿用当时的模型）
	if sess.Meta.Model != "" && *model == "" {
		cfg.Model = sess.Meta.Model
	}

	if err := cfg.CheckReady(); err != nil {
		return err
	}
	a, err := newApp(cfg, store, sess, *permFlag)
	if err != nil {
		return err
	}

	if *prompt != "" {
		a.showBanner()
		return a.turn(*prompt)
	}
	return a.repl()
}

// newApp 装配 agent。
func newApp(cfg *config.Config, store *session.Store, sess *session.Session, permFlag string) (*app, error) {
	level, err := perm.ParseLevel(cfg.Permission)
	if err != nil {
		return nil, err
	}
	gate := perm.New(level)
	// CLI 审批：直接问用户
	gate.Approver = func(ctx context.Context, req perm.Request) (bool, error) {
		fmt.Fprintf(os.Stderr, "\n【审批】%s → %s\n  档位「%s」，是否允许？[y/N] ", req.Tool, req.Summary, req.Level)
		var ans string
		if _, err := fmt.Fscanln(os.Stdin, &ans); err != nil {
			return false, nil
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		return ans == "y" || ans == "yes", nil
	}

	todos := agent.NewTodoStore()
	reg := tool.NewRegistry()
	reg.RegisterBuiltins()

	a := &app{cfg: cfg, store: store, sess: sess, gate: gate, todos: todos, toolReg: reg}

	// 按深度决定是否允许派子代理
	if cfg.MaxSubagentDepth > 0 {
		reg.Register(&agent.SubagentTool{
			NewChild: func(depth int) *agent.Runner {
				return a.newRunner(depth)
			},
			Depth:    0,
			MaxDepth: cfg.MaxSubagentDepth,
		})
	}
	reg.Register(&agent.TodoWriteTool{Store: todos})
	reg.Register(&agent.TodoReadTool{Store: todos})

	// 外部插件：不重新编译主二进制即可增加工具
	specs := make([]plugin.Spec, 0, len(cfg.Plugins))
	for _, p := range cfg.Plugins {
		specs = append(specs, plugin.Spec{Name: p.Name, Command: p.Command, Args: p.Args, Risk: p.Risk})
	}
	pm := plugin.Load(context.Background(), specs, reg)
	for _, err := range pm.Failures {
		fmt.Fprintf(os.Stderr, "⚠ 插件加载失败：%v\n", err)
	}
	a.plugins = pm

	a.runner = a.newRunner(0)
	a.runner.OnCompact = func(info *agent.CompactInfo) {
		if err := sess.WriteCompact(session.CompactRecord{
			Summary:      info.Summary,
			Cut:          info.Cut,
			TokensBefore: info.TokensBefore,
			TokensAfter:  info.TokensAfter,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "（摘要落盘失败：%v）\n", err)
		}
	}
	a.titles = agent.NewTitleGenerator(llm.New(cfg.BaseURL, cfg.APIKey), cfg.Model, 24, 6)
	return a, nil
}

// newRunner 构造指定深度的 Runner。
func (a *app) newRunner(depth int) *agent.Runner {
	client := llm.New(a.cfg.BaseURL, a.cfg.APIKey)
	// 重试提示直接打到 stderr，不打断流式输出
	client.OnRetry = func(attempt int, err error, delay time.Duration) {
		fmt.Fprintf(os.Stderr, "\n⚠ 请求失败，%v 后重试（第 %d 次）：%v\n", delay.Round(time.Millisecond), attempt, err)
	}

	sysPrompt := agent.DefaultSystemPrompt
	if custom, err := a.cfg.LoadSystemPrompt(); err == nil && custom != "" {
		sysPrompt = custom
	}
	r := &agent.Runner{
		Client:       client,
		Registry:     a.toolReg,
		Model:        a.cfg.Model,
		SystemPrompt: sysPrompt,
		MaxSteps:     a.cfg.MaxSteps,
		WorkDir:      a.cfg.WorkDir,
		MaxOutput:    a.cfg.MaxOutput,
		Gate:         a.gate,
		Todos:        a.todos,
		Compactor:    agent.NewCompactor(llm.New(a.cfg.BaseURL, a.cfg.APIKey), a.cfg.Model, a.cfg.ContextWindow(), a.cfg.CompactionKeepLast),
		// 摘要模型复用同一个端点
		Depth:          depth,
		MaxDepth:       a.cfg.MaxSubagentDepth,
		EnableSubagent: depth < a.cfg.MaxSubagentDepth,
	}
	return r
}

// budget 计算当前上下文预算快照。
//
// Used 用估算值（不调用分词器），与手机端 ContextMeter 同源。
func (a *app) budget() agent.Budget {
	used := agent.CountMessages(a.sess.Messages)
	if sys := a.runner.ComposedSystemPrompt(); sys != "" {
		used += agent.EstimateTokens(sys)
	}
	return agent.Budget{
		Window:                a.cfg.ContextWindow(),
		Used:                  used,
		TurnCount:             a.sess.Meta.Turns,
		StepCount:             a.steps,
		TotalPromptTokens:     a.prompt,
		TotalCompletionTokens: a.complete,
		TotalCachedTokens:     a.cached,
	}
}

func (a *app) showBanner() {
	fmt.Fprintf(os.Stderr, "▶ 模型 %s | 端点 %s\n", a.cfg.Model, a.cfg.BaseURL)
	fmt.Fprintf(os.Stderr, "▶ 权限 %s | 工作目录 %s | 工具 %d 个\n",
		a.gate.Level, a.cfg.WorkDir, len(a.toolReg.Names()))
	if b := a.budget(); b.Window > 0 {
		fmt.Fprintf(os.Stderr, "▶ 上下文 %s %s\n", b.Bar(), b.UsedText())
	}
	fmt.Fprintln(os.Stderr)
}

// turn 跑一轮对话并持久化。
func (a *app) turn(text string) error {
	res, messages, err := a.runner.Run(context.Background(), a.sess.Messages, text, printEvent(os.Stdout))
	if perr := persistNew(a.sess, messages); perr != nil {
		return perr
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "\n—— %d 回合，%d prompt / %d completion tokens\n",
		res.Steps, res.Usage.PromptTokens, res.Usage.CompletionTokens)

	// 累加统计
	a.steps += res.Steps
	a.prompt += res.Usage.PromptTokens
	a.complete += res.Usage.CompletionTokens
	a.cached += res.Usage.CachedTokens()
	a.reason += res.Usage.ReasoningTokens()

	// 轮数用于标题刷新节奏，也显示在会话列表里
	_ = a.sess.SetTurns(a.sess.Meta.Turns + 1)
	a.maybeUpdateTitle()
	return nil
}

// maybeUpdateTitle 按需生成/刷新会话标题。
//
// 首轮必生成；之后按 RefreshEvery 轮刷新，让标题跟着话题走。
// 生成失败不影响对话，只记一条警告。
func (a *app) maybeUpdateTitle() {
	if a.titles == nil {
		return
	}
	turns := len(a.sess.Messages) / 2
	if !a.titles.NeedsGenerate(a.sess.Meta.Title != "", turns) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	title, err := a.titles.Generate(ctx, a.sess.Messages)
	if err != nil {
		fmt.Fprintf(os.Stderr, "（标题生成失败：%v）\n", err)
		return
	}
	if err := a.sess.SetTitle(title); err != nil {
		fmt.Fprintf(os.Stderr, "（标题保存失败：%v）\n", err)
		return
	}
	if title != "" {
		fmt.Fprintf(os.Stderr, "【标题】%s\n", title)
	}
}

// repl 是交互模式。
func (a *app) repl() error {
	a.showBanner()
	fmt.Fprintln(os.Stderr, "  斜杠命令：/model /provider /perm /todos /compact /status /exit")
	fmt.Fprintln(os.Stderr)
	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Fprint(os.Stderr, "你> ")
		line, err := reader.ReadString('\n')
		if err != nil {
			fmt.Fprintln(os.Stderr)
			return nil
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			done, err := a.command(line)
			if err != nil {
				fmt.Fprintf(os.Stderr, "错误: %v\n\n", err)
				continue
			}
			if done {
				return nil
			}
			continue
		}
		if err := a.turn(line); err != nil {
			fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		}
		fmt.Fprintln(os.Stderr)
	}
}

// command 处理斜杠命令。返回 true 表示退出。
func (a *app) command(line string) (bool, error) {
	parts := strings.Fields(line)
	cmd := parts[0]
	arg := ""
	if len(parts) > 1 {
		arg = strings.Join(parts[1:], " ")
	}
	switch cmd {
	case "/exit", "/quit":
		return true, nil

	case "/model":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "当前模型：%s（provider %s）\n", a.cfg.Model, a.cfg.Active)
			return false, nil
		}
		if err := a.cfg.UseModel(arg); err != nil {
			return false, err
		}
		a.runner.Model = a.cfg.Model
		_ = a.sess.SetModel(arg)
		fmt.Fprintf(os.Stderr, "已切换模型：%s\n", arg)
		return false, nil

	case "/provider":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "当前 provider：%s（%s）\n可用：%s\n",
				a.cfg.Active, a.cfg.BaseURL, strings.Join(a.cfg.ProviderNames(), ", "))
			return false, nil
		}
		if err := a.cfg.UseProvider(arg); err != nil {
			return false, err
		}
		a.runner.Model = a.cfg.Model
		a.runner.Client = llm.New(a.cfg.BaseURL, a.cfg.APIKey)
		fmt.Fprintf(os.Stderr, "已切换 provider：%s → %s / %s\n", arg, a.cfg.BaseURL, a.cfg.Model)
		return false, nil

	case "/perm":
		if arg == "" {
			fmt.Fprintf(os.Stderr, "当前权限：%s\n可选：view（仅可查看）/ workspace（工作区内修改）/ full（完全权限）\n", a.gate.Level)
			return false, nil
		}
		level, err := perm.ParseLevel(arg)
		if err != nil {
			return false, err
		}
		a.gate.Level = level
		fmt.Fprintf(os.Stderr, "已切换权限：%s\n", level)
		return false, nil

	case "/todos":
		items := a.todos.List()
		if len(items) == 0 {
			fmt.Fprintln(os.Stderr, "(任务清单为空)")
			return false, nil
		}
		for i, it := range items {
			mark := " "
			switch it.Status {
			case "done":
				mark = "✓"
			case "in_progress":
				mark = "▶"
			}
			fmt.Fprintf(os.Stderr, " %s %d. %s\n", mark, i+1, it.Content)
		}
		fmt.Fprintf(os.Stderr, "（%s）\n", a.todos.Summary())
		return false, nil

	case "/compact":
		before := agent.CountMessages(a.sess.Messages)
		out, info, err := a.runner.Compactor.Compact(context.Background(), a.sess.Messages)
		if err != nil {
			return false, err
		}
		if info == nil {
			fmt.Fprintln(os.Stderr, "消息太少，无需压缩")
			return false, nil
		}
		after := agent.CountMessages(out)
		fmt.Fprintf(os.Stderr, "%s\n", a.runner.Compactor.CompressionNote(before, after))
		// 落盘：重启后不用重新压缩
		if err := a.sess.WriteCompact(session.CompactRecord{
			Summary:      info.Summary,
			Cut:          info.Cut,
			TokensBefore: info.TokensBefore,
			TokensAfter:  info.TokensAfter,
		}); err != nil {
			return false, err
		}
		fmt.Fprintln(os.Stderr, "摘要已写入会话文件（重启后直接复用）")
		return false, nil

	case "/title":
		if arg != "" {
			if err := a.sess.SetTitle(arg); err != nil {
				return false, err
			}
			fmt.Fprintf(os.Stderr, "已设置标题：%s\n", arg)
			return false, nil
		}
		a.maybeUpdateTitle()
		fmt.Fprintf(os.Stderr, "当前标题：%s\n", a.sess.Meta.Title)
		return false, nil

	case "/plugins":
		if a.plugins == nil || len(a.plugins.Procs()) == 0 {
			fmt.Fprintln(os.Stderr, "(没有已加载的外部插件)")
			return false, nil
		}
		for _, p := range a.plugins.Procs() {
			fmt.Fprintf(os.Stderr, "  %-16s %-16s 工具 %d 个（%s %s）\n",
				p.Name, p.Info.Name, len(p.Tools), p.Info.Version, p.Command)
		}
		return false, nil

	case "/budget", "/ctx":
		for _, line := range a.budget().DetailLines() {
			fmt.Fprintf(os.Stderr, "%s\n", line)
		}
		return false, nil

	case "/search":
		if arg == "" {
			return false, fmt.Errorf("用法：/search <关键词>")
		}
		return false, searchCmd(a.store, arg, false)

	case "/fork":
		if arg == "" {
			return false, fmt.Errorf("用法：/fork [消息序号]，省略表示复制到当前全部消息")
		}
		upTo := 0
		if _, err := fmt.Sscanf(arg, "%d", &upTo); err != nil {
			return false, fmt.Errorf("消息序号必须是整数：%v", err)
		}
		child, err := a.store.Fork(a.sess.Meta.ID, upTo, "")
		if err != nil {
			return false, err
		}
		child.Close()
		fmt.Fprintf(os.Stderr, "已分叉：%s（复制 %d 条消息）\n", child.Meta.ID, child.Meta.ForkedFromMessage)
		fmt.Fprintf(os.Stderr, "用 -session %s 继续\n", child.Meta.ID)
		return false, nil

	case "/archive":
		if arg == "" {
			return false, fmt.Errorf("用法：/archive <会话id>")
		}
		return false, archiveCmd(a.store, arg, true)

	case "/unarchive":
		if arg == "" {
			return false, fmt.Errorf("用法：/unarchive <会话id>")
		}
		return false, archiveCmd(a.store, arg, false)

	case "/pin":
		if arg == "" {
			return false, fmt.Errorf("用法：/pin <会话id>")
		}
		return false, pinCmd(a.store, arg, true)

	case "/unpin":
		if arg == "" {
			return false, fmt.Errorf("用法：/unpin <会话id>")
		}
		return false, pinCmd(a.store, arg, false)

	case "/delete":
		if arg == "" {
			return false, fmt.Errorf("用法：/delete <会话id>，可逗号分隔多个")
		}
		if err := deleteCmd(a.store, arg, true); err != nil {
			return false, err
		}
		return false, nil

	case "/status":
		fmt.Fprintf(os.Stderr, "模型    %s\n", a.cfg.Model)
		fmt.Fprintf(os.Stderr, "provider %s → %s\n", a.cfg.Active, a.cfg.BaseURL)
		fmt.Fprintf(os.Stderr, "权限    %s\n", a.gate.Level)
		fmt.Fprintf(os.Stderr, "会话    %s（%d 条消息）\n", a.sess.Meta.ID, len(a.sess.Messages))
		for _, line := range a.budget().DetailLines() {
			fmt.Fprintf(os.Stderr, "  %s\n", line)
		}
		fmt.Fprintf(os.Stderr, "状态行  %s\n", a.budget().StatusLine())
		fmt.Fprintf(os.Stderr, "工作区  %s\n", a.cfg.WorkDir)
		fmt.Fprintf(os.Stderr, "工具    %d 个：%s\n", len(a.toolReg.Names()), strings.Join(a.toolReg.Names(), ", "))
		return false, nil

	case "/help", "/?":
		usage()
		return false, nil
	}
	return false, fmt.Errorf("未知命令 %s", cmd)
}

// persistNew 把 runner 返回的历史里、会话尚缺的部分追加落盘。
func persistNew(sess *session.Session, messages []llm.Message) error {
	have := len(sess.Messages)
	offset := 0
	if len(messages) > 0 && messages[0].Role == llm.RoleSystem {
		offset = 1
	}
	body := messages[offset:]
	if len(body) < have {
		return nil
	}
	for _, m := range body[have:] {
		if err := sess.Append(m); err != nil {
			return err
		}
	}
	return nil
}

func listSessionsCmd(store *session.Store, includeArchived bool) error {
	ids, err := store.ListWith(session.StoreListOptions{IncludeArchived: includeArchived})
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		fmt.Println("(没有会话)")
		return nil
	}
	for _, id := range ids {
		s, err := store.Open(id)
		if err != nil {
			fmt.Printf("  %-30s (无法读取)\n", id)
			continue
		}
		title := s.Meta.Title
		if title == "" {
			title = "(无标题)"
		}
		title = padRunes(title, 24)
		mark := "  "
		if s.Meta.Pinned {
			mark = "📌"
		} else if s.Meta.Archived {
			mark = "📦"
		} else if s.Meta.ForkedFrom != "" {
			mark = "⑂"
		}
		fmt.Printf("  %s %-26s %s %-10s %s  %d 轮\n",
			mark, id, title, s.Meta.Model, s.Meta.CreatedAt.Format("01-02 15:04"), s.Meta.Turns)
	}
	return nil
}

// padRunes 把字符串截断/补齐到 n 个 rune 宽度（按 rune 数，不按显示宽度）。
func padRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s + strings.Repeat(" ", n-len(r))
}

// searchCmd 搜索会话。
func searchCmd(store *session.Store, query string, includeArchived bool) error {
	results, err := store.Search(query, session.SearchOptions{
		IncludeArchived: includeArchived,
		Limit:           20,
	})
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Printf("没有匹配 %q 的会话\n", query)
		return nil
	}
	fmt.Printf("匹配 %q 的会话 %d 个：\n\n", query, len(results))
	for _, r := range results {
		title := r.Title
		if title == "" {
			title = "(无标题)"
		}
		mark := ""
		if r.Archived {
			mark = " [已归档]"
		}
		fmt.Printf("  %s%s\n", r.ID, mark)
		fmt.Printf("    %s\n", title)
		fmt.Printf("    %s：%s\n\n", r.Field, r.Snippet)
	}
	return nil
}

// archiveCmd 归档或取消归档。
func archiveCmd(store *session.Store, commaList string, archived bool) error {
	ids := strings.Split(commaList, ",")
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		s, err := store.Open(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  %s：%v\n", id, err)
			continue
		}
		if err := s.SetArchived(archived); err != nil {
			fmt.Fprintf(os.Stderr, "  %s：%v\n", id, err)
			continue
		}
		s.Close()
		if archived {
			fmt.Fprintf(os.Stderr, "已归档 %s\n", id)
		} else {
			fmt.Fprintf(os.Stderr, "已取消归档 %s\n", id)
		}
	}
	return nil
}

// printEvent 把 agent 事件渲染到终端。
func printEvent(w *os.File) func(agent.Event) {
	return func(e agent.Event) {
		switch e.Type {
		case "text":
			fmt.Fprint(w, e.Text)
		case "tool_start":
			fmt.Fprintf(os.Stderr, "\n⚙ %s", e.ToolCall.Name)
		case "tool_end":
			firstLine := e.ToolResult
			if i := strings.IndexByte(firstLine, '\n'); i >= 0 {
				firstLine = firstLine[:i]
			}
			if len(firstLine) > 100 {
				firstLine = firstLine[:100] + "…"
			}
			fmt.Fprintf(os.Stderr, " → %s\n", firstLine)
		case "tool_denied":
			fmt.Fprintf(os.Stderr, "\n⛔ 被拒绝：%s\n", e.ToolResult)
		case "compacted":
			fmt.Fprintf(os.Stderr, "\n⟳ %s\n", e.Note)
		case "error":
			fmt.Fprintf(os.Stderr, "\n[错误] %v\n", e.Err)
		}
	}
}

// findProjectDir 找到项目根（含 go.mod 的上级或当前目录）。
func findProjectDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := wd
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			parent := filepath.Dir(dir)
			if _, err := os.Stat(filepath.Join(parent, "README.md")); err == nil {
				return parent, nil
			}
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return wd, nil
}

func usage() {
	fmt.Fprint(os.Stderr, `kite-agent —— 轻量 agent harness

用法：
  kite-agent -p "要问的问题"              跑一轮然后退出
  kite-agent                              进入交互模式
  kite-agent -session <id> -p "继续问"     恢复会话
  kite-agent -sessions                    列出会话

常用参数：
  -provider <name>   覆盖 provider
  -model <id>        覆盖模型
  -perm <档>         权限：view / workspace / full
  -workdir <dir>     工具工作目录
  -new               强制新建会话（忽略 -session）
  -config <path>     配置文件路径
  -system <path>     自定义系统提示文件
  -version           打印版本

会话管理：
  -search <词>        搜索会话（标题与内容）
  -archive <id>       归档会话（可逗号分隔多个）
  -unarchive <id>     取消归档
  -pin <id>           置顶会话（可逗号分隔多个）
  -unpin <id>         取消置顶
  -all                列出会话时包含已归档的

交互模式斜杠命令：
  /model [id]        查看/切换模型
  /provider [name]   查看/切换 provider
  /perm [档]         查看/切换权限档位
  /todos             查看任务清单
  /compact           手动压缩上下文
  /status            查看运行状态
  /budget, /ctx      查看上下文预算
  /search <词>       搜索会话
  /archive <id>      归档会话
  /unarchive <id>    取消归档
  /pin <id>          置顶会话
  /unpin <id>        取消置顶
  /title [文本]      查看/设置会话标题
  /plugins           查看已加载的外部插件
  /delete <id>       删除会话

环境变量：
  OPENAI_API_KEY     provider openai 的密钥
  KITE_PROVIDER      覆盖 provider
  KITE_MODEL         覆盖模型
  KITE_WORKDIR       覆盖工作目录
`)
}

// deleteCmd 删除会话。commaList 是逗号分隔的 id。
// confirm 为 true 时逐个确认（CLI 用）；为 false 直接删（自动化用）。
func deleteCmd(store *session.Store, commaList string, confirm bool) error {
	ids := strings.Split(commaList, ",")
	var cleaned []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" {
			cleaned = append(cleaned, id)
		}
	}
	if len(cleaned) == 0 {
		return fmt.Errorf("没有给出会话 id")
	}

	if confirm {
		fmt.Fprintf(os.Stderr, "即将删除 %d 个会话：\n", len(cleaned))
		for _, id := range cleaned {
			s, err := store.Open(id)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  - %s（不存在或无法读取）\n", id)
				continue
			}
			title := s.Meta.Title
			if title == "" {
				title = "(无标题)"
			}
			fmt.Fprintf(os.Stderr, "  - %s  %s  （%d 条消息）\n", id, title, len(s.Messages))
		}
		fmt.Fprint(os.Stderr, "删除后不可恢复。确认？[y/N] ")
		var ans string
		if _, err := fmt.Fscanln(os.Stdin, &ans); err != nil {
			return nil
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans != "y" && ans != "yes" {
			fmt.Fprintln(os.Stderr, "已取消")
			return nil
		}
	}

	deleted, err := store.DeleteMany(cleaned)
	for _, id := range deleted {
		fmt.Fprintf(os.Stderr, "已删除 %s\n", id)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "共删除 %d 个会话\n", len(deleted))
	return nil
}

// forkCmd 处理 -fork <源id>[:序号]。
func forkCmd(store *session.Store, spec string) error {
	id := spec
	upTo := 0
	if i := strings.LastIndex(spec, ":"); i > 0 {
		id = spec[:i]
		if _, err := fmt.Sscanf(spec[i+1:], "%d", &upTo); err != nil {
			return fmt.Errorf("消息序号必须是整数：%v", err)
		}
	}
	child, err := store.Fork(id, upTo, "")
	if err != nil {
		return err
	}
	defer child.Close()
	fmt.Printf("新会话：%s\n", child.Meta.ID)
	fmt.Printf("来源：%s（复制 %d 条消息）\n", child.Meta.ForkedFrom, child.Meta.ForkedFromMessage)
	return nil
}

// pinCmd 置顶 / 取消置顶。
func pinCmd(store *session.Store, commaList string, pinned bool) error {
	for _, id := range strings.Split(commaList, ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		sess, err := store.Open(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  %s：%v\n", id, err)
			continue
		}
		if err := sess.SetPinned(pinned); err != nil {
			fmt.Fprintf(os.Stderr, "  %s：%v\n", id, err)
			sess.Close()
			continue
		}
		sess.Close()
		if pinned {
			fmt.Fprintf(os.Stderr, "已置顶 %s\n", id)
		} else {
			fmt.Fprintf(os.Stderr, "已取消置顶 %s\n", id)
		}
	}
	return nil
}

// isServeInvocation 判断这次调用是否应该起 serve 模式。
//
// 规则：
//   - 没有参数 → serve（默认模式）
//   - 只有 serve 相关参数（-addr/-data/-instance/-pairing）→ serve
//   - 出现 -p / -session / -sessions 等 CLI 专有参数 → 交互式 CLI
func isServeInvocation(args []string) bool {
	if len(args) == 0 {
		return true
	}
	serveFlags := map[string]bool{
		"-addr": true, "-data": true, "-instance": true, "-pairing": true,
	}
	cliFlags := map[string]bool{
		"-p": true, "-session": true, "-sessions": true, "-new": true,
		"-search": true, "-delete": true, "-archive": true, "-unarchive": true,
		"-pin": true, "-unpin": true, "-fork": true, "-all": true,
		"-version": true, "-workdir": true, "-system": true,
	}
	for _, a := range args {
		name := a
		if i := strings.IndexByte(a, '='); i > 0 {
			name = a[:i]
		}
		if !strings.HasPrefix(name, "-") {
			continue // 位置参数（serve 不需要，忽略）
		}
		if cliFlags[name] {
			return false
		}
		if !serveFlags[name] {
			// 未知参数交给 flag 解析去报错
			return false
		}
	}
	return true
}
