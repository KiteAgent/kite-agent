package aihub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func decodeFrame(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("帧不是 JSON: %v (%s)", err, raw)
	}
	return m
}

// TestQuestionBrokerFrameAndAnswer：requested 帧形状（顶层、带 rpcId/questions）、
// 回答归一化、resolved 帧带 questionRpcId，且与审批卡的字段不同。
func TestQuestionBrokerFrameAndAnswer(t *testing.T) {
	frames := make(chan map[string]any, 8)
	b := NewQuestionBroker(func(sid string, raw []byte) { frames <- decodeFrame(t, raw) })

	questions := []map[string]any{
		{"id": "q1", "question": "选哪个？", "multiSelect": true,
			"options": []any{map[string]any{"label": "A"}, map[string]any{"label": "B", "description": "第二个"}}},
	}
	done := make(chan []map[string]any, 1)
	go func() {
		ans, err := b.Request(context.Background(), "s1", questions, 5*time.Second)
		if err != nil {
			t.Errorf("Request: %v", err)
		}
		done <- ans
	}()

	var req map[string]any
	select {
	case req = <-frames:
	case <-time.After(time.Second):
		t.Fatal("没收到 question/requested 帧")
	}
	if req["type"] != "question/requested" || req["sessionId"] != "s1" {
		t.Fatalf("requested 帧 = %v", req)
	}
	rpc, _ := req["rpcId"].(string)
	if !strings.HasPrefix(rpc, "m-") {
		t.Fatalf("rpcId = %q，want m- 前缀（DSH 同形）", rpc)
	}
	qarr, _ := req["questions"].([]any)
	if len(qarr) != 1 {
		t.Fatalf("questions = %v", req["questions"])
	}
	if _, hasMsg := req["message"]; hasMsg {
		t.Error("requested 帧不应套 message 字段")
	}

	if err := b.Resolve(rpc, "s1", []any{
		map[string]any{"id": "q1", "selected": []any{"A", "B"}, "custom": "补充"},
	}); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	select {
	case ans := <-done:
		if len(ans) != 1 || ans[0]["id"] != "q1" {
			t.Fatalf("answers = %v", ans)
		}
		sel, _ := ans[0]["selected"].([]any)
		if len(sel) != 2 || ans[0]["custom"] != "补充" {
			t.Fatalf("answer[0] = %v", ans[0])
		}
	case <-time.After(time.Second):
		t.Fatal("Request 没有返回")
	}
	select {
	case res := <-frames:
		if res["type"] != "question/resolved" || res["questionRpcId"] != rpc {
			t.Fatalf("resolved 帧 = %v（必须用 questionRpcId，不是 rpcId）", res)
		}
		if _, expired := res["expired"]; expired {
			t.Errorf("正常作答不应带 expired: %v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("没收到 question/resolved 帧")
	}
	if got := b.Pending("s1"); got != 0 {
		t.Errorf("结算后 pending = %d, want 0", got)
	}
}

// TestQuestionBrokerTimeoutSkips：超时按跳过处理 —— answers 每题 selected 为空、
// 无 custom；resolved 帧带 expired:true（App 据此显示「过期」，而不是卡一直挂着）。
func TestQuestionBrokerTimeoutSkips(t *testing.T) {
	frames := make(chan map[string]any, 8)
	b := NewQuestionBroker(func(sid string, raw []byte) { frames <- decodeFrame(t, raw) })
	questions := []map[string]any{{"id": "q1", "question": "?"}, {"id": "q2", "question": "??"}}
	ans, err := b.Request(context.Background(), "s1", questions, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if len(ans) != 2 {
		t.Fatalf("answers = %v", ans)
	}
	for i, a := range ans {
		sel, _ := a["selected"].([]any)
		if len(sel) != 0 {
			t.Errorf("超时后 answer[%d].selected = %v, want 空", i, a["selected"])
		}
		if _, ok := a["custom"]; ok {
			t.Errorf("跳过的题不应带 custom: %v", a)
		}
	}
	var res map[string]any
	deadline := time.After(time.Second)
	for res == nil {
		select {
		case f := <-frames:
			if f["type"] == "question/resolved" {
				res = f
			}
		case <-deadline:
			t.Fatal("没收到 resolved 帧")
		}
	}
	if res["expired"] != true {
		t.Fatalf("超时 resolved 帧应带 expired:true: %v", res)
	}
}

// TestQuestionBrokerCancelSkips：ctx 取消也按跳过处理并收卡（不能挂着一张永远可点的卡）。
func TestQuestionBrokerCancelSkips(t *testing.T) {
	frames := make(chan map[string]any, 8)
	b := NewQuestionBroker(func(sid string, raw []byte) { frames <- decodeFrame(t, raw) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan []map[string]any, 1)
	go func() {
		ans, err := b.Request(ctx, "s1", []map[string]any{{"id": "q1", "question": "?"}}, 0)
		if err != nil {
			t.Errorf("Request: %v", err)
		}
		done <- ans
	}()
	<-frames // requested
	cancel()
	select {
	case ans := <-done:
		if len(ans) != 1 {
			t.Fatalf("answers = %v", ans)
		}
		if sel, _ := ans[0]["selected"].([]any); len(sel) != 0 {
			t.Fatalf("取消后应为跳过: %v", ans[0])
		}
	case <-time.After(time.Second):
		t.Fatal("取消后 Request 没有返回")
	}
}

// TestQuestionBrokerRejectsBadAnswers：答案缺题/重复/多给都拒绝，且挂起项保留（可重答）。
func TestQuestionBrokerRejectsBadAnswers(t *testing.T) {
	b := NewQuestionBroker(func(string, []byte) {})
	questions := []map[string]any{{"id": "q1", "question": "?"}, {"id": "q2", "question": "??"}}
	done := make(chan struct{})
	go func() {
		_, _ = b.Request(context.Background(), "s1", questions, 0)
		close(done)
	}()
	// 等挂起项出现
	for i := 0; i < 50 && b.Pending("s1") == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	b.mu.Lock()
	var rpc string
	for k := range b.pending {
		rpc = k
	}
	b.mu.Unlock()
	if rpc == "" {
		t.Fatal("没有挂起项")
	}
	cases := []any{
		[]any{map[string]any{"id": "q1", "selected": []any{"A"}}},                                                  // 少一题
		[]any{map[string]any{"id": "q1", "selected": []any{"A"}}, map[string]any{"id": "q1", "selected": []any{}}}, // 重复 id
		[]any{map[string]any{"id": "q1", "selected": []any{1}}, map[string]any{"id": "q2", "selected": []any{}}},   // selected 非字符串
		"nope",
	}
	for i, bad := range cases {
		if err := b.Resolve(rpc, "s1", bad); err == nil {
			t.Errorf("case %d 应被拒绝", i)
		}
	}
	if b.Pending("s1") != 1 {
		t.Error("拒绝非法答案后挂起项应保留")
	}
	if err := b.Resolve(rpc, "other-session", []any{}); err == nil {
		t.Error("sessionId 不匹配应拒绝")
	}
	if err := b.Resolve(rpc, "s1", []any{
		map[string]any{"id": "q1", "selected": []any{}},
		map[string]any{"id": "q2", "selected": []any{"B"}},
	}); err != nil {
		t.Fatalf("合法答案应通过: %v", err)
	}
	<-done
}

// TestQuestionRespondRoute：POST /question/respond 的请求/响应契约（App 形状）。
func TestQuestionRespondRoute(t *testing.T) {
	srv, _ := newTestServer(t)
	client := newTestClient(t, srv)
	client.pair()

	frames := make(chan map[string]any, 8)
	srv.Questions = NewQuestionBroker(func(sid string, raw []byte) { frames <- decodeFrame(t, raw) })

	questions := []map[string]any{{"id": "q1", "question": "继续吗？", "options": []any{
		map[string]any{"label": "继续"}, map[string]any{"label": "停止"},
	}}}
	done := make(chan []map[string]any, 1)
	go func() {
		ans, _ := srv.Questions.Request(context.Background(), "s1", questions, 5*time.Second)
		done <- ans
	}()
	req := <-frames
	rpc := req["rpcId"].(string)

	// 非法的答案 → bad-request 且不结算
	_, body := client.call("POST", "question/respond", "", map[string]any{
		"rpcId": rpc, "sessionId": "s1", "answer": map[string]any{"answers": []any{}},
	})
	if body["ok"] != false {
		t.Fatalf("空 answers 应失败: %v", body)
	}
	if e, _ := body["error"].(map[string]any); e["code"] != "bad-request" {
		t.Errorf("error.code = %v, want bad-request", e["code"])
	}

	// 合法答案
	_, body = client.call("POST", "question/respond", "", map[string]any{
		"rpcId": rpc, "sessionId": "s1",
		"answer": map[string]any{"answers": []any{map[string]any{"id": "q1", "selected": []any{"继续"}}}},
	})
	if body["ok"] != true || body["accepted"] != true {
		t.Fatalf("respond 响应 = %v, want {ok:true, accepted:true}", body)
	}
	select {
	case ans := <-done:
		if len(ans) != 1 {
			t.Fatalf("answers = %v", ans)
		}
	case <-time.After(time.Second):
		t.Fatal("respond 后工具没有拿到答案")
	}
	// 再答一次 → not-pending
	_, body = client.call("POST", "question/respond", "", map[string]any{
		"rpcId": rpc, "sessionId": "s1",
		"answer": map[string]any{"answers": []any{map[string]any{"id": "q1", "selected": []any{"停止"}}}},
	})
	if e, _ := body["error"].(map[string]any); body["ok"] != false || e["code"] != "not-pending" {
		t.Fatalf("重复回答应 not-pending: %v", body)
	}
}
