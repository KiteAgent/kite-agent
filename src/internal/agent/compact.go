package agent

import (
	"context"
	"fmt"
	"kite-agent/internal/tool"
	"strings"
	"unicode/utf8"

	"kite-agent/internal/llm"
)

// EstimateTokens 粗估一段文本的 token 数。
//
// 不引入分词器——本项目只需要一个保守的触发阈值，不需要精确值。
// 规则：CJK 字符按 1 token 计，其余按 4 字节 1 token。
// 这个估法对中文偏重，是刻意保守（宁可早压缩，不要超窗口）。
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	cjk := 0
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			cjk++
		}
	}
	other := len(s) - cjk*3 // CJK 在 UTF-8 里占 3 字节
	if other < 0 {
		other = 0
	}
	return cjk + other/4
}

// CountMessages 估算一组消息的 token 总量。
func CountMessages(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += EstimateTokens(m.Content)
		for _, tc := range m.ToolCalls {
			total += EstimateTokens(tc.Name) + EstimateTokens(tc.Arguments)
		}
		// 每条消息还有固定的信封开销
		total += 4
	}
	return total
}

// Compactor 负责上下文压缩。
//
// 策略（与 DSH 的 compaction-basic 类似，但更简化）：
//  1. 保留 system 提示与最近 keepLast 条消息
//  2. 把更早的部分交给模型总结成一段摘要
//  3. 用「摘要 + 最近消息」替换原始历史
//
// 只压缩**发送侧**（不改动已持久化的会话），这样原始记录永远可查。
type Compactor struct {
	// Client 用于生成摘要；应与主模型同一端点
	Client *llm.Client
	// Model 是生成摘要用的模型，默认继承主模型
	Model string
	// ContextWindow 是上下文窗口（token）。>0 时按窗口比例计算阈值。
	ContextWindow int
	// ThresholdRatio 是触发压缩的窗口占比，默认 0.9（对齐 DSH 的 thresholdRatio）。
	ThresholdRatio float64
	// HeadroomTokens 是必须留给后续轮次与摘要的余量，默认 32768。
	// 对齐 DSH 的 headroomTokens：阈值还会被 contextWindow-headroom 限制。
	HeadroomTokens int
	// Threshold 是窗口未知时的绝对阈值兜底。
	Threshold int
	// KeepLast 是压缩后保留的最近消息条数
	KeepLast int
}

// DefaultThresholdRatio 是默认压缩触发比例（DSH 同款 0.9）。
const DefaultThresholdRatio = 0.9

// DefaultHeadroomTokens 是默认保留余量（DSH 同款 32768）。
const DefaultHeadroomTokens = 32768

// NewCompactor 构造压缩器。threshold 为 0 时默认 60000，keepLast 为 0 时默认 12。
func NewCompactor(client *llm.Client, model string, window, keepLast int) *Compactor {
	if keepLast <= 0 {
		keepLast = 12
	}
	return &Compactor{
		Client:         client,
		Model:          model,
		ContextWindow:  window,
		ThresholdRatio: DefaultThresholdRatio,
		HeadroomTokens: DefaultHeadroomTokens,
		Threshold:      60000,
		KeepLast:       keepLast,
	}
}

// ThresholdTokens 返回当前生效的压缩阈值（token）。
//
// 公式与 DSH 的 compaction-basic 一致：
//
//	threshold = floor(min(window * ratio, window - headroom))
//
// 窗口未知时回落到绝对阈值 Threshold。
func (c *Compactor) ThresholdTokens() int {
	if c == nil || c.ContextWindow <= 0 {
		if c == nil {
			return 0
		}
		return c.Threshold
	}
	ratio := c.ThresholdRatio
	if ratio <= 0 || ratio > 1 {
		ratio = DefaultThresholdRatio
	}
	budget := float64(c.ContextWindow) * ratio
	// headroom 只在小窗口仍留得出正预算时才封顶；
	// 窗口比 headroom 还小时（测试或小模型）不能把阈值压成 0，否则永远不压缩。
	if headroom := c.HeadroomTokens; headroom > 0 {
		if capped := float64(c.ContextWindow - headroom); capped > 0 && capped < budget {
			budget = capped
		}
	}
	if budget < 1 {
		budget = 1
	}
	return int(budget)
}

// NeedsCompact 判断是否该压缩。
func (c *Compactor) NeedsCompact(msgs []llm.Message) bool {
	if c == nil || c.Client == nil {
		return false
	}
	threshold := c.ThresholdTokens()
	if threshold <= 0 {
		return false
	}
	return CountMessages(msgs) >= threshold
}

// CompactInfo 描述一次压缩的结果，供持久化使用。
type CompactInfo struct {
	// Summary 是摘要正文
	Summary string
	// Cut 是被摘要取代的消息条数
	Cut int
	// TokensBefore / TokensAfter 便于观察效果
	TokensBefore int
	TokensAfter  int
}

