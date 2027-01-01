// Package prompt 处理发送前的文本预处理，主要是 `@` 文件引用展开。
//
// DSH 的 `@` 是"文件选择器 + 引用"：App 侧输入 `@` 弹出模糊匹配列表
// （数据来自 GET /api/mobile/v1/file-references），选中后把引用插进消息。
// 宿主这边负责：
//
//  1. file-references 端点：按 query 返回候选文件/目录
//  2. 发消息时把 `@路径` 展开成文件内容（带行号），让模型真的能看到
//
// 参考来源：lib/mobile/references.js 与 valen 的 @ picker 行为。
package prompt

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 默认限制（对齐 DSH 的 REFERENCE_MAX_ITEMS 与常见工具输出上限）。
const (
	// MaxItems 是一次返回的候选上限。
	MaxItems = 50
	// MaxQueryChars 是查询串长度上限。
	MaxQueryChars = 200
	// MaxFileBytes 是单个被引用文件的最大读取字节数。
	MaxFileBytes = 64 * 1024
	// MaxTotalBytes 是所有引用文件展开后的总上限。
	MaxTotalBytes = 256 * 1024
	// MaxPerFileLines 是单个文件最多展开多少行。
	MaxPerFileLines = 400
)

// Candidate 是一个引用候选。
type Candidate struct {
	// Path 是相对工作目录的路径
	Path string `json:"path"`
	// Kind 取 file / directory（对齐 DSH 的 REFERENCE_KINDS）
	Kind string `json:"kind"`
}

