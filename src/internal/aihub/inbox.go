package aihub

// 会话级待发队列（对齐 DSH 宿主投影的 `inbox`）。
//
// DSH 把待发行按组放在 `inbox['next-step']`（插话：正在跑的那一轮会取走）与
// `inbox['next-turn']`（排队：本轮结束后转正成新一轮）；移动端把两组**摊平**成
// `session/queue` 帧的 `items`，`placement` 分别是 `steering` / `queued`：
//
//	{ id, placement, message: { id, content, source?, clientMessageId? } }
//
// 三个必须守住的形状（DSH event-synthesis.js queueItems 的注释）：
//
//  1. `message.id` 用宿主行自己的 id —— App 靠它与正文去重；没有 id 的行只能丢。
//  2. `source.rpcId = "mobile:<clientMessageId>"` 必须带上 —— App 靠它把队列行认给
//     自己那条乐观行，只给 `{id, content}` 会把同一句话画两条。
//  3. 只摊平用户本人说的话（DSH 按 `source.kind` 过滤系统注入）。我们这条队列里的
//     行全部来自 /session/send，本来就只有用户的话，所以不再过滤。
//
// 有界：超过 max 条拒绝并回明确错误 —— 静默丢弃会让用户以为发出去了。

import (
	"errors"
	"sync"
	"time"
)

const (
	// inboxMaxItems 是每条会话的待发行上限。
	inboxMaxItems = 20
	// inboxKindSteer 是插话（进 next-step，placement=steering）。
	inboxKindSteer = "steer"
	// inboxKindQueue 是排队（进 next-turn，placement=queued）。
	inboxKindQueue = "queue"
)

// ErrInboxFull 是队列已满。
var ErrInboxFull = errors.New("待发队列已满（上限 20 条）：请先处理排队中的消息，或等当前回合结束")

// ErrInboxItemNotFound 是按 id 找不到待发行（含跨会话）。
var ErrInboxItemNotFound = errors.New("待发消息不存在或已发出")

// inboxItem 是一条待发行。
type inboxItem struct {
	// ID 是宿主侧标识（与 session/queue 快照、queue/update 的 itemId 一致）。
	ID string `json:"id"`
	// Kind 取 steer / queue（决定 placement）。
	Kind string `json:"kind"`
	// Text 是交给模型的纯文本。
	Text string `json:"text"`
	// Content 是 App 侧形状（DSH 的 `[{type:'text',text}]`），编辑时原地替换。
	Content []any `json:"content"`
	// ClientMessageID 是 App 的关联键（`mobile-…`），折成 source.rpcId。
	ClientMessageID string `json:"clientMessageId,omitempty"`
	// SessionID 是归属会话：跨会话查不到（这就是越权闸门）。
	SessionID string `json:"sessionId"`
	// CreatedAt 是入队时刻（毫秒）。
	CreatedAt int64 `json:"createdAt"`
}

// Placement 是 DSH 的语义标记：steering 只作回执，queued 进排队条。
func (it *inboxItem) Placement() string {
	if it != nil && it.Kind == inboxKindSteer {
		return "steering"
	}
	return "queued"
}

// Row 是 `session/queue` 帧里的一行（形状对齐 DSH queueItems）。
func (it *inboxItem) Row() map[string]any {
	body := map[string]any{"id": it.ID, "content": it.Content}
	if it.ClientMessageID != "" {
		// 投递身份：App 的 claimRow 按 `mobile:` 前缀把队列行认给自己的乐观行。
		body["source"] = map[string]any{
			"kind": "user", "rpcId": "mobile:" + it.ClientMessageID,
			"clientMessageId": it.ClientMessageID,
		}
		body["clientMessageId"] = it.ClientMessageID
	}
	return map[string]any{"id": it.ID, "placement": it.Placement(), "message": body}
}

// Inbox 是所有会话的待发队列（按 sessionId 隔离）。
type Inbox struct {
	mu   sync.Mutex
	max  int
	rows map[string][]*inboxItem
}

// NewInbox 构造队列存储；max <= 0 时用 inboxMaxItems。
func NewInbox(max int) *Inbox {
	if max <= 0 {
		max = inboxMaxItems
	}
	return &Inbox{max: max, rows: map[string][]*inboxItem{}}
}

// Limit 返回单会话上限。
func (b *Inbox) Limit() int {
	if b == nil {
		return inboxMaxItems
	}
	return b.max
}

// Add 入队。超上限回 ErrInboxFull。
func (b *Inbox) Add(sessionID string, it *inboxItem) error {
	if b == nil {
		return errors.New("待发队列未启用")
	}
	if sessionID == "" || it == nil || it.ID == "" || it.Text == "" {
		return errors.New("待发行缺少 id / 文本")
	}
	it.SessionID = sessionID
	if it.CreatedAt == 0 {
		it.CreatedAt = time.Now().UnixMilli()
	}
	if it.Kind != inboxKindSteer && it.Kind != inboxKindQueue {
		it.Kind = inboxKindQueue
	}
	if len(it.Content) == 0 {
		it.Content = []any{map[string]any{"type": "text", "text": it.Text}}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.rows[sessionID]) >= b.max {
		return ErrInboxFull
	}
	b.rows[sessionID] = append(b.rows[sessionID], it)
	return nil
}

