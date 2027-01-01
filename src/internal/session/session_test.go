package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kite-agent/internal/llm"
)

// TestRoundTrip 校验 写入 → 重新打开 → 消息一致。
func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("s1", "test-model", "/tmp/wd")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "你好"},
		{Role: llm.RoleAssistant, Content: "你好！", ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "read", Arguments: `{"path":"a"}`},
		}},
		{Role: llm.RoleTool, ToolCallID: "c1", Name: "read", Content: "内容"},
	}
	for _, m := range msgs {
		if err := sess.Append(m); err != nil {
			t.Fatalf("追加失败: %v", err)
		}
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := store.Open("s1")
	if err != nil {
		t.Fatalf("重开失败: %v", err)
	}
	if reopened.Meta.Model != "test-model" {
		t.Errorf("模型不对: %s", reopened.Meta.Model)
	}
	if reopened.Meta.WorkDir != "/tmp/wd" {
		t.Errorf("工作目录不对: %s", reopened.Meta.WorkDir)
	}
	if len(reopened.Messages) != len(msgs) {
		t.Fatalf("消息数不对: %d != %d", len(reopened.Messages), len(msgs))
	}
	last := reopened.Messages[2]
	if last.Role != llm.RoleTool || last.ToolCallID != "c1" || last.Content != "内容" {
		t.Errorf("tool 消息往返后不一致: %+v", last)
	}
	// 工具调用也要完整往返
	asst := reopened.Messages[1]
	if len(asst.ToolCalls) != 1 || asst.ToolCalls[0].Arguments != `{"path":"a"}` {
		t.Errorf("工具调用往返后不一致: %+v", asst.ToolCalls)
	}
}

// TestCreateRefusesDuplicate 校验重复创建同一 id 会被拒绝。
func TestCreateRefusesDuplicate(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("dup", "m", "/w"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("dup", "m", "/w"); err == nil {
		t.Fatal("重复创建应被拒绝")
	}
}

// TestOpenMissing 校验打开不存在的会话会报错。
func TestOpenMissing(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open("nope"); err == nil {
		t.Fatal("打开不存在的会话应报错")
	}
}

// TestListOrder 校验会话列表按修改时间倒序。
func TestListOrder(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "new"} {
		s, err := store.Create(id, "m", "/w")
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	// 手动把 old 的时间调旧
	old := filepath.Join(dir, "old.jsonl")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	ids, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("应有 2 个会话，实得 %v", ids)
	}
	if ids[0] != "new" {
		t.Fatalf("最新会话应排第一，实得 %v", ids)
	}
}

