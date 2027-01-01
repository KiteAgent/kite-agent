package aihub

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// TrafficSample 是一个采样点的累计字节数。
//
// 形状对齐 DSH 的 `/api/relay/traffic` 里 `samples[]` 的元素：
//
//	{"at": 1798694096239, "sentBytes": 12345, "receivedBytes": 6789}
//
// ★ 必须是**累计值**而不是增量：面板自己算差值求速率
// （`(p.sentBytes - f.sentBytes) / (p.at - f.at) * 1000`）。
// 给增量会让曲线变成一堆尖峰。
type TrafficSample struct {
	At            int64 `json:"at"`
	SentBytes     int64 `json:"sentBytes"`
	ReceivedBytes int64 `json:"receivedBytes"`
}

// TrafficMeter 统计进出字节并按秒采样。
//
// 采样窗口与 DSH 对齐：面板只画最近 6 分钟（`cj = 6`），
// 所以我们保留 6 分钟 + 一点余量的逐秒点。
const (
	trafficSampleEvery = time.Second
	trafficKeepSeconds = 400
)

// NewTrafficMeter 构造计量器。
func NewTrafficMeter() *TrafficMeter {
	return &TrafficMeter{
		since: time.Now().UnixMilli(),
	}
}

// TrafficMeter 是并发安全的字节计数器 + 采样环形缓冲。
type TrafficMeter struct {
	mu      sync.Mutex
	since   int64
	sent    int64
	recv    int64
	lastAt  int64
	samples []TrafficSample
	now     func() time.Time
}

// AddSent 累加发送字节。
func (m *TrafficMeter) AddSent(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	m.sent += n
	m.mu.Unlock()
}

// AddReceived 累加接收字节。
func (m *TrafficMeter) AddReceived(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	m.recv += n
	m.mu.Unlock()
}

// Snapshot 返回当前累计值与采样序列。
//
// 每次调用顺便补一个采样点（按秒节流），这样面板轮询时总是拿到最新的。
func (m *TrafficMeter) Snapshot() (since, sent, recv int64, samples []TrafficSample) {
	if m == nil {
		now := time.Now().UnixMilli()
		return now, 0, 0, []TrafficSample{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	nowMs := time.Now().UnixMilli()
	// 按秒采样：距上一个点不足 1 秒就不新增
	if nowMs-m.lastAt >= trafficSampleEvery.Milliseconds() {
		m.samples = append(m.samples, TrafficSample{
			At: nowMs, SentBytes: m.sent, ReceivedBytes: m.recv,
		})
		m.lastAt = nowMs
		// 超出窗口的丢掉，避免无限增长
		if len(m.samples) > trafficKeepSeconds {
			m.samples = m.samples[len(m.samples)-trafficKeepSeconds:]
		}
	}

	out := make([]TrafficSample, len(m.samples))
	copy(out, m.samples)
	return m.since, m.sent, m.recv, out
}

// countingWriter 包装 ResponseWriter，统计写出的字节。
type countingWriter struct {
	http.ResponseWriter
	meter *TrafficMeter
}

// Write 在真正写出后累加字节数。
func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.meter.AddSent(int64(n))
	return n, err
}

// Flush 保留 Flusher 接口（SSE 依赖它）。
func (w *countingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack 保留 Hijacker 接口。
//
// ★ WebSocket 升级（/mux）必须拿到底层连接。我们的中间件把 ResponseWriter
// 包了一层，如果这层不转发 Hijacker，`w.(http.Hijacker)` 会失败 →
// mux 回 500，App 只能降级到 SSE/轮询（实测踩过）。
func (w *countingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("mux: 底层连接不支持 Hijack")
}

// countingReader 包装请求体，统计读入的字节。
type countingReader struct {
	http.ResponseWriter
	r     *http.Request
	meter *TrafficMeter
}

// TrafficMiddleware 统计所有请求的进出字节。
//
// 这是「实时流量」卡片的数据来源。放在最外层，保证连 SSE 的流量也算进去
// （长连接推送是主要流量来源，漏掉它曲线就永远是 0）。
func TrafficMiddleware(meter *TrafficMeter, next http.Handler) http.Handler {
	if meter == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &countingWriter{ResponseWriter: w, meter: meter}
		if r.ContentLength > 0 {
			meter.AddReceived(r.ContentLength)
		}
		next.ServeHTTP(cw, r)
	})
}
