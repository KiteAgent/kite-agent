package aihub

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStepLiveHTTPRetry(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	get := func(q string, want int) map[string]any {
		status, body := c.call("GET", "session/step", q, nil)
		if status != want || body["ok"] != (want == 200) {
			t.Fatalf("step status=%d, want %d", status, want)
		}
		d, _ := body["step"].(map[string]any)
		return d
	}
	w := srv.Bus.BeginTurnSteps("s1", 1)
	other := srv.Bus.BeginTurnSteps("s2", 1)
	defer other.Close()
	const q = "sessionId=s1&kind=think&index=1"
	get(q, 404)
	w.Thinking("当前思考")
	w.Thinking("更多")
	for range 2 {
		d := get(q, 200)
		if d["state"] != "running" || d["live"] != true || d["text"] != "当前思考更多" {
			t.Fatal("empty thought status")
		}
	}
	get(q+"&seq=500", 404)
	get("sessionId=s2&kind=think&index=1", 404)
	const tool = "sessionId=s1&kind=tool&callId=repeat"
	w.ToolCall("repeat", "read", `{"file_path":"x","command":"PRIVATE","password":"PRIVATE"}`, "PRIVATE")
	other.ToolCall("repeat", "read", `{}`, "")
	other.ToolResult("repeat", false, "other")
	if d := get(tool, 200); d["state"] != "running" || strings.Contains(stepJSON(d), "PRIVATE") {
		t.Fatal("unsafe running tool")
	}
	w.ToolResult("repeat", true, "failed")
	if d := get(tool, 200); d["state"] != "error" || d["output"] != "failed" {
		t.Fatal("result missing")
	}
	if get(strings.Replace(tool, "s1", "s2", 1), 200)["output"] != "other" {
		t.Fatal("session collision")
	}
	w.Close()
	get(q, 404)
	get(tool, 404)
}

func TestStepRefExpiryAndRotation(t *testing.T) {
	b := NewEventBus()
	old := b.BeginTurnSteps("s", 1)
	old.Thinking()
	old.BindStep(1, "", 7, -1)
	next := b.BeginTurnSteps("s", 2)
	next.Thinking()
	next.BindStep(1, "", 17, -1)
	next.Close()
	old.Close()
	_, ref, r := b.lookupStep("s", "think", "", 1)
	if r == nil || ref.seq != 17 || ref.index != 0 || r.turn != 2 {
		t.Fatal("late close overwrote newer turn")
	}
	if _, _, v := b.lookupStep("other", "think", "", 1); v != nil {
		t.Fatal("cross-session lookup")
	}
	b.mu.Lock()
	r.until = time.Now().Add(-time.Second)
	b.mu.Unlock()
	if _, _, v := b.lookupStep("s", "think", "", 1); v != nil || b.currentRefs("s", r) {
		t.Fatal("expired ref used")
	}
	b.expireStepRefs()
	b.mu.Lock()
	n := len(b.recentSteps)
	b.mu.Unlock()
	if n != 0 {
		t.Fatal("expired ref retained")
	}
	w := b.BeginTurnSteps("s", 3)
	w.Thinking()
	w.BindStep(1, "", 25, -1)
	w.BindStep(1, "", 26, -1)
	w.Close()
	if _, _, v := b.lookupStep("s", "think", "", 1); v != nil {
		t.Fatal("ambiguous identity resolved")
	}
}

func TestStepLimitAndRedaction(t *testing.T) {
	b := NewEventBus()
	w := b.BeginTurnSteps("s", 1)
	for i := 0; i < maxRefs+5; i++ {
		id := fmt.Sprint(i)
		w.ToolCall(id, "read", "{}", "")
		w.ToolResult(id, false, strings.Repeat("界", 6000))
		w.BindStep(0, id, int64(2*i+1), int64(2*i+2))
	}
	if len(w.details) > maxLiveTools || len(w.refs) > maxRefs {
		t.Fatal("cache over limit")
	}
	d, _, _ := b.lookupStep("s", "tool", "0", -1)
	if out := d["output"].(string); len(out) > maxLiveOutput || !utf8.ValidString(out) || d["truncated"] != true {
		t.Fatal("unsafe truncation")
	}
	w.Close()
	if w.details != nil {
		t.Fatal("retained live body")
	}
	for _, v := range []string{"API_KEY=PRIVATE", "Authorization: Bearer PRIVATE", "-----BEGIN PRIVATE KEY-----", "password: PRIVATE", "data:image/png;base64,PRIVATE"} {
		d := ToolStepDetail("read", `{"description":"token=PRIVATE"}`, v, "ok", false)
		if strings.Contains(stepJSON(d), "PRIVATE") {
			t.Fatal("leaked secret marker")
		}
	}
}
