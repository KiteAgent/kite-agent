package llm

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestDefaultRetryPolicy 校验默认策略与 DSH 的 dsh-llm 默认值一致。
func TestDefaultRetryPolicy(t *testing.T) {
	p := DefaultRetryPolicy()
	if p.MaxRetries != 5 {
		t.Errorf("MaxRetries 应为 5，实得 %d", p.MaxRetries)
	}
	if p.InitialDelayMs != 500 {
		t.Errorf("InitialDelayMs 应为 500，实得 %d", p.InitialDelayMs)
	}
	if p.MaxDelayMs != 10000 {
		t.Errorf("MaxDelayMs 应为 10000，实得 %d", p.MaxDelayMs)
	}
	if p.JitterRatio != 0.1 {
		t.Errorf("JitterRatio 应为 0.1，实得 %v", p.JitterRatio)
	}
	// 五个可重试码（DSH: EMPTY_RESPONSE, RATE_LIMIT, SERVER, TIMEOUT, TRANSPORT）
	for _, code := range []string{CodeEmptyResponse, CodeRateLimit, CodeServer, CodeTimeout, CodeTransport} {
		if !p.Retryable(code) {
			t.Errorf("默认策略应可重试 %s", code)
		}
	}
	for _, code := range []string{CodeAuth, CodeInvalidRequest, CodeAborted} {
		if p.Retryable(code) {
			t.Errorf("默认策略不应重试 %s", code)
		}
	}
}

// TestRetryDelayExponential 校验指数退避的增长与上界。
func TestRetryDelayExponential(t *testing.T) {
	p := DefaultRetryPolicy()
	p.JitterRatio = 0 // 关掉抖动，便于断言
	d1 := p.Delay(1, nil)
	d2 := p.Delay(2, nil)
	d3 := p.Delay(3, nil)
	if d1 != 500*time.Millisecond {
		t.Fatalf("第 1 次应为 500ms，实得 %v", d1)
	}
	if d2 != 1000*time.Millisecond {
		t.Fatalf("第 2 次应为 1s，实得 %v", d2)
	}
	if d3 != 2000*time.Millisecond {
		t.Fatalf("第 3 次应为 2s，实得 %v", d3)
	}
	// 收敛到上限
	for retry := 4; retry <= 20; retry++ {
		d := p.Delay(retry, nil)
		if d > 10*time.Second {
			t.Fatalf("第 %d 次超出上限：%v", retry, d)
		}
	}
}

// TestRetryDelayJitter 校验抖动不会让延迟变成负数或超上限。
func TestRetryDelayJitter(t *testing.T) {
	p := DefaultRetryPolicy()
	// 抖动上下界：ratio=0.1 → 乘数在 [0.9, 1.1]
	for _, r := range []float64{0, 0.5, 1} {
		d := p.Delay(1, func() float64 { return r })
		if d <= 0 {
			t.Fatalf("抖动 %v 时延迟不应为负：%v", r, d)
		}
		if d > 10*time.Second {
			t.Fatalf("抖动 %v 时延迟不应超上限：%v", r, d)
		}
	}
	// 固定随机值下应满足 0.9*500 <= d <= 1.1*500
	lo := p.Delay(1, func() float64 { return 0 })
	hi := p.Delay(1, func() float64 { return 1 })
	if lo != 450*time.Millisecond {
		t.Fatalf("抖动下界应为 450ms，实得 %v", lo)
	}
	if hi != 550*time.Millisecond {
		t.Fatalf("抖动上界应为 550ms，实得 %v", hi)
	}
}

// TestAllowRetry 校验 normal 模式的重试次数上限。
func TestAllowRetry(t *testing.T) {
	p := DefaultRetryPolicy()
	if !p.AllowRetry(1) {
		t.Fatal("第 1 次应允许")
	}
	if !p.AllowRetry(5) {
		t.Fatal("第 5 次应允许")
	}
	if p.AllowRetry(6) {
		t.Fatal("第 6 次应停止")
	}

	always := p
	always.Mode = "always"
	if !always.AllowRetry(999) {
		t.Fatal("always 模式不应有上限")
	}
}

// TestClassifyHTTP 校验状态码映射。
func TestClassifyHTTP(t *testing.T) {
	cases := map[int]string{
		429: CodeRateLimit,
		500: CodeServer,
		502: CodeServer,
		503: CodeServer,
		401: CodeAuth,
		403: CodeAuth,
		400: CodeInvalidRequest,
		404: CodeInvalidRequest,
		408: CodeTimeout,
	}
	for status, want := range cases {
		if got := classifyHTTP(status); got != want {
			t.Errorf("classifyHTTP(%d) = %s，期望 %s", status, got, want)
		}
	}
}

// TestClassifyTransport 校验网络错误映射。
func TestClassifyTransport(t *testing.T) {
	if got := classifyTransport(context.Canceled); got != CodeAborted {
		t.Errorf("取消应为 ABORTED，实得 %s", got)
	}
	if got := classifyTransport(context.DeadlineExceeded); got != CodeTimeout {
		t.Errorf("超时应为 TIMEOUT，实得 %s", got)
	}
	for _, msg := range []string{"connection reset by peer", "EOF", "connection refused"} {
		if got := classifyTransport(errors.New(msg)); got != CodeTransport {
			t.Errorf("%q 应为 TRANSPORT，实得 %s", msg, got)
		}
	}
	if got := classifyTransport(errors.New("some timeout happened")); got != CodeTimeout {
		t.Errorf("含 timeout 的消息应为 TIMEOUT，实得 %s", got)
	}
}

// TestParseRetryAfter 校验 Retry-After 头解析。
func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("5"); got != 5*time.Second {
		t.Errorf("秒数形式应解析为 5s，实得 %v", got)
	}
	if got := parseRetryAfter(""); got != 0 {
		t.Errorf("空值应为 0，实得 %v", got)
	}
	if got := parseRetryAfter("abc"); got != 0 {
		t.Errorf("非法值应为 0，实得 %v", got)
	}
	// HTTP 日期形式
	future := time.Now().Add(3 * time.Second).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
	if got := parseRetryAfter(future); got <= 0 {
		t.Errorf("未来日期应解析为正等待，实得 %v", got)
	}
}

// TestRequestErrorUnwrap 校验错误链可追溯。
func TestRequestErrorUnwrap(t *testing.T) {
	base := errors.New("boom")
	re := &RequestError{Code: CodeServer, Err: base}
	if !errors.Is(re, base) {
		t.Fatal("RequestError 应支持 errors.Is")
	}
	if re.Error() == "" {
		t.Fatal("Error() 不应为空")
	}
}
