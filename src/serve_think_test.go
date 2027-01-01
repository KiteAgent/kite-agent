package main

import "testing"

// TestThinkStepSummaryMatchesDSH 锁住 think 摘要口径：剥签名块、去掉 `**` 粗体标记、
// 只取第一行非空文本、连续空白压成一个空格、上限 72 字符（超出 71+…）。
// 对应 DSH lib/mobile/step-index.js 的 reasoningStepSummary。
func TestThinkStepSummaryMatchesDSH(t *testing.T) {
	sig := "<signature>AAAA==</signature>\n\n**真正**  的 第一行\n第二行"
	if got := thinkStepSummary(sig); got != "真正 的 第一行" {
		t.Errorf("summary = %q, want %q", got, "真正 的 第一行")
	}
	long := ""
	for i := 0; i < 100; i++ {
		long += "字"
	}
	out := []rune(thinkStepSummary(long))
	if len(out) != 72 || out[71] != '…' {
		t.Errorf("长摘要 = %d 字符 (末尾 %q), want 72 且以 … 结尾", len(out), string(out[len(out)-1]))
	}
	if got := thinkStepSummary("<signature>AAAA==</signature>\n"); got != "" {
		t.Errorf("只剥签名后应为空, got %q", got)
	}
}
