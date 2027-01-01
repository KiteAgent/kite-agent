package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/command"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/perm"
	"kite-agent/internal/tool"
)

func commandFixture(t *testing.T, a *agentAPI) *aihub.Server {
	t.Helper()
	cfg := a.cfg
	gate := a.gate
	todos := agent.NewTodoStore()
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a), aihub.WithHead(a.SessionHead), aihub.WithHistory(a.History), aihub.WithMessages(a.Messages), aihub.WithCommands(buildCommands(cfg, gate, todos), nil))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus
	return srv
}
func slash(t *testing.T, srv *aihub.Server, text string) map[string]any {
	t.Helper()
	_, raw := srv.Routes[aihub.APIBase+"session/send"](&aihub.Ctx{Body: map[string]any{"sessionId": "s1", "text": text}})
	return raw.(map[string]any)
}
func cmdHistory(srv *aihub.Server, after int64) []map[string]any {
	_, raw := srv.Routes[aihub.APIBase+"session/messages"](&aihub.Ctx{Params: url.Values{"sessionId": {"s1"}, "afterSeq": {fmt.Sprint(after)}}})
	return raw.(map[string]any)["items"].([]map[string]any)
}
func cmdReplay(t *testing.T, srv *aihub.Server, after int64) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	err := srv.Streams[aihub.APIBase+"session/stream"](&aihub.Ctx{R: req, Server: srv, Params: url.Values{"sessionId": {"s1"}, "lastSeq": {fmt.Sprint(after)}}}, rec)
	if err != nil {
		t.Fatal(err)
	}
	var evs []map[string]any
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line[6:]), &ev) != nil {
			t.Fatal("bad replay event")
		}
		if ev["seq"] != nil {
			evs = append(evs, ev)
		}
	}
	return evs
}
func TestMobileCommandHistory(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	makeAPI := func() *agentAPI {
		return &agentAPI{store: store, cfg: &config.Config{}, reg: tool.NewRegistry(), gate: perm.New(perm.View)}
	}
	a := makeAPI()
	srv := commandFixture(t, a)
	ch, cancel := srv.Bus.Subscribe("s1")
	defer cancel()
	for i, cmd := range []string{"/help", "/unknown"} {
		kind := []string{"success", "error"}[i]
		result := slash(t, srv, cmd)
		if result["commandResult"] != kind || len(ch) != 2 {
			t.Fatal("command did not finish")
		}
		var events [2]struct {
			Event struct {
				Seq  int64          `json:"seq"`
				Data map[string]any `json:"data"`
			} `json:"event"`
		}
		for j := range events {
			if json.Unmarshal(<-ch, &events[j]) != nil {
				t.Fatal("event")
			}
		}
		run, done := events[0].Event, events[1].Event
		page := cmdHistory(srv, run.Seq)
		if len(page) != 1 {
			t.Fatalf("after run got %d items, want 1", len(page))
		}
		row := page[0]
		if row["id"] != run.Data["commandId"] || row["id"] != done.Data["commandId"] || row["status"] != "done" || row["resultKind"] != kind || row["text"] != result["text"] || row["name"] != cmd[1:] || row["seq"] != done.Seq || row["turn"] != nil || row["role"] != nil {
			t.Fatal("bad command row")
		}
		if len(cmdHistory(srv, done.Seq)) != 0 {
			t.Fatal("repeated done")
		}
		if known, head := a.SessionHead("s1"); !known || head != done.Seq {
			t.Fatal("stale head")
		}
		if replay := cmdReplay(t, srv, run.Seq); len(replay) != 1 || replay[0]["type"] != "command/done" {
			t.Fatal("wrong resume")
		}
	}
	again := makeAPI()
	srv = commandFixture(t, again)
	if len(cmdHistory(srv, 0)) != 2 || len(cmdReplay(t, srv, 0)) != 4 {
		t.Fatal("reopen lost or duplicated commands")
	}
	opened, err := store.Open("s1")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if len(opened.Messages) != 0 || opened.Meta.Turns != 0 || len(opened.Meta.TurnEvents) > 0 || opened.Meta.Title != "" {
		t.Fatal("commands entered model history")
	}
	if again.seqOf("s1") <= 4 {
		t.Fatal("allocator regressed")
	}
}

