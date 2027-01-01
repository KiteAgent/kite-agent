// Package llm 实现 OpenAI 兼容的聊天补全客户端。
//
// 只支持 chat/completions 一种 wire 格式（本项目用的就是它），
// 不抽象 provider——多 provider 是后续需求，现在做只会增加复杂度。
package llm

import "encoding/json"

// Role 是消息角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall 是模型发起的一次工具调用。
// Arguments 是**未解析的 JSON 字符串**——原样透传给工具，由工具自己校验。
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// AttachmentRef 是一条图片附件的**可持久化引用**（不含字节）。
//
// 形状对齐 DSH 宿主消息块里的 `attachment`（history-derive.js:110-133 的 imageEntryOf）：
//
//	{attachmentId, mediaType, name?, width?, height?, bytes?}
//
// **主键是 attachmentId（`sha256:<64hex>`）**，与 DSH 逐字段一致；手机拿它去
// `POST /session/attachment {sessionId, attachmentId}` 现取字节（我们同时也认 uploadId，
// 那是兼容别名，不写进投影）。
//
// 为什么存引用不存 data URL：见 Message.Attachments 的注释。
type AttachmentRef struct {
	// AttachmentID 是内容寻址编号（`sha256:<64 位小写十六进制>`）。
	AttachmentID string `json:"attachmentId"`
	// MediaType 是图片类型（image/png …）。
	MediaType string `json:"mediaType"`
	// Name 是原始文件名，给 App 显示用。
	Name string `json:"name,omitempty"`
	// Width/Height 是原始宽高。
	//
	// **不能省**：DSH 注释写明「宽高是挂载那一帧就占好位置的前提」，少这两格手机
	// 只能先占 240 方盒、解码后再改高，而贴底列表上方一变高，屏幕内容就往下退一段
	// （「先落到底、再被顶回去」）。
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// Bytes 是字节数，供界面写体积（不参与读回）。
	Bytes int64 `json:"bytes,omitempty"`
}

// Message 是一条对话消息。
//
// 同一个结构承载四种角色：assistant 带 ToolCalls，tool 带 ToolCallID，
// system/user 只有 Content。用 omitempty 保证发给服务端时形状正确。
type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	// Seq 是这条消息在**会话日志**里的全局序号。
	//
	// ★ 与流事件共用同一套编号（对齐 DSH）：App 用流里收到的 seq 当下一轮
	// 轮询的 `afterSeq`，两套编号不一致会导致它永远拿不到新消息。
	Seq int64 `json:"seq,omitempty"`
	// TimeMs 是这条消息真实产生的时刻（毫秒 epoch）。
	//
	// 历史接口要把它当 item.time 交给 App：App 在 turnLifecycle 缺 startedAt/endedAt
	// 时回退用它算「已完成，用时 N 秒」，所以不能拿会话创建时间凑数。
	// 不进 wire 请求（wire.go 是显式转换），只用于落盘与历史下发。
	TimeMs int64 `json:"timeMs,omitempty"`
	// ClientMessageID 是 App 发消息时带的 clientMessageId（`mobile-…`）。
	//
	// ★ 必须随消息落盘：DSH 的 `/session/messages` item 会把 user 消息的
	//   `source.rpcId`（`mobile:<clientMessageId>`）折成 item.clientMessageId；
	//   App 的 `claimRow`（app.js）就是按这个字段把**本地乐观气泡**认领成权威条目。
	//   少了它，刚结束那一轮的 opener 仍是本地行（没有 turnProcess）→ 过程区块空白。
	//   不进 wire 请求（wire.go 是显式转换）。
	ClientMessageID string `json:"clientMessageId,omitempty"`
	// Placement 标记这条 user 消息的投递位置：`steering` = 插话（本轮内注入），
	// 空 = 普通新一轮开头。
	//
	// 对齐 DSH 的 inbox：插话行在移动端是「引导消息回执」，不是普通用户气泡。
	// 落盘后 `/session/messages` 会把它折成 item.placement + source.rpcId，
	// App 靠这两格把它画在**它真正被发出的位置**，而不是当成本轮开头。
	Placement string `json:"placement,omitempty"`
	// Usage 是这一轮模型调用消耗的 token（持久化，供移动端状态栏汇总）。
	Usage Usage `json:"usage,omitempty"`
	// Reasoning 是模型这一轮的推理内容（thinking）。
	//
	// 端侧只把它渲染成 `thinking` block，**不发回服务端**（服务端不用它做上下文），
	// 所以这里不参与 wire 序列化，只为历史回看保留。
	Reasoning string `json:"reasoning,omitempty"`
	// Images 是随消息发送的图片，每项是一个 data URL（data:image/png;base64,...）。
	//
	// 只在 user 消息上有意义。线上会把 content 从字符串换成 parts 数组
	// （见 wire.go）：OpenAI 的多模态格式要求
	// [{type:"text",...},{type:"image_url",...}]。
	//
	// ★ **不落盘**（`json:"-"`）：base64 不写进会话文件。原因见 ImageRef。
	Images []string `json:"-"`
	// Attachments 是同上那些图片的**可持久化引用**（attachmentId / 类型 / 宽高，没有字节）。
	//
	// 为什么存引用不存 data URL：
	//
	//   - `session.Store.Open` 会把整个 JSONL 解析进内存，而 `/session/messages`
	//     每次都要 Open —— 把 base64 塞进会话文件，等于让**每次拉消息**都为图片
	//     字节付费（6.3MB 的图 base64 后约 8.4MB，且按张累加）；
	//   - `Session.Append` 是 O_APPEND 追加一行，引用只有几十字节，代价可以忽略；
	//   - DSH 也是这么做的（`attachments/v1/objects/` 附件库 + item 里只放引用）。
	//
	// 历史回看时投影层**不读字节**：只在 item.images 里给 attachmentId，字节由 App
	// 按 id 现取（对齐 DSH history-derive.js:781-793）。文件被清理过时降级成
	// `unavailableImages`（不报错、不回 500）。
	Attachments []AttachmentRef `json:"attachments,omitempty"`
	// ToolImages 是工具（read_image）返回的图片 data URL，随 tool 消息落盘，
	// 用于历史重载后把图片挂回对应助手条目的 images。不进 wire 请求。
	ToolImages []string `json:"toolImages,omitempty"`
}

