package main

// 「真机发图卡死」的流级回归锁。
//
// 根因：带图时 sendTurn 先预留 user 消息的 seq，随后 request/header 又现场
// 抢走中间号，于是 user/message 到达时 seq 已小于流的水位，被 stream.go 的
// 去重（`seq <= lastDelivered`）整条丢掉 —— App 拿不到自己的权威行，界面
// 永远停在「正在处理」。纯文本路径不预留号，所以不卡。
//
// 本测试**用真实的 handleSessionStream**（bus 订阅 + SSE 解码）跑一整轮带图
// 发送，断言：user/message 确实出现在流里，且所有带 seq 的帧严格单调递增。
//
// 同时锁住实时 image 块的形状：DSH 实测是**嵌套**的
// `{type:'image', attachment:{attachmentId, mediaType, width, height, bytes, name}}`
// 且不带 data；历史投影那边才是扁平 `{type:'image', attachmentId, ...}`。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"kite-agent/internal/agent"
	"kite-agent/internal/aihub"
	"kite-agent/internal/config"
	"kite-agent/internal/llm"
	"kite-agent/internal/tool"
)

type streamFrame struct {
	Type string         `json:"type"`
	Seq  int64          `json:"seq"`
	Data map[string]any `json:"data"`
}

// parseStreamFrames 把 SSE 响应体解成帧列表（只取 `data:` 行）。
func parseStreamFrames(body string) []streamFrame {
	var frames []streamFrame
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var f streamFrame
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &f) == nil {
			frames = append(frames, f)
		}
	}
	return frames
}

func TestImageTurnStreamKeepsUserMessage(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"看见了\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer model.Close()

	a := &agentAPI{cfg: &config.Config{BaseURL: model.URL, Model: "test-model", MaxSteps: 2, WorkDir: t.TempDir()},
		store: store, reg: tool.NewRegistry()}
	srv, err := aihub.NewServer("test", nil, aihub.WithAgent(a))
	if err != nil {
		t.Fatal(err)
	}
	a.bus = srv.Bus

	// 真实的 session/stream 处理函数（不经鉴权外壳，与 aihub 包内测试同口径）。
	streamFn := srv.Streams[aihub.APIBase+"session/stream"]
	if streamFn == nil {
		t.Fatal("session/stream 没注册")
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/api/mobile/v1/session/stream?sessionId=s1", nil).WithContext(ctx)
	c := &aihub.Ctx{R: req, Server: srv, Params: url.Values{"sessionId": {"s1"}}}
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- streamFn(c, rec) }()
	for i := 0; i < 500 && !srv.Bus.HasSubscribers("s1"); i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if !srv.Bus.HasSubscribers("s1") {
		t.Fatal("流没有订阅到 bus")
	}

	const aid = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	refs := []llm.AttachmentRef{{AttachmentID: aid, MediaType: "image/png", Name: "shot.png", Width: 640, Height: 480, Bytes: 10553}}
	if _, err := a.sendTurn(context.Background(), s, agent.NewControl(), "s1", "能看见吗",
		[]string{"data:image/png;base64,iVBORw0KGgo="}, refs); err != nil {
		t.Fatalf("sendTurn: %v", err)
	}

	// 等 turn/end 落到响应体（最多 3s）。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.Body.String(), `"type":"turn/end"`) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("流没有退出")
	}

	frames := parseStreamFrames(rec.Body.String())
	var userFrame *streamFrame
	lastSeq := int64(0)
	seen := make([]string, 0, len(frames))
	for i := range frames {
		f := &frames[i]
		if f.Seq > 0 {
			seen = append(seen, fmt.Sprintf("%s(%d)", f.Type, f.Seq))
			if f.Seq <= lastSeq {
				t.Errorf("seq 不单调：%s seq=%d 出现在 seq=%d 之后（去重会把这一帧丢掉）", f.Type, f.Seq, lastSeq)
			}
			lastSeq = f.Seq
		}
		if f.Type == "user/message" {
			userFrame = f
		}
	}
	if userFrame == nil {
		t.Fatalf("带图回合的流里没有 user/message（会被去重丢掉）。实收帧: %s", strings.Join(seen, " "))
	}

	// ── 实时 image 块必须是嵌套 attachment、不带 data ──
	content, _ := userFrame.Data["content"].([]any)
	var img map[string]any
	for _, raw := range content {
		p, _ := raw.(map[string]any)
		if p != nil && p["type"] == "image" {
			img = p
		}
	}
	if img == nil {
		t.Fatalf("user/message 没有 image 块：%v", content)
	}
	att, _ := img["attachment"].(map[string]any)
	if att == nil {
		t.Fatalf("实时 image 块应是嵌套 attachment（DSH 实测形状）：%v", img)
	}
	if att["attachmentId"] != aid {
		t.Errorf("attachmentId = %v", att["attachmentId"])
	}
	if _, leaked := img["data"]; leaked {
		t.Errorf("实时 image 块不该带 data：%v", img)
	}
	if _, flat := img["attachmentId"]; flat {
		t.Errorf("实时 image 块不该有扁平 attachmentId：%v", img)
	}

	// ── 历史投影不受影响：item.images 仍是扁平引用 ──
	items := a.Messages("s1")
	var userItem map[string]any
	for _, raw := range items {
		m, _ := raw.(map[string]any)
		if m != nil && m["role"] == "user" {
			userItem = m
		}
	}
	if userItem == nil {
		t.Fatal("历史里找不到 user item")
	}
	hist, _ := userItem["images"].([]any)
	if len(hist) == 0 {
		t.Fatalf("历史 item 没有 images：%v", userItem)
	}
	entry, _ := hist[0].(map[string]any)
	if entry["attachmentId"] != aid {
		t.Errorf("历史 images 条目应是扁平 attachmentId：%v", entry)
	}
	if _, nested := entry["attachment"]; nested {
		t.Errorf("历史 images 条目不该是嵌套形状：%v", entry)
	}
	if _, leaked := entry["data"]; leaked {
		t.Errorf("有 attachmentId 的历史条目不该带 data（互斥）：%v", entry)
	}
}
