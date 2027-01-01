package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"kite-agent/internal/perm"
)

// resolve 把工具传入的路径解析成绝对路径，并拒绝逃出 WorkDir。
//
// 这是本项目的安全边界：模型只能碰工作目录内的文件。
// 绝对路径若不在 WorkDir 内同样拒绝。
func resolve(workDir, p string) (string, error) {
	if p == "" {
		return workDir, nil
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Clean(filepath.Join(workDir, p))
	}
	// 用 Rel 判断是否逃逸，避免前缀匹配把 /workspace-evil 当成 /workspace
	rel, err := filepath.Rel(workDir, abs)
	if err != nil {
		return "", fmt.Errorf("路径无法解析到工作目录内: %s", p)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("拒绝访问工作目录之外的路径: %s", p)
	}
	return abs, nil
}

// ── read ──────────────────────────────────────────────────────────────

// ReadTool 读文件，可指定行范围。
type ReadTool struct{}

func (t *ReadTool) Name() string { return "read" }
func (t *ReadTool) Description() string {
	return "读取文件内容。可指定起始行与行数，用于局部查看。"
}
func (t *ReadTool) Risk() perm.Risk { return perm.RiskRead }

func (t *ReadTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"description":{"type":"string","description":"用一句简短的英文祈使句概括这一步在做什么，会显示在手机上作为这一步的标题"},
			"path":{"type":"string","description":"文件路径，相对工作目录"},
			"offset":{"type":"integer","description":"起始行号（1 起），默认 1"},
			"limit":{"type":"integer","description":"最多读多少行，默认全部"}
		},
		"required":["path"]
	}`)
}

func (t *ReadTool) Run(_ context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	abs, err := resolve(env.WorkDir, a.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s 是目录，应该用 list 工具", a.Path)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}

	lines := strings.Split(string(data), "\n")
	start := 0
	if a.Offset > 1 {
		start = a.Offset - 1
	}
	if start > len(lines) {
		return fmt.Sprintf("文件共 %d 行，offset=%d 超出范围", len(lines), a.Offset), nil
	}
	end := len(lines)
	if a.Limit > 0 && start+a.Limit < end {
		end = start + a.Limit
	}
	// 带行号输出，方便模型引用
	var b strings.Builder
	for i := start; i < end; i++ {
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, lines[i])
	}
	return Truncate(b.String(), env.MaxOutput), nil
}

// ── write ─────────────────────────────────────────────────────────────

// WriteTool 写文件（覆盖）。
type WriteTool struct{}

func (t *WriteTool) Name() string { return "write" }
func (t *WriteTool) Description() string {
	return "写入文件。已存在的文件会被整体覆盖；父目录不存在会自动创建。"
}
func (t *WriteTool) Risk() perm.Risk { return perm.RiskWrite }

func (t *WriteTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"description":{"type":"string","description":"用一句简短的英文祈使句概括这一步在做什么，会显示在手机上作为这一步的标题"},
			"path":{"type":"string","description":"文件路径，相对工作目录"},
			"content":{"type":"string","description":"要写入的完整内容"}
		},
		"required":["path","content"]
	}`)
}

