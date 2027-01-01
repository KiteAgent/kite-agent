// Package perm 实现 agent 的三档权限模型。
//
// 三档（用户定义）：
//   - view      仅可查看：只允许只读工具
//   - workspace 工作区内修改：可读写，但文件操作限制在 WorkDir；执行命令需审批
//   - full      完全权限：不限制
//
// 设计要点：判断依据是**工具自身的风险等级**（tool.Risk），
// 而不是工具名字。新增工具只要声明 Risk，权限自动生效——
// 忘记声明的工具不会意外获得高权限（零值 RiskRead 是最低风险，
// 但高危工具必须显式声明，见 tool 包的约定）。
package perm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// Level 是权限档位。
type Level int

const (
	// View 仅可查看：只允许 RiskRead。
	View Level = iota
	// Workspace 工作区内修改：允许 RiskRead / RiskWrite；RiskExecute 需审批。
	Workspace
	// Full 完全权限：全部允许。
	Full
)

// String 返回档位的中文名，用于显示。
func (l Level) String() string {
	switch l {
	case View:
		return "仅可查看"
	case Workspace:
		return "工作区内修改"
	case Full:
		return "完全权限"
	default:
		return fmt.Sprintf("未知档位(%d)", int(l))
	}
}

// Key 返回档位的短标识，用于配置文件与命令行。
func (l Level) Key() string {
	switch l {
	case View:
		return "view"
	case Workspace:
		return "workspace"
	case Full:
		return "full"
	default:
		return "unknown"
	}
}

// DSHValue 返回 DSH 移动端认识的档位标识。
//
// ★ 不能直接回我们内部的 view/workspace/full：App 只认
// `read-only` / `workspace-write` / `danger-full-access` 这三个值
// （实测 DSH 的 /session/stats 里 permissions.currentValue 就是它们），
// 回内部名字会让权限选择器认不出当前档、也切不动。
func (l Level) DSHValue() string {
	switch l {
	case View:
		return "read-only"
	case Workspace:
		return "workspace-write"
	default:
		return "danger-full-access"
	}
}

// FromDSHValue 把 DSH 的档位标识解析回内部档位。
func FromDSHValue(s string) (Level, error) {
	switch s {
	case "read-only", "readonly":
		return View, nil
	case "workspace-write":
		return Workspace, nil
	case "danger-full-access":
		return Full, nil
	}
	return View, fmt.Errorf("未知的权限档位 %q", s)
}

// ParseLevel 解析档位标识。接受中英文与常见别名。
func ParseLevel(s string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	// ★ 两套取值都要认，且在同一组 case 里（分开写会 duplicate case 编译不过）：
	//   我们内部的：view / workspace / full
	//   DSH 与 App 的：read-only / workspace-write / danger-full-access
	//
	// 实测踩过：只认前者时，App 发的 workspace-write / danger-full-access
	// 解析失败 → 「工作区内修改」「完全权限」都切不动，只有「仅可查看」能切
	// （用户反馈「权限切换不行」）。
	case "view", "read", "readonly", "read-only", "view-only", "仅可查看", "查看", "只读":
		return View, nil
	case "workspace", "ws", "workdir", "workspace-write", "workspace_write", "writable",
		"工作区内修改", "工作区", "工作区内":
		return Workspace, nil
	case "full", "all", "danger-full-access", "danger_full_access", "full-access",
		"完全权限", "完全", "全部":
		return Full, nil
	default:
		return View, fmt.Errorf("未知权限档位 %q（可选：read-only / workspace-write / danger-full-access）", s)
	}
}

// Decision 是权限裁决结果。
type Decision int

const (
	// Allow 直接放行。
	Allow Decision = iota
	// Ask 需要审批。
	Ask
	// Deny 直接拒绝。
	Deny
)

// String 返回可读的裁决。
func (d Decision) String() string {
	switch d {
	case Allow:
		return "allow"
	case Ask:
		return "ask"
	case Deny:
		return "deny"
	default:
		return "unknown"
	}
}

// Request 是一次权限请求，交给审批器判断。
type Request struct {
	// SessionID 是发起审批的会话（给 HTTP 审批通道定位要推给哪条流）。
	//
	// 从 ctx 里取（见 WithSession）：工具执行路径不直接持有会话对象。
	SessionID string
	// Tool 是工具名。
	Tool string
	// Summary 是给人看的一句话说明（如要执行的命令、要写的路径）。
	Summary string
	// Level 是当前档位。
	Level Level
}

// Approver 审批回调。返回 true 表示同意执行。
//
// CLI 用它读 stdin，HTTP 层用它向手机推审批卡片。
// 传 nil 表示「无法审批」，此时 Ask 一律按拒绝处理（fail closed）。
type Approver func(ctx context.Context, req Request) (bool, error)

// Gate 是权限闸门。
type Gate struct {
	// mu 保护 Level：移动端可以运行时切档（/session/permissions）。
	mu sync.RWMutex
	// Level 是当前档位。
	Level Level
	// Approver 处理 Ask 类请求；nil 表示拒绝。
	Approver Approver
	// DeniedLog 记录被拒绝的操作，便于排查。
	DeniedLog func(req Request)
}

