package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveRejectsEscape 校验路径逃逸必须被拒绝。
// 这是本项目对模型的安全边界，改坏了等于放开任意文件读写。
func TestResolveRejectsEscape(t *testing.T) {
	workDir := t.TempDir()

	ok := []string{"", "a.txt", "./a.txt", "sub/b.txt"}
	for _, p := range ok {
		if _, err := resolve(workDir, p); err != nil {
			t.Errorf("resolve(%q) 应通过，实得错误: %v", p, err)
		}
	}

	bad := []string{"..", "../x", "../../etc/passwd", "/etc/passwd", "/tmp/x"}
	for _, p := range bad {
		if _, err := resolve(workDir, p); err == nil {
			t.Errorf("resolve(%q) 应被拒绝，但没有", p)
		}
	}
}

// TestResolveSiblingPrefix 校验兄弟目录不会被前缀匹配误判为子目录。
// /tmp/a 与 /tmp/ab：后者以 /tmp/a 为前缀但不是子目录。
func TestResolveSiblingPrefix(t *testing.T) {
	base := t.TempDir()
	workDir := filepath.Join(base, "a")
	sibling := filepath.Join(base, "ab")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve(workDir, sibling); err == nil {
		t.Fatalf("兄弟目录 %s 应被拒绝（前缀匹配陷阱）", sibling)
	}
}

// TestGlobPatterns 校验 glob 语义，重点在 ** 的展开。
func TestGlobPatterns(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"a.go",
		"sub/b.go",
		"sub/deep/c.go",
		"sub/readme.md",
	}
	for _, f := range files {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		pattern string
		want    []string
	}{
		{"*.go", []string{"a.go"}},
		{"**/*.go", []string{"a.go", "sub/b.go", "sub/deep/c.go"}},
		{"sub/*.go", []string{"sub/b.go"}},
		{"sub/**/*.go", []string{"sub/b.go", "sub/deep/c.go"}},
		{"*.md", nil},
	}
	for _, c := range cases {
		got, err := Glob(root, c.pattern, 100)
		if err != nil {
			t.Errorf("Glob(%q) 出错: %v", c.pattern, err)
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("Glob(%q) = %v，期望 %v", c.pattern, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("Glob(%q) = %v，期望 %v", c.pattern, got, c.want)
				break
			}
		}
	}
}

// TestGlobSkipsVendored 校验 node_modules 等目录被跳过。
func TestGlobSkipsVendored(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "node_modules", "pkg", "big.js")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Glob(root, "**/*.js", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("node_modules 应被跳过，实得 %v", got)
	}
}

// TestEditRequiresUniqueMatch 校验 edit 在匹配不唯一时拒绝（防止误改）。
func TestEditRequiresUniqueMatch(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "f.txt")
	if err := os.WriteFile(target, []byte("aaa aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	ed := &EditTool{}
	args, _ := json.Marshal(map[string]any{
		"path": "f.txt", "old": "aaa", "new": "bbb",
	})
	_, err := ed.Run(context.Background(), args, &Env{WorkDir: root, MaxOutput: 1024})
	if err == nil {
		t.Fatal("匹配不唯一时应报错")
	}
	if !strings.Contains(err.Error(), "2 次") {
		t.Fatalf("错误应说明出现次数，实得: %v", err)
	}

	// replace_all 应该成功
	args, _ = json.Marshal(map[string]any{
		"path": "f.txt", "old": "aaa", "new": "bbb", "replace_all": true,
	})
	if _, err := ed.Run(context.Background(), args, &Env{WorkDir: root, MaxOutput: 1024}); err != nil {
		t.Fatalf("replace_all 应成功: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "bbb bbb" {
		t.Fatalf("替换结果错误: %q", got)
	}
}

// TestReadRejectsDirectory 校验 read 对目录给出可读错误。
func TestReadRejectsDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"path": "sub"})
	_, err := (&ReadTool{}).Run(context.Background(), args, &Env{WorkDir: root, MaxOutput: 1024})
	if err == nil || !strings.Contains(err.Error(), "目录") {
		t.Fatalf("应提示这是目录，实得: %v", err)
	}
}

// TestTruncate 校验截断行为。
func TestTruncate(t *testing.T) {
	if got := Truncate("short", 100); got != "short" {
		t.Fatalf("短字符串不应被改: %q", got)
	}
	long := strings.Repeat("x", 1000)
	got := Truncate(long, 100)
	if len(got) < 100 {
		t.Fatalf("截断后过短: %d", len(got))
	}
	if strings.Contains(got, "输出已截断") == false {
		t.Fatal("截断应附带说明")
	}
}

// TestBuiltinToolsHaveValidSchemas 校验每个内置工具的 schema 都是合法 JSON。
// schema 写坏会让模型直接拿不到该工具。
func TestBuiltinToolsHaveValidSchemas(t *testing.T) {
	r := NewRegistry()
	r.RegisterBuiltins()
	for _, name := range r.Names() {
		tool, ok := r.Get(name)
		if !ok {
			t.Fatalf("注册了但取不到: %s", name)
		}
		var probe map[string]any
		if err := json.Unmarshal(tool.Parameters(), &probe); err != nil {
			t.Errorf("工具 %s 的 schema 不是合法 JSON: %v", name, err)
			continue
		}
		if probe["type"] != "object" {
			t.Errorf("工具 %s 的 schema 顶层 type 应为 object", name)
		}
		if tool.Description() == "" {
			t.Errorf("工具 %s 缺 description", name)
		}
	}
}

// TestShellCapturesExitCode 校验 shell 工具返回退出码而不吞掉。
func TestShellCapturesExitCode(t *testing.T) {
	root := t.TempDir()
	tool := &ShellTool{}
	args, _ := json.Marshal(map[string]any{"command": "echo hi; exit 3"})
	out, err := tool.Run(context.Background(), args, &Env{WorkDir: root, MaxOutput: 1024})
	if err != nil {
		t.Fatalf("退出码非零不应算工具错误: %v", err)
	}
	if !strings.Contains(out, "hi") {
		t.Fatalf("应包含输出: %q", out)
	}
	if !strings.Contains(out, "退出码 3") {
		t.Fatalf("应包含退出码: %q", out)
	}
}
