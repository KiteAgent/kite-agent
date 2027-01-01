package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"kite-agent/internal/perm"
)

// AskUserQuestionTool 是「向用户提一个（或一批）选择题」的工具。
//
// 参数与结果形状对齐 DSH 的 dsh-tool-ask-user：
//
//	参数：questions:[{id, question, header?, options?:[{label, description?}], multi_select?}]
//	      timeout: 等待秒数（默认 120；-1 表示一直等）
//	结果：{"answers":[{"id":"q1","selected":["A"],"custom":"可选"}]}
//
// 跳过语义：`selected` 为空且没有 `custom` = 用户跳过该题（超时/取消也按跳过处理）。
// 与 DSH 的差别：DSH 的限时提问超时后回 {pending:true}（题目仍可答），这里按调用方要求
// 简化成「超时即跳过」。
type AskUserQuestionTool struct {
	// Ask 由宿主注入（aihub.questionBroker.Request）：推卡并等待。
	Ask func(ctx context.Context, sessionID string, questions []map[string]any, timeout time.Duration) ([]map[string]any, error)
}

func (t *AskUserQuestionTool) Name() string { return "ask_user_question" }
func (t *AskUserQuestionTool) Description() string {
	return "向用户提问：需要确认、做选择或补充信息时使用。questions 里每题有 id / question，" +
		"可带 options（每个选项 {label, description?}）与 multi_select。回答以 JSON " +
		`{"answers":[{"id","selected":["标签"],"custom":"自由文本"}]} 返回；某题 selected 为空且无 custom ` +
		"表示用户跳过了该题，跳过不要当成授权，也不要重复问；超时/取消同样按跳过返回。"
}

// Risk 是只读：提问不修改任何东西，也不该触发越权审批（否则要先审批才让提问，卡两层）。
func (t *AskUserQuestionTool) Risk() perm.Risk { return perm.RiskRead }

func (t *AskUserQuestionTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"questions":{
				"type":"array",
				"description":"要问用户的问题列表",
				"items":{
					"type":"object",
					"properties":{
						"id":{"type":"string","description":"稳定的问题 id，会原样回显在答案里"},
						"question":{"type":"string","description":"问题正文"},
						"header":{"type":"string","description":"可选短标题（如 Confirm / Choose Mode）"},
						"options":{
							"type":"array",
							"description":"可选选项；推荐的那个放第一并加 (Recommended) 后缀",
							"items":{"type":"object","properties":{
								"label":{"type":"string","description":"选项短标签"},
								"description":{"type":"string","description":"一句话说明影响/取舍"}
							},"required":["label"]}
						},
						"multi_select":{"type":"boolean","description":"是否可多选，默认 false"}
					},
					"required":["id","question"]
				}
			},
			"timeout":{
				"type":"integer",
				"description":"等待用户回答的秒数（默认 120）；-1 表示一直等到用户作答或被取消"
			}
		},
		"required":["questions"]
	}`)
}

// askTimeoutMax 对齐 DSH 的 timeout 上限（2147483 秒）。
const askTimeoutMax = 2147483

type askQuestion struct {
	ID          string `json:"id"`
	Question    string `json:"question"`
	Header      string `json:"header"`
	MultiSelect bool   `json:"multi_select"`
	Options     []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

func (t *AskUserQuestionTool) Run(ctx context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Questions []askQuestion `json:"questions"`
		Timeout   *int          `json:"timeout"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	if len(a.Questions) == 0 {
		return "", fmt.Errorf("参数错误: questions 不能为空")
	}
	if t.Ask == nil || env == nil || env.SessionID == "" {
		return "", fmt.Errorf("当前环境不支持向用户提问（没有会话上下文或提问通道）")
	}
	// 默认 120 秒；-1 = 不限时。对齐 DSH 的 validateTimeout。
	timeout := 120 * time.Second
	if a.Timeout != nil {
		n := *a.Timeout
		if n == -1 {
			timeout = 0
		} else if n < 1 || n > askTimeoutMax {
			return "", fmt.Errorf("参数错误: timeout 必须是 -1 或 1..%d 的整数", askTimeoutMax)
		} else {
			timeout = time.Duration(n) * time.Second
		}
	}
	seen := map[string]bool{}
	questions := make([]map[string]any, 0, len(a.Questions))
	for i, q := range a.Questions {
		id := strings.TrimSpace(q.ID)
		if id == "" {
			return "", fmt.Errorf("参数错误: questions[%d].id 不能为空", i)
		}
		if seen[id] {
			return "", fmt.Errorf("参数错误: questions 里 id 重复: %s", id)
		}
		seen[id] = true
		question := strings.TrimSpace(q.Question)
		if question == "" {
			return "", fmt.Errorf("参数错误: questions[%d].question 不能为空", i)
		}
		m := map[string]any{"id": id, "question": question}
		if h := strings.TrimSpace(q.Header); h != "" {
			m["header"] = h
		}
		if len(q.Options) > 0 {
			opts := make([]any, 0, len(q.Options))
			for j, o := range q.Options {
				label := strings.TrimSpace(o.Label)
				if label == "" {
					return "", fmt.Errorf("参数错误: questions[%d].options[%d].label 不能为空", i, j)
				}
				om := map[string]any{"label": label}
				if d := strings.TrimSpace(o.Description); d != "" {
					om["description"] = d
				}
				opts = append(opts, om)
			}
			m["options"] = opts
		}
		if q.MultiSelect {
			m["multiSelect"] = true
		}
		questions = append(questions, m)
	}
	answers, err := t.Ask(ctx, env.SessionID, questions, timeout)
	if err != nil {
		return "", err
	}
	if answers == nil {
		answers = []map[string]any{}
	}
	out, err := json.Marshal(map[string]any{"answers": answers})
	if err != nil {
		return "", err
	}
	return string(out), nil
}