// SetLevel 切换档位（并发安全：移动端可能在回合进行中切）。
func (g *Gate) SetLevel(l Level) error {
	if g == nil {
		return fmt.Errorf("权限闸门未初始化")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Level = l
	return nil
}

// CurrentLevel 读取当前档位（并发安全）。
func (g *Gate) CurrentLevel() Level {
	if g == nil {
		return View
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.Level
}

// WithLevel 返回一份只改档位的闸门副本（保留 Approver 与 DeniedLog）。
//
// 用途：每个会话有自己的档位（DSH 口径）。不能直接改全局 Gate.Level，
// 否则切换一个会话会影响所有会话。
func (g *Gate) WithLevel(l Level) *Gate {
	if g == nil {
		return &Gate{Level: l}
	}
	return &Gate{Level: l, Approver: g.Approver, DeniedLog: g.DeniedLog}
}

// New 构造闸门。
func New(level Level) *Gate {
	return &Gate{Level: level}
}

// Decide 判定某风险等级的操作是否放行。
//
// 规则表：
//
//	             Read   Write   Execute
//	View         allow  deny    deny
//	Workspace    allow  allow   ask
//	Full         allow  allow   allow
func (g *Gate) Decide(r Risk) Decision {
	if g == nil {
		return Deny
	}
	switch g.CurrentLevel() {
	case Full:
		return Allow
	case Workspace:
		switch r {
		case RiskRead, RiskWrite:
			return Allow
		default:
			return Ask
		}
	case View:
		if r == RiskRead {
			return Allow
		}
		return Deny
	default:
		return Deny
	}
}

// RejectedError 是审批被用户拒绝时返回的错误（可带用户填写的理由）。
// Gate 会把它转成「用户拒绝了该操作：…：<理由>」，让模型看到拒绝原因。
type RejectedError struct {
	Reason string
}

func (e *RejectedError) Error() string {
	if e.Reason != "" {
		return "用户拒绝了该操作：" + e.Reason
	}
	return "用户拒绝了该操作"
}

// Check 判定并（必要时）请求审批。返回 nil 表示放行。
func (g *Gate) Check(ctx context.Context, toolName string, r Risk, summary string) error {
	req := Request{Tool: toolName, Summary: summary, Level: g.CurrentLevel(), SessionID: SessionFromContext(ctx)}
	switch g.Decide(r) {
	case Allow:
		return nil
	case Deny:
		if g.DeniedLog != nil {
			g.DeniedLog(req)
		}
		return fmt.Errorf("权限不足：当前档位是「%s」，%s 不被允许（%s）", g.Level, toolName, 需要的高权限(r))
	case Ask:
		if g.Approver == nil {
			if g.DeniedLog != nil {
				g.DeniedLog(req)
			}
			return fmt.Errorf("需要审批但当前没有审批通道：%s（%s）", toolName, summary)
		}
		ok, err := g.Approver(ctx, req)
		if err != nil {
			var rej *RejectedError
			if errors.As(err, &rej) {
				if g.DeniedLog != nil {
					g.DeniedLog(req)
				}
				if rej.Reason != "" {
					return fmt.Errorf("用户拒绝了该操作：%s（%s）：%s", toolName, summary, rej.Reason)
				}
				return fmt.Errorf("用户拒绝了该操作：%s（%s）", toolName, summary)
			}
			return fmt.Errorf("审批失败: %w", err)
		}
		if !ok {
			if g.DeniedLog != nil {
				g.DeniedLog(req)
			}
			return fmt.Errorf("用户拒绝了该操作：%s（%s）", toolName, summary)
		}
		return nil
	default:
		return fmt.Errorf("无法裁决 %s 的权限", toolName)
	}
}

// 需要的高权限 把风险等级翻译成中文提示。
func 需要的高权限(r Risk) string {
	switch r {
	case RiskRead:
		return "需要只读权限"
	case RiskWrite:
		return "需要工作区写入权限（view 档不允许）"
	case RiskExecute:
		return "需要完全权限，或审批通过"
	default:
		return "需要更高权限"
	}
}

// Risk 是操作风险等级，是本项目的权威定义。
// 依赖方向是 tool → perm（工具声明自己的风险），不是反过来，
// 这样 perm 不会牵动 tool/llm 的依赖链。
type Risk int

const (
	// RiskRead 只读：读文件、搜索、列目录。
	RiskRead Risk = iota
	// RiskWrite 写工作区：写文件、改文件。
	RiskWrite
	// RiskExecute 执行命令或有副作用。
	RiskExecute
)

// String 返回风险等级的可读名。
func (r Risk) String() string {
	switch r {
	case RiskRead:
		return "read"
	case RiskWrite:
		return "write"
	case RiskExecute:
		return "execute"
	default:
		return "unknown"
	}
}

// sessionKey 是 ctx 里携带会话 id 的键类型（不导出，避免与调用方撞键）。
type sessionKey struct{}

// WithSession 把会话 id 放进 ctx，供权限闸门构造审批请求。
//
// 为什么用 ctx：工具执行链路（agent.Runner → tool → perm.Gate）不持有
// 会话对象，但审批卡片必须知道推给哪条流。
func WithSession(ctx context.Context, sessionID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionKey{}, sessionID)
}

// SessionFromContext 取出 ctx 里的会话 id（没有则空串）。
func SessionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(sessionKey{}).(string)
	return v
}
