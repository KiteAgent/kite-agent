package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/config"
	"kite-agent/internal/tool"
)

func TestReadImageToolResultCarriesSourceAndHistoryImages(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	path := filepath.Join(t.TempDir(), "one.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_img","function":{"name":"read_image","arguments":"{\"path\":\"one.png\"}"}}]},"finish_reason":"tool_calls"}]}

`)
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}

`)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()
	reg := tool.NewRegistry()
	reg.Register(&tool.ReadImageTool{})
	a := &agentAPI{cfg: &config.Config{BaseURL: model.URL, Model: "test-model", MaxSteps: 3, WorkDir: filepath.Dir(path)}, store: store, reg: reg}
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus
	ch, cancel := srv.Bus.Subscribe("s1")
	defer cancel()
	if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "u", nil, nil); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	for len(ch) > 0 {
		var frame struct {
			Event map[string]any `json:"event"`
		}
		if json.Unmarshal(<-ch, &frame) != nil {
			t.Fatal("bad event")
		}
		if frame.Event["type"] == "tool/result" {
			result = frame.Event["data"].(map[string]any)
			break
		}
	}
	if result == nil {
		t.Fatal("missing tool result")
	}
	msg := result["message"].(map[string]any)
	src, _ := msg["source"].(map[string]any)
	if src["callId"] != "call_img" || msg["content"].([]any)[1].(map[string]any)["mediaType"] != "image/png" {
		t.Fatal("result lost source or image block")
	}
	if strings.TrimSpace(msg["content"].([]any)[1].(map[string]any)["data"].(string)) == "" {
		t.Fatal("empty image data")
	}
	items := a.Messages("s1")
	var found bool
	for _, v := range items {
		row := v.(map[string]any)
		images, _ := row["images"].([]any)
		if len(images) > 0 {
			found = true
			im := images[0].(map[string]any)
			if im["mediaType"] != "image/png" || im["data"] == "" {
				t.Fatal("history image invalid")
			}
		}
	}
	if !found {
		t.Fatal("history image missing")
	}
}
