// Package tool 定义 agent 可用的工具，并提供注册表。
//
// 工具是本项目的扩展点：新增工具只需实现 Tool 接口并注册，
// 不需要改 agent 循环（循环只认 Registry）。
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
)

// Env 是工具执行时的环境。
type Env struct {
	// WorkDir 是工作目录，所有相对路径都以它为基准。
	WorkDir string
	// MaxOutput 是单次工具输出的字节上限，超出会截断。
	MaxOutput int
	// SessionID 是发起本轮（及工具调用）的会话 id。ask_user_question 靠它把卡推到
	// 正确的会话流；其它工具不需要。
	SessionID string
	// Images 是本次工具调用产出的图片（如 read_image），由 agent 收集后随
	// tool_end 事件与工具消息落盘；每轮工具调用前清空。
	Images []ImageResult
}

// AddImage 追加一张工具产出图片（nil env 或空 DataURL 忽略）。
func (e *Env) AddImage(img ImageResult) {
	if e == nil || img.DataURL == "" {
		return
	}
	e.Images = append(e.Images, img)
}

// Tool 是一个工具。
type Tool interface {
	// Name 是模型调用的名字，必须唯一。
	Name() string
	// Description 是给模型看的说明。
	Description() string
	// Parameters 是 JSON Schema。
	Parameters() json.RawMessage
	// Risk 声明该工具的风险等级，权限系统据此决定放行/审批/拒绝。
	//
	// 约定：**只读**工具返回 perm.RiskRead；写工作区返回 perm.RiskWrite；
	// 执行命令或有副作用的返回 perm.RiskExecute。
	// 新增工具必须显式实现，不能依赖零值（否则高危工具会被当成只读放行）。
	Risk() perm.Risk
	// Run 执行工具，返回给模型看的文本结果。
	Run(ctx context.Context, args json.RawMessage, env *Env) (string, error)
}

// Registry 是工具注册表。
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
	order []string
}

// NewRegistry 构造空注册表。
func NewRegistry() *Registry {
	return &Registry{tools: make(map[string]Tool)}
}

// Register 注册工具。同名覆盖并保留原顺序。
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[t.Name()]; !exists {
		r.order = append(r.order, t.Name())
	}
	r.tools[t.Name()] = t
}

// Get 取出工具。
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Names 返回按注册顺序排列的工具名。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// Specs 返回发给模型的工具声明（按名字排序，保证请求可复现）。
func (r *Registry) Specs() []llm.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	specs := make([]llm.ToolSpec, 0, len(names))
	for _, n := range names {
		t := r.tools[n]
		specs = append(specs, llm.ToolSpec{
			Type: "function",
			Function: llm.FunctionSpec{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Parameters(),
			},
		})
	}
	return specs
}

// RegisterBuiltins 注册全部内置工具。
func (r *Registry) RegisterBuiltins() {
	for _, t := range []Tool{
		&ReadTool{},
		&WriteTool{},
		&EditTool{},
		&GlobTool{},
		&GrepTool{},
		&ListTool{},
		&ShellTool{},
		&PatchTool{},
		&ReadImageTool{},
	} {
		r.Register(t)
	}
}

// Truncate 按字节上限截断输出，并附上说明，避免把模型上下文撑爆。
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	head := max / 2
	tail := max - head
	return fmt.Sprintf("%s\n\n... [输出已截断，共 %d 字节，仅显示首 %d + 尾 %d] ...\n\n%s",
		s[:head], len(s), head, tail, s[len(s)-tail:])
}