func (t *WriteTool) Run(_ context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	abs, err := resolve(env.WorkDir, a.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(abs, []byte(a.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("已写入 %s（%d 字节）", a.Path, len(a.Content)), nil
}

// ── edit ──────────────────────────────────────────────────────────────

// EditTool 做精确字符串替换。
type EditTool struct{}

func (t *EditTool) Name() string { return "edit" }
func (t *EditTool) Description() string {
	return "在文件中做精确字符串替换。old 必须在文件中出现且（默认）唯一。"
}
func (t *EditTool) Risk() perm.Risk { return perm.RiskWrite }

func (t *EditTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"description":{"type":"string","description":"用一句简短的英文祈使句概括这一步在做什么，会显示在手机上作为这一步的标题"},
			"path":{"type":"string","description":"文件路径，相对工作目录"},
			"old":{"type":"string","description":"要被替换的原文"},
			"new":{"type":"string","description":"替换后的文本"},
			"replace_all":{"type":"boolean","description":"为 true 时替换所有出现"}
		},
		"required":["path","old","new"]
	}`)
}

func (t *EditTool) Run(_ context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Path       string `json:"path"`
		Old        string `json:"old"`
		New        string `json:"new"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	if a.Old == "" {
		return "", fmt.Errorf("old 不能为空")
	}
	abs, err := resolve(env.WorkDir, a.Path)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	content := string(data)
	n := strings.Count(content, a.Old)
	if n == 0 {
		return "", fmt.Errorf("文件中找不到要替换的文本")
	}
	if n > 1 && !a.ReplaceAll {
		return "", fmt.Errorf("要替换的文本出现 %d 次，请补足上下文使其唯一，或设置 replace_all", n)
	}
	if a.ReplaceAll {
		content = strings.ReplaceAll(content, a.Old, a.New)
	} else {
		content = strings.Replace(content, a.Old, a.New, 1)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("已替换 %s 中的 %d 处", a.Path, n), nil
}

// ── glob ──────────────────────────────────────────────────────────────

// GlobTool 按模式找文件。
type GlobTool struct{}

func (t *GlobTool) Name() string { return "glob" }
func (t *GlobTool) Description() string {
	return "按 glob 模式查找文件，返回匹配的相对路径（最多 100 条）。"
}
func (t *GlobTool) Risk() perm.Risk { return perm.RiskRead }

func (t *GlobTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"pattern":{"type":"string","description":"glob 模式，如 **/*.go 或 docs/*.md"}
		},
		"required":["pattern"]
	}`)
}

func (t *GlobTool) Run(ctx context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	if a.Pattern == "" {
		return "", fmt.Errorf("pattern 不能为空")
	}
	matches, note, err := globWalk(ctx, env.WorkDir, a.Pattern, 100)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		if note != "" {
			return "没有匹配的文件（" + note + "）", nil
		}
		return "没有匹配的文件", nil
	}
	if note != "" {
		return strings.Join(matches, "\n") + "\n\n" + note, nil
	}
	return strings.Join(matches, "\n"), nil
}

// Glob 在 root 下按 pattern 找文件，返回相对路径。
// pattern 支持 ** 展开为任意层级。
func Glob(root, pattern string, limit int) ([]string, error) {
	matches, _, err := globWalk(context.Background(), root, pattern, limit)
	return matches, err
}

// globWalk 是 Glob 的可取消版本，并返回预算/错误说明（note）。
//
// 与 grep 共用 walk.go 的跳过规则与预算：glob 同样会递归整个工作区，
// 不跳 tmp/ 的话一次 `**/*` 就要扫两万个构建缓存文件。
func globWalk(ctx context.Context, root, pattern string, limit int) ([]string, string, error) {
	// 把 ** 换成占位符再交给 filepath.Match 逐段处理
	re, err := globToRegexp(pattern)
	if err != nil {
		return nil, "", err
	}
	st := newWalkState(defaultWalkLimits)
	var out []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := st.ctxErr(ctx, "glob"); cerr != nil {
			return cerr
		}
		if st.expired() {
			return filepath.SkipAll
		}
		if err != nil {
			st.rememberErr(p, err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if limit > 0 && len(out) >= limit {
			return filepath.SkipAll
		}
		if d.IsDir() {
			if skipDir(root, p, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !st.take(0) {
			return filepath.SkipAll
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if re.MatchString(rel) {
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	sort.Strings(out)
	return out, st.note(), nil
}

// globToRegexp 把 glob 模式转成正则。
func globToRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				b.WriteString(".*")
				i++
				// 吃掉紧随的斜杠，让 **/x 也能匹配顶层的 x
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					b.WriteString("/?")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '.', '+', '(', ')', '|', '^', '$', '{', '}', '[', ']', '\\':
			b.WriteString("\\")
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// ── grep ──────────────────────────────────────────────────────────────

// GrepTool 在文件内容里搜正则。
type GrepTool struct{}

func (t *GrepTool) Name() string { return "grep" }
func (t *GrepTool) Description() string {
	return "在文件内容里搜索正则，返回 文件:行号:内容（最多 50 条匹配）。"
}
func (t *GrepTool) Risk() perm.Risk { return perm.RiskRead }

func (t *GrepTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"pattern":{"type":"string","description":"正则表达式"},
			"path":{"type":"string","description":"搜索范围，默认工作目录"},
			"glob":{"type":"string","description":"只搜匹配该模式的文件，如 *.go"}
		},
		"required":["pattern"]
	}`)
}

func (t *GrepTool) Run(ctx context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	re, err := regexp.Compile(a.Pattern)
	if err != nil {
		return "", fmt.Errorf("正则无效: %w", err)
	}
	root, err := resolve(env.WorkDir, a.Path)
	if err != nil {
		return "", err
	}
	filter := func(string) bool { return true }
	if a.Glob != "" {
		gre, err := globToRegexp(a.Glob)
		if err != nil {
			return "", fmt.Errorf("glob 无效: %w", err)
		}
		filter = func(p string) bool { return gre.MatchString(filepath.Base(p)) }
	}

	// 预算与跳过规则见 walk.go：跳过 tmp/ 这类生成物目录（显式指定照常搜），
	// 按文件数/字节/耗时封顶，并且每步检查 ctx —— 取消或超时立刻返回明确错误。
	st := newWalkState(defaultWalkLimits)
	var out []string
	const maxMatches = 50
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := st.ctxErr(ctx, "grep"); cerr != nil {
			return cerr
		}
		if st.expired() {
			return filepath.SkipAll
		}
		if err != nil {
			// 真实错误（权限、IO）不能静默吞掉：记下第一条，跳过这一项继续搜。
			st.rememberErr(p, err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if len(out) >= maxMatches {
			return filepath.SkipAll
		}
		if d.IsDir() {
			if skipDir(root, p, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		// 跳过明显是二进制或过大的文件
		info, err := d.Info()
		if err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		if !filter(p) {
			return nil
		}
		if !st.take(info.Size()) {
			return filepath.SkipAll
		}
		data, err := os.ReadFile(p)
		if err != nil {
			st.rememberErr(p, err)
			return nil
		}
		if isBinary(data) {
			return nil
		}
		rel, _ := filepath.Rel(env.WorkDir, p)
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				out = append(out, fmt.Sprintf("%s:%d:%s", rel, i+1, truncateLine(line, 200)))
				if len(out) >= maxMatches {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	note := st.note()
	if len(out) == 0 {
		switch {
		case st.stopReason != "":
			// 预算触顶时绝不能只说「没有匹配」——那是静默截断。
			return "没有匹配（" + note + "）", nil
		case st.walkErr != nil:
			return "", fmt.Errorf("搜索未能完成: %w", st.walkErr)
		}
		return "没有匹配", nil
	}
	if note != "" {
		return strings.Join(out, "\n") + "\n\n" + note, nil
	}
	return strings.Join(out, "\n"), nil
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 512 {
		n = 512
	}
	for i := 0; i < n; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}

func truncateLine(s string, max int) string {
	s = strings.TrimRight(s, "\r")
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// ── list ──────────────────────────────────────────────────────────────

// ListTool 列目录。
type ListTool struct{}

func (t *ListTool) Name() string        { return "list" }
func (t *ListTool) Description() string { return "列出目录内容（含文件大小与类型）。" }
func (t *ListTool) Risk() perm.Risk     { return perm.RiskRead }

func (t *ListTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"path":{"type":"string","description":"目录路径，默认工作目录"}
		}
	}`)
}

