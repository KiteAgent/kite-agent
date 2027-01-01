package tool

// apply_patch：一次改动可以跨多个文件、多个位置。
//
// 对齐 DSH 的 dsh-tool-* 里 apply_patch 的语义（DSH 的系统提示词里反复强调它，
// 因为一次重构往往要同时动好几个文件；逐文件调 edit 既慢又容易漏）。
//
// 补丁格式（与 DSH / Codex 一致）：
//
//	*** Begin Patch
//	*** Update File: path/to/file.go
//	@@ context line
//	  unchanged
//	-removed
//	+added
//	*** Add File: path/to/new.txt
//	+content
//	*** Delete File: path/to/old.txt
//	*** End Patch
//
// 设计取舍：**先整体校验，再落盘**。
// 任一 hunk 匹配不上就整个补丁不生效（不落半个补丁），
// 这是 DSH 的原话——半应用的状态最难排查。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"kite-agent/internal/perm"
)

// PatchTool 是 apply_patch 工具。
type PatchTool struct{}

func (t *PatchTool) Name() string { return "apply_patch" }

func (t *PatchTool) Description() string {
	return "在多个文件上做一次原子改动（新增 / 修改 / 删除）。" +
		"补丁里的每个 hunk 都必须能在当前文件里唯一匹配，否则**整个补丁不生效**（不会落半个补丁）。" +
		"比逐个文件调 edit 更适合重构：一次调用改完所有相关文件，也便于在手机上一步看清改了哪些。"
}

func (t *PatchTool) Risk() perm.Risk { return perm.RiskWrite }

