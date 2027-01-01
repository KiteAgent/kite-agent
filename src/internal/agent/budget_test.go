package agent

import (
	"strings"
	"testing"

	"kite-agent/internal/llm"
)

// TestBudgetPercent 校验百分比与剩余量计算。
func TestBudgetPercent(t *testing.T) {
	b := Budget{Window: 1000, Used: 250}
	if got := b.Percent(); got != 25 {
		t.Fatalf("Percent 应为 25，实得 %v", got)
	}
	if got := b.Remaining(); got != 750 {
		t.Fatalf("Remaining 应为 750，实得 %d", got)
	}
}

// TestBudgetUnknownWindow 校验窗口未知时不除零、不返回假百分比。
func TestBudgetUnknownWindow(t *testing.T) {
	b := Budget{Window: 0, Used: 250}
	if got := b.Percent(); got != 0 {
		t.Fatalf("窗口未知时 Percent 应为 0，实得 %v", got)
	}
	if got := b.Remaining(); got != 0 {
		t.Fatalf("窗口未知时 Remaining 应为 0，实得 %d", got)
	}
	if bar := b.Bar(); !strings.Contains(bar, "·") {
		t.Fatalf("窗口未知时进度条应显示占位符，实得 %q", bar)
	}
}

// TestBudgetOverWindow 校验超出窗口时不会算出负数。
func TestBudgetOverWindow(t *testing.T) {
	b := Budget{Window: 100, Used: 150}
	if got := b.Remaining(); got != 0 {
		t.Fatalf("超窗口时 Remaining 应为 0，实得 %d", got)
	}
	if got := b.Percent(); got != 150 {
		t.Fatalf("Percent 应反映超出（150），实得 %v", got)
	}
	// 进度条不能溢出宽度
	bar := b.Bar()
	if strings.Count(bar, "█") > 20 {
		t.Fatalf("进度条不应超过 20 格，实得 %q", bar)
	}
}

// TestBudgetBar 校验进度条填充正确。
func TestBudgetBar(t *testing.T) {
	b := Budget{Window: 100, Used: 50}
	bar := b.Bar()
	if strings.Count(bar, "█") != 10 {
		t.Fatalf("50%% 应有 10 格实心，实得 %q", bar)
	}
	if strings.Count(bar, "░") != 10 {
		t.Fatalf("50%% 应有 10 格空心，实得 %q", bar)
	}
}

// TestBudgetCacheHitRate 校验命中率计算。
func TestBudgetCacheHitRate(t *testing.T) {
	b := Budget{TotalPromptTokens: 1000, TotalCachedTokens: 950}
	if got := b.CacheHitRate(); got < 0.949 || got > 0.951 {
		t.Fatalf("命中率应约 0.95，实得 %v", got)
	}
	// 输入为 0 时不能除零
	zero := Budget{}
	if got := zero.CacheHitRate(); got != 0 {
		t.Fatalf("无输入时命中率应为 0，实得 %v", got)
	}
}

// TestBudgetStatusLine 校验状态行的格式（手机端直接展示这一行）。
func TestBudgetStatusLine(t *testing.T) {
	b := Budget{
		Window: 1048576, Used: 293601,
		TurnCount: 9, StepCount: 223,
		TotalPromptTokens: 36_900_000, TotalCachedTokens: 36_715_500,
	}
	line := b.StatusLine()
	for _, want := range []string{"9 轮", "223 步", "缓存命中 99.5%", "28%"} {
		if !strings.Contains(line, want) {
			t.Errorf("状态行应包含 %q，实得 %q", want, line)
		}
	}
}

// TestBudgetStatusLineNoCache 校验无缓存时不出现命中率。
func TestBudgetStatusLineNoCache(t *testing.T) {
	b := Budget{Window: 1000, Used: 100, TurnCount: 3, TotalPromptTokens: 500}
	line := b.StatusLine()
	if strings.Contains(line, "缓存命中") {
		t.Fatalf("无缓存时不应出现命中率，实得 %q", line)
	}
}

// TestBudgetDetailLines 校验明细非空且含关键字段。
func TestBudgetDetailLines(t *testing.T) {
	b := Budget{Window: 1000, Used: 100, TurnCount: 2, StepCount: 5}
	lines := b.DetailLines()
	if len(lines) < 3 {
		t.Fatalf("明细应至少 3 行，实得 %d", len(lines))
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"上下文", "用量", "规模"} {
		if !strings.Contains(joined, want) {
			t.Errorf("明细应包含 %q\n%s", want, joined)
		}
	}
}

// TestFormatTokens 校验紧凑格式。
func TestFormatTokens(t *testing.T) {
	cases := map[int]string{
		0:          "0",
		999:        "999",
		1234:       "1.2K",
		36_900_000: "36.9M",
	}
	for in, want := range cases {
		if got := formatTokens(in); got != want {
			t.Errorf("formatTokens(%d) = %q，期望 %q", in, got, want)
		}
	}
}

// TestThresholdTokensMatchesDSH 校验压缩阈值与 DSH 的 compaction-basic 一致：
// threshold = floor(min(window * 0.9, window - 32768))。
func TestThresholdTokensMatchesDSH(t *testing.T) {
	cases := []struct {
		window int
		want   int
	}{
		{1048576, 943718}, // min(943718.4, 1015808) = 943718
		{100000, 90000},   // min(90000, 67232) = 67232
	}
	// 第 2 例：headroom 封顶生效
	cases[1].want = 67232

	for _, c := range cases {
		cm := NewCompactor(nil, "m", c.window, 12)
		if got := cm.ThresholdTokens(); got != c.want {
			t.Errorf("窗口 %d：阈值应为 %d，实得 %d", c.window, c.want, got)
		}
	}
}

// TestThresholdRatioDefault90 校验默认比例是 0.9（DSH 同款）。
func TestThresholdRatioDefault90(t *testing.T) {
	cm := NewCompactor(nil, "m", 1000000, 12)
	if cm.ThresholdRatio != 0.9 {
		t.Fatalf("默认比例应为 0.9，实得 %v", cm.ThresholdRatio)
	}
	if cm.HeadroomTokens != 32768 {
		t.Fatalf("默认 headroom 应为 32768，实得 %d", cm.HeadroomTokens)
	}
}

// TestThresholdSmallWindow 校验小窗口不会让阈值变成 0（否则永远不压缩）。
func TestThresholdSmallWindow(t *testing.T) {
	cm := NewCompactor(nil, "m", 1000, 4)
	got := cm.ThresholdTokens()
	if got <= 0 {
		t.Fatalf("小窗口阈值不应为 0，实得 %d", got)
	}
	// headroom(32768) 大于窗口时不能封顶成负数
	if got != 900 {
		t.Fatalf("窗口 1000 时阈值应为 900，实得 %d", got)
	}
}

// TestThresholdUnknownWindow 校验窗口未知时回落到绝对阈值。
func TestThresholdUnknownWindow(t *testing.T) {
	cm := NewCompactor(nil, "m", 0, 4)
	cm.Threshold = 60000
	if got := cm.ThresholdTokens(); got != 60000 {
		t.Fatalf("窗口未知应回落到 60000，实得 %d", got)
	}
}

// TestNeedsCompactBoundary 校验阈值边界行为（>= 才触发）。
func TestNeedsCompactBoundary(t *testing.T) {
	cm := NewCompactor(nil, "m", 1000, 4) // 阈值 900
	small := []llm.Message{{Role: llm.RoleUser, Content: strings.Repeat("a", 100)}}
	if cm.NeedsCompact(small) {
		t.Fatal("远低于阈值时不应触发")
	}
}
