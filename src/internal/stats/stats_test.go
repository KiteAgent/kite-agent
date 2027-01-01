package stats

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// osWriteFile 抽取出来，便于替换。
func osWriteFile(path string, b []byte) error { return os.WriteFile(path, b, 0o600) }

// TestRecordAndOverview 校验记录与汇总。
func TestRecordAndOverview(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "stats.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.Record(Event{
		SessionID: "s1", Title: "测试会话", Workspace: "ws",
		Provider: "p", Model: "m",
		Usage:    Usage{UncachedInputTokens: 100, CacheReadTokens: 900, OutputTokens: 50, Turns: 1, Steps: 3, LlmMs: 1000, ToolMs: 200},
		Requests: 3, At: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}

	sum := s.Overview("today", now)
	if sum.Kpi.UncachedInputTokens != 100 {
		t.Errorf("uncached 应为 100，实得 %d", sum.Kpi.UncachedInputTokens)
	}
	if sum.Kpi.CacheReadTokens != 900 {
		t.Errorf("cacheRead 应为 900，实得 %d", sum.Kpi.CacheReadTokens)
	}
	if sum.Kpi.OutputTokens != 50 {
		t.Errorf("output 应为 50，实得 %d", sum.Kpi.OutputTokens)
	}
	if sum.Kpi.Turns != 1 || sum.Kpi.Steps != 3 {
		t.Errorf("turns/steps 不对: %d/%d", sum.Kpi.Turns, sum.Kpi.Steps)
	}
	if sum.Kpi.Sessions != 1 {
		t.Errorf("sessions 应为 1，实得 %d", sum.Kpi.Sessions)
	}
	// 热力图固定 364 天
	if len(sum.Heatmap) != 364 {
		t.Errorf("热力图应为 364 天，实得 %d", len(sum.Heatmap))
	}
	// today 范围只有 1 天
	if len(sum.Days) != 1 {
		t.Errorf("today 应只有 1 天，实得 %d", len(sum.Days))
	}
}

// TestRanges 校验六档范围的边界。
func TestRanges(t *testing.T) {
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.Local)
	cases := []struct {
		rng  string
		days int
	}{
		{"today", 1},
		{"yesterday", 1},
		{"3d", 3},
		{"7d", 7},
		{"30d", 30},
	}
	for _, c := range cases {
		start, end := RangeBounds(c.rng, now)
		got := int(end.Sub(start).Hours()/24) + 1
		if got != c.days {
			t.Errorf("range %s 应跨 %d 天，实得 %d", c.rng, c.days, got)
		}
	}
}

// TestInvalidRangeFallsBack 校验非法范围回落到 7d。
func TestInvalidRangeFallsBack(t *testing.T) {
	if ValidRange("bogus") {
		t.Fatal("bogus 不应合法")
	}
	s, _ := OpenStore(filepath.Join(t.TempDir(), "s.json"))
	if sum := s.Overview("bogus", time.Now()); sum.Range != "7d" {
		t.Fatalf("非法范围应回落到 7d，实得 %s", sum.Range)
	}
}

// TestPersist 校验落盘与重开。
func TestPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	s, _ := OpenStore(path)
	now := time.Now()
	s.Record(Event{
		SessionID: "a", Provider: "p", Model: "m",
		Usage: Usage{OutputTokens: 42, Turns: 2}, At: now.UnixMilli(),
	})

	re, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := re.Overview("today", now)
	if sum.Kpi.OutputTokens != 42 {
		t.Fatalf("重开后 output 应为 42，实得 %d", sum.Kpi.OutputTokens)
	}
	se := re.SessionUsage("a")
	if se == nil || se.OutputTokens != 42 {
		t.Fatalf("会话账目应保留: %+v", se)
	}
}

// TestSessionsSorted 校验会话按最近使用时间倒序。
func TestSessionsSorted(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "s.json"))
	now := time.Now()
	s.Record(Event{SessionID: "old", Provider: "p", Model: "m", Usage: Usage{OutputTokens: 10}, At: now.Add(-2 * time.Hour).UnixMilli()})
	s.Record(Event{SessionID: "new", Provider: "p", Model: "m", Usage: Usage{OutputTokens: 5}, At: now.UnixMilli()})

	list := s.Sessions(10)
	if len(list) != 2 {
		t.Fatalf("应有 2 条会话，实得 %d", len(list))
	}
	if list[0].ID != "new" {
		t.Fatalf("最近使用的应排第一，实得 %s", list[0].ID)
	}
}

// TestMarkGone 校验删除标记不影响账目。
func TestMarkGone(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "s.json"))
	now := time.Now()
	s.Record(Event{SessionID: "d", Usage: Usage{OutputTokens: 7}, At: now.UnixMilli()})
	if err := s.MarkGone("d"); err != nil {
		t.Fatal(err)
	}
	se := s.SessionUsage("d")
	if se == nil || !se.Gone {
		t.Fatalf("应标记为 gone: %+v", se)
	}
	if se.OutputTokens != 7 {
		t.Fatalf("账目应保留，实得 %d", se.OutputTokens)
	}
}

// TestCorruptLedgerRecovers 校验账本损坏时能重建而不是启动失败。
func TestCorruptLedgerRecovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	if err := writeFile(path, "{不是合法 JSON"); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("损坏账本不应导致打开失败: %v", err)
	}
	if s == nil {
		t.Fatal("应返回可用 store")
	}
}

// TestConcurrentRecord 校验并发写入不丢数据。
func TestConcurrentRecord(t *testing.T) {
	s, _ := OpenStore(filepath.Join(t.TempDir(), "s.json"))
	done := make(chan bool, 10)
	for i := 0; i < 10; i++ {
		go func() {
			for j := 0; j < 5; j++ {
				s.Record(Event{SessionID: "x", Usage: Usage{OutputTokens: 1}})
			}
			done <- true
		}()
	}
	for i := 0; i < 10; i++ {
		<-done
	}
	se := s.SessionUsage("x")
	if se == nil || se.OutputTokens != 50 {
		t.Fatalf("并发写入应累计 50，实得 %+v", se)
	}
}

// writeFile 是小工具，避免测试里重复 os.WriteFile 的样板。
func writeFile(path, content string) error {
	return osWriteFile(path, []byte(content))
}
