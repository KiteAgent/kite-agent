package aihub

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
)

// 模拟 App 没有 inline/carried 步骤时第一次展开：无游标，只有一个步骤。
func TestTurnStepsLatestFirstOpen(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Messages = func(id string) []any {
		if id != "s1" {
			return nil
		}
		return []any{
			map[string]any{"role": "user", "turn": 1, "seq": 2},
			map[string]any{"role": "user", "turn": 2, "seq": 12,
				"turnProcess": map[string]any{"count": 1, "steps": []any{
					map[string]any{"kind": "think", "index": 0, "seq": 18, "summary": "摘要"},
				}}},
			map[string]any{"role": "assistant", "turn": 2, "seq": 18},
		}
	}
	c := newTestClient(t, srv)
	c.pair()
	code, page := c.call("GET", "session/turn-steps", "sessionId=s1&turn=2&limit=24", nil)
	steps, _ := page["steps"].([]any)
	if code != 200 || page["ok"] != true || len(steps) != 1 || page["count"] != float64(1) || page["hasMore"] != false {
		t.Fatalf("first open: http=%d ok=%v steps=%d error=%v", code, page["ok"], len(steps), page["error"])
	}
	st := steps[0].(map[string]any)
	if st["kind"] != "think" || st["seq"] != float64(18) || st["index"] != float64(0) || page["nextCursor"] != `["think","",18,0]` {
		t.Error("unexpected first-step identity")
	}
	_, old := c.call("GET", "session/turn-steps", "sessionId=s1&turn=1", nil)
	if old["ok"] != true || old["count"] != float64(0) || len(old["steps"].([]any)) != 0 || old["nextCursor"] != nil || old["hasMore"] != false || old["bytes"] != float64(2) {
		t.Fatal("known empty turn must not borrow steps from the latest turn")
	}
}

func TestTurnStepsPages(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	opener := withThinkSteps(textItem("u", "user", 2, 1), 4)
	items := []any{opener}
	for i := 0; i < 25; i++ {
		items = append(items, textItem("a", "assistant", int64(4+i), 1, map[string]any{
			"type": "tool-call", "id": fmt.Sprintf("c%d", i), "name": "read", "arguments": `{"path":"A<&>📁","body":"PRIVATE"}`,
		}))
	}
	srv.Messages = func(string) []any { return items }
	srv.ToolResults = func(string) map[string]any {
		return map[string]any{"c0": map[string]any{"seq": 31, "isError": true, "output": "PRIVATE"}}
	}
	query := "sessionId=s1&turn=1"
	code, page := c.call("GET", "session/turn-steps", query, nil)
	if code != 200 || page["count"] != float64(26) || page["hasMore"] != true || page["nextCursor"] != `["tool","c1",5,""]` {
		t.Fatal("expected newest 24 steps of 26")
	}
	steps := page["steps"].([]any)
	if len(steps) != 24 || steps[23].(map[string]any)["callId"] != "c24" {
		t.Fatal("wrong page order")
	}
	for _, step := range steps {
		if len(step.(map[string]any)) != 6 {
			t.Fatal("unexpected fields in tool summary")
		}
	}
	code, older := c.call("GET", "session/turn-steps", query+"&cursor="+url.QueryEscape(page["nextCursor"].(string)), nil)
	if code != 200 || older["count"] != float64(26) || older["hasMore"] != false || older["nextCursor"] != `["think","",4,0]` {
		t.Fatal("older page metadata")
	}
	steps = older["steps"].([]any)
	if len(steps) != 2 || steps[0].(map[string]any)["kind"] != "think" {
		t.Fatal("same-seq think precedes tool")
	}
	tool := steps[1].(map[string]any)
	if tool["callId"] != "c0" || tool["state"] != "error" || tool["resultSeq"] != float64(31) || strings.Contains(stepJSON(steps), "PRIVATE") {
		t.Fatal("incorrect public result reference")
	}
	want := `[{"kind":"think","index":0,"seq":4,"summary":"想一下"},{"kind":"tool","callId":"c0","name":"read","state":"error","seq":4,"resultSeq":31,"summary":"A<&>📁"}]`
	if older["bytes"] != float64(len(utf16.Encode([]rune(want)))) {
		t.Fatal("bytes must be JS string length")
	}
	_, empty := c.call("GET", "session/turn-steps", query+"&cursor="+url.QueryEscape(older["nextCursor"].(string)), nil)
	if len(empty["steps"].([]any)) != 0 || empty["nextCursor"] != nil || empty["hasMore"] != false || empty["bytes"] != float64(2) {
		t.Fatal("must stop at empty first boundary")
	}
	if opener["turnProcess"].(map[string]any)["count"] != 1 {
		t.Fatal("must not mutate source items")
	}
}

