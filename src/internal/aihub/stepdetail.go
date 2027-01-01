package aihub

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	maxLiveTools      = 32
	maxLiveOutput     = 16 << 10
	maxCallID         = 512
	maxRefs           = 256
	maxRecentSessions = 64
	stepTTL           = 90 * time.Second
	detailTextMax     = 200000
)

// ThoughtDetail 返回该步真实推理正文；空正文时不以占位文案充数。
func ThoughtDetail(running bool, text string) map[string]any {
	d := map[string]any{"kind": "think", "text": "", "truncated": false}
	if running {
		d["live"] = true
		d["state"] = "running"
	} else {
		d["state"] = "ok"
	}
	if text == "" {
		return d
	}
	size := 0
	cut := len(text)
	for i, r := range text {
		size += utf16.RuneLen(r)
		if size > detailTextMax {
			cut = i
			break
		}
	}
	if cut < len(text) {
		d["text"] = text[:cut]
		d["truncated"] = true
	} else {
		d["text"] = strings.Clone(text)
	}
	return d
}

// 不转发原始参数。工具输出含疑似凭据、签名或嵌入图片时整段隐藏，避免只处理一行。
var privateLog = regexp.MustCompile(`(?i)(authorization|bearer\s|cookie|password|passwd|private[ _-]?key|api[ _-]?key|access[ _-]?key|token|secret|credential|signature|reasoning_content|<think>|data:image|-----begin|sk-[a-z0-9_-]{5,}|gh[pousr]_|github_pat_|akia[0-9a-z]{16}|[a-z0-9_+/=-]{40,}|://[^/\s]+:[^/\s]+@)`)

func setStepOutput(d map[string]any, output string, limit int) {
	if output == "" {
		return
	}
	if privateLog.MatchString(output) {
		d["output"] = "已隐藏可能包含敏感信息的工具输出。"
		return
	}
	if len(output) > limit {
		for limit > 0 && !utf8.RuneStart(output[limit]) {
			limit--
		}
		output = output[:limit]
		d["truncated"] = true
	}
	d["output"] = strings.Clone(output)
}

func ToolStepDetail(name, args, output, state string, live bool) map[string]any {
	d := map[string]any{"kind": "tool", "state": state}
	if len(name) <= 128 && !privateLog.MatchString(name) {
		d["name"] = name
	}
	// 仅展示允许公开的短描述或文件定位信息，不回传 command/content 等参数。
	var raw map[string]any
	if len(args) <= 64<<10 && json.Unmarshal([]byte(args), &raw) == nil {
		public := map[string]string{}
		for _, k := range []string{"description", "path", "file_path", "pattern"} {
			if v, ok := raw[k].(string); ok && v != "" && len(v) <= 256 && !privateLog.MatchString(v) {
				public[k] = v
			}
		}
		if len(public) > 0 {
			d["argsRaw"] = stepJSON(public)
		}
	}
	if live {
		d["live"] = true
		if state == "running" && d["argsRaw"] == nil {
			d["output"] = "工具正在运行。"
		}
	}
	setStepOutput(d, output, 200000)
	return d
}

type stepRef struct{ seq, index, resultSeq int64 }
type recentStepRefs struct {
	turn  int64
	until time.Time
	byKey map[string]stepRef
}

// BindStep 只接收本轮实际产生的直播身份和写入成功后的持久位置。
func (w *TurnStepWriter) BindStep(ordinal int, callID string, seq, resultSeq int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := "tool:" + callID
	index := int64(-1)
	if callID == "" {
		key = fmt.Sprintf("think:%d", ordinal)
		index = 0
	}
	if seq <= 0 || len(callID) > maxCallID || w.store.steps[key] == nil || w.ambiguous[key] {
		return
	}
	if _, exists := w.refs[key]; exists {
		delete(w.refs, key)
		w.ambiguous[key] = true
		return
	}
	if len(w.refs) < maxRefs {
		w.refs[key] = stepRef{seq, index, resultSeq}
	}
}

func (b *EventBus) finishSteps(w *TurnStepWriter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.details = nil
	if !b.activeSteps.CompareAndDelete(w.id, w) || len(w.refs) == 0 {
		return
	}
	if b.recentSteps == nil {
		b.recentSteps = make(map[string]*recentStepRefs)
	}
	if len(b.recentSteps) >= maxRecentSessions {
		var first string
		for k, v := range b.recentSteps {
			if first == "" || v.until.Before(b.recentSteps[first].until) {
				first = k
			}
		}
		delete(b.recentSteps, first)
	}
	b.recentSteps[w.id] = &recentStepRefs{turn: w.turn, until: time.Now().Add(stepTTL), byKey: maps.Clone(w.refs)}
	// 惰性检查保证端点不会使用过期位置；清理定时器只持有 bus，不捕获 writer。
	time.AfterFunc(stepTTL, b.expireStepRefs)
}

func (b *EventBus) expireStepRefs() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for id, r := range b.recentSteps {
		if !now.Before(r.until) {
			delete(b.recentSteps, id)
		}
	}
}

func (b *EventBus) currentRefs(id string, refs *recentStepRefs) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.recentSteps[id] == refs && time.Now().Before(refs.until)
}

func (b *EventBus) lookupStep(id, kind, callID string, index int64) (map[string]any, stepRef, *recentStepRefs) {
	if b == nil {
		return nil, stepRef{}, nil
	}
	key := "tool:" + callID
	if kind == "think" {
		key = fmt.Sprintf("think:%d", index)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if current, ok := b.activeSteps.Load(id); ok {
		w := current.(*TurnStepWriter)
		w.mu.Lock()
		defer w.mu.Unlock()
		if st := w.store.steps[key]; st != nil && !w.ambiguous[key] {
			if kind == "think" {
				ordinal, _ := st["index"].(int)
				d := ThoughtDetail(st["state"] == "running", w.thoughts[ordinal].String())
				d["live"] = true
				return d, stepRef{}, nil
			}
			return maps.Clone(w.details[key]), stepRef{}, nil
		}
	} else if r := b.recentSteps[id]; r != nil && time.Now().Before(r.until) {
		if ref, ok := r.byKey[key]; ok {
			return nil, ref, r
		}
	}
	return nil, stepRef{}, nil
}
