package aihub

// 斜杠命令必须发 command/run → command/done 事件（App 用 structuralItemFromEvent 折命令行；
// 只回响应文本 App 不显示）。响应仍带 DSH 的 handledAs/commandResult。

import (
	"testing"

	"kite-agent/internal/command"
)

type cmdCaptureAgent struct {
	*testAgent
	events []map[string]any
}

func (a *cmdCaptureAgent) PublishCommandEvent(sessionID, eventType string, data map[string]any) {
	ev := map[string]any{"sessionId": sessionID, "type": eventType}
	for k, v := range data {
		ev[k] = v
	}
	a.events = append(a.events, ev)
}

func TestSlashCommandPublishesRunDoneEvents(t *testing.T) {
	srv, _ := newTestServer(t)
	agent := &cmdCaptureAgent{testAgent: &testAgent{}}
	srv.Agent = agent
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "help", Description: "列出可用命令", Run: func(*command.Context, string) (string, error) {
		return "可用命令：\n  /help 列出可用命令", nil
	}})
	srv.Commands = reg
	srv.CommandContext = func() *command.Context { return &command.Context{WorkDir: "/tmp"} }
	c := newTestClient(t, srv)
	c.pair()

	_, body := c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "content": []any{map[string]any{"type": "text", "text": "/help"}},
	})
	if body["handledAs"] != "command" || body["commandResult"] != "success" {
		t.Fatalf("响应 = %v，需 handledAs=command / commandResult=success", body)
	}
	if len(agent.events) != 2 {
		t.Fatalf("应发 run+done 两条事件，实得 %v", agent.events)
	}
	run, done := agent.events[0], agent.events[1]
	if run["type"] != "command/run" || run["name"] != "help" {
		t.Errorf("command/run = %v", run)
	}
	id, _ := run["commandId"].(string)
	if id == "" {
		t.Fatalf("commandId 不能为空: %v", run)
	}
	if done["type"] != "command/done" || done["commandId"] != id || done["kind"] != "success" {
		t.Errorf("command/done = %v", done)
	}
	if txt, _ := done["text"].(string); txt == "" {
		t.Errorf("command/done 应带 text: %v", done)
	}

	// 未知命令：同样发 run+done（error + 明确提示），而不是静默或发给模型
	agent.events = nil
	_, body = c.call("POST", "session/send", "", map[string]any{
		"sessionId": "s1", "content": []any{map[string]any{"type": "text", "text": "/nope"}},
	})
	if body["handledAs"] != "command" || body["commandResult"] != "error" {
		t.Fatalf("未知命令响应 = %v", body)
	}
	if len(agent.events) != 2 || agent.events[1]["kind"] != "error" {
		t.Fatalf("未知命令事件 = %v", agent.events)
	}
	if txt, _ := agent.events[1]["text"].(string); txt == "" {
		t.Errorf("未知命令应有明确提示文案")
	}
}
