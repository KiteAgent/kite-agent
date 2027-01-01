package agent

import (
	"context"
	"fmt"
	"strings"

	"kite-agent/internal/llm"
)

// TitleGenerator 根据对话内容生成会话标题。
//
// 策略（与 DSH 的 session-title + session-title-first-prompt-llm 类似）：
//   - 第一条用户消息立刻生成标题（够用且快）
//   - 之后每 RefreshEvery 轮用累积的对话刷新一次，让标题跟着话题演进
//
// 生成标题用独立的小请求，不占主回合的 token 预算。
type TitleGenerator struct {
	// Client 是生成标题用的客户端
	Client *llm.Client
	// Model 是生成标题用的模型
	Model string
	// MaxRunes 是标题最大长度，默认 24
	MaxRunes int
	// RefreshEvery 是刷新间隔（轮），默认 6
	RefreshEvery int
}

// NewTitleGenerator 构造生成器。maxRunes / refreshEvery 为 0 时取默认值。
func NewTitleGenerator(client *llm.Client, model string, maxRunes, refreshEvery int) *TitleGenerator {
	if maxRunes <= 0 {
		maxRunes = 24
	}
	if refreshEvery <= 0 {
		refreshEvery = 6
	}
	return &TitleGenerator{
		Client:       client,
		Model:        model,
		MaxRunes:     maxRunes,
		RefreshEvery: refreshEvery,
	}
}

// NeedsGenerate 判断是否需要生成标题。
func (g *TitleGenerator) NeedsGenerate(hasTitle bool, turns int) bool {
	if g == nil || g.Client == nil {
		return false
	}
	if !hasTitle {
		return true
	}
	return turns > 0 && turns%g.RefreshEvery == 0
}

// titlePrompt 是固定的标题生成提示。
const titlePrompt = `你是会话标题生成器。根据对话内容生成一个简短标题。

要求：
- 中文，不超过 20 个字
- 概括这次对话**实际在做什么**，不要写成疑问句
- 不要加引号、书名号、序号或任何装饰
- 不要输出解释，只输出标题本身`

// Generate 根据会话内容生成标题。
//
// 只取最近的部分消息做输入，避免把整份历史塞进标题请求。
func (g *TitleGenerator) Generate(ctx context.Context, msgs []llm.Message) (string, error) {
	if g == nil || g.Client == nil {
		return "", fmt.Errorf("标题生成器未初始化")
	}

	// 取最近 16 条消息渲染成对话
	const maxMessages = 16
	body := msgs
	if len(body) > maxMessages {
		body = body[len(body)-maxMessages:]
	}
	var sb strings.Builder
	for _, m := range body {
		switch m.Role {
		case llm.RoleUser:
			fmt.Fprintf(&sb, "用户：%s\n", truncateStr(m.Content, 400))
		case llm.RoleAssistant:
			if m.Content != "" {
				fmt.Fprintf(&sb, "助手：%s\n", truncateStr(m.Content, 400))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&sb, "助手调用工具 %s\n", tc.Name)
			}
		case llm.RoleTool:
			// 工具结果不参与标题：噪音大且通常很长
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", fmt.Errorf("没有可生成标题的内容")
	}

	res, err := g.Client.Chat(ctx, llm.ChatRequest{
		Model: g.Model,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: titlePrompt},
			{Role: llm.RoleUser, Content: text},
		},
		Stream: true,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("生成标题失败: %w", err)
	}

	title := cleanTitle(res.Content, g.MaxRunes)
	if title == "" {
		return "", fmt.Errorf("生成的标题为空")
	}
	return title, nil
}

// cleanTitle 清洗模型输出的标题。
func cleanTitle(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	// 去掉可能的前缀
	for _, p := range []string{"标题：", "标题:", "title:", "Title:"} {
		s = strings.TrimPrefix(s, p)
	}
	s = strings.TrimSpace(s)
	// 去掉首尾引号与装饰
	s = strings.Trim(s, `"'「」『』【】《》*# `)
	// 只取第一行
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// 按 rune 截断
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		s = string(runes[:maxRunes])
	}
	return strings.TrimRight(s, "。.，,；;、 ")
}