func TestSessionHeadEmptySessionKnown(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	a := &agentAPI{store: store, cfg: &config.Config{}, reg: tool.NewRegistry(), gate: perm.New(perm.View)}
	if known, head := a.SessionHead("s1"); !known || head != 0 {
		t.Fatalf("empty session head known=%v seq=%d", known, head)
	}
	if known, _ := a.SessionHead("missing"); known {
		t.Fatal("missing session reported known")
	}
}
func TestMobileStatusSession(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	s.Meta.Provider = "longcat2"
	s.Meta.Model = "chosen"
	s.Meta.Turns = 3
	s.Meta.Title = "fixture"
	if err := s.WriteMeta(); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: llm.RoleAssistant, Content: "a", Usage: llm.Usage{PromptTokens: 123456, CompletionTokens: 999}}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Active: "mockA", Model: "default", Providers: map[string]config.Provider{"longcat2": {ContextWindow: 98765}}}
	a := &agentAPI{store: store, cfg: cfg, reg: tool.NewRegistry(), gate: perm.New(perm.Full), sessionPerm: map[string]perm.Level{"s1": perm.View}}
	a.reg.Register(&mockLogTool{})
	srv := commandFixture(t, a)
	st, err := a.SessionStats("s1")
	if err != nil {
		t.Fatal(err)
	}
	pressure := st["projections"].(map[string]any)["contextPressure"].(map[string]any)["pressureTokens"]
	text := slash(t, srv, "/status")["text"].(string)
	for _, want := range []string{"chosen", "longcat2", "仅可查看", "1 个：mock_log", "98765", "轮数      3", "fixture", fmt.Sprint(pressure), "估算"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing expected status field %s", want)
		}
	}
	if strings.Contains(text, "123456") || strings.Contains(text, "124455") {
		t.Fatal("cumulative usage presented as context")
	}
	delete(cfg.Providers, "longcat2")
	if unknown := slash(t, srv, "/status")["text"].(string); !strings.Contains(unknown, "窗口未知") {
		t.Fatal("unconfigured window reported as known")
	}
	if got := cmdHistory(srv, 0); len(got) != 3 || got[1]["text"] != text || got[1]["status"] != "done" {
		t.Fatal("status history changed after config change")
	}
}

func TestMobileCommandReconnectDuringRun(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	a := &agentAPI{store: store, cfg: &config.Config{}, reg: tool.NewRegistry(), gate: perm.New(perm.View)}
	srv := commandFixture(t, a)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv.Commands.Register(&command.Command{Name: "wait", Run: func(*command.Context, string) (string, error) { close(entered); <-release; return "fixture", nil }})
	initial, unsubscribe := srv.Bus.Subscribe("s1")
	go func() { defer close(finished); slash(t, srv, "/wait") }()
	<-entered
	var run, done struct {
		Event struct {
			Type string         `json:"type"`
			Seq  int64          `json:"seq"`
			Data map[string]any `json:"data"`
		} `json:"event"`
	}
	if len(initial) != 1 || json.Unmarshal(<-initial, &run) != nil {
		close(release)
		t.Fatal("missing run")
	}
	unsubscribe()
	resumed, stop := srv.Bus.Subscribe("s1")
	defer stop()
	before := cmdHistory(srv, run.Event.Seq)
	close(release)
	<-finished
	if len(before) != 0 || len(resumed) != 1 || json.Unmarshal(<-resumed, &done) != nil {
		t.Fatal("resume sequence")
	}
	if done.Event.Type != "command/done" || done.Event.Data["commandId"] != run.Event.Data["commandId"] || done.Event.Seq <= run.Event.Seq {
		t.Fatal("lost done")
	}
	for _, cursor := range []int64{0, run.Event.Seq} {
		items := cmdHistory(srv, cursor)
		if len(items) != 1 || items[0]["status"] != "done" || items[0]["id"] != run.Event.Data["commandId"] || items[0]["text"] != "fixture" {
			t.Fatal("wrong merged command")
		}
	}
}
