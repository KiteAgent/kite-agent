package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runPatch(t *testing.T, dir, patch string) (string, error) {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"input": patch})
	return (&PatchTool{}).Run(context.Background(), args, &Env{WorkDir: dir})
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestApplyPatchMoveOnly：`*** Update File: a` + `*** Move to: b`（无 hunk）= 纯移动；
// 源消失、目标内容不变、输出 R 行。
func TestApplyPatchMoveOnly(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.txt"), "hello\nworld\n")
	out, err := runPatch(t, dir, "*** Begin Patch\n*** Update File: a.txt\n*** Move to: sub/b.txt\n*** End Patch")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out, "R a.txt → sub/b.txt") {
		t.Errorf("输出 = %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Error("源文件应被移走")
	}
	if got := mustRead(t, filepath.Join(dir, "sub/b.txt")); got != "hello\nworld\n" {
		t.Errorf("目标内容 = %q", got)
	}
}

// TestApplyPatchMoveWithEdit：移动 + 用 hunk 修改内容（DSH 的 Move to 主用法）。
func TestApplyPatchMoveWithEdit(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.txt"), "one\ntwo\n")
	_, err := runPatch(t, dir, "*** Begin Patch\n*** Update File: a.txt\n*** Move to: b.txt\n@@\n one\n-two\n+three\n*** End Patch")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Error("源文件应被移走")
	}
	if got := mustRead(t, filepath.Join(dir, "b.txt")); got != "one\nthree\n" {
		t.Errorf("目标内容 = %q, want one\\nthree\\n", got)
	}
}

// TestApplyPatchMoveRefusals：目标已存在 / 目标越界 / 源=目标 → 拒绝且不动文件；
// Move to 放在 hunk 之后是语法错误；整个补丁失败时前面的移动也不生效（原子）。
func TestApplyPatchMoveRefusals(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.txt"), "a\n")
	mustWrite(t, filepath.Join(dir, "b.txt"), "b\n")
	if _, err := runPatch(t, dir, "*** Begin Patch\n*** Update File: a.txt\n*** Move to: b.txt\n*** End Patch"); err == nil {
		t.Error("目标已存在应拒绝")
	}
	if got := mustRead(t, filepath.Join(dir, "a.txt")); got != "a\n" {
		t.Errorf("失败后源被改了: %q", got)
	}
	if _, err := runPatch(t, dir, "*** Begin Patch\n*** Update File: a.txt\n*** Move to: ../out.txt\n*** End Patch"); err == nil {
		t.Error("目标越界应拒绝")
	}
	if _, err := runPatch(t, dir, "*** Begin Patch\n*** Update File: a.txt\n*** Move to: a.txt\n*** End Patch"); err == nil {
		t.Error("源=目标应拒绝")
	}
	// Move to 必须在 hunk 之前
	if _, err := runPatch(t, dir, "*** Begin Patch\n*** Update File: a.txt\n@@\n-a\n+b\n*** Move to: c.txt\n*** End Patch"); err == nil {
		t.Error("Move to 放在 hunk 之后应报语法错误")
	}
	// 原子：先列一个合法移动，后一个 hunk 匹配不上 → 整份补丁不生效
	bad := "*** Begin Patch\n*** Update File: a.txt\n*** Move to: moved.txt\n*** Update File: b.txt\n@@\n-nope\n+x\n*** End Patch"
	if _, err := runPatch(t, dir, bad); err == nil {
		t.Fatal("坏补丁应失败")
	}
	if _, err := os.Stat(filepath.Join(dir, "moved.txt")); !os.IsNotExist(err) {
		t.Error("坏补丁不应落移动目标")
	}
	if got := mustRead(t, filepath.Join(dir, "a.txt")); got != "a\n" {
		t.Errorf("坏补丁不应移动源: %q", got)
	}
}
