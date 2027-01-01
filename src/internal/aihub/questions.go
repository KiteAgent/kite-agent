package aihub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// questionBroker 是「ask_user_question 工具 → 手机提问卡」的桥。
//
// 对齐 DSH lib/mobile/questions.js 的契约（App 的 streamFrame.ts 也认这一套）：
//
//	发（顶层帧，不套 session/event）：
//	  {type:"question/requested", sessionId, rpcId, questions:[
//	     {id, question, header?, options?:[{label, description?}], multiSelect?}]}
//	收：POST /question/respond {rpcId, sessionId, answer:{answers:[{id, selected:[...], custom?}]}}
//	回（顶层帧）：{type:"question/resolved", sessionId, questionRpcId, expired?}
//
// 与审批卡的区别：
//   - 审批是二值结论（allowed-once / rejected），靠 approvalId / rpcId 一次结算；
//   - 提问是「按题作答的一批」，结算帧用 `questionRpcId`（不是 rpcId），
//     回答在 `answer.answers[]` 里，每题一条（selected 可多选，custom 自由文本）；
//   - 被取消/超时收卡时带 `expired:true`。
type questionBroker struct {
	mu      sync.Mutex
	pending map[string]*questionEntry
	// publish 把一帧投进会话事件总线（由 Server 注入）。
	publish func(sessionID string, frame []byte)
}

type questionEntry struct {
	rpcID     string
	sessionID string
	questions []map[string]any
	ch        chan []map[string]any
}

// errQuestionNotPending 表示这条提问已不在等待（已答过/已超时/重启后丢失）。
// 端点据此回 not-pending（对齐 DSH 的 409 语义）。
var errQuestionNotPending = errors.New("这条提问已经不在等待回答")

// NewQuestionBroker 构造提问桥。
func NewQuestionBroker(publish func(string, []byte)) *questionBroker {
	return &questionBroker{
		pending: map[string]*questionEntry{},
		publish: publish,
	}
}

// Request 推一张提问卡并等待用户作答。
//
// timeout == 0 表示不限时（对齐 DSH 的 timeout:-1）；超时或 ctx 取消按「跳过」处理：
// 返回每题 `selected:[]` 的答案，且 resolved 帧带 expired:true（取消也收卡，避免挂着的卡）。
func (b *questionBroker) Request(ctx context.Context, sessionID string, questions []map[string]any, timeout time.Duration) ([]map[string]any, error) {
	skipped := skippedAnswers(questions)
	if b == nil {
		return skipped, fmt.Errorf("提问通道未初始化")
	}
	if sessionID == "" {
		return skipped, fmt.Errorf("提问请求缺少 sessionId")
	}
	if len(questions) == 0 {
		return skipped, fmt.Errorf("提问请求至少需要一个 question")
	}
	rpcID := "m-" + randomID(12)
	entry := &questionEntry{
		rpcID: rpcID, sessionID: sessionID,
		questions: questions,
		ch:        make(chan []map[string]any, 1),
	}
	b.mu.Lock()
	b.pending[rpcID] = entry
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, rpcID)
		b.mu.Unlock()
	}()

	b.emit(map[string]any{
		"type": "question/requested", "sessionId": sessionID, "rpcId": rpcID,
		"questions": questions,
	})

	var timerC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	select {
	case answers := <-entry.ch:
		b.emit(map[string]any{
			"type": "question/resolved", "sessionId": sessionID, "questionRpcId": rpcID,
		})
		return answers, nil
	case <-ctx.Done():
		// 取消：按跳过处理（不是错误，工具把空选择交回模型让它继续），并收卡。
		b.emit(map[string]any{
			"type": "question/resolved", "sessionId": sessionID, "questionRpcId": rpcID, "expired": true,
		})
		return skipped, nil
	case <-timerC:
		b.emit(map[string]any{
			"type": "question/resolved", "sessionId": sessionID, "questionRpcId": rpcID, "expired": true,
		})
		return skipped, nil
	}
}

// Resolve 处理 /question/respond 的回答批次。
//
// rawAnswers 是 App 的 `answer.answers`（[]any）。校验口径对齐 DSH 的 normalizeAnswers：
// 每题恰好一条、选中项为字符串数组、custom 可选；不合法时 entry 保留等待（可重答）。
func (b *questionBroker) Resolve(rpcID, sessionID string, rawAnswers any) error {
	if b == nil {
		return fmt.Errorf("提问通道未初始化")
	}
	b.mu.Lock()
	entry := b.pending[rpcID]
	b.mu.Unlock()
	if entry == nil || entry.sessionID != sessionID {
		return errQuestionNotPending
	}
	answers, err := normalizeQuestionAnswers(entry.questions, rawAnswers)
	if err != nil {
		return err
	}
	select {
	case entry.ch <- answers:
	default:
		return errQuestionNotPending
	}
	return nil
}