// AddText 是 Add 的便捷入口（宿主侧与测试共用，避免各自拼 inboxItem）。
func (b *Inbox) AddText(sessionID, kind, id, text, clientMessageID string) error {
	return b.Add(sessionID, inboxItemFrom(kind, id, text, clientMessageID))
}

// Items 是当前快照（DSH 同形，已摊平；`next-turn` 在前、`next-step` 在后）。
func (b *Inbox) Items(sessionID string) []map[string]any {
	if b == nil || sessionID == "" {
		return []map[string]any{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := b.rows[sessionID]
	out := make([]map[string]any, 0, len(rows))
	// 分组顺序对齐 DSH：next-turn → queued，next-step → steering。
	for _, kind := range []string{inboxKindQueue, inboxKindSteer} {
		for _, it := range rows {
			if it.Kind == kind {
				out = append(out, it.Row())
			}
		}
	}
	return out
}

// Len 是某会话的待发行数。
func (b *Inbox) Len(sessionID string) int {
	if b == nil || sessionID == "" {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.rows[sessionID])
}

// Get 按 id 取一条；跨会话一律查不到。
func (b *Inbox) Get(sessionID, id string) (*inboxItem, bool) {
	if b == nil || sessionID == "" || id == "" {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, it := range b.rows[sessionID] {
		if it.ID == id {
			return it, true
		}
	}
	return nil, false
}

// Remove 摘掉一条，返回被摘掉的行。
func (b *Inbox) Remove(sessionID, id string) (*inboxItem, bool) {
	if b == nil || sessionID == "" || id == "" {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := b.rows[sessionID]
	for i, it := range rows {
		if it.ID != id {
			continue
		}
		b.rows[sessionID] = append(rows[:i:i], rows[i+1:]...)
		return it, true
	}
	return nil, false
}

// Edit 替换一条的正文（session/queue/update 的 action.kind="edit"）。
func (b *Inbox) Edit(sessionID, id string, content []any) (*inboxItem, error) {
	if len(content) == 0 {
		return nil, errors.New("编辑不能为空")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, it := range b.rows[sessionID] {
		if it.ID != id {
			continue
		}
		it.Content = content
		it.Text = textOfContent(content)
		return it, nil
	}
	return nil, ErrInboxItemNotFound
}

// TakeKind 摘掉某个 kind 的全部行（按入队顺序），供消费方转正/出队。
func (b *Inbox) TakeKind(sessionID, kind string) []*inboxItem {
	if b == nil || sessionID == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rows := b.rows[sessionID]
	var taken, keep []*inboxItem
	for _, it := range rows {
		if it.Kind == kind {
			taken = append(taken, it)
			continue
		}
		keep = append(keep, it)
	}
	if len(taken) == 0 {
		return nil
	}
	b.rows[sessionID] = keep
	return taken
}

// SetKind 改一条的投递位置（DSH 的 queue/update steer：排队行改插话，行**保留**）。
//
// DSH 的 App 侧 applyQueuePatch 对 `action.kind === 'steer'` 就是
// `item.placement = 'steering'` —— 行还在队列里，只是语义从「排队」变成「已插话」。
func (b *Inbox) SetKind(sessionID, id, kind string) (*inboxItem, error) {
	if kind != inboxKindSteer && kind != inboxKindQueue {
		return nil, errors.New("未知投递位置")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, it := range b.rows[sessionID] {
		if it.ID != id {
			continue
		}
		it.Kind = kind
		return it, nil
	}
	return nil, ErrInboxItemNotFound
}

// Clear 清空某会话的待发行（打断时用）。
func (b *Inbox) Clear(sessionID string) {
	if b == nil || sessionID == "" {
		return
	}
	b.mu.Lock()
	b.rows[sessionID] = nil
	b.mu.Unlock()
}

// textOfContent 从 `[{type:'text',text}]` 里折出纯文本（交给模型的那份）。
func textOfContent(content []any) string {
	out := ""
	for _, part := range content {
		m, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if t, ok := m["text"].(string); ok {
			out += t
		}
	}
	return out
}

// inboxItemFrom 构造一条待发行。
func inboxItemFrom(kind, id, text, clientMessageID string) *inboxItem {
	return &inboxItem{
		ID:              id,
		Kind:            kind,
		Text:            text,
		Content:         []any{map[string]any{"type": "text", "text": text}},
		ClientMessageID: clientMessageID,
	}
}
