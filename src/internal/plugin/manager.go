package plugin

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// Spec 是一个插件的启动声明（对应配置文件里的 plugins[] 一项）。
type Spec struct {
	// Name 是插件标识，用于日志与工具名前缀
	Name string `json:"name"`
	// Command 是启动命令（可执行文件）
	Command string `json:"command"`
	// Args 是启动参数
	Args []string `json:"args,omitempty"`
	// Risk 是插件工具的默认风险等级：read / write / execute。
	// 不填时按 execute 处理（外部插件是任意代码，必须从严）。
	Risk string `json:"risk,omitempty"`
}

// Manager 管理一组插件进程。
type Manager struct {
	procs []*Process
	// Failures 记录启动失败的插件（不阻断主流程）
	Failures []error
	mu       sync.Mutex
}

// Load 启动全部插件并把它们的工具注册进注册表。
//
// 单个插件启动失败**不中断整体**：记录到 Failures 后继续。
// 这遵循 fail soft —— 一个坏插件不该让整个 agent 起不来。
func Load(ctx context.Context, specs []Spec, reg *tool.Registry) *Manager {
	m := &Manager{}
	for _, spec := range specs {
		if strings.TrimSpace(spec.Command) == "" {
			m.Failures = append(m.Failures, fmt.Errorf("插件 %s：command 为空", spec.Name))
			continue
		}
		risk := parseRisk(spec.Risk)

		proc, err := Start(ctx, spec.Name, spec.Command, spec.Args, 0)
		if err != nil {
			m.Failures = append(m.Failures, err)
			continue
		}
		m.procs = append(m.procs, proc)

		for _, def := range proc.Tools {
			pt := &ProcessTool{Proc: proc, Def: def, RiskLevel: risk}
			// 注册名带插件前缀，避免不同插件声明同名工具时互相覆盖；
			// 而 Def.Name 保持插件侧的真实名字，调用时用它。
			pt.SetRegisteredName(pt.QualifiedName())
			reg.Register(pt)
		}
	}
	return m
}

// parseRisk 解析风险等级；空或非法值一律按 execute（最严）。
func parseRisk(s string) perm.Risk {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "read", "readonly", "read-only", "只读":
		return perm.RiskRead
	case "write", "写入", "写":
		return perm.RiskWrite
	default:
		return perm.RiskExecute
	}
}

// Procs 返回已启动的进程。
func (m *Manager) Procs() []*Process {
	if m == nil {
		return nil
	}
	return m.procs
}

// Close 关闭全部插件进程。
func (m *Manager) Close() {
	if m == nil {
		return
	}
	for _, p := range m.procs {
		_ = p.Close()
	}
}
