package tool

// 目录遍历的预算与跳过规则测试（2027-01 的 P0：grep 扫 16835 个文件、75 秒、rchar 2.4GB）。
//
// 全部用 t.TempDir() 隔离，不碰真实工作区。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFile 建目录并写文件。
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// grepRun 按 JSON 参数跑一次 GrepTool。
func grepRun(t *testing.T, ctx context.Context, root string, args map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return (&GrepTool{}).Run(ctx, raw, &Env{WorkDir: root, MaxOutput: 1 << 20})
}

// legacyGrepWalk 复刻修复前的遍历（只跳 .git node_modules .venv __pycache__ .pnpm），
// 用来在同一夹具上量出「修复前」的代价。
func legacyGrepWalk(t *testing.T, root string) (files int, elapsed time.Duration) {
	t.Helper()
	start := time.Now()
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".venv", "__pycache__", ".pnpm":
				return filepath.SkipDir
			}
			return nil
		}
		files++
		_, _ = os.ReadFile(p)
		return nil
	})
	return files, time.Since(start)
}

// TestGrepSkipsGeneratedDirs 是这次修复的核心：tmp/ 里有大量碎文件时，
// `path="."` 必须跳过它并很快返回；显式 `path="tmp"` 时必须仍能搜到。
func TestGrepSkipsGeneratedDirs(t *testing.T) {
	root := t.TempDir()
	const tmpFiles = 1500
	for i := 0; i < tmpFiles; i++ {
		writeFile(t, filepath.Join(root, "tmp", "gocache", "ab",
			fmt.Sprintf("cdefghijklmnopqrstuvwx-%05d-a", i)),
			"build cache payload "+strings.Repeat("x", 200))
	}
	writeFile(t, filepath.Join(root, "tmp", "needle.txt"), "KITE-PROBE-NONEXISTENT")
	writeFile(t, filepath.Join(root, "src", "app.go"), "package app // KITE-PROBE-NONEXISTENT\n")
	writeFile(t, filepath.Join(root, "docs", "readme.md"), "KITE-PROBE-NONEXISTENT in docs\n")

	oldFiles, oldElapsed := legacyGrepWalk(t, root)

	start := time.Now()
	out, err := grepRun(t, context.Background(), root, map[string]any{"pattern": "KITE-PROBE-NONEXISTENT", "path": "."})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	newElapsed := time.Since(start)

	if strings.Contains(out, "tmp/") || strings.Contains(out, filepath.Join("tmp", "needle.txt")) {
		t.Errorf("path=\".\" 不应搜进 tmp/: %s", out)
	}
	for _, want := range []string{filepath.Join("src", "app.go"), filepath.Join("docs", "readme.md")} {
		if !strings.Contains(out, want) {
			t.Errorf("path=\".\" 漏了 %s: %s", want, out)
		}
	}
	if newElapsed > oldElapsed/2 {
		t.Errorf("跳过生成物后没有明显变快: 新 %s / 旧 %s", newElapsed, oldElapsed)
	}
	t.Logf("夹具 %d 个 tmp 文件：旧遍历 %d 个文件 %s；新 grep(path=\".\") %s",
		tmpFiles, oldFiles, oldElapsed.Round(time.Millisecond), newElapsed.Round(time.Millisecond))

	// 显式把 path 指向 tmp/：必须照常搜（root 自己不能跳过）。
	explicit, err := grepRun(t, context.Background(), root, map[string]any{"pattern": "KITE-PROBE-NONEXISTENT", "path": "tmp"})
	if err != nil {
		t.Fatalf("grep path=tmp: %v", err)
	}
	if !strings.Contains(explicit, "needle.txt") {
		t.Errorf("显式 path=\"tmp\" 应能搜到: %s", explicit)
	}

	// 显式指向 tmp/ 下的子目录同样能搜（只有 root 自己豁免，孙目录仍按名字跳过）。
	deep, err := grepRun(t, context.Background(), root, map[string]any{"pattern": "build cache payload", "path": "tmp/gocache/ab"})
	if err != nil {
		t.Fatalf("grep 深路径: %v", err)
	}
	if !strings.Contains(deep, "a:") {
		t.Errorf("显式深路径应能搜到: %.120s", deep)
	}
}