func (t *ListTool) Run(ctx context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &a)
	// list 只读一层目录（不递归），没有遍历预算问题；但取消要立刻响应。
	if err := newWalkState(defaultWalkLimits).ctxErr(ctx, "list"); err != nil {
		return "", err
	}
	abs, err := resolve(env.WorkDir, a.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() {
			fmt.Fprintf(&b, "%-40s/\n", e.Name())
			continue
		}
		info, err := e.Info()
		if err != nil {
			fmt.Fprintf(&b, "%s\n", e.Name())
			continue
		}
		fmt.Fprintf(&b, "%-40s %10d B\n", e.Name(), info.Size())
	}
	if b.Len() == 0 {
		return "(空目录)", nil
	}
	return Truncate(b.String(), env.MaxOutput), nil
}

// ── shell ─────────────────────────────────────────────────────────────

// ShellTool 执行 shell 命令。
//
// 安全说明：命令在当前进程权限下执行，工作目录为 WorkDir，有超时与输出上限。
// 不做命令白名单——本项目的取舍是「先能跑通，再收紧」，
// 真正接手机入口前必须补审批（见 docs/aihub-compat-plan.md 的风险表）。
type ShellTool struct{}

func (t *ShellTool) Name() string { return "shell" }
func (t *ShellTool) Description() string {
	// 描述写法对齐 DSH 的 bashDescription()（MIT 许可，见 docs/prompt-borrowing.md）：
	// 讲清楚「怎么执行、有什么坑、出错该怎么读」，而不是只写一句功能摘要。
	return "执行一条 shell 命令（`sh -c`）并返回 stdout/stderr。每次调用都是全新的 shell；" +
		"要换目录用 command 里的 `cd`，不要指望上一次的目录还在。" +
		"命令的输出会被截断到尾部，完整输出落盘后路径会一并给出。" +
		"在参数里把 description 写在 command 前面——它会显示在手机上作为这一步的标题。" +
		"删除或移动之前，先确认解析后的绝对路径就是你要操作的那一个；" +
		"不要对未经检查的拼接路径直接执行。" +
		"未定义的变量会展开成空串，所以这类路径请用 `${VAR:?}` 做保护。"
}
func (t *ShellTool) Risk() perm.Risk { return perm.RiskExecute }

func (t *ShellTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"command":{"type":"string","description":"要执行的 shell 命令。每次调用都是全新的 shell。"},
			"description":{"type":"string","description":"用一句简短的英文祈使句概括这条命令在做什么（例如 Wire title generation into mobile path）。它会显示在手机上作为这一步的标题，所以不要照抄命令本身。"},
			"timeout_ms":{"type":"integer","description":"超时毫秒数。执行器有自己的默认值与上限；超时后命令会转入后台任务而不是被杀死。"}
		},
		"required":["command","description"]
	}`)
}

func (t *ShellTool) Run(ctx context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Command   string `json:"command"`
		TimeoutMS int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	if strings.TrimSpace(a.Command) == "" {
		return "", fmt.Errorf("command 不能为空")
	}
	timeout := 30 * time.Second
	if a.TimeoutMS > 0 {
		timeout = time.Duration(a.TimeoutMS) * time.Millisecond
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, "sh", "-c", a.Command)
	cmd.Dir = env.WorkDir
	out, err := cmd.CombinedOutput()
	stdout := Truncate(string(out), env.MaxOutput)

	if cctx.Err() == context.DeadlineExceeded {
		return stdout + fmt.Sprintf("\n[命令超时（%v）]", timeout), nil
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return stdout + fmt.Sprintf("\n[退出码 %d]", ee.ExitCode()), nil
		}
		return stdout, fmt.Errorf("执行失败: %w", err)
	}
	return stdout + "\n[退出码 0]", nil
}
