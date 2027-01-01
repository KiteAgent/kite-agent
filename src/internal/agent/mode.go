package agent

import (
	"fmt"
	"strings"

	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// ModeInfo 是注入到系统提示里的运行模式信息。
//
// 为什么要注入：模型看不到权限档位，就不知道哪些操作会被拒。
// 实测（2026-12-30）不注入时，模型在 view 档会先尝试 write 被拒、
// 再试 shell 被拒、最后才放弃——白烧几轮。注入后它会直接说明
// "当前档位不允许"，不再空转。
type ModeInfo struct {
	// Level 是权限档位
	Level perm.Level
	// WorkDir 是工作目录
	WorkDir string
	// Model 是当前模型
	Model string
	// Depth 是代理深度（0 为主代理）
	Depth int
	// Tools 是可用工具名（已过滤）
	Tools []string
}

// BuildSystemPrompt 把基础提示与模式说明拼成最终系统提示。
func BuildSystemPrompt(base string, info ModeInfo) string {
	var b strings.Builder
	b.WriteString(base)
	b.WriteString("\n\n---\n\n")
	b.WriteString(DescribeMode(info))
	return b.String()
}

// DescribeMode 生成「当前运行模式」段落。
func DescribeMode(info ModeInfo) string {
	var b strings.Builder
	b.WriteString("【当前运行模式】\n\n")

	switch info.Level {
	case perm.View:
		b.WriteString("- 权限档位：**仅可查看**（view）\n")
		b.WriteString("  - 只允许：读取文件、搜索内容、列出目录\n")
		b.WriteString("  - **禁止**：写入或修改任何文件、执行 shell 命令\n")
		b.WriteString("  - 用户需要改动时，明确说明「当前是仅可查看模式，需要切换到工作区内修改或完全权限」，" +
			"**不要尝试用其他工具绕过**。\n")
	case perm.Workspace:
		b.WriteString("- 权限档位：**工作区内修改**（workspace）\n")
		b.WriteString("  - 可以：读取、搜索、列出目录\n")
		b.WriteString("  - 可以：读写**" + info.WorkDir + "** 之内的文件\n")
		b.WriteString("  - 执行 shell 命令需要**用户审批**；被拒绝属于正常结果，" +
			"应改用只读工具（read / list / glob / grep）完成，或向用户说明原因。\n")
		b.WriteString("  - 工作目录之外的文件无法访问，这是设计约束，不是故障。\n")
	case perm.Full:
		b.WriteString("- 权限档位：**完全权限**（full）\n")
		b.WriteString("  - 文件与命令均不受工作区限制\n")
		b.WriteString("  - 但这不意味着可以随意执行破坏性操作：删除、覆盖、批量改写前仍要说明影响。\n")
	default:
		b.WriteString("- 权限档位：未知\n")
	}

	fmt.Fprintf(&b, "- 工作目录：`%s`\n", info.WorkDir)
	if info.Model != "" {
		fmt.Fprintf(&b, "- 模型：`%s`\n", info.Model)
	}
	if info.Depth > 0 {
		fmt.Fprintf(&b, "- 你的角色：**子代理**（深度 %d）。你只负责被分配的任务，"+
			"没有父对话的上下文；完成后用简洁的文本汇报结果即可，不要反问父代理。\n", info.Depth)
	}

	if len(info.Tools) > 0 {
		fmt.Fprintf(&b, "- 可用工具：%s\n", strings.Join(info.Tools, "、"))
	}
	return b.String()
}

// ToolNames 从注册表取工具名列表。
func ToolNames(reg *tool.Registry) []string {
	if reg == nil {
		return nil
	}
	return reg.Names()
}
