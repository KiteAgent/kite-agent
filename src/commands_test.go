package main

import (
	"strings"
	"testing"

	"kite-agent/internal/agent"
	"kite-agent/internal/config"
	"kite-agent/internal/perm"
)

// TestBuildCommandsIncludesDSHStandard：/commands 目录要含 DSH 的标准六条
// （compact/export/feedback/goal/permission/plan）+ 本机的 help/status/model/perm/todos；
// /help 的文本要把它们都列出来（手机输入 /help 能看到）。
func TestBuildCommandsIncludesDSHStandard(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Load("", dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	gate := perm.New(perm.Workspace)
	reg := buildCommands(cfg, gate, agent.NewTodoStore())
	names := map[string]bool{}
	for _, it := range reg.Items() {
		names[it.Name] = true
		switch it.Name {
		case "feedback", "goal", "permission", "plan":
			if it.Description == "" || it.Input == nil || it.Input.Hint == "" {
				t.Errorf("DSH 命令 %s 缺 description/hint: %+v", it.Name, it)
			}
		case "compact", "export":
			if it.Description == "" {
				t.Errorf("DSH 命令 %s 缺 description: %+v", it.Name, it)
			}
		}
	}
	for _, want := range []string{"compact", "export", "feedback", "goal", "permission", "plan", "help", "status", "model", "perm", "todos"} {
		if !names[want] {
			t.Errorf("命令目录缺少 /%s（实得 %v）", want, names)
		}
	}
	help := reg.HelpText()
	for _, want := range []string{"/compact", "/permission", "/plan", "/help"} {
		if !strings.Contains(help, want) {
			t.Errorf("/help 文本缺 %s: %q", want, help)
		}
	}
}
