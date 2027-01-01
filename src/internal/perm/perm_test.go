package perm

import (
	"context"
	"strings"
	"testing"
)

// TestDecideMatrix 校验三档 × 三风险的裁决表。
// 这是权限系统的核心不变量，改动必须同步更新此表。
func TestDecideMatrix(t *testing.T) {
	cases := []struct {
		level Level
		risk  Risk
		want  Decision
	}{
		// view：只允许读
		{View, RiskRead, Allow},
		{View, RiskWrite, Deny},
		{View, RiskExecute, Deny},
		// workspace：读写放行，执行需审批
		{Workspace, RiskRead, Allow},
		{Workspace, RiskWrite, Allow},
		{Workspace, RiskExecute, Ask},
		// full：全放
		{Full, RiskRead, Allow},
		{Full, RiskWrite, Allow},
		{Full, RiskExecute, Allow},
	}
	for _, c := range cases {
		g := New(c.level)
		if got := g.Decide(c.risk); got != c.want {
			t.Errorf("档位 %s + 风险 %s：期望 %s，实得 %s",
				c.level, c.risk, c.want, got)
		}
	}
}

// TestViewDeniesWrite 校验 view 档确实写不了文件。
func TestViewDeniesWrite(t *testing.T) {
	g := New(View)
	err := g.Check(context.Background(), "write", RiskWrite, "路径: a.txt")
	if err == nil {
		t.Fatal("view 档应拒绝写操作")
	}
	if !strings.Contains(err.Error(), "仅可查看") {
		t.Fatalf("错误应说明当前档位，实得: %v", err)
	}
}

// TestViewAllowsRead 校验 view 档可以读。
func TestViewAllowsRead(t *testing.T) {
	g := New(View)
	if err := g.Check(context.Background(), "read", RiskRead, "路径: a.txt"); err != nil {
		t.Fatalf("view 档应允许读: %v", err)
	}
}

// TestNilApproverFailsClosed 校验没有审批通道时 Ask 一律拒绝（fail closed）。
// 这是一个安全属性：宁可拒绝，也不能默认放行。
func TestNilApproverFailsClosed(t *testing.T) {
	g := New(Workspace)
	g.Approver = nil
	err := g.Check(context.Background(), "shell", RiskExecute, "命令: rm -rf /")
	if err == nil {
		t.Fatal("无审批通道时应拒绝，不能默认放行")
	}
	if !strings.Contains(err.Error(), "没有审批通道") {
		t.Fatalf("错误应说明缺审批通道，实得: %v", err)
	}
}

// TestApproverAllowAndDeny 校验审批通过/拒绝两条路径。
func TestApproverAllowAndDeny(t *testing.T) {
	g := New(Workspace)

	g.Approver = func(_ context.Context, req Request) (bool, error) {
		if req.Tool != "shell" {
			t.Errorf("请求的工具名应为 shell，实得 %s", req.Tool)
		}
		return true, nil
	}
	if err := g.Check(context.Background(), "shell", RiskExecute, "命令: ls"); err != nil {
		t.Fatalf("审批通过应放行: %v", err)
	}

	g.Approver = func(context.Context, Request) (bool, error) { return false, nil }
	err := g.Check(context.Background(), "shell", RiskExecute, "命令: ls")
	if err == nil {
		t.Fatal("审批拒绝应放行失败")
	}
	if !strings.Contains(err.Error(), "拒绝") {
		t.Fatalf("错误应说明被拒绝，实得: %v", err)
	}
}

// TestFullBypassesApprover 校验 full 档不再走审批。
func TestFullBypassesApprover(t *testing.T) {
	called := false
	g := New(Full)
	g.Approver = func(context.Context, Request) (bool, error) {
		called = true
		return false, nil
	}
	if err := g.Check(context.Background(), "shell", RiskExecute, "命令: rm -rf /"); err != nil {
		t.Fatalf("full 档应直接放行: %v", err)
	}
	if called {
		t.Fatal("full 档不应调用审批器")
	}
}

// TestDeniedLogCalled 校验拒绝时会回调 DeniedLog（便于排查）。
func TestDeniedLogCalled(t *testing.T) {
	var logged []Request
	g := New(View)
	g.DeniedLog = func(r Request) { logged = append(logged, r) }

	_ = g.Check(context.Background(), "write", RiskWrite, "路径: x")
	if len(logged) != 1 {
		t.Fatalf("应记录 1 次拒绝，实得 %d", len(logged))
	}
	if logged[0].Tool != "write" {
		t.Fatalf("记录的工具名不对: %s", logged[0].Tool)
	}
}

// TestParseLevel 校验档位别名解析。
func TestParseLevel(t *testing.T) {
	ok := map[string]Level{
		"view": View, "read": View, "只读": View, "仅可查看": View,
		"workspace": Workspace, "ws": Workspace, "工作区内修改": Workspace,
		"full": Full, "all": Full, "完全权限": Full,
		" VIEW ": View, // 容忍空格与大小写
	}
	for in, want := range ok {
		got, err := ParseLevel(in)
		if err != nil {
			t.Errorf("ParseLevel(%q) 出错: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseLevel(%q) = %v，期望 %v", in, got, want)
		}
	}

	for _, bad := range []string{"", "nope", "readonly-ish"} {
		if _, err := ParseLevel(bad); err == nil {
			t.Errorf("ParseLevel(%q) 应报错", bad)
		}
	}
}

// TestLevelString 校验中文显示名（会出现在手机上）。
func TestLevelString(t *testing.T) {
	cases := map[Level]string{
		View:      "仅可查看",
		Workspace: "工作区内修改",
		Full:      "完全权限",
	}
	for l, want := range cases {
		if got := l.String(); got != want {
			t.Errorf("Level(%d).String() = %q，期望 %q", int(l), got, want)
		}
	}
}
