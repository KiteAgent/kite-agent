package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client 是 OpenAI 兼容聊天补全客户端。
type Client struct {
	// BaseURL 形如 https://api.longcat.com/openai/v1（不含末尾斜杠）。
	BaseURL string
	// APIKey 放进 Authorization: Bearer。
	APIKey string
	// HTTP 可注入；为 nil 时用默认客户端。
	HTTP *http.Client
	// Retry 是重试策略。零值等价于 DefaultRetryPolicy()。
	Retry RetryPolicy
	// OnRetry 在每次重试前被调用（用于给用户提示）。
	OnRetry func(attempt int, err error, delay time.Duration)
	// sleep 可注入，测试里替换成不等待。
	sleep func(ctx context.Context, d time.Duration) error
}

// New 构造客户端。baseURL 末尾的斜杠会被去掉。
func New(baseURL, apiKey string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		HTTP:    &http.Client{Timeout: 10 * time.Minute},
	}
}

// apiError 是服务端返回的错误信封，尽量保留可读信息。
type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

// Chat 发一轮补全并消费完整流，返回最终结果。
//
// 无论是否流式，返回的 Result 都是完整的（文本已拼接、工具调用已合并）。
// 流的好处是可以通过 onEvent 把增量文本实时推给调用方（CLI / SSE）。
//
// 重试：可重试的错误（429 / 5xx / 超时 / 网络抖动 / 空响应）会按 Retry 策略
// 指数退避重试。策略默认值与 DSH 的 dsh-llm 一致。
func (c *Client) Chat(ctx context.Context, req ChatRequest, onEvent func(Event)) (*Result, error) {
	policy := c.Retry
	if !policy.Enabled() {
		policy = DefaultRetryPolicy()
	}
	for attempt := 0; ; attempt++ {
		res, err := c.chatOnce(ctx, req, onEvent)
		if err == nil {
			return res, nil
		}

		re, ok := err.(*RequestError)
		if !ok || !policy.Retryable(re.Code) {
			return nil, err
		}
		if !policy.AllowRetry(attempt + 1) {
			return nil, err
		}

		delay := policy.Delay(attempt+1, nil)
		// 服务端给了 Retry-After 且可接受，就用它
		if re.RetryAfter > 0 && re.RetryAfter <= time.Duration(policy.MaxDelayMs)*time.Millisecond {
			delay = re.RetryAfter
		}
		if c.OnRetry != nil {
			c.OnRetry(attempt+1, err, delay)
		}
		if err := c.wait(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// wait 等待一段时间，支持取消。sleep 可注入以便测试。
func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// chatOnce 执行一次请求（不含重试）。
func (c *Client) chatOnce(ctx context.Context, req ChatRequest, onEvent func(Event)) (*Result, error) {
	// 走 wire 形状：assistant 的 tool_calls 必须是嵌套 function 对象
	body := wireRequest{
		Model:           req.Model,
		Messages:        toWire(req.Messages),
		Tools:           req.Tools,
		Stream:          true,
		ReasoningEffort: req.ReasoningEffort,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llm: 序列化请求失败: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("llm: 构造请求失败: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	// 关闭中间层缓冲，保证增量到达
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Cache-Control", "no-cache")

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		code := classifyTransport(err)
		return nil, &RequestError{Code: code, Err: fmt.Errorf("请求失败: %w", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		code := classifyHTTP(resp.StatusCode)
		msg := strings.TrimSpace(string(raw))
		var e apiError
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		return nil, &RequestError{
			Code:       code,
			Status:     resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Err:        fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg),
		}
	}

	res, err := c.consumeStream(ctx, resp.Body, onEvent)
	if err != nil {
		// 流中途断开按传输层错误处理，交由上层重试
		code := classifyTransport(err)
		return nil, &RequestError{Code: code, Err: err}
	}
	// 空响应也纳入重试（DSH 的 EMPTY_RESPONSE）
	if res.Content == "" && len(res.ToolCalls) == 0 && res.FinishReason == "" {
		return nil, &RequestError{Code: CodeEmptyResponse, Status: resp.StatusCode,
			Err: fmt.Errorf("响应为空（无文本、无工具调用）")}
	}
	return res, nil
}

// toolCallAcc 累积同一个 index 上的工具调用分片。
type toolCallAcc struct {
	id   string
	name string
	args strings.Builder
}

// consumeStream 解析 SSE 流，拼装出完整结果。
//
// OpenAI 的 delta 语义：文本在 delta.content，工具调用在 delta.tool_calls[]，
// 分片之间同一个 index 的 arguments 是**追加**关系，不是一次给全。
func (c *Client) consumeStream(ctx context.Context, r io.Reader, onEvent func(Event)) (*Result, error) {
	res := &Result{}
	startedAt := time.Now()
	var firstTokenAt time.Time
	var text strings.Builder
	var reasoning strings.Builder
	accs := map[int]*toolCallAcc{}
	var order []int

	scanner := bufio.NewScanner(r)
	// 单行可能很长（base64 图片、长参数），把缓冲上限抬到 4 MB
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
					// reasoning_content 是 LongCat / DeepSeek 等返回思考内容的字段名
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *Usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			// 单个 chunk 解析失败不中止整轮：宁可少一段也不要整轮崩
			continue
		}

		if chunk.Usage != nil {
			res.Usage = *chunk.Usage
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.ReasoningContent != "" {
				if firstTokenAt.IsZero() {
					firstTokenAt = time.Now()
				}
				reasoning.WriteString(ch.Delta.ReasoningContent)
				// 实时推给移动端：思考过程要边想边显示，不能等整轮结束。
				if onEvent != nil {
					onEvent(Event{Kind: "reasoning", Text: ch.Delta.ReasoningContent})
				}
			}
			if ch.Delta.Content != "" {
				if firstTokenAt.IsZero() {
					firstTokenAt = time.Now()
				}
				text.WriteString(ch.Delta.Content)
				if onEvent != nil {
					onEvent(Event{Kind: "text", Text: ch.Delta.Content})
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				acc, ok := accs[tc.Index]
				if !ok {
					acc = &toolCallAcc{}
					accs[tc.Index] = acc
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				acc.args.WriteString(tc.Function.Arguments)
			}
			if ch.FinishReason != "" {
				res.FinishReason = ch.FinishReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("llm: 读取流失败: %w", err)
	}

	res.Content = text.String()
	res.Reasoning = reasoning.String()
	// 耗时：首 token 之前算等待（ttft），之后算解码（decode）。
	// tok/s = decodeTokens / decodeMs * 1000 —— 口径必须与移动端一致。
	res.TotalMs = time.Since(startedAt).Milliseconds()
	if !firstTokenAt.IsZero() {
		res.TtftMs = firstTokenAt.Sub(startedAt).Milliseconds()
		res.DecodeMs = time.Since(firstTokenAt).Milliseconds()
	} else {
		res.TtftMs = res.TotalMs
	}
	for _, idx := range order {
		acc := accs[idx]
		res.ToolCalls = append(res.ToolCalls, ToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: acc.args.String(),
		})
	}
	if onEvent != nil {
		for i := range res.ToolCalls {
			tc := res.ToolCalls[i]
			onEvent(Event{Kind: "tool_call", ToolCall: &tc})
		}
		onEvent(Event{Kind: "done"})
	}
	return res, nil
}
