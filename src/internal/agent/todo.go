package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// Todo 是一条待办。
type Todo struct {
	// Content 是事项内容
	Content string `json:"content"`
	// Status 取 "pending" / "in_progress" / "done"
	Status string `json:"status"`
}

// TodoStore 是会话级的待办列表。
//
// 参考 DSH 的 tool-todo：给模型一个可见的任务清单，让它能规划多步骤工作，
// 而不是把所有计划塞在回复里。
type TodoStore struct {
	mu    sync.RWMutex
	items []Todo
}

// NewTodoStore 构造空清单。
func NewTodoStore() *TodoStore { return &TodoStore{} }

// Set 整体替换清单。
func (s *TodoStore) Set(items []Todo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = make([]Todo, len(items))
	copy(s.items, items)
}

// List 返回当前清单的副本。
func (s *TodoStore) List() []Todo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Todo, len(s.items))
	copy(out, s.items)
	return out
}

// Summary 返回 "n/m 完成" 形式的摘要。
func (s *TodoStore) Summary() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	done := 0
	for _, it := range s.items {
		if it.Status == "done" {
			done++
		}
	}
	return fmt.Sprintf("%d/%d 完成", done, len(s.items))
}

// TodoWriteTool 写入任务清单。
type TodoWriteTool struct{ Store *TodoStore }

func (t *TodoWriteTool) Name() string { return "todo_write" }

func (t *TodoWriteTool) Description() string {
	return "写入/更新任务清单（整体覆盖）。用于多步骤任务：先把计划写进去，每完成一步就更新状态。" +
		"status 取 pending / in_progress / done。"
}

func (t *TodoWriteTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"todos":{"type":"array","description":"完整清单（整体覆盖）","items":{
				"type":"object",
				"properties":{
					"content":{"type":"string","description":"事项内容"},
					"status":{"type":"string","enum":["pending","in_progress","done"]}
				},
				"required":["content","status"]
			}}
		},
		"required":["todos"]
	}`)
}

func (t *TodoWriteTool) Risk() perm.Risk { return perm.RiskRead }

func (t *TodoWriteTool) Run(_ context.Context, args json.RawMessage, _ *tool.Env) (string, error) {
	var a struct {
		Todos []Todo `json:"todos"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	for i, it := range a.Todos {
		switch it.Status {
		case "pending", "in_progress", "done":
		default:
			return "", fmt.Errorf("第 %d 项的 status 无效: %q（应为 pending / in_progress / done）", i+1, it.Status)
		}
	}
	if t.Store == nil {
		return "", fmt.Errorf("未初始化任务清单存储")
	}
	t.Store.Set(a.Todos)
	return fmt.Sprintf("已写入 %d 项（%s）", len(a.Todos), t.Store.Summary()), nil
}

// TodoReadTool 读取任务清单。
type TodoReadTool struct{ Store *TodoStore }

func (t *TodoReadTool) Name() string { return "todo_read" }

func (t *TodoReadTool) Description() string { return "读取当前任务清单与完成进度。" }

func (t *TodoReadTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

func (t *TodoReadTool) Risk() perm.Risk { return perm.RiskRead }

func (t *TodoReadTool) Run(_ context.Context, _ json.RawMessage, _ *tool.Env) (string, error) {
	if t.Store == nil {
		return "", fmt.Errorf("未初始化任务清单存储")
	}
	items := t.Store.List()
	if len(items) == 0 {
		return "(清单为空)", nil
	}
	out := ""
	for i, it := range items {
		mark := " "
		switch it.Status {
		case "done":
			mark = "✓"
		case "in_progress":
			mark = "▶"
		}
		out += fmt.Sprintf("%s %d. %s\n", mark, i+1, it.Content)
	}
	return fmt.Sprintf("%s（%s）\n%s", "任务清单", t.Store.Summary(), out), nil
}

var (
	_ tool.Tool = (*TodoWriteTool)(nil)
	_ tool.Tool = (*TodoReadTool)(nil)
)
