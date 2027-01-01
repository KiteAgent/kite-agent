package llm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 供应商无关的失败码。取值与 DSH 的 LLM_FAILURE_CODES 对齐，
// 这样同一套策略可以直接照搬（来源：@deepseek-ai/dsh-llm 0.4.0-rc.2）。
const (
	// CodeRateLimit 是 429。
	CodeRateLimit = "RATE_LIMIT"
	// CodeServer 是 5xx。
	CodeServer = "SERVER"
	// CodeTimeout 是请求超时。
	CodeTimeout = "TIMEOUT"
	// CodeTransport 是网络层错误（连接被拒、DNS 失败、连接中途断开）。
	CodeTransport = "TRANSPORT"
	// CodeAborted 是调用方取消。
	CodeAborted = "ABORTED"
	// CodeAuth 是 401 / 403。
	CodeAuth = "AUTH"
	// CodeInvalidRequest 是 400 一类（参数、模型名等）。
	CodeInvalidRequest = "INVALID_REQUEST"
	// CodeEmptyResponse 是 HTTP 200 但既无文本也无工具调用。
	CodeEmptyResponse = "EMPTY_RESPONSE"
)

// RequestError 是带失败码的请求错误。
//
// 拆分出 Code 是为了让重试策略按码判定，而不是解析错误字符串。
type RequestError struct {
	// Code 是供应商无关的失败码
	Code string
	// Status 是 HTTP 状态码（0 表示没有 HTTP 响应）
	Status int
	// RetryAfter 是服务端要求的重试等待（来自 Retry-After 头）
	RetryAfter time.Duration
	// Err 是原始错误
	Err error
}

// Error 实现 error。
func (e *RequestError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Code, e.Err)
	}
	return e.Code
}

// Unwrap 支持 errors.Is/As。
func (e *RequestError) Unwrap() error { return e.Err }

// RetryPolicy 是重试策略。
//
// 默认值与 DSH 的 dsh-llm 默认策略一致：
// maxRetries=5、initialDelayMs=500、maxDelayMs=10000、jitterRatio=0.1，
// 可重试码为 [EMPTY_RESPONSE, RATE_LIMIT, SERVER, TIMEOUT, TRANSPORT]。
type RetryPolicy struct {
	// Mode 取 "normal"（受 MaxRetries 限制）或 "always"（不限次数）
	Mode string `json:"mode"`
	// MaxRetries 是 normal 模式下的最大重试次数
	MaxRetries int `json:"maxRetries"`
	// RetryableCodes 是可重试的失败码
	RetryableCodes []string `json:"retryableCodes"`
	// InitialDelayMs 是首次重试的基础等待
	InitialDelayMs int `json:"initialDelayMs"`
	// MaxDelayMs 是单次等待上限
	MaxDelayMs int `json:"maxDelayMs"`
	// JitterRatio 是抖动比例（0 表示无抖动）
	JitterRatio float64 `json:"jitterRatio"`
}

// DefaultRetryPolicy 返回与 DSH 默认值一致的策略。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		Mode:           "normal",
		MaxRetries:     5,
		RetryableCodes: []string{CodeEmptyResponse, CodeRateLimit, CodeServer, CodeTimeout, CodeTransport},
		InitialDelayMs: 500,
		MaxDelayMs:     10000,
		JitterRatio:    0.1,
	}
}

// Enabled 表示策略是否启用。
func (p RetryPolicy) Enabled() bool {
	return p.Mode != "" && len(p.RetryableCodes) > 0
}

// Retryable 判断某个失败码是否可重试。
func (p RetryPolicy) Retryable(code string) bool {
	if p.Mode == "always" {
		return true
	}
	for _, c := range p.RetryableCodes {
		if c == code {
			return true
		}
	}
	return false
}

// Delay 计算第 retry 次重试的等待时长（retry 从 1 开始）。
//
// 公式与 DSH 一致：
//
//	exponential = min(initial * 2^(min(retry-1, 1024)), max)
//	jitter      = 1 - jitterRatio + 2*jitterRatio*random()
//	delay       = min(exponential * jitter, max)
func (p RetryPolicy) Delay(retry int, rnd func() float64) time.Duration {
	if rnd == nil {
		rnd = rand.Float64
	}
	initial := p.InitialDelayMs
	maxDelay := p.MaxDelayMs
	if initial <= 0 {
		initial = 500
	}
	if maxDelay <= 0 {
		maxDelay = 10000
	}
	exp := minInt(retry-1, 1024)
	exponential := float64(initial) * math.Pow(2, float64(exp))
	if exponential > float64(maxDelay) {
		exponential = float64(maxDelay)
	}
	jitter := 1 - p.JitterRatio + 2*p.JitterRatio*rnd()
	d := exponential * jitter
	if d > float64(maxDelay) {
		d = float64(maxDelay)
	}
	if d < 0 {
		d = 0
	}
	return time.Duration(d) * time.Millisecond
}

// AllowRetry 判断是否还应该继续重试。
func (p RetryPolicy) AllowRetry(attempt int) bool {
	if p.Mode == "always" {
		return true
	}
	return attempt <= p.MaxRetries
}

// classifyHTTP 把 HTTP 状态码翻译成失败码。
func classifyHTTP(status int) string {
	switch {
	case status == 429:
		return CodeRateLimit
	case status >= 500:
		return CodeServer
	case status == 401 || status == 403:
		return CodeAuth
	case status == 408:
		return CodeTimeout
	default:
		return CodeInvalidRequest
	}
}

var (
	contextDeadlineExceeded = context.DeadlineExceeded
	contextCanceled         = context.Canceled
)

// classifyTransport 把网络错误翻译成失败码。
func classifyTransport(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, contextDeadlineExceeded) || errors.Is(err, contextCanceled) {
		// 超时与取消要分开：取消不该重试
		if errors.Is(err, contextCanceled) {
			return CodeAborted
		}
		return CodeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return CodeTimeout
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline"):
		return CodeTimeout
	case strings.Contains(msg, "reset by peer"), strings.Contains(msg, "broken pipe"),
		strings.Contains(msg, "connection refused"), strings.Contains(msg, "no such host"),
		strings.Contains(msg, "eof"), strings.Contains(msg, "connection aborted"):
		return CodeTransport
	default:
		return CodeTransport
	}
}

// parseRetryAfter 解析 Retry-After 头。
// 支持两种形式：秒数（整数）与 HTTP 日期。
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