// Compact 执行压缩，返回新的消息序列与压缩信息。
//
// 若消息太少（没有可总结的部分），原样返回且 info 为 nil。
func (c *Compactor) Compact(ctx context.Context, msgs []llm.Message) ([]llm.Message, *CompactInfo, error) {
	if c == nil || c.Client == nil {
		return msgs, nil, nil
	}
	if len(msgs) <= c.KeepLast+1 {
		return msgs, nil, nil
	}

	// 分离 system 提示
	var systemMsg *llm.Message
	body := msgs
	if len(msgs) > 0 && msgs[0].Role == llm.RoleSystem {
		m := msgs[0]
		systemMsg = &m
		body = msgs[1:]
	}
	if len(body) <= c.KeepLast {
		return msgs, nil, nil
	}

	cut := len(body) - c.KeepLast
	toSummarize := body[:cut]
	recent := body[cut:]

	// 把要总结的部分渲染成可读文本
	var sb strings.Builder
	for _, m := range toSummarize {
		switch m.Role {
		case llm.RoleUser:
			fmt.Fprintf(&sb, "用户：%s\n", m.Content)
		case llm.RoleAssistant:
			if m.Content != "" {
				fmt.Fprintf(&sb, "助手：%s\n", m.Content)
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&sb, "助手调用工具 %s(%s)\n", tc.Name, truncateStr(tc.Arguments, 300))
			}
		case llm.RoleTool:
			fmt.Fprintf(&sb, "工具结果：%s\n", truncateStr(m.Content, 300))
		}
	}
	if sb.Len() == 0 {
		return msgs, nil, nil
	}

	summaryReq := []llm.Message{
		{Role: llm.RoleSystem, Content: "你把一段 agent 对话历史压缩成要点摘要。保留：已完成的事实、" +
			"关键结论、未完成的事项、涉及的文件路径。丢弃：重复的寒暄、被否决的探索过程、原始工具输出的大段内容。" +
			"用中文，尽量精炼，不要编造。"},
		{Role: llm.RoleUser, Content: "请压缩以下对话历史：\n\n" + sb.String()},
	}
	res, err := c.Client.Chat(ctx, llm.ChatRequest{
		Model:    c.Model,
		Messages: summaryReq,
		Stream:   true,
	}, nil)
	if err != nil {
		return msgs, nil, fmt.Errorf("生成摘要失败: %w", err)
	}

	// 组装新历史：system + 摘要 + 最近消息
	out := make([]llm.Message, 0, 2+len(recent))
	if systemMsg != nil {
		out = append(out, *systemMsg)
	}
	out = append(out, llm.Message{
		Role:    llm.RoleUser,
		Content: "[以下是前序对话的压缩摘要，原始细节已省略，需要时可重新查看文件]\n\n" + res.Content,
	})
	out = append(out, recent...)
	info := &CompactInfo{
		Summary:      res.Content,
		Cut:          cut,
		TokensBefore: CountMessages(msgs),
		TokensAfter:  CountMessages(out),
	}
	return out, info, nil
}

// truncateStr 截断字符串到 n 个 rune。
func truncateStr(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n]) + "…"
}

// CompressionNote 是压缩发生时给调用方看的一句话说明。
func (c *Compactor) CompressionNote(before, after int) string {
	if c == nil {
		return ""
	}
	threshold := c.ThresholdTokens()
	if threshold > 0 {
		return fmt.Sprintf("上下文压缩：%d → %d token（阈值 %d）", before, after, threshold)
	}
	return fmt.Sprintf("上下文压缩：%d → %d token", before, after)
}

// UsageTotals 是一批消息的 token 用量汇总。
type UsageTotals struct {
	Input      int // 未命中缓存的输入 token
	Output     int // 输出 token
	CacheRead  int // 命中缓存的输入 token
	CacheWrite int
}

// CountUsage 汇总一批消息里记录的 usage。
//
// 我们的消息在持久化时把每轮的 usage 存在最后一轮 assistant 消息上；
// 这里累加所有消息的 Usage，供移动端状态栏显示。
func CountUsage(msgs []llm.Message) UsageTotals {
	var t UsageTotals
	for _, m := range msgs {
		u := m.Usage
		t.Input += u.PromptTokens
		t.Output += u.CompletionTokens
		if u.PromptDetails != nil {
			t.CacheRead += u.PromptDetails.CachedTokens
		}
	}
	// 缓存读过的部分不再算进未缓存输入
	if t.CacheRead > t.Input {
		t.Input = 0
	} else {
		t.Input -= t.CacheRead
	}
	return t
}

// CountSystemPrompt 估算系统提示的 token 数（状态栏的固定开销）。
func CountSystemPrompt(s string) int { return EstimateTokens(s) }

// CountTools 估算工具定义的 token 数（状态栏的固定开销）。
//
// 只算 name + description + 参数 schema：这些是每轮都随请求发出去的固定成本。
func CountTools(reg *tool.Registry) int {
	if reg == nil {
		return 0
	}
	total := 0
	for _, d := range reg.Specs() {
		total += EstimateTokens(d.Function.Name) +
			EstimateTokens(d.Function.Description) +
			EstimateTokens(string(d.Function.Parameters))
	}
	return total
}
