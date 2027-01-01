package llm

// 线上请求的消息形状。
//
// 注意：这跟内部的 Message **不是**同一个结构。OpenAI 的 wire 格式要求
// assistant 的工具调用是嵌套的：
//
//	{"id":..., "type":"function", "function":{"name":..., "arguments":...}}
//
// 而内部用扁平的 {id, name, arguments} 更方便处理。混用会让服务端报
// "missing field `function`"（已踩过）。所以这里显式转换。
type wireMessage struct {
	Role       Role           `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

// contentPart 是多模态内容的一部分。
type contentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *imageURLPart `json:"image_url,omitempty"`
}

// imageURLPart 是图片部分。
type imageURLPart struct {
	URL string `json:"url"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireToolCallFunc `json:"function"`
}

type wireToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// wireRequest 是线上的请求体。
type wireRequest struct {
	Model    string        `json:"model"`
	Messages []wireMessage `json:"messages"`
	Tools    []ToolSpec    `json:"tools,omitempty"`
	Stream   bool          `json:"stream"`
	// ReasoningEffort 对齐 DSH 的 `reasoningEffort`：显式告诉模型「这一轮要想」。
	//
	// 实测踩过（用户反馈「DSH 每次都有思考，我们有时候没有」）：不传这个参数时
	// 模型对闲聊、一眼就会的问题会直接给答案，`reasoning_content` 为空 ——
	// 手机上就表现为「这条没有思考过程」。传了之后每轮都有推理。
	//
	// 空串表示不传（omitempty），保持对不认识该字段的 provider 兼容。
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// toWire 把内部消息转成线上形状。
//
// 一个细节：assistant 带工具调用时，content 必须显式传空串而不是省略。
// 某些服务端（含 LongCat）对带 tool_calls 的 assistant 消息容忍 null/缺省，
// 但显式空串最稳。
func toWire(msgs []Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		wm := wireMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		// 带图时 content 必须是 parts 数组，不能是字符串
		if len(m.Images) > 0 {
			parts := make([]contentPart, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, contentPart{Type: "text", Text: m.Content})
			}
			for _, img := range m.Images {
				if img == "" {
					continue
				}
				parts = append(parts, contentPart{
					Type:     "image_url",
					ImageURL: &imageURLPart{URL: img},
				})
			}
			wm.Content = parts
		}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: wireToolCallFunc{
						Name:      tc.Name,
						Arguments: tc.Arguments,
					},
				})
			}
		}
		out = append(out, wm)
	}
	return out
}
