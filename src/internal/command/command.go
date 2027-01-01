// Package command 实现斜杠命令：手机端输入以 `/` 开头的内容时，
// 走命令注册表而不是发给模型。
//
// 对齐 DSH 的行为（lib/mobile/session-send.js）：
//
//	单条文本块且 trim 后以 `/` 开头 → 派发为 slash 命令，不发给模型，
//	响应标注 handledAs: "command"，commandResult: "success" | "error"。
//
// 命令目录通过 GET /api/mobile/v1/commands 暴露给 App，用于输入法的自动补全。
package command

import (
	"fmt"
	"kite-agent/internal/perm"
	"sort"
	"strings"
	"sync"
)

// Item 是命令目录里的一项（对应 DSH 的 {name, description, input?:{hint}}）。
type Item struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Input       *Input `json:"input,omitempty"`
}

// Input 是命令的输入提示（可选）。
type Input struct {
	Hint string `json:"hint"`
}

// Context 是命令执行时能看到的环境。
//
// 刻意做小：命令只读这些字段，具体动作通过闭包完成，
// 这样 command 包不需要知道 agent / session / perm 的存在。
type Context struct {
	// WorkDir 是工作目录
	WorkDir string
	// Model 是当前模型
	Model string
	// Provider 是当前 provider
	Provider string
	// Permission 是当前权限档位的中文名
	Permission string
	// ToolNames 是可用工具
	ToolNames []string
	// Tokens 是当前上下文占用（估算）
	Tokens int
	// Window 是上下文窗口
	Window int
	// Turns 是会话轮数
	Turns int
	// Title 是会话标题
	Title string
	// SessionID 是当前会话（移动端每条消息都属于某个会话）。
	SessionID string
	// SetSessionPermission 切换**本会话**的权限档位（nil 表示不支持，退回全局）。
	SetSessionPermission func(level perm.Level) error
	// SessionPermission 读本会话的档位（nil 时用 Permission 字段）。
	SessionPermission func() perm.Level
}

// Result 是命令执行结果。
type Result struct {
	// Handled 表示这行确实被当命令执行了（而不是未知命令）
	Handled bool
	// Kind 取 success / error
	Kind string
	// Text 是给用户看的结果
	Text string
}

// Handler 执行命令。args 是 `/name` 之后的原文（已 trim）。
type Handler func(ctx *Context, args string) (string, error)

// Command 是一条命令。
type Command struct {
	// Name 不含前导斜杠，如 "model"
	Name string
	// Description 是给输入法显示的说明
	Description string
	// Hint 是输入提示（可选）
	Hint string
	// Run 是处理函数
	Run Handler
}

// Registry 是命令注册表。
type Registry struct {
	mu     sync.RWMutex
	order  []string
	byName map[string]*Command
}

// NewRegistry 构造空注册表。
func NewRegistry() *Registry {
	return &Registry{byName: map[string]*Command{}}
}

// Register 注册命令。同名覆盖但保留原顺序。
func (r *Registry) Register(c *Command) {
	if c == nil || c.Name == "" {
		return
	}
	name := strings.TrimPrefix(strings.TrimSpace(c.Name), "/")
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[name]; !exists {
		r.order = append(r.order, name)
	}
	r.byName[name] = &Command{Name: name, Description: c.Description, Hint: c.Hint, Run: c.Run}
}

// Get 取出命令。
func (r *Registry) Get(name string) (*Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.byName[strings.TrimPrefix(name, "/")]
	return c, ok
}

// Items 返回命令目录（按注册顺序）。
func (r *Registry) Items() []Item {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Item, 0, len(r.order))
	for _, name := range r.order {
		c := r.byName[name]
		item := Item{Name: c.Name, Description: c.Description}
		if c.Hint != "" {
			item.Input = &Input{Hint: c.Hint}
		}
		out = append(out, item)
	}
	return out
}

// Names 返回命令名列表（排序，便于测试与显示）。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	sort.Strings(out)
	return out
}

// IsCommand 判断一行是否应作为命令派发。
//
// 规则与 DSH 一致：trim 后以 `/` 开头。单独一个 `/` 不算命令。
func IsCommand(line string) bool {
	s := strings.TrimSpace(line)
	return len(s) > 1 && s[0] == '/'
}

// Split 把 `/name args` 拆成名字与参数。
func Split(line string) (name, args string) {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "/")
	if i := strings.IndexAny(s, " \t\n"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i+1:])
	}
	return s, ""
}

// Execute 执行一行命令。
//
// 未知命令不算错误——返回 Handled=false，让调用方决定（CLI 提示、App 原样发给模型）。
func (r *Registry) Execute(line string, ctx *Context) Result {
	if !IsCommand(line) {
		return Result{Handled: false}
	}
	name, args := Split(line)
	c, ok := r.Get(name)
	if !ok {
		return Result{Handled: false}
	}
	if c.Run == nil {
		return Result{Handled: true, Kind: "success", Text: "（该命令没有实现）"}
	}
	out, err := c.Run(ctx, args)
	if err != nil {
		return Result{Handled: true, Kind: "error", Text: err.Error()}
	}
	return Result{Handled: true, Kind: "success", Text: out}
}

// HelpText 生成命令帮助文本。
func (r *Registry) HelpText() string {
	items := r.Items()
	if len(items) == 0 {
		return "（没有注册任何命令）"
	}
	var b strings.Builder
	b.WriteString("可用命令：\n")
	for _, it := range items {
		fmt.Fprintf(&b, "  /%-12s %s", it.Name, it.Description)
		if it.Input != nil && it.Input.Hint != "" {
			fmt.Fprintf(&b, "  <%s>", it.Input.Hint)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