// TestGrepRespectsContext 校验取消/超时立刻返回明确错误，不返回半截结果。
func TestGrepRespectsContext(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 20; i++ {
		writeFile(t, filepath.Join(root, "src", "f"+string(rune('a'+i))+".go"), "hello KITE\n")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := grepRun(t, cancelled, root, map[string]any{"pattern": "KITE", "path": "."}); err == nil {
		t.Fatal("ctx 已取消时 grep 必须返回错误")
	} else if !strings.Contains(err.Error(), "已取消") {
		t.Errorf("取消错误应明确说明：%v", err)
	}

	timed, cancel2 := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel2()
	if _, err := grepRun(t, timed, root, map[string]any{"pattern": "KITE", "path": "."}); err == nil {
		t.Fatal("ctx 已超时时 grep 必须返回错误")
	} else if !strings.Contains(err.Error(), "已超时") && !strings.Contains(err.Error(), "已取消") {
		t.Errorf("超时错误应明确说明：%v", err)
	}

	// glob 同样尊重 ctx
	if _, _, err := globWalk(cancelled, root, "**/*.go", 100); err == nil {
		t.Fatal("ctx 已取消时 glob 必须返回错误")
	}
}

// TestGrepBudgetIsReportedNotSilent 校验触顶时明确告知「结果可能不完整」，而不是静默截断。
func TestGrepBudgetIsReportedNotSilent(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 12; i++ {
		writeFile(t, filepath.Join(root, "src", "f"+string(rune('a'+i))+".txt"), "payload "+strings.Repeat("y", 128)+"\n")
	}

	old := defaultWalkLimits
	defer func() { defaultWalkLimits = old }()

	// 文件数上限：3 个文件就够不到任何匹配。
	defaultWalkLimits = walkLimits{MaxFiles: 3, MaxBytes: 1 << 20, MaxDur: 10 * time.Second}
	out, err := grepRun(t, context.Background(), root, map[string]any{"pattern": "NO-SUCH-PATTERN", "path": "."})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(out, "没有匹配") || !strings.Contains(out, "结果可能不完整") {
		t.Fatalf("触顶时不能只说「没有匹配」: %s", out)
	}
	if !strings.Contains(out, "已扫描 3 个文件") {
		t.Errorf("触顶原因应带上扫描数: %s", out)
	}

	// 有匹配时也要在结果后面说明被截断：全部文件都命中，预算只够 3 个。
	for i := 0; i < 12; i++ {
		writeFile(t, filepath.Join(root, "hits", "h"+string(rune('a'+i))+".txt"), "HIT-ME\n")
	}
	out, err = grepRun(t, context.Background(), root, map[string]any{"pattern": "HIT-ME", "path": "hits"})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(out, "HIT-ME") || !strings.Contains(out, "结果可能不完整") {
		t.Errorf("有匹配但被预算截断时也必须说明: %s", out)
	}

	// 字节上限：单文件就顶穿预算。
	defaultWalkLimits = walkLimits{MaxFiles: 1000, MaxBytes: 64, MaxDur: 10 * time.Second}
	out, err = grepRun(t, context.Background(), root, map[string]any{"pattern": "payload", "path": "."})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(out, "结果可能不完整") || !strings.Contains(out, "已读取") {
		t.Errorf("字节触顶应说明: %s", out)
	}

	// 耗时上限：上限设成 0 之外的最小值也会立刻触顶。
	defaultWalkLimits = walkLimits{MaxFiles: 1000, MaxBytes: 0, MaxDur: time.Nanosecond}
	out, err = grepRun(t, context.Background(), root, map[string]any{"pattern": "payload", "path": "."})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(out, "结果可能不完整") || !strings.Contains(out, "已扫描") {
		t.Errorf("耗时触顶应说明: %s", out)
	}
}

// TestGlobSkipsGeneratedDirs 校验 glob 走同一套跳过规则，且导出的 Glob 不回归。
func TestGlobSkipsGeneratedDirs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "tmp", "cache", "big.js"), "x")
	writeFile(t, filepath.Join(root, "src", "app.js"), "x")
	writeFile(t, filepath.Join(root, "docs", "a.md"), "x")

	got, err := Glob(root, "**/*.js", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "src/app.js" {
		t.Fatalf("glob 应跳过 tmp/: %v", got)
	}
	// 显式从 tmp 起搜：root 自己不跳过。
	if sub, err := Glob(filepath.Join(root, "tmp"), "**/*.js", 100); err != nil || len(sub) != 1 {
		t.Fatalf("显式从 tmp 起搜应能拿到文件: %v %v", sub, err)
	}
	// 原有行为：node_modules 仍跳过。
	writeFile(t, filepath.Join(root, "node_modules", "pkg", "x.js"), "x")
	if got, _ := Glob(root, "**/*.js", 100); len(got) != 1 {
		t.Errorf("node_modules 应被跳过: %v", got)
	}
}

// TestGrepNormalCasesUnchanged 兜底：普通搜索与「没有匹配」的行为不能变。
func TestGrepNormalCasesUnchanged(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.txt"), "alpha\nbeta gamma\n")
	writeFile(t, filepath.Join(root, "sub", "b.txt"), "beta\n")

	out, err := grepRun(t, context.Background(), root, map[string]any{"pattern": "beta", "path": "."})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(out, "a.txt:2:beta gamma") || !strings.Contains(out, "sub/b.txt:1:beta") {
		t.Errorf("搜索结果不对: %s", out)
	}
	out, err = grepRun(t, context.Background(), root, map[string]any{"pattern": "zeta", "path": "."})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if out != "没有匹配" {
		t.Errorf("无匹配应仍是「没有匹配」: %q", out)
	}
	// glob 过滤仍然生效
	out, err = grepRun(t, context.Background(), root, map[string]any{"pattern": "beta", "path": ".", "glob": "b.txt"})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if strings.Contains(out, "a.txt") || !strings.Contains(out, "b.txt") {
		t.Errorf("glob 过滤失效: %s", out)
	}
}
