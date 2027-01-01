package agent

import (
	"strings"
	"testing"

	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
)

// TestDescribeModeCoversAllLevels 校验三档都有明确的模式说明。
// 这是模型知道自己能干什么的前提。
func TestDescribeModeCoversAllLevels(t *testing.T) {
	cases := []struct {
		level perm.Level
		want  []string
		bad   []string
	}{
		{perm.View, []string{"仅可查看", "禁止"}, []string{"可以：读写"}},
		{perm.Workspace, []string{"工作区内修改", "审批"}, nil},
		{perm.Full, []string{"完全权限", "不受工作区限制"}, nil},
	}
	for _, c := range cases {
		got := DescribeMode(ModeInfo{Level: c.level, WorkDir: "/w"})
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("档位 %s 的说明应包含 %q\n实得：\n%s", c.level, w, got)
			}
		}
		for _, bad := range c.bad {
			if strings.Contains(got, bad) {
				t.Errorf("档位 %s 的说明不应包含 %q", c.level, bad)
			}
		}
	}
}

// TestViewModeForbidsBypass 校验 view 档的说明明确要求「不要用其他工具绕过」。
// 实测中出现过模型被 write 拒绝后改试 shell 的情况，这句约束是有针对性的。
func TestViewModeForbidsBypass(t *testing.T) {
	got := DescribeMode(ModeInfo{Level: perm.View, WorkDir: "/w"})
	if !strings.Contains(got, "绕过") {
		t.Fatalf("view 档说明应包含「不要绕过」的约束\n%s", got)
	}
	if !strings.Contains(got, "shell") {
		t.Fatalf("view 档说明应点名禁止 shell\n%s", got)
	}
}

// TestWorkspaceModeExplainsApproval 校验 workspace 档说明 shell 需审批，
// 并告诉模型被拒后改用只读工具（减少空转）。
func TestWorkspaceModeExplainsApproval(t *testing.T) {
	got := DescribeMode(ModeInfo{Level: perm.Workspace, WorkDir: "/w"})
	if !strings.Contains(got, "审批") {
		t.Fatalf("应说明需要审批\n%s", got)
	}
	if !strings.Contains(got, "read") || !strings.Contains(got, "grep") {
		t.Fatalf("应提示被拒后改用只读工具\n%s", got)
	}
}

// TestWorkspaceModeShowsWorkDir 校验工作目录被写进说明（模型需要知道边界在哪）。
func TestWorkspaceModeShowsWorkDir(t *testing.T) {
	got := DescribeMode(ModeInfo{Level: perm.Workspace, WorkDir: "/tmp/project"})
	if !strings.Contains(got, "/tmp/project") {
		t.Fatalf("应包含工作目录\n%s", got)
	}
}

// TestSubagentModeMarked 校验子代理能被识别出来。
func TestSubagentModeMarked(t *testing.T) {
	got := DescribeMode(ModeInfo{Level: perm.Full, WorkDir: "/w", Depth: 1})
	if !strings.Contains(got, "子代理") {
		t.Fatalf("深度 >0 时应标明子代理身份\n%s", got)
	}
}

// TestBuildSystemPromptIncludesBase 校验基础提示没被模式说明覆盖掉。
func TestBuildSystemPromptIncludesBase(t *testing.T) {
	got := BuildSystemPrompt("基础提示内容", ModeInfo{Level: perm.View, WorkDir: "/w"})
	if !strings.Contains(got, "基础提示内容") {
		t.Fatal("基础提示应保留")
	}
	if !strings.Contains(got, "仅可查看") {
		t.Fatal("模式说明应追加")
	}
}

// TestComposedSystemPromptReflectsGate 校验 Runner 组装提示时用的是当前档位。
// 这保证 /perm 切换后立刻生效，不需要重建 Runner。
func TestComposedSystemPromptReflectsGate(t *testing.T) {
	g := perm.New(perm.View)
	r := &Runner{SystemPrompt: "base", Gate: g, WorkDir: "/w"}

	if got := r.ComposedSystemPrompt(); !strings.Contains(got, "仅可查看") {
		t.Fatalf("初始档位应为 view\n%s", got)
	}

	g.Level = perm.Full
	if got := r.ComposedSystemPrompt(); !strings.Contains(got, "完全权限") {
		t.Fatalf("切换档位后应立即反映到提示\n%s", got)
	}
}

// TestEstimateTokens 校验 token 估算的量级。
func TestEstimateTokens(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("空串应为 0，实得 %d", got)
	}
	// 100 个中文字 ≈ 100 token（保守估法）
	cjk := strings.Repeat("中", 100)
	if got := EstimateTokens(cjk); got < 90 || got > 130 {
		t.Fatalf("100 个中文字估算应接近 100，实得 %d", got)
	}
	// 400 个 ASCII 字节 ≈ 100 token
	ascii := strings.Repeat("a", 400)
	if got := EstimateTokens(ascii); got < 90 || got > 130 {
		t.Fatalf("400 个 ASCII 估算应接近 100，实得 %d", got)
	}
}

// TestCountMessagesIncludesToolArgs 校验工具参数也计入估算。
func TestCountMessagesIncludesToolArgs(t *testing.T) {
	msgs := []llm.Message{
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "c1", Name: "write", Arguments: strings.Repeat("x", 400)},
			},
		},
	}
	n := CountMessages(msgs)
	if n < 90 {
		t.Fatalf("工具参数应计入估算，实得 %d", n)
	}
}