// ListCandidates 按 query 模糊匹配工作目录下的文件与目录。
//
// 匹配规则：路径里包含 query（大小写不敏感）。query 为空时列出顶层条目。
// 跳过 .git / node_modules 等目录，避免把依赖树塞满输入法。
func ListCandidates(workDir, query string, limit int) ([]Candidate, error) {
	if limit <= 0 {
		limit = MaxItems
	}
	query = strings.TrimSpace(query)
	if len([]rune(query)) > MaxQueryChars {
		return nil, fmt.Errorf("query 过长（上限 %d 字符）", MaxQueryChars)
	}
	info, err := os.Stat(workDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("工作目录不可用: %s", workDir)
	}

	lower := strings.ToLower(query)
	var out []Candidate
	seen := map[string]bool{}

	// 目录优先：输入法里先看到文件夹更方便逐层进入
	err = filepath.WalkDir(workDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p == workDir {
			return nil
		}
		rel, rerr := filepath.Rel(workDir, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if d.IsDir() {
			switch name {
			case ".git", "node_modules", ".venv", "__pycache__", ".pnpm", "dist", "bin":
				return filepath.SkipDir
			}
			if !matchQuery(rel, lower) {
				return nil
			}
			if len(out) >= limit {
				return filepath.SkipAll
			}
			if !seen[rel] {
				seen[rel] = true
				out = append(out, Candidate{Path: rel, Kind: "directory"})
			}
			return nil
		}
		if !matchQuery(rel, lower) {
			return nil
		}
		if len(out) >= limit {
			return filepath.SkipAll
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, Candidate{Path: rel, Kind: "file"})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 排序：目录在前，其次按路径
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind == "directory"
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

// matchQuery 判断相对路径是否命中 query。
//
// query 为空时只匹配顶层（不含分隔符），避免空查询把整棵树列出来。
func matchQuery(rel, lowerQuery string) bool {
	if lowerQuery == "" {
		return !strings.Contains(rel, "/")
	}
	return strings.Contains(strings.ToLower(rel), lowerQuery)
}

// atRefRe 匹配 @路径 引用。
//
// 允许的路径字符：字母数字、_ - . / 以及中文等；遇到空白、标点（,;:!?）或结尾停止。
// `@[label](url)` 这种 markdown mention 不在这里处理——那是会话引用的形状。
var atRefRe = regexp.MustCompile(`(?:^|\s)@([A-Za-z0-9_\-./\x{4e00}-\x{9fff}]+)`)

// Expand 把文本里的 @路径 展开成文件内容。
//
// 返回展开后的文本与实际展开的路径列表。展开失败（文件不存在等）**不报错**：
// 把原因写进文本里，模型能看到"这个引用打不开"，比静默丢弃更好。
func Expand(text, workDir string) (string, []string) {
	matches := atRefRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, nil
	}

	type expansion struct {
		start, end int
		body       string
		path       string
	}
	var exps []expansion
	used := map[string]bool{}
	total := 0

	for _, m := range matches {
		pathStart, pathEnd := m[2], m[3]
		rel := text[pathStart:pathEnd]
		if rel == "" || used[rel] {
			continue
		}
		used[rel] = true

		abs, err := resolveWithin(workDir, rel)
		if err != nil {
			exps = append(exps, expansion{m[0], m[1], fmt.Sprintf("\n[@%s 无法访问：%v]\n", rel, err), rel})
			continue
		}
		info, err := os.Stat(abs)
		if err != nil {
			exps = append(exps, expansion{m[0], m[1], fmt.Sprintf("\n[@%s 不存在]\n", rel), rel})
			continue
		}
		if info.IsDir() {
			entries, _ := os.ReadDir(abs)
			var names []string
			for i, e := range entries {
				if i >= 30 {
					names = append(names, "…")
					break
				}
				names = append(names, e.Name())
			}
			exps = append(exps, expansion{m[0], m[1],
				fmt.Sprintf("\n[@%s 是目录，内容：%s]\n", rel, strings.Join(names, ", ")), rel})
			continue
		}
		if total >= MaxTotalBytes {
			exps = append(exps, expansion{m[0], m[1],
				fmt.Sprintf("\n[@%s 已省略：引用总量超过 %d 字节]\n", rel, MaxTotalBytes), rel})
			continue
		}

		read := info.Size()
		if read > MaxFileBytes {
			read = MaxFileBytes
		}
		data := make([]byte, read)
		f, err := os.Open(abs)
		if err != nil {
			exps = append(exps, expansion{m[0], m[1], fmt.Sprintf("\n[@%s 打开失败：%v]\n", rel, err), rel})
			continue
		}
		n, _ := f.Read(data)
		f.Close()
		data = data[:n]
		total += len(data)

		body := inlineFile(rel, string(data))
		exps = append(exps, expansion{m[0], m[1], body, rel})
	}

	if len(exps) == 0 {
		return text, nil
	}

	// 从后往前替换，避免下标漂移
	var paths []string
	out := text
	for i := len(exps) - 1; i >= 0; i-- {
		e := exps[i]
		if e.start < 0 || e.end > len(out) || e.start > e.end {
			continue
		}
		out = out[:e.start] + e.body + out[e.end:]
		paths = append(paths, e.path)
	}
	// paths 是倒序追加的，翻回来
	for i, j := 0, len(paths)-1; i < j; i, j = i+1, j-1 {
		paths[i], paths[j] = paths[j], paths[i]
	}
	return out, paths
}

// inlineFile 把文件内容包成带行号的块。
func inlineFile(rel, content string) string {
	lines := strings.Split(content, "\n")
	truncated := false
	if len(lines) > MaxPerFileLines {
		lines = lines[:MaxPerFileLines]
		truncated = true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n<file path=%q>\n", rel)
	for i, line := range lines {
		fmt.Fprintf(&b, "%5d\t%s\n", i+1, line)
	}
	if truncated {
		fmt.Fprintf(&b, "… （已截断到第 %d 行）\n", MaxPerFileLines)
	}
	b.WriteString("</file>\n")
	return b.String()
}

// resolveWithin 把引用路径解析到工作目录内，拒绝逃逸。
func resolveWithin(workDir, rel string) (string, error) {
	if strings.Contains(rel, "..") {
		return "", fmt.Errorf("不允许 .. 路径")
	}
	abs := filepath.Clean(filepath.Join(workDir, filepath.FromSlash(rel)))
	got, err := filepath.Rel(workDir, abs)
	if err != nil || got == ".." || strings.HasPrefix(got, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("路径越界")
	}
	return abs, nil
}
