package aihub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
)

// TurnStepWriter 是单个 sendTurn 的摘要索引。复用直播的 key、ordinal 与工具摘要，
// 清单不保存正文；单步工具详情独立限额、脱敏，收尾即释放。订阅者数量不影响计数。
type TurnStepWriter struct {
	bus       *EventBus
	id        string
	turn      int64
	mu        sync.Mutex
	store     *liveStepStore
	ordinal   int
	thinking  string
	details   map[string]map[string]any
	refs      map[string]stepRef
	ambiguous map[string]bool
	thoughts  map[int]*strings.Builder
}

func (b *EventBus) BeginTurnSteps(id string, turn int64) *TurnStepWriter {
	w := &TurnStepWriter{bus: b, id: id, turn: turn, store: newLiveStepStore(), details: make(map[string]map[string]any), refs: make(map[string]stepRef), ambiguous: make(map[string]bool), thoughts: make(map[int]*strings.Builder)}
	if b != nil {
		b.mu.Lock()
		delete(b.recentSteps, id)
		b.activeSteps.Store(id, w)
		b.mu.Unlock()
	}
	return w
}

func (w *TurnStepWriter) Close() {
	if w.bus != nil {
		w.bus.finishSteps(w)
	}
}

func (w *TurnStepWriter) Thinking(text ...string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.thinking == "" {
		w.ordinal++
		w.thinking = fmt.Sprintf("think:%d", w.ordinal)
		w.store.put(w.thinking, map[string]any{"kind": "think", "state": "running", "index": w.ordinal, "summary": ""})
		w.thoughts[w.ordinal] = &strings.Builder{}
	}
	if len(text) > 0 {
		w.thoughts[w.ordinal].WriteString(text[0])
	}
	return w.ordinal
}

func (w *TurnStepWriter) ToolCall(id, name, args, thoughtSummary string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.thinking != "" {
		st := w.store.steps[w.thinking]
		st["state"], st["summary"] = "ok", strings.Clone(thoughtSummary)
		w.thinking = ""
	}
	if id != "" {
		key := "tool:" + id
		if w.store.steps[key] != nil {
			w.ambiguous[key] = true
			delete(w.details, key)
		}
		w.store.put(key, map[string]any{"kind": "tool", "callId": id, "name": name, "state": "running", "summary": stepSummary(name, args)})
		if !w.ambiguous[key] && len(w.details) < maxLiveTools && len(id) <= maxCallID {
			w.details[key] = ToolStepDetail(name, args, "", "running", true)
		}
	}
}

func (w *TurnStepWriter) ToolResult(id string, failed bool, output ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st := w.store.steps["tool:"+id]; st != nil {
		st["state"] = "ok"
		if failed {
			st["state"] = "error"
		}
		if detail := w.details["tool:"+id]; detail != nil {
			detail["state"] = st["state"]
			delete(detail, "output")
			if len(output) > 0 {
				setStepOutput(detail, output[0], maxLiveOutput)
			}
		}
	}
}

