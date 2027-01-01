package tool

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// TestAskUserQuestionTool：参数 → questions 帧字段（multiSelect/options），
// 结果以 DSH 的 {"answers":[…]} JSON 串返回；timeout 默认 120s、-1 = 不限时。
func TestAskUserQuestionTool(t *testing.T) {
	var got []map[string]any
	var gotTimeout time.Duration
	var gotSession string
	toolObj := &AskUserQuestionTool{Ask: func(_ context.Context, sessionID string, questions []map[string]any, timeout time.Duration) ([]map[string]any, error) {
		got = questions
		gotTimeout = timeout
		gotSession = sessionID
		return []map[string]any{{"id": "q1", "selected": []any{"A"}, "custom": "备注"}}, nil
	}}
	args := json.RawMessage(`{"questions":[{"id":"q1","question":"选哪个？","header":"确认","multi_select":true,` +
		`"options":[{"label":"A","description":"甲"},{"label":"B"}]}]}`)
	out, err := toolObj.Run(context.Background(), args, &Env{SessionID: "s1"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotSession != "s1" || gotTimeout != 120*time.Second {
		t.Errorf("session=%q timeout=%v", gotSession, gotTimeout)
	}
	var q map[string]any
	if err := json.Unmarshal([]byte(mustJSON(t, got[0])), &q); err != nil {
		t.Fatal(err)
	}
	if q["multiSelect"] != true || q["header"] != "确认" {
		t.Errorf("question frame = %v", q)
	}
	opts, _ := q["options"].([]any)
	if len(opts) != 2 {
		t.Fatalf("options = %v", q["options"])
	}
	var res struct {
		Answers []map[string]any `json:"answers"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("结果不是 JSON: %v (%s)", err, out)
	}
	if len(res.Answers) != 1 || res.Answers[0]["id"] != "q1" || res.Answers[0]["custom"] != "备注" {
		t.Errorf("answers = %v", res.Answers)
	}

	// timeout -1 = 不限时（0）
	if _, err := toolObj.Run(context.Background(), json.RawMessage(`{"questions":[{"id":"q","question":"?"}],"timeout":-1}`), &Env{SessionID: "s1"}); err != nil {
		t.Fatalf("timeout -1: %v", err)
	}
	if gotTimeout != 0 {
		t.Errorf("timeout -1 应传 0（不限时），实得 %v", gotTimeout)
	}
	// 非法：重复 id / 空问题 / 没有会话上下文
	if _, err := toolObj.Run(context.Background(), json.RawMessage(`{"questions":[{"id":"q","question":"?"},{"id":"q","question":"??"}]}`), &Env{SessionID: "s1"}); err == nil {
		t.Error("重复 id 应报错")
	}
	if _, err := toolObj.Run(context.Background(), json.RawMessage(`{"questions":[{"id":"q","question":" "}]}`), &Env{SessionID: "s1"}); err == nil {
		t.Error("空 question 应报错")
	}
	if _, err := toolObj.Run(context.Background(), args, &Env{}); err == nil {
		t.Error("没有 SessionID 应报错")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
