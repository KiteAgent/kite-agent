package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/tool"
)

func TestMobileTitleRouteAndRecovery(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	var badTitles, goodTitles atomic.Int32
	endpoint := func(good bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 1 {
				t.Error("bad request")
				return
			}
			reply := "ok"
			if strings.Contains(req.Messages[0].Content, "会话标题生成器") {
				if !good {
					badTitles.Add(1)
					http.Error(w, "unavailable", 400)
					return
				}
				if req.Model != "chosen" || strings.Contains(req.Messages[1].Content, "/help") {
					t.Error("wrong title input or model")
				}
				reply = fmt.Sprintf("自动%d", goodTitles.Add(1))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", reply)
		}))
	}
	bad := endpoint(false)
	defer bad.Close()
	good := endpoint(true)
	defer good.Close()
	cfg := &config.Config{Active: "mockA", BaseURL: bad.URL, Model: "default", WorkDir: store.Dir(), Providers: map[string]config.Provider{"longcat2": {BaseURL: good.URL, Model: "chosen"}}}
	a := &agentAPI{cfg: cfg, store: store, reg: tool.NewRegistry(), titles: agent.NewTitleGenerator(llm.New(bad.URL, ""), cfg.Model, 24, 6)}
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a), aihub.WithRename(a.RenameSession), aihub.WithCommands(buildCommands(cfg, nil, agent.NewTodoStore()), nil))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus
	read := func(path string) map[string]any {
		_, v := srv.Routes[aihub.APIBase+path](&aihub.Ctx{Params: url.Values{"sessionId": {"s1"}}})
		return v.(map[string]any)
	}
	listTitle := func() string { return read("sessions")["items"].([]any)[0].(map[string]any)["title"].(string) }
	if listTitle() != "新会话" || badTitles.Load() != 0 {
		t.Fatal("empty title")
	}
	srv.Routes[aihub.APIBase+"session/send"](&aihub.Ctx{Body: map[string]any{"sessionId": "s1", "text": "/help"}})
	if badTitles.Load() != 0 || goodTitles.Load() != 0 {
		t.Fatal("command caused a title request")
	}
	ch, cancel := srv.Bus.Subscribe("*")
	defer cancel()
	send := func() {
		t.Helper()
		if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "fixture", nil); err != nil {
			t.Fatal(err)
		}
	}
	send()
	if badTitles.Load() != 1 || listTitle() != "新会话" {
		t.Fatal("failed title should remain empty")
	}
	if err := s.SetProvider("longcat2"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("chosen"); err != nil {
		t.Fatal(err)
	}
	send()
	if badTitles.Load() != 1 || goodTitles.Load() != 1 || listTitle() != "自动1" {
		t.Fatalf("title not recovered via session route: A=%d B=%d", badTitles.Load(), goodTitles.Load())
	}
	for range 4 {
		send()
	}
	if listTitle() != "自动2" || goodTitles.Load() != 2 {
		t.Fatal("sixth turn did not refresh")
	}
	rev := read("sessions")["revision"]
	monitorRev := read("monitor")["revision"]
	if err := a.RenameSession("s1", "manual"); err != nil {
		t.Fatal(err)
	}
	if rev == read("sessions")["revision"] || monitorRev == read("monitor")["revision"] {
		t.Fatal("title not covered by revision")
	}
	for range 6 {
		send()
	}
	if listTitle() != "manual" || read("session")["session"].(map[string]any)["title"] != "manual" || goodTitles.Load() != 2 {
		t.Fatal("manual title overwritten")
	}
	var titles int
	var prior float64
	for len(ch) > 0 {
		var e struct {
			Event struct {
				Type string         `json:"type"`
				Seq  float64        `json:"seq"`
				Data map[string]any `json:"data"`
			} `json:"event"`
		}
		if json.Unmarshal(<-ch, &e) != nil {
			t.Fatal("bad event")
		}
		if e.Event.Seq <= prior {
			t.Fatal("non-monotone event sequence")
		}
		prior = e.Event.Seq
		if e.Event.Type == "session/title" {
			titles++
			if e.Event.Data["title"] == nil || e.Event.Data["source"] == nil || e.Event.Data["messageSeqs"] == nil {
				t.Fatal("missing event fields")
			}
		}
	}
	if titles != 3 {
		t.Fatalf("got %d title events", titles)
	}
}

func TestMobileTitleFirstAndStaleCommit(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"generated\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer model.Close()
	a := &agentAPI{cfg: &config.Config{Active: "longcat2", BaseURL: model.URL, Model: "test-model", WorkDir: store.Dir()}, store: store, reg: tool.NewRegistry(), titles: agent.NewTitleGenerator(nil, "", 24, 6)}
	if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "u", nil); err != nil {
		t.Fatal(err)
	}
	if s.Meta.Title != "generated" || s.Meta.TitleSource != "provider" {
		t.Fatal("missing first title")
	}
	if err := a.RenameSession("s1", "fixed"); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMeta(); err != nil {
		t.Fatal(err)
	}
	if err := a.commitTitle("s1", "stale", s, map[string]any{"kind": "provider"}, nil); err != nil {
		t.Fatal(err)
	}
	latest, err := store.Open("s1")
	if err != nil {
		t.Fatal(err)
	}
	defer latest.Close()
	if latest.Meta.Title != "fixed" || latest.Meta.TitleSource != "user" {
		t.Fatal("stale commit won")
	}
	legacy, err := store.Create("legacy", "m", store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	legacy.Meta.Title = "old"
	legacy.Meta.Turns = 6
	if err := legacy.WriteMeta(); err != nil {
		t.Fatal(err)
	}
	a.maybeUpdateTitle(context.Background(), legacy, a.newRunner("legacy"), "longcat2")
	if legacy.Meta.Title != "old" {
		t.Fatal("unattributed legacy title overwritten")
	}
}