func (b *EventBus) turnSteps(id string, turn int64) ([]any, bool) {
	if b == nil {
		return nil, false
	}
	v, ok := b.activeSteps.Load(id)
	if !ok {
		return nil, false
	}
	w := v.(*TurnStepWriter)
	if w.turn != turn {
		return nil, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	steps := make([]any, 0, len(w.store.order))
	for _, key := range w.store.order {
		steps = append(steps, maps.Clone(w.store.steps[key]))
	}
	return steps, true
}

// 生产宿主在同一个只读快照中提供未裁剪的步骤来源与结果位置。
type turnStepHistory interface {
	TurnStepHistory(sessionID string, turn int64) (items, results []any, found bool)
}

func (s *Server) stepsForTurn(id string, turn int64) ([]any, bool) {
	if live, ok := s.Bus.turnSteps(id, turn); ok {
		return live, true
	}
	var raw, results []any
	var found bool
	if src, ok := s.Agent.(turnStepHistory); ok {
		raw, results, found = src.TurnStepHistory(id, turn)
	} else if s.Messages != nil {
		raw = s.Messages(id)
		if s.ToolResults != nil {
			for callID, v := range s.ToolResults(id) {
				m, _ := v.(map[string]any)
				state := "ok"
				if m["isError"] == true {
					state = "error"
				}
				results = append(results, map[string]any{"callId": callID, "seq": m["seq"], "state": state})
			}
		}
	}
	var items []map[string]any
	var opener map[string]any
	for _, v := range raw {
		m, _ := v.(map[string]any)
		if t, ok := toInt64(m["turn"]); ok && t == turn {
			item := maps.Clone(m)
			if opener == nil && item["role"] == "user" {
				opener = item
			}
			items = append(items, item)
			found = true
		}
	}
	if !found {
		return nil, false
	}
	if opener == nil {
		// 压缩可能去掉开轮行，仍可从有明确轮号的工具调用折步骤。仅作折叠载体。
		opener = map[string]any{"role": "user", "turn": turn}
		items = append(items, opener)
	}
	foldTurnProcess(items, results, 0)
	tp, _ := opener["turnProcess"].(map[string]any)
	steps, _ := tp["steps"].([]any)
	return steps, true
}

const maxStepInteger = 1<<53 - 1

func positiveStepNumber(raw string) (int64, bool) {
	n, err := strconv.ParseUint(raw, 10, 53)
	return int64(n), err == nil && n > 0
}

// 每次输出都按字段白名单投影，不能把 {key,step} 包装或模型正文带给分页接口。
func publicTurnStep(st map[string]any) map[string]any {
	out := map[string]any{"kind": st["kind"]}
	for _, k := range []string{"name", "callId", "summary"} {
		if v, ok := st[k].(string); ok && (v != "" || k == "summary") {
			out[k] = v
		}
	}
	switch st["state"] {
	case "running", "ok", "error", "stopped":
		out["state"] = st["state"]
	}
	for _, k := range []string{"seq", "resultSeq", "index"} {
		if n, ok := toInt64(st[k]); ok && n >= -maxStepInteger && n <= maxStepInteger {
			out[k] = n
		}
	}
	return out
}

// JSON.stringify 的游标四元组。缺位填空串，不能把 index=0 当缺位。
func stepIdentity(st map[string]any) [4]any {
	fields := [4]any{"", "", "", ""}
	for i, key := range [...]string{"kind", "callId", "seq", "index"} {
		if v := st[key]; v != nil {
			fields[i] = v
		}
	}
	return fields
}

func parseStepCursor(raw string) ([4]any, bool) {
	var v []any
	if json.Unmarshal([]byte(raw), &v) != nil || len(v) != 4 || (v[0] != "think" && v[0] != "tool") {
		return [4]any{}, false
	}
	if _, ok := v[1].(string); !ok {
		return [4]any{}, false
	}
	for i := 2; i < 4; i++ {
		if v[i] == "" {
			continue
		}
		n, ok := v[i].(float64)
		if !ok || n != float64(int64(n)) || n < -maxStepInteger || n > maxStepInteger {
			return [4]any{}, false
		}
		v[i] = int64(n)
	}
	return [4]any(v), true
}

func stepJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

// GET /session/turn-steps：App 第一次展开空行也会调用，不仅是翻旧页。
func (s *Server) handleTurnSteps(ctx *Ctx) (int, any) {
	q := ctx.Params
	id := q.Get("sessionId")
	turn, ok := positiveStepNumber(q.Get("turn"))
	if !ok || strings.TrimSpace(id) == "" || strings.ContainsAny(id, "/\\\x00") || id == "." || id == ".." {
		return 400, errPayload("bad-request", "需要 sessionId 和有效的正整数 turn")
	}
	limit := int64(24)
	if raw := q.Get("limit"); raw != "" {
		limit, ok = positiveStepNumber(raw)
		if !ok || limit > 200 {
			return 400, errPayload("bad-request", "limit 必须是 1..200 的整数")
		}
	}
	if q.Has("parentSessionId") || q.Has("mode") {
		if strings.TrimSpace(q.Get("parentSessionId")) == "" || (q.Get("mode") != "one-shot" && q.Get("mode") != "continuable") {
			return 400, errPayload("bad-request", "子代理会话需要 parentSessionId 和有效 mode")
		}
		// 宿主暂不支持子会话地址；不能误读同 ID 的主会话。
		return 404, errPayload("turn-not-found", "找不到指定轮次")
	}
	steps, found := s.stepsForTurn(id, turn)
	if !found {
		return 404, errPayload("turn-not-found", "这一轮的步骤已经不在电脑上了")
	}
	var cursor [4]any
	if q.Has("cursor") {
		cursor, ok = parseStepCursor(q.Get("cursor"))
		if !ok {
			return 400, errPayload("bad-request", "游标无效")
		}
	}
	all := make([]any, 0, len(steps))
	seen := make(map[[4]any]bool)
	end := -1
	for _, v := range steps {
		st, _ := v.(map[string]any)
		if (st["kind"] != "think" && st["kind"] != "tool") || st["name"] == "ask_user_question" {
			continue
		}
		step := publicTurnStep(st)
		identity := stepIdentity(step)
		// 兼容已折过 tool 的消息来源；不能把 opener 和 blocks 中同一调用算两次。
		if seen[identity] {
			continue
		}
		seen[identity] = true
		if identity == cursor {
			end = len(all)
		}
		all = append(all, step)
	}
	if !q.Has("cursor") {
		end = len(all)
	}
	if end < 0 {
		return 400, errPayload("bad-request", "游标无效")
	}
	start := max(0, end-int(limit))
	page := all[start:end]
	// DSH bytes 实为 JS JSON.stringify(page).length，即 UTF-16 码元数。
	size := 0
	for _, r := range stepJSON(page) {
		size += utf16.RuneLen(r)
	}
	body := map[string]any{"ok": true, "steps": page, "hasMore": start > 0, "count": len(all), "bytes": size}
	if len(page) > 0 {
		body["nextCursor"] = stepJSON(stepIdentity(page[0].(map[string]any)))
	}
	return 200, body
}
