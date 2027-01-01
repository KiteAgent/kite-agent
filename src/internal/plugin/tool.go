package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// stderr 返回主进程的标准错误，独立成函数便于测试替换。
func stderr() io.Writer { return os.Stderr }

// prefixWriter 给每行输出加前缀，便于区分多个插件的日志。
type prefixWriter struct {
	prefix string
	w      io.Writer
	mu     sync.Mutex
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// 只在行首插入前缀，避免把一行拆成多段
	out := make([]byte, 0, len(p.prefix)+len(b))
	start := 0
	for i := 0; i < len(b); i++ {
		if i == 0 || b[i-1] == '\n' {
			out = append(out, p.prefix...)
		}
		out = append(out, b[i])
		start = i
	}
	_ = start
	if _, err := p.w.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

// ProcessTool 把一个插件的某个工具适配成 tool.Tool。
type ProcessTool struct {
	// Proc 是宿主进程
	Proc *Process
	// Def 是工具声明
	Def ToolDef
	// regName 是注册到宿主的名字（带插件前缀），避免跨插件同名冲突。
	// 注意与 Def.Name（插件侧的真实名字）区分：发给插件时必须用后者。
	regName string
	// RiskLevel 是该工具的风险等级。
	//
	// MCP 协议本身不携带风险信息，所以**默认按最高风险（Execute）处理**：
	// 外部插件是任意代码，在 workspace 档下必须走审批，不能被默认放行。
	// 需要在 workspace 档免审批使用，插件方应在配置里显式声明风险（见 Config.Risk）。
	RiskLevel perm.Risk
}

// Name 返回注册名（`<插件名>.<工具名>`）。
func (t *ProcessTool) Name() string {
	if t.regName != "" {
		return t.regName
	}
	return t.Def.Name
}

// SetRegisteredName 设置注册名。
func (t *ProcessTool) SetRegisteredName(n string) { t.regName = n }

// Description 返回工具说明。
func (t *ProcessTool) Description() string {
	if t.Def.Description != "" {
		return t.Def.Description
	}
	return fmt.Sprintf("外部插件 %s 提供的工具 %s", t.Proc.Name, t.Def.Name)
}

// Parameters 返回参数 schema。插件没给时回一个空对象 schema。
func (t *ProcessTool) Parameters() json.RawMessage {
	if len(t.Def.InputSchema) > 0 {
		return t.Def.InputSchema
	}
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

// Risk 返回风险等级。
func (t *ProcessTool) Risk() perm.Risk { return t.RiskLevel }

// Run 调用插件。
//
// 插件的返回既可能是正常结果也可能是错误（isError），两者都当结果回填给模型，
// 与内置工具的行为保持一致——模型需要看到"为什么失败"。
func (t *ProcessTool) Run(ctx context.Context, args json.RawMessage, _ *tool.Env) (string, error) {
	out, isErr, err := t.Proc.CallTool(ctx, t.Def.Name, args)
	if err != nil {
		return "", fmt.Errorf("插件 %s 的工具 %s 调用失败: %w", t.Proc.Name, t.Def.Name, err)
	}
	if isErr {
		return "", fmt.Errorf("插件 %s 的工具 %s 返回错误: %s", t.Proc.Name, t.Def.Name, out)
	}
	return out, nil
}

// QualifiedName 返回带插件前缀的工具名，用于注册表去重。
func (t *ProcessTool) QualifiedName() string {
	return t.Proc.Name + "." + t.Def.Name
}
