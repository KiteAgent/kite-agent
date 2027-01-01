package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

// SubagentTool 是 task 工具：派生一个子代理，给它独立的对话历史。
//
// 设计要点（参考 valen 的 task 子代理）：
//   - 子代理**不看父对话历史**，只拿到 task 描述，避免把父上下文的噪音带进去
//   - 子代理的结果是一段文本，作为工具结果回到父对话
//   - 深度限制防止无限递归（默认 2 层）
//   - 支持一次派生多个（并行），每个都是独立 goroutine
type SubagentTool struct {
	// NewChild 构造一个子 Runner。由 agent 包装配时注入，
	// 这样 tool 包不需要知道 Runner 的存在。
	NewChild func(depth int) *Runner
	// Depth 是当前深度。
	Depth int
	// MaxDepth 是允许的最大深度。
	MaxDepth int
}

func (t *SubagentTool) Name() string { return "task" }

func (t *SubagentTool) Description() string {
	return "派生子代理执行独立任务。子代理有独立的对话历史，适合'调研某个问题''在子目录里做一批修改'这类不需要父上下文的活。" +
		"可一次派生多个（并行执行）。结果以文本返回。"
}

func (t *SubagentTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"task":{"type":"string","description":"单个子任务"},
			"tasks":{"type":"array","items":{"type":"string"},"description":"多个子任务（并行执行）。与 task 二选一"},
			"model":{"type":"string","description":"子代理使用的模型，默认继承父代理"}
		},
		"anyOf":[{"required":["task"]},{"required":["tasks"]}]
	}`)
}

func (t *SubagentTool) Risk() perm.Risk { return perm.RiskRead }

func (t *SubagentTool) Run(ctx context.Context, args json.RawMessage, env *tool.Env) (string, error) {
	var a struct {
		Task  string   `json:"task"`
		Tasks []string `json:"tasks"`
		Model string   `json:"model"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	tasks := a.Tasks
	if a.Task != "" {
		tasks = append([]string{a.Task}, tasks...)
	}
	if len(tasks) == 0 {
		return "", fmt.Errorf("task 与 tasks 不能同时为空")
	}
	if t.MaxDepth > 0 && t.Depth >= t.MaxDepth {
		return "", fmt.Errorf("已达到子代理最大深度 %d，不能再派生", t.MaxDepth)
	}

	type outcome struct {
		index  int
		result string
		err    error
	}
	results := make([]outcome, len(tasks))
	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Add(1)
		go func(i int, task string) {
			defer wg.Done()
			child := t.NewChild(t.Depth + 1)
			if child == nil {
				results[i] = outcome{index: i, err: fmt.Errorf("无法创建子代理")}
				return
			}
			if a.Model != "" {
				child.Model = a.Model
			}
			// 子代理有独立历史：不继承父对话
			res, _, err := child.Run(ctx, nil, task, nil)
			if err != nil {
				results[i] = outcome{index: i, err: err}
				return
			}
			results[i] = outcome{index: i, result: res.Text}
		}(i, task)
	}
	wg.Wait()

	var b strings.Builder
	failed := 0
	for i, r := range results {
		if len(tasks) > 1 {
			fmt.Fprintf(&b, "### 子任务 %d\n", i+1)
		}
		if r.err != nil {
			failed++
			fmt.Fprintf(&b, "（失败）%v\n", r.err)
			continue
		}
		b.WriteString(r.result)
		b.WriteString("\n")
	}
	if failed == len(tasks) {
		return "", fmt.Errorf("%d 个子任务全部失败", failed)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// SubagentRisk 是子代理工具的风险等级。
//
// 它声明为只读，是因为它自身不产生副作用；但它派生的子代理会带自己的
// 工具集与权限档位，权限检查在子代理内部对每个工具单独做。
const SubagentRisk = perm.RiskRead

var _ tool.Tool = (*SubagentTool)(nil)