// ToolSpec 是发给模型的工具声明。
type ToolSpec struct {
	Type     string       `json:"type"` // 恒为 "function"
	Function FunctionSpec `json:"function"`
}

// FunctionSpec 是工具的名称、说明与参数 schema。
type FunctionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Usage 是 token 用量。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// PromptDetails 含缓存命中（兼容端点可能返回这个形状）
	PromptDetails *PromptDetails `json:"prompt_tokens_details,omitempty"`
	// CompletionDetails 含推理 token
	CompletionDetails *CompletionDetails `json:"completion_tokens_details,omitempty"`
}

// PromptDetails 是输入侧的细分。
type PromptDetails struct {
	// CachedTokens 是命中前缀缓存的 token 数
	CachedTokens int `json:"cached_tokens"`
}

// CompletionDetails 是输出侧的细分。
type CompletionDetails struct {
	// ReasoningTokens 是模型内部推理消耗的 token
	ReasoningTokens int `json:"reasoning_tokens"`
}

// CachedTokens 返回命中缓存的 token 数（无明细时为 0）。
func (u Usage) CachedTokens() int {
	if u.PromptDetails == nil {
		return 0
	}
	return u.PromptDetails.CachedTokens
}

// ReasoningTokens 返回推理 token 数（无明细时为 0）。
func (u Usage) ReasoningTokens() int {
	if u.CompletionDetails == nil {
		return 0
	}
	return u.CompletionDetails.ReasoningTokens
}

// CacheHitRate 返回缓存命中率（0~1）。输入为 0 时返回 0。
func (u Usage) CacheHitRate() float64 {
	if u.PromptTokens == 0 {
		return 0
	}
	return float64(u.CachedTokens()) / float64(u.PromptTokens)
}

// ChatRequest 是一次补全请求。
type ChatRequest struct {
	Model    string     `json:"model"`
	Messages []Message  `json:"messages"`
	Tools    []ToolSpec `json:"tools,omitempty"`
	Stream   bool       `json:"stream"`
	// ReasoningEffort 是推理强度（low / medium / high），空串表示不指定。
	//
	// 对齐 DSH 的 `reasoningEffort` 模型级配置：显式要求推理，
	// 否则模型对简单问题会跳过思考（用户反馈「DSH 每次都有思考」）。
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// Result 是一轮流式的结果。
type Result struct {
	Content string
	// Reasoning 是这一轮的推理内容（模型返回 reasoning_content 时才有）
	Reasoning    string
	ToolCalls    []ToolCall
	Usage        Usage
	FinishReason string
	// TtftMs 是首 token 延迟（请求发出 → 第一个内容 token 到达）。
	// 统计用：移动端的 tok/s 与首字延迟都靠它。
	TtftMs int64
	// DecodeMs 是解码阶段耗时（首 token → 最后一个 token）。
	//
	// tok/s 的定义就是 DecodeTokens / DecodeMs * 1000，所以这里**不含**
	// 首 token 之前的等待时间，否则算出来的速度会明显偏低。
	DecodeMs int64
	// TotalMs 是整次调用耗时。
	TotalMs int64
}

// Event 是流式过程中的一个片段。
type Event struct {
	// Kind 取 "text" / "reasoning" / "tool_call" / "done" / "error"。
	Kind string
	// Text 是增量文本（Kind=="text" 或 Kind=="reasoning"）。
	Text string
	// ToolCall 是完整解析出的工具调用（Kind=="tool_call"，流结束时才下发）。
	ToolCall *ToolCall
	// Err 是流内错误（Kind=="error"）。
	Err error
}
