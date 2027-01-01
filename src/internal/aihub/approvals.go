package aihub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"kite-agent/internal/perm"
)

// approvalBroker 是「工具越权执行 → 手机审批卡片」的桥。
//
// 对齐 DSH lib/mobile/approvals.js 的契约：
//
//	发：{type:"approval/requested", sessionId, rpcId, approvalId, toolName, reason?, command?}
//	收：POST /approval/respond {rpcId, outcome:"allowed-once"|"rejected", reason?}
//	回：{type:"approval/resolved", sessionId, approvalId, outcome}
//
// ★ 这些是**顶层帧**，不是 session/event：App 的 deliverFrame 在交给会话
//
//	sink 之前就先认 `approval/requested`（见反编译 app.js:1586084-1586394）。
//	所以发布到 bus 时不能用 session/event 外壳包起来。
type approvalBroker struct {
	mu      sync.Mutex
	pending map[string]*approvalEntry
	// publish 把一帧投进会话事件总线（由 Server 注入）。
	publish func(sessionID string, frame []byte)
	// timeout 是等审批的最长时间（超过按拒绝处理，避免回合永久挂起）。
	timeout time.Duration
}

type approvalEntry struct {
	rpcID      string
	approvalID string
	sessionID  string
	toolName   string
	summary    string
	reason     string // 拒绝时用户填写的理由（随 resolved 帧回显，并交给模型）
	settled    bool
	ch         chan string // 收到 "allowed-once" / "rejected"
}

// errApprovalNotPending 表示这条审批已不在等待（已答/超时/重启丢失）。
var errApprovalNotPending = errors.New("这条审批已经不在等待结论")

// NewApprovalBroker 构造审批桥（publish 由 Server 注入，用于把卡片投进会话事件总线）。
func NewApprovalBroker(publish func(string, []byte)) *approvalBroker {
	return &approvalBroker{
		pending: map[string]*approvalEntry{},
		publish: publish,
		timeout: 30 * time.Minute,
	}
}

// Request 推一张审批卡并等待结论。返回 true 表示允许执行。
//
// ctx 取消（用户停止这一轮 / 客户端断开）也算拒绝，不能让它一直挂着。
func (b *approvalBroker) Request(ctx context.Context, sessionID, toolName, summary string) (bool, error) {
	if b == nil {
		return false, fmt.Errorf("审批通道未初始化")
	}
	if sessionID == "" {
		return false, fmt.Errorf("审批请求缺少 sessionId")
	}
	rpcID := randomID(12)
	approvalID := randomID(12)
	entry := &approvalEntry{
		rpcID: rpcID, approvalID: approvalID,
		sessionID: sessionID, toolName: toolName, summary: summary,
		ch: make(chan string, 1),
	}
	b.mu.Lock()
	b.pending[rpcID] = entry
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, rpcID)
		b.mu.Unlock()
	}()

	frame := map[string]any{
		"type": "approval/requested", "sessionId": sessionID,
		"rpcId": rpcID, "approvalId": approvalID,
	}
	if toolName != "" {
		frame["toolName"] = toolName
	}
	if summary != "" {
		frame["reason"] = summary
		frame["fact"] = summary
	}
	b.emit(frame)

	timer := time.NewTimer(b.timeout)
	defer timer.Stop()

	var outcome string
	select {
	case outcome = <-entry.ch:
	case <-ctx.Done():
		outcome = "rejected"
		b.emit(map[string]any{
			"type": "approval/resolved", "sessionId": sessionID,
			"approvalId": approvalID, "outcome": "cancelled",
		})
		return false, ctx.Err()
	case <-timer.C:
		outcome = "rejected"
		b.emit(map[string]any{
			"type": "approval/resolved", "sessionId": sessionID,
			"approvalId": approvalID, "outcome": "cancelled",
		})
		return false, fmt.Errorf("审批超时（%v），已按拒绝处理", b.timeout)
	}

	resolved := map[string]any{
		"type": "approval/resolved", "sessionId": sessionID,
		"approvalId": approvalID, "outcome": outcome,
	}
	if outcome != "allowed-once" && entry.reason != "" {
		resolved["reason"] = entry.reason
	}
	b.emit(resolved)
	if outcome != "allowed-once" && entry.reason != "" {
		// 拒绝理由要进工具结果（模型据此调整），Gate 会把 RejectedError 转成
		// 「用户拒绝了该操作：…：<reason>」。
		return false, &perm.RejectedError{Reason: entry.reason}
	}
	return outcome == "allowed-once", nil
}

// Resolve 处理 /approval/respond 的结论。
//
// 对齐 DSH approvals.js：校验 sessionId/approvalId（给了就校验）、outcome 只认
// allowed-once / rejected（调用方已归一化）、reason 截断后记在挂起项上（resolved
// 帧与工具拒绝原因都会带上）。
func (b *approvalBroker) Resolve(rpcID, sessionID, approvalID, outcome, reason string) error {
	if b == nil {
		return fmt.Errorf("审批通道未初始化")
	}
	b.mu.Lock()
	entry := b.pending[rpcID]
	b.mu.Unlock()
	if entry == nil {
		return errApprovalNotPending
	}
	if sessionID != "" && entry.sessionID != sessionID {
		return errApprovalNotPending
	}
	if approvalID != "" && entry.approvalID != approvalID {
		return errApprovalNotPending
	}
	b.mu.Lock()
	if entry.settled {
		b.mu.Unlock()
		return errApprovalNotPending
	}
	entry.settled = true
	entry.reason = reason
	b.mu.Unlock()
	select {
	case entry.ch <- outcome:
	default:
		return errApprovalNotPending
	}
	return nil
}

// Pending 返回某个会话尚未结算的审批数（诊断/自检用）。
func (b *approvalBroker) Pending(sessionID string) int {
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

func (b *approvalBroker) emit(frame map[string]any) {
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

func randomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
