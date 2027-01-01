package agent

import (
	"fmt"
	"strings"
)

// Budget 是上下文预算快照。
//
// 给手机端 ContextMeter 与 CLI 的 /status 用同一个数据源。
type Budget struct {
	// Window 是上下文窗口大小（0 表示未知）
	Window int
	// Used 是当前估算的 token 占用（含系统提示）
	Used int
	// TurnCount 是会话轮数
	TurnCount int
	// StepCount 是累计模型回合（一次工具调用 = 一个回合）
	StepCount int
	// TotalPromptTokens 是累计输入 token
	TotalPromptTokens int
	// TotalCompletionTokens 是累计输出 token
	TotalCompletionTokens int
	// TotalCachedTokens 是累计命中缓存的 token
	TotalCachedTokens int
	// LastUsage 是最近一次的用量
	LastUsage Usage
}

// Usage 是聚合后的用量（避免 agent 包与 llm 包互相耦合过多字段）。
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	ReasoningTokens  int
}

// Percent 返回已用百分比。窗口未知时返回 0。
func (b Budget) Percent() float64 {
	if b.Window <= 0 {
		return 0
	}
	return float64(b.Used) * 100 / float64(b.Window)
}

// Remaining 返回剩余 token 数。窗口未知时返回 0。
func (b Budget) Remaining() int {
	if b.Window <= 0 {
		return 0
	}
	r := b.Window - b.Used
	if r < 0 {
		return 0
	}
	return r
}

// CacheHitRate 返回缓存命中率（0~1）。
func (b Budget) CacheHitRate() float64 {
	if b.TotalPromptTokens == 0 {
		return 0
	}
	return float64(b.TotalCachedTokens) / float64(b.TotalPromptTokens)
}

// Bar 返回一个文本进度条，宽度固定 20 格。
func (b Budget) Bar() string {
	const width = 20
	if b.Window <= 0 {
		return "[" + strings.Repeat("·", width) + "]"
	}
	filled := int(b.Percent() / 100 * width)
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}

// StatusLine 返回一行紧凑的状态，形如：
//
//	9 轮 223 步 · 36.9M tok · 缓存命中 99.5% · 28%
func (b Budget) StatusLine() string {
	var parts []string
	parts = append(parts, fmt.Sprintf("%d 轮", b.TurnCount))
	if b.StepCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 步", b.StepCount))
	}
	parts = append(parts, fmt.Sprintf("%s tok", formatTokens(b.TotalPromptTokens+b.TotalCompletionTokens)))
	if rate := b.CacheHitRate(); rate > 0 {
		parts = append(parts, fmt.Sprintf("缓存命中 %.1f%%", rate*100))
	}
	if b.Window > 0 {
		parts = append(parts, fmt.Sprintf("%.0f%%", b.Percent()))
	}
	return strings.Join(parts, " · ")
}

// DetailLines 返回多行明细，给 /status 用。
func (b Budget) DetailLines() []string {
	lines := []string{
		fmt.Sprintf("上下文  %s %s", b.Bar(), b.UsedText()),
	}
	if b.Window > 0 {
		lines = append(lines, fmt.Sprintf("         %d / %d token（剩余 %s）",
			b.Used, b.Window, formatTokens(b.Remaining())))
	}
	lines = append(lines,
		fmt.Sprintf("用量     输入 %s · 输出 %s · 缓存 %s",
			formatTokens(b.TotalPromptTokens),
			formatTokens(b.TotalCompletionTokens),
			formatTokens(b.TotalCachedTokens)),
	)
	if r := b.CacheHitRate(); r > 0 {
		lines = append(lines, fmt.Sprintf("缓存命中 %.1f%%", r*100))
	}
	lines = append(lines, fmt.Sprintf("规模     %d 轮 · %d 步", b.TurnCount, b.StepCount))
	return lines
}

// UsedText 返回 "28% (300K)" 形式的占用描述。
func (b Budget) UsedText() string {
	if b.Window <= 0 {
		return formatTokens(b.Used) + "（窗口未知）"
	}
	return fmt.Sprintf("%.0f%%（%s）", b.Percent(), formatTokens(b.Used))
}

// formatTokens 把 token 数格式化成紧凑形式：1.2K / 36.9M。
func formatTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1000:
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
