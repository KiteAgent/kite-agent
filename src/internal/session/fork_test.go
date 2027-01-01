package session

import (
	"testing"

	"kite-agent/internal/llm"
)

// TestForkCopiesPrefix 校验分叉只复制指定条数，且互不影响。
func TestForkCopiesPrefix(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	src, _ := store.Create("src", "m", "/w")
	for i := 0; i < 5; i++ {
		src.Append(llm.Message{Role: llm.RoleUser, Content: "msg"})
	}
	src.Close()

	child, err := store.Fork("src", 2, "child")
	if err != nil {
		t.Fatalf("分叉失败: %v", err)
	}
	defer child.Close()

	if len(child.Messages) != 2 {
		t.Fatalf("应复制 2 条，实得 %d", len(child.Messages))
	}
	if child.Meta.ForkedFrom != "src" {
		t.Fatalf("forkedFrom 应为 src，实得 %q", child.Meta.ForkedFrom)
	}
	if child.Meta.ForkedFromMessage != 2 {
		t.Fatalf("forkedFromMessage 应为 2，实得 %d", child.Meta.ForkedFromMessage)
	}

	// 血缘可持久化：重开后仍在
	re, err := store.Open("child")
	if err != nil {
		t.Fatal(err)
	}
	if re.Meta.ForkedFrom != "src" || re.Meta.ForkedFromMessage != 2 {
		t.Fatalf("血缘未持久化: %+v", re.Meta)
	}
}

// TestForkDoesNotAffectSource 校验分叉后往子会话写不影响源会话。
func TestForkDoesNotAffectSource(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	src, _ := store.Create("s", "m", "/w")
	src.Append(llm.Message{Role: llm.RoleUser, Content: "one"})
	src.Close()

	child, err := store.Fork("s", 1, "c")
	if err != nil {
		t.Fatal(err)
	}
	child.Append(llm.Message{Role: llm.RoleAssistant, Content: "child only"})
	child.Close()

	re, _ := store.Open("s")
	if len(re.Messages) != 1 {
		t.Fatalf("源会话应仍为 1 条，实得 %d", len(re.Messages))
	}
}

// TestForkAllWhenUpToZero 校验 upTo=0 复制全部。
func TestForkAllWhenUpToZero(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	src, _ := store.Create("s2", "m", "/w")
	for i := 0; i < 3; i++ {
		src.Append(llm.Message{Role: llm.RoleUser, Content: "x"})
	}
	src.Close()

	child, err := store.Fork("s2", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if len(child.Messages) != 3 {
		t.Fatalf("upTo=0 应复制全部 3 条，实得 %d", len(child.Messages))
	}
	if child.Meta.ID == "" {
		t.Fatal("应自动生成新会话 id")
	}
}

// TestForkSkipsCompaction 校验分叉不复制压缩摘要。
// 带着旧摘要会让新会话误以为前面还有未显示的内容。
func TestForkSkipsCompaction(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	src, _ := store.Create("s3", "m", "/w")
	for i := 0; i < 4; i++ {
		src.Append(llm.Message{Role: llm.RoleUser, Content: "y"})
	}
	if err := src.WriteCompact(CompactRecord{Summary: "旧摘要", Cut: 2}); err != nil {
		t.Fatal(err)
	}
	src.Close()

	child, err := store.Fork("s3", 2, "c3")
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	for _, m := range child.Messages {
		if contains(m.Content, "旧摘要") {
			t.Fatal("分叉不应复制压缩摘要")
		}
	}
}

// TestForkMissingSource 校验源会话不存在时报错。
func TestForkMissingSource(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	if _, err := store.Fork("nope", 1, ""); err == nil {
		t.Fatal("源会话不存在应报错")
	}
}

// TestLineage 校验血缘描述文本。
func TestLineage(t *testing.T) {
	m := Meta{ForkedFrom: "abc", ForkedFromMessage: 3}
	if got := m.Lineage(); got == "" {
		t.Fatal("应返回血缘描述")
	}
	if (Meta{}).Lineage() != "" {
		t.Fatal("非分叉会话应返回空")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