// Pending 返回某个会话尚未结算的提问数（诊断/自检用）。
func (b *questionBroker) Pending(sessionID string) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, e := range b.pending {
		if sessionID == "" || e.sessionID == sessionID {
			n++
		}
	}
	return n
}

func (b *questionBroker) emit(frame map[string]any) {
	if b.publish == nil {
		return
	}
	data, err := json.Marshal(frame)
	if err != nil {
		return
	}
	sid, _ := frame["sessionId"].(string)
	b.publish(sid, data)
}

// skippedAnswers 生成「全部跳过」的答案批（超时/取消时用；每題 selected 为空、无 custom）。
func skippedAnswers(questions []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(questions))
	for _, q := range questions {
		id, _ := q["id"].(string)
		out = append(out, map[string]any{"id": id, "selected": []any{}})
	}
	return out
}

// normalizeQuestionAnswers 校验并归一化回答批次（对齐 DSH normalizeAnswers）。
// 返回的答案按 questions 顺序排列，每题恰好一条，selected/custom 类型合法。
func normalizeQuestionAnswers(questions []map[string]any, raw any) ([]map[string]any, error) {
	list, ok := raw.([]any)
	if !ok {
		if m, ok2 := raw.([]map[string]any); ok2 {
			list = make([]any, 0, len(m))
			for _, v := range m {
				list = append(list, v)
			}
		} else {
			return nil, fmt.Errorf("answer.answers 必须是数组")
		}
	}
	if len(list) != len(questions) {
		return nil, fmt.Errorf("answer.answers 必须每题恰好一条")
	}
	byID := map[string]map[string]any{}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("answer.answers 的每一项必须是对象")
		}
		id, _ := m["id"].(string)
		if id == "" {
			return nil, fmt.Errorf("answer.answers 缺少 id")
		}
		if _, dup := byID[id]; dup {
			return nil, fmt.Errorf("answer.answers 中 id 重复: %s", id)
		}
		selRaw, ok := m["selected"].([]any)
		if !ok {
			if ss, ok2 := m["selected"].([]string); ok2 {
				selRaw = make([]any, 0, len(ss))
				for _, s := range ss {
					selRaw = append(selRaw, s)
				}
			} else {
				return nil, fmt.Errorf("answer %s 的 selected 必须是字符串数组", id)
			}
		}
		selected := make([]any, 0, len(selRaw))
		for _, v := range selRaw {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("answer %s 的 selected 必须是字符串数组", id)
			}
			selected = append(selected, s)
		}
		answer := map[string]any{"id": id, "selected": selected}
		if c, ok := m["custom"].(string); ok && c != "" {
			answer["custom"] = c
		}
		byID[id] = answer
	}
	out := make([]map[string]any, 0, len(questions))
	for _, q := range questions {
		id, _ := q["id"].(string)
		a, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("answer.answers 缺少问题 %s 的回答", id)
		}
		out = append(out, a)
	}
	return out, nil
}

// handleQuestionRespond 是 POST /api/mobile/v1/question/respond。
//
// 请求体（对齐 DSH）：{"rpcId":"…","sessionId":"…","answer":{"answers":[
//
//	{"id":"q1","selected":["A"],"custom":"可选"}]}}
//
// 成功回 {ok:true, accepted:true}；不合法回 bad-request；已结算回 not-pending（对齐 DSH 409）。
func (s *Server) handleQuestionRespond(ctx *Ctx) (int, any) {
	rpcID := strField(ctx.Body, "rpcId")
	sessionID := strField(ctx.Body, "sessionId")
	if rpcID == "" || sessionID == "" {
		return 200, errPayload("bad-request", "需要 { rpcId, sessionId, answer }")
	}
	if s.Questions == nil {
		return 200, errPayload("no-questioner", "本机没有可用的提问通道")
	}
	var rawAnswers any
	if answer, ok := ctx.Body["answer"].(map[string]any); ok {
		rawAnswers = answer["answers"]
	} else {
		rawAnswers = ctx.Body["answers"]
	}
	if err := s.Questions.Resolve(rpcID, sessionID, rawAnswers); err != nil {
		if errors.Is(err, errQuestionNotPending) {
			return 200, errPayload("not-pending", err.Error())
		}
		return 200, errPayload("bad-request", err.Error())
	}
	return 200, map[string]any{"ok": true, "accepted": true}
}