// TestOpenSkipsCorruptLine 校验坏行不应让整份会话读不出来。
func TestOpenSkipsCorruptLine(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("c", "m", "/w")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: llm.RoleUser, Content: "ok"}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	f, err := os.OpenFile(store.Path("c"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{这不是合法 JSON\n")
	f.Close()

	reopened, err := store.Open("c")
	if err != nil {
		t.Fatalf("含坏行的会话仍应可读: %v", err)
	}
	if len(reopened.Messages) != 1 {
		t.Fatalf("应保留 1 条有效消息，实得 %d", len(reopened.Messages))
	}
}

// TestArchiveHiddenByDefault 校验归档会话默认不出现在列表里。
func TestArchiveHiddenByDefault(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("keep", "m", "/w")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := store.Create("hidden", "m", "/w")
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.SetArchived(true); err != nil {
		t.Fatal(err)
	}
	s2.Close()

	def, err := store.ListWith(StoreListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(def) != 1 || def[0] != "keep" {
		t.Fatalf("归档会话应被隐藏，实得 %v", def)
	}

	all, err := store.ListWith(StoreListOptions{IncludeArchived: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("IncludeArchived 应返回 2 个，实得 %v", all)
	}

	only, err := store.ListWith(StoreListOptions{OnlyArchived: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 1 || only[0] != "hidden" {
		t.Fatalf("OnlyArchived 应只返回 hidden，实得 %v", only)
	}
}

// TestUnarchive 校验取消归档能恢复显示。
func TestUnarchive(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, _ := store.Create("x", "m", "/w")
	if err := s.SetArchived(true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetArchived(false); err != nil {
		t.Fatal(err)
	}
	s.Close()

	def, _ := store.ListWith(StoreListOptions{})
	if len(def) != 1 {
		t.Fatalf("取消归档后应重新出现，实得 %v", def)
	}
}

// TestSearchFindsTitle 校验按标题能搜到。
func TestSearchFindsTitle(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	s, _ := store.Create("a", "m", "/w")
	s.SetTitle("讨论闭包与递归")
	s.Append(llm.Message{Role: llm.RoleUser, Content: "随便聊聊"})
	s.Close()

	hits, err := store.Search("闭包", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "a" || hits[0].Field != "title" {
		t.Fatalf("应命中标题，实得 %+v", hits)
	}
}

// TestSearchFindsContent 校验按内容能搜到，并给出片段。
func TestSearchFindsContent(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	s, _ := store.Create("b", "m", "/w")
	s.SetTitle("无关键标题")
	s.Append(llm.Message{Role: llm.RoleUser, Content: "请帮我排查 nginx 502 的问题"})
	s.Close()

	hits, err := store.Search("502", SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "b" || hits[0].Field != "message" {
		t.Fatalf("应命中内容，实得 %+v", hits)
	}
	if !strings.Contains(hits[0].Snippet, "502") {
		t.Fatalf("片段应包含关键词，实得 %q", hits[0].Snippet)
	}
}

// TestSearchSkipsArchived 校验默认不搜归档会话。
func TestSearchSkipsArchived(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	s, _ := store.Create("c", "m", "/w")
	s.SetTitle("归档的关键词")
	s.SetArchived(true)
	s.Close()

	hits, _ := store.Search("关键词", SearchOptions{})
	if len(hits) != 0 {
		t.Fatalf("默认不应搜到归档会话，实得 %v", hits)
	}
	hits, _ = store.Search("关键词", SearchOptions{IncludeArchived: true})
	if len(hits) != 1 {
		t.Fatalf("IncludeArchived 应能搜到，实得 %v", hits)
	}
}

// TestSearchEmptyQuery 校验空搜索词报错。
func TestSearchEmptyQuery(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	if _, err := store.Search("  ", SearchOptions{}); err == nil {
		t.Fatal("空搜索词应报错")
	}
}

// TestSearchLimit 校验 limit 生效。
func TestSearchLimit(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("s%d", i)
		s, _ := store.Create(id, "m", "/w")
		s.Append(llm.Message{Role: llm.RoleUser, Content: "共同关键词"})
		s.Close()
	}
	hits, err := store.Search("共同关键词", SearchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("limit=2 应返回 2 条，实得 %d", len(hits))
	}
}

// TestCompactPersisted 校验压缩记录落盘并在重开时应用。
func TestCompactPersisted(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	s, _ := store.Create("k", "m", "/w")
	// 造 6 条消息
	for i := 0; i < 6; i++ {
		if err := s.Append(llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("msg-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WriteCompact(CompactRecord{
		Summary: "前 4 条已摘要", Cut: 4, TokensBefore: 100, TokensAfter: 40,
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	re, err := store.Open("k")
	if err != nil {
		t.Fatal(err)
	}
	// 期望：1 条摘要 + 原 6 条里剩下的 2 条
	if len(re.Messages) != 3 {
		t.Fatalf("应用压缩后应为 3 条（1 摘要 + 2 剩余），实得 %d", len(re.Messages))
	}
	if !strings.Contains(re.Messages[0].Content, "前 4 条已摘要") {
		t.Fatalf("第一条应是摘要，实得 %q", re.Messages[0].Content)
	}
	if re.Messages[2].Content != "msg-5" {
		t.Fatalf("最后一条应是 msg-5，实得 %q", re.Messages[2].Content)
	}
	if re.Meta.LastCompactAt.IsZero() {
		t.Fatal("LastCompactAt 应被设置")
	}
}

// TestCompactCutOutOfRange 校验 cut 超出消息数时不会 panic。
func TestCompactCutOutOfRange(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	s, _ := store.Create("o", "m", "/w")
	s.Append(llm.Message{Role: llm.RoleUser, Content: "one"})
	if err := s.WriteCompact(CompactRecord{Summary: "s", Cut: 999}); err != nil {
		t.Fatalf("cut 超范围不应报错: %v", err)
	}
	s.Close()
	re, err := store.Open("o")
	if err != nil {
		t.Fatalf("应能正常读取: %v", err)
	}
	if len(re.Messages) != 1 {
		t.Fatalf("cut 超范围时应只剩摘要，实得 %d", len(re.Messages))
	}
}