func (t *PatchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type":"object",
		"properties":{
			"input":{"type":"string","description":"补丁正文，必须以 *** Begin Patch 开头、*** End Patch 结尾。片段用 *** Update File:/*** Add File:/*** Delete File: 声明，修改用 @@ 定位上下文，- 开头是删除、+ 开头是新增、空格开头是未改动的上下文行。"}
		},
		"required":["input"]
	}`)
}

// patchOp 是一个文件级操作。
type patchOp struct {
	kind    string // update / add / delete
	path    string
	hunks   []patchHunk
	newText string // add 用
	// moveTo 是 `*** Move to:`（只允许紧跟 Update File 之后）：先把源内容按
	// hunks 改好，再写到目标路径并删掉源文件（对齐 DSH 的 Move to 语义）。
	moveTo string
}

// patchHunk 是一个 @@ 定位的替换块。
type patchHunk struct {
	context []string // 用于定位的上下文（可含 +/- 行，匹配时按原样）
	oldText string
	newText string
}

// Run 执行补丁。
func (t *PatchTool) Run(_ context.Context, args json.RawMessage, env *Env) (string, error) {
	var a struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("参数错误: %w", err)
	}
	ops, err := parsePatch(a.Input)
	if err != nil {
		return "", err
	}
	if len(ops) == 0 {
		return "", fmt.Errorf("补丁里没有任何文件操作")
	}

	// ── 第一遍：全部读进来并算出结果，不落盘 ──
	type planned struct {
		op      patchOp
		abs     string
		destAbs string // move 目标（空 = 普通 update）
		content string
		existed bool
	}
	plans := make([]planned, 0, len(ops))
	for _, op := range ops {
		abs, err := resolve(env.WorkDir, op.path)
		if err != nil {
			return "", err
		}
		switch op.kind {
		case "delete":
			if _, err := os.Stat(abs); err != nil {
				return "", fmt.Errorf("删除失败，文件不存在: %s", op.path)
			}
			plans = append(plans, planned{op: op, abs: abs})
		case "add":
			if _, err := os.Stat(abs); err == nil {
				return "", fmt.Errorf("新增失败，文件已存在: %s", op.path)
			}
			plans = append(plans, planned{op: op, abs: abs, content: op.newText})
		case "update":
			raw, err := os.ReadFile(abs)
			if err != nil {
				return "", fmt.Errorf("读取失败: %s: %w", op.path, err)
			}
			next, err := applyHunks(string(raw), op.hunks)
			if err != nil {
				return "", fmt.Errorf("%s: %w", op.path, err)
			}
			destAbs := ""
			if op.moveTo != "" {
				destAbs, err = resolve(env.WorkDir, op.moveTo)
				if err != nil {
					return "", err
				}
				if destAbs == abs {
					return "", fmt.Errorf("移动失败：源与目标相同: %s", op.path)
				}
				if _, err := os.Stat(destAbs); err == nil {
					return "", fmt.Errorf("移动失败：目标已存在: %s", op.moveTo)
				} else if !os.IsNotExist(err) {
					return "", fmt.Errorf("移动失败：无法检查目标 %s: %w", op.moveTo, err)
				}
			}
			plans = append(plans, planned{op: op, abs: abs, destAbs: destAbs, content: next, existed: true})
		}
	}

	// ── 第二遍：全部通过校验，才落盘 ──
	var out strings.Builder
	changed := 0
	for _, p := range plans {
		switch p.op.kind {
		case "delete":
			if err := os.Remove(p.abs); err != nil {
				return "", fmt.Errorf("删除失败: %s: %w", p.op.path, err)
			}
			fmt.Fprintf(&out, "D %s\n", p.op.path)
		case "add":
			if dir := dirOf(p.abs); dir != "" {
				_ = os.MkdirAll(dir, 0o755)
			}
			if err := os.WriteFile(p.abs, []byte(p.content), 0o644); err != nil {
				return "", fmt.Errorf("写入失败: %s: %w", p.op.path, err)
			}
			fmt.Fprintf(&out, "A %s (+%d 行)\n", p.op.path, countLines(p.content))
		case "update":
			if p.destAbs != "" {
				// Move to：写到目标 → 删源（目标写失败时源保持原样）。
				if dir := dirOf(p.destAbs); dir != "" {
					_ = os.MkdirAll(dir, 0o755)
				}
				if err := os.WriteFile(p.destAbs, []byte(p.content), 0o644); err != nil {
					return "", fmt.Errorf("移动写入失败: %s: %w", p.op.moveTo, err)
				}
				if err := os.Remove(p.abs); err != nil {
					return "", fmt.Errorf("移动删除源失败: %s: %w", p.op.path, err)
				}
				fmt.Fprintf(&out, "R %s → %s\n", p.op.path, p.op.moveTo)
			} else {
				if err := os.WriteFile(p.abs, []byte(p.content), 0o644); err != nil {
					return "", fmt.Errorf("写入失败: %s: %w", p.op.path, err)
				}
				fmt.Fprintf(&out, "M %s\n", p.op.path)
			}
		}
		changed++
	}
	fmt.Fprintf(&out, "\n共 %d 个文件", changed)
	return out.String(), nil
}

// parsePatch 解析补丁文本。
func parsePatch(text string) ([]patchOp, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	// 去掉首尾的 Begin/End 标记
	start, end := -1, -1
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "*** Begin Patch") && start < 0 {
			start = i
		}
		if strings.HasPrefix(strings.TrimSpace(l), "*** End Patch") {
			end = i
			break
		}
	}
	if start < 0 || end < 0 || end <= start {
		return nil, fmt.Errorf("补丁格式错误：需要 *** Begin Patch … *** End Patch")
	}
	body := lines[start+1 : end]

	var ops []patchOp
	var cur *patchOp
	var hunkLines []string
	flushHunk := func() error {
		if cur == nil || len(hunkLines) == 0 {
			hunkLines = nil
			return nil
		}
		h, err := buildHunk(hunkLines)
		if err != nil {
			return err
		}
		cur.hunks = append(cur.hunks, h)
		hunkLines = nil
		return nil
	}

	for _, raw := range body {
		line := strings.TrimRight(raw, " \t")
		switch {
		case strings.HasPrefix(line, "*** Update File:"):
			if err := flushHunk(); err != nil {
				return nil, err
			}
			ops = append(ops, patchOp{kind: "update", path: strings.TrimSpace(strings.TrimPrefix(line, "*** Update File:"))})
			cur = &ops[len(ops)-1]
		case strings.HasPrefix(line, "*** Move to:"):
			// 对齐 DSH 的 MOVE 标记：只允许**紧跟** Update File 之后（还没有任何
			// hunk 内容时），否则视为格式错误。
			if cur == nil || cur.kind != "update" {
				return nil, fmt.Errorf("补丁格式错误：*** Move to: 只能跟在 *** Update File: 之后")
			}
			if cur.moveTo != "" || len(cur.hunks) > 0 || len(hunkLines) > 0 {
				return nil, fmt.Errorf("补丁格式错误：*** Move to: 必须紧跟在 *** Update File: 之后（不能放在 hunk 之后）")
			}
			cur.moveTo = strings.TrimSpace(strings.TrimPrefix(line, "*** Move to:"))
			if cur.moveTo == "" {
				return nil, fmt.Errorf("补丁格式错误：*** Move to: 缺少目标路径")
			}
		case strings.HasPrefix(line, "*** Add File:"):
			if err := flushHunk(); err != nil {
				return nil, err
			}
			ops = append(ops, patchOp{kind: "add", path: strings.TrimSpace(strings.TrimPrefix(line, "*** Add File:"))})
			cur = &ops[len(ops)-1]
		case strings.HasPrefix(line, "*** Delete File:"):
			if err := flushHunk(); err != nil {
				return nil, err
			}
			ops = append(ops, patchOp{kind: "delete", path: strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File:"))})
			cur = &ops[len(ops)-1]
		case strings.HasPrefix(line, "@@"):
			if cur != nil && cur.kind == "update" {
				if err := flushHunk(); err != nil {
					return nil, err
				}
			}
		default:
			if cur == nil {
				continue
			}
			switch cur.kind {
			case "add":
				if strings.HasPrefix(line, "+") {
					cur.newText += line[1:] + "\n"
				}
			case "update":
				hunkLines = append(hunkLines, raw)
			}
		}
	}
	if err := flushHunk(); err != nil {
		return nil, err
	}
	return ops, nil
}

// buildHunk 把若干行折成 old/new。
func buildHunk(lines []string) (patchHunk, error) {
	var oldB, newB strings.Builder
	var ctx []string
	for _, raw := range lines {
		if raw == "" {
			// 空行：在补丁里表示上下文空行
			oldB.WriteString("\n")
			newB.WriteString("\n")
			ctx = append(ctx, "")
			continue
		}
		switch raw[0] {
		case ' ':
			oldB.WriteString(raw[1:] + "\n")
			newB.WriteString(raw[1:] + "\n")
			ctx = append(ctx, raw[1:])
		case '-':
			oldB.WriteString(raw[1:] + "\n")
		case '+':
			newB.WriteString(raw[1:] + "\n")
		default:
			return patchHunk{}, fmt.Errorf("无法识别的补丁行: %q", raw)
		}
	}
	return patchHunk{context: ctx, oldText: oldB.String(), newText: newB.String()}, nil
}

// applyHunks 按顺序应用所有 hunk。
func applyHunks(content string, hunks []patchHunk) (string, error) {
	out := content
	for i, h := range hunks {
		if h.oldText == "" {
			return "", fmt.Errorf("第 %d 个 hunk 没有可匹配的内容", i+1)
		}
		n := strings.Count(out, h.oldText)
		if n == 0 {
			return "", fmt.Errorf("第 %d 个 hunk 匹配不到（上下文可能已过期）", i+1)
		}
		if n > 1 {
			return "", fmt.Errorf("第 %d 个 hunk 匹配到 %d 处，不唯一——请加上更多上下文", i+1, n)
		}
		out = strings.Replace(out, h.oldText, h.newText, 1)
	}
	return out, nil
}

func dirOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return ""
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}