func TestTurnStepsBadRequests(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Messages = func(id string) []any {
		if id != "s1" {
			return nil
		}
		return []any{withThinkSteps(textItem("u", "user", 2, 1), 4)}
	}
	for _, query := range []string{
		"turn=1", "sessionId=s1", "sessionId=../s1&turn=1", "sessionId=s1&turn=0", "sessionId=s1&turn=+1",
		"sessionId=s1&turn=1.1", "sessionId=s1&turn=9007199254740992", "sessionId=s1&turn=1&limit=201",
		"sessionId=s1&turn=1&limit=0", "sessionId=s1&turn=1&mode=one-shot", "sessionId=s1&turn=1&cursor=",
		`sessionId=s1&turn=1&cursor=["think","","4",0]`, `sessionId=s1&turn=1&cursor=["think","",5,0]`,
		`sessionId=s1&turn=1&cursor=["think","",4,{}]`, `sessionId=s1&turn=1&cursor=["think","",4,0.5]`,
	} {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		status, v := srv.handleTurnSteps(&Ctx{Params: q})
		if status != 400 || v.(map[string]any)["error"].(map[string]any)["code"] != "bad-request" {
			t.Errorf("bad query %s: %d", query, status)
		}
	}
	for _, query := range []string{"sessionId=s2&turn=1", "sessionId=s1&turn=2", "sessionId=s1&turn=1&mode=one-shot&parentSessionId=p"} {
		q, _ := url.ParseQuery(query)
		status, v := srv.handleTurnSteps(&Ctx{Params: q})
		if status != 404 || v.(map[string]any)["error"].(map[string]any)["code"] != "turn-not-found" {
			t.Error("unknown turn or unsupported scope must not expose main session")
		}
	}
}

func TestTurnStepsProjection(t *testing.T) {
	srv, _ := newTestServer(t)
	call := map[string]any{"type": "tool-call", "id": "c", "name": "list"}
	srv.Messages = func(string) []any {
		return []any{
			map[string]any{"turn": 1, "role": "user", "turnProcess": map[string]any{"steps": []any{
				map[string]any{"kind": "tool", "name": "list", "seq": 4, "callId": "c", "argsRaw": "PRIVATE", "text": "PRIVATE", "key": "PRIVATE", "output": "PRIVATE"},
			}}},
			textItem("a", "assistant", 4, 1, call, map[string]any{"type": "tool-call", "id": "ask", "name": "ask_user_question"}),
			textItem("b", "assistant", 8, 2, call),
		}
	}
	for _, turn := range []string{"1", "2"} {
		status, v := srv.handleTurnSteps(&Ctx{Params: url.Values{"sessionId": {"s1"}, "turn": {turn}}})
		if status != 200 || v.(map[string]any)["count"] != 1 || strings.Contains(stepJSON(v), "PRIVATE") {
			t.Fatal("duplicated, missing, or non-public step")
		}
	}
}

func TestTurnStepsLiveIsolation(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Messages = func(string) []any { return []any{withThinkSteps(textItem("u", "user", 2, 1), 4)} }
	a := srv.Bus.BeginTurnSteps("s1", 2)
	b := srv.Bus.BeginTurnSteps("s2", 2)
	defer b.Close()
	a.Thinking()
	a.Thinking()
	a.ToolCall("x", "read", `{"path":"file","body":"PRIVATE"}`, "摘要")
	a.ToolCall("x", "read", `{"path":"file"}`, "")
	b.ToolCall("x", "list", `{}`, "")
	if srv.Bus.HasSubscribers("s1") {
		t.Fatal("fixture should have no SSE connection")
	}
	get := func(id, turn string) []any {
		code, p := srv.handleTurnSteps(&Ctx{Params: url.Values{"sessionId": {id}, "turn": {turn}}})
		if code != 200 {
			t.Fatalf("unexpected status %d", code)
		}
		return p.(map[string]any)["steps"].([]any)
	}
	first := get("s1", "2")
	if len(first) != 2 || first[0].(map[string]any)["index"] != int64(1) || strings.Contains(stepJSON(first), "PRIVATE") || first[1].(map[string]any)["name"] != "read" {
		t.Fatal("wrong live references")
	}
	a.ToolResult("x", true)
	a.Thinking()
	next := get("s1", "2")
	if len(next) != 3 || next[2].(map[string]any)["index"] != int64(2) || next[1].(map[string]any)["state"] != "error" || first[1].(map[string]any)["state"] != "running" {
		t.Fatal("live snapshot drift")
	}
	if get("s2", "2")[0].(map[string]any)["name"] != "list" || get("s1", "1")[0].(map[string]any)["seq"] != int64(4) {
		t.Fatal("cross-session/turn contamination")
	}
	newer := srv.Bus.BeginTurnSteps("s1", 3)
	a.Close()
	if len(get("s1", "3")) != 0 {
		t.Fatal("old writer survived rotation")
	}
	newer.Close()
	if _, ok := srv.Bus.activeSteps.Load("s1"); ok {
		t.Fatal("completed turn retained in memory")
	}
}

func TestTurnStepsConcurrentSnapshot(t *testing.T) {
	srv, _ := newTestServer(t)
	w := srv.Bus.BeginTurnSteps("s1", 1)
	defer w.Close()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 40; j++ {
				if i == 0 {
					id := fmt.Sprint(j)
					w.Thinking()
					w.ToolCall(id, "read", "{}", "")
					w.ToolResult(id, false)
					continue
				}
				status, v := srv.handleTurnSteps(&Ctx{Params: url.Values{"sessionId": {"s1"}, "turn": {"1"}}})
				p := v.(map[string]any)
				if status != 200 || len(p["steps"].([]any)) != min(24, p["count"].(int)) {
					t.Error("torn page")
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if steps, _ := srv.Bus.turnSteps("s1", 1); len(steps) != 80 {
		t.Fatalf("got %d steps", len(steps))
	}
}
