package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestListCandidatesBasic 校验候选列表的基本行为。
func TestListCandidatesBasic(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "b.go"), []byte("y"), 0o644)

	items, err := ListCandidates(dir, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("空 query 应只列顶层 2 项（a.txt + sub），实得 %v", items)
	}
	// 目录应排在文件前
	if items[0].Kind != "directory" {
		t.Fatalf("目录应排第一，实得 %v", items[0])
	}
}

// TestListCandidatesQuery 校验按 query 模糊匹配。
func TestListCandidatesQuery(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "readme.md"), []byte("y"), 0o644)

	items, err := ListCandidates(dir, "go", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Path != "main.go" {
		t.Fatalf("query=go 应只命中 main.go，实得 %v", items)
	}
}

// TestListCandidatesSkipsVendored 校验跳过 node_modules。
func TestListCandidatesSkipsVendored(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755)
	os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "x.js"), []byte("x"), 0o644)

	items, err := ListCandidates(dir, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("node_modules 应被跳过，实得 %v", items)
	}
}

// TestListCandidatesLimit 校验数量上限。
func TestListCandidatesLimit(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		os.WriteFile(filepath.Join(dir, string(rune('a'+i))+".txt"), []byte("x"), 0o644)
	}
	items, err := ListCandidates(dir, "", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("limit=3 应返回 3 项，实得 %d", len(items))
	}
}

// TestListCandidatesLongQuery 校验超长 query 报错。
func TestListCandidatesLongQuery(t *testing.T) {
	_, err := ListCandidates(t.TempDir(), strings.Repeat("x", 300), 50)
	if err == nil {
		t.Fatal("超长 query 应报错")
	}
}

// TestExpandInlinesFile 校验 @文件 被展开成带行号的内容。
func TestExpandInlinesFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("第一行\n第二行\n"), 0o644)

	out, paths := Expand("看一下 @a.txt 的内容", dir)
	if len(paths) != 1 || paths[0] != "a.txt" {
		t.Fatalf("应记录展开的路径，实得 %v", paths)
	}
	if !strings.Contains(out, "<file path=\"a.txt\">") {
		t.Fatalf("应包在 <file> 块里：%s", out)
	}
	if !strings.Contains(out, "第一行") {
		t.Fatalf("应包含文件内容：%s", out)
	}
	if !strings.Contains(out, "1\t第一行") {
		t.Fatalf("应带行号：%s", out)
	}
	if strings.Contains(out, "@a.txt") {
		t.Fatalf("引用标记应被替换掉：%s", out)
	}
}

// TestExpandMissingFile 校验不存在的文件不报错但要留说明。
func TestExpandMissingFile(t *testing.T) {
	dir := t.TempDir()
	out, paths := Expand("看 @nope.txt", dir)
	if len(paths) != 1 {
		t.Fatalf("应记录 1 个路径，实得 %v", paths)
	}
	if !strings.Contains(out, "不存在") {
		t.Fatalf("应说明文件不存在：%s", out)
	}
}

// TestExpandDirectory 校验目录引用列出条目。
func TestExpandDirectory(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "x.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "sub", "y.txt"), []byte("y"), 0o644)

	out, _ := Expand("看 @sub", dir)
	if !strings.Contains(out, "是目录") {
		t.Fatalf("应说明这是目录：%s", out)
	}
	if !strings.Contains(out, "x.txt") {
		t.Fatalf("应列出目录内容：%s", out)
	}
}

// TestExpandRejectsEscape 校验 .. 引用被拒。
func TestExpandRejectsEscape(t *testing.T) {
	dir := t.TempDir()
	out, _ := Expand("看 @../etc/passwd", dir)
	if !strings.Contains(out, "无法访问") && !strings.Contains(out, "不存在") {
		t.Fatalf("越界引用应被拒：%s", out)
	}
}

// TestExpandNoRef 校验没有引用时原样返回。
func TestExpandNoRef(t *testing.T) {
	dir := t.TempDir()
	in := "普通消息，没有引用"
	out, paths := Expand(in, dir)
	if out != in {
		t.Fatalf("无引用时不应改动文本：%q", out)
	}
	if len(paths) != 0 {
		t.Fatalf("不应有路径：%v", paths)
	}
}

// TestExpandDedup 校验重复引用只展开一次。
func TestExpandDedup(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("内容"), 0o644)
	out, paths := Expand("@a.txt 和 @a.txt", dir)
	if len(paths) != 1 {
		t.Fatalf("重复引用应去重，实得 %v", paths)
	}
	if strings.Count(out, "<file") != 1 {
		t.Fatalf("只应展开一次：%s", out)
	}
}
