package agent

import (
	"context"
	"sync"
)

// Control 是单轮对话的运行时控制句柄。
//
// 它解决两件事（对应 DSH 的 mode: "queue" | "steer"）：
//
//   - **插话（steer）**：用户在一轮还没结束时发消息，希望模型**在当前这轮里**就看到。
//     实现：把文本放进 steer 队列，循环在**每个模型回合开始前**取出来，
//     作为一条 user 消息插进历史。
//   - **排队（queue）**：用户发消息，但希望等当前这轮跑完再处理。
//     实现：放进 queue 队列；当前轮结束时若还有内容，循环不返回，继续下一轮。
//
// 另外它记录最近一次的部分输出，供"打断后给用户看做到了哪"。
type Control struct {
	mu      sync.Mutex
	steer   []SteerItem
	queue   []SteerItem
	cancel  context.CancelFunc
	partial string
	// stopped 标记是否被主动打断
	stopped bool
}

// SteerItem 是一条待发行的投递单位：文本 + 宿主侧的 id。
//
// id 不是装饰：inbox（session/queue 快照）按它定位行，`session/queue/update` 的
// edit / remove / steer 也按它找。没有 id 的行 App 认领不了，会被丢弃。
type SteerItem struct {
	// ID 是这条待发行的宿主侧标识（与 session/queue 快照里的 id 一致）。
	ID string
	// ClientMessageID 是 App 发消息时带的关联键（`mobile-…`）。
	ClientMessageID string
	// Text 是要交给模型的纯文本。
	Text string
}

// NewControl 构造一个控制句柄。
func NewControl() *Control { return &Control{} }

// SetCancel 登记取消函数（由运行方设置）。
func (c *Control) SetCancel(fn context.CancelFunc) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cancel = fn
	c.mu.Unlock()
}

// Steer 插话：注入到当前轮，下一个模型回合就能看到。
func (c *Control) Steer(text string) {
	c.SteerWithID("", "", text)
}

// SteerWithID 插话，并带上待发行 id 与客户端关联键。
func (c *Control) SteerWithID(id, clientMessageID, text string) {
	if c == nil || text == "" {
		return
	}
	c.mu.Lock()
	c.steer = append(c.steer, SteerItem{ID: id, ClientMessageID: clientMessageID, Text: text})
	c.mu.Unlock()
}

// Queue 排队：当前轮结束后再执行。
func (c *Control) Queue(text string) {
	c.QueueWithID("", "", text)
}

// QueueWithID 排队，并带上待发行 id 与客户端关联键。
func (c *Control) QueueWithID(id, clientMessageID, text string) {
	if c == nil || text == "" {
		return
	}
	c.mu.Lock()
	c.queue = append(c.queue, SteerItem{ID: id, ClientMessageID: clientMessageID, Text: text})
	c.mu.Unlock()
}

// TakeSteer 取走全部插话内容。
func (c *Control) TakeSteer() []string {
	items := c.TakeSteerItems()
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Text)
	}
	return out
}

// TakeSteerItems 取走全部插话（带 id）。
func (c *Control) TakeSteerItems() []SteerItem {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.steer) == 0 {
		return nil
	}
	out := c.steer
	c.steer = nil
	return out
}

// HasSteer 报告是否还有未消费的插话（steer 要在当前轮的下一个模型步继续跑）。
func (c *Control) HasSteer() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.steer) > 0
}

// TakeQueue 取走一条排队消息（没有则返回空）。
func (c *Control) TakeQueue() string {
	it := c.TakeQueueItem()
	return it.Text
}

// TakeQueueItem 取走一条排队消息（带 id；没有则零值）。
func (c *Control) TakeQueueItem() SteerItem {
	if c == nil {
		return SteerItem{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return SteerItem{}
	}
	next := c.queue[0]
	c.queue = c.queue[1:]
	return next
}

// Pending 返回排队与插话的数量（供状态展示）。
func (c *Control) Pending() (steered, queued int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.steer), len(c.queue)
}

// Interrupt 打断当前轮。
//
// 返回是否真的取消了一个正在运行的回合。
func (c *Control) Interrupt() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	fn := c.cancel
	c.stopped = true
	c.steer = nil
	c.queue = nil
	c.mu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

// Stopped 返回是否被主动打断过。
func (c *Control) Stopped() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

// SetPartial 记录当前已生成的文本（增量更新）。
func (c *Control) SetPartial(s string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.partial = s
	c.mu.Unlock()
}

// Partial 返回最近一次的部分输出。
func (c *Control) Partial() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.partial
}

// Reset 清空状态（开始新回合前调用）。
func (c *Control) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.partial = ""
	c.stopped = false
	c.mu.Unlock()
}
