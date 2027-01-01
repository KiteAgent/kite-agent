package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"kite-agent/internal/llm"
	"kite-agent/internal/tool"
)

// TestRunDoesNotPanicWhenModelCallFails 锁住一个进程级崩溃 bug。
//
// 2027-01-01 实测：模型调用失败（额度耗尽 / 端点不可达 / 401 / 429）时
// `Client.Chat` 返回 `(nil, err)`，而 `Runner.Run` 把
//
//	res.TtftMs += result.TtftMs
//
// 三行写在 `if err != nil` **之前**，于是 nil 解引用 → panic →
// **整个进程退出**（systemd 5 秒后拉起）。
//
// 用户侧的表现是「发消息卡住、切到别的会话再回来才看到结果」，
// 而服务端日志里每条消息一次 panic、一次重启。
//
// 这个测试断言：模型调用失败时 Run 返回 error，且不 panic。
func TestRunDoesNotPanicWhenModelCallFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"额度耗尽 402", http.StatusPaymentRequired, `{"error":{"message":"quota exceeded"}}`},
		{"限流 429", http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`},
		{"鉴权失败 401", http.StatusUnauthorized, `{"error":{"message":"invalid api key"}}`},
		{"服务端 500", http.StatusInternalServerError, `internal error`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			reg := tool.NewRegistry()
			c := llm.New(srv.URL, "test-key")
			// 关掉重试退避：这个用例只关心「失败时会不会 panic」。
			// 默认策略重试 5 次、单次最多等 10 秒，会把用例拖到几十秒。
			// 注意 Enabled() 要求 RetryableCodes 非空，否则会回退到默认策略，
			// 所以这里给一个不会命中的码 + MaxRetries=0。
			c.Retry = llm.RetryPolicy{
				Mode:           "normal",
				MaxRetries:     0,
				RetryableCodes: []string{"__never__"},
				InitialDelayMs: 1,
				MaxDelayMs:     1,
			}
			r := &Runner{
				Client:   c,
				Registry: reg,
				Model:    "test-model",
				MaxSteps: 2,
			}

			// 关键断言：不能 panic。
			// 旧实现在这里直接 SIGSEGV，测试进程会挂掉而不是报 fail。
			res, _, err := r.Run(context.Background(), nil, "你好", nil)
			if err == nil {
				t.Fatal("模型调用失败时 Run 必须返回 error，而不是 nil error")
			}
			if res != nil {
				t.Fatalf("失败时 Run 不应返回结果，实得 %+v", res)
			}
		})
	}
}
