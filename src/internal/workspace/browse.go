package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Listing 是目录列表（形状对齐 DSH 的 host.listDirectory）。
type Listing struct {
	// Path 是当前路径
	Path string `json:"path"`
	// Home 是用户主目录（App 用它做"回到家"）
	Home string `json:"home"`
	// Crumbs 是面包屑
	Crumbs []Crumb `json:"crumbs"`
	// Entries 是条目
	Entries []Entry `json:"entries"`
	// Truncated 表示条目被截断
	Truncated bool `json:"truncated"`
}

// Crumb 是面包屑的一项。
type Crumb struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Entry 是目录里的一项。
type Entry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size,omitempty"`
	ModTime int64  `json:"modTime,omitempty"`
}

// MaxEntries 是单次返回的条目上限。
const MaxEntries = 500

// ListDirectory 列目录内容。
//
// path 为空时用主目录。只列直接子项，递归由客户端逐层发起。
func ListDirectory(path string) (*Listing, error) {
	home, _ := os.UserHomeDir()
	if path == "" {
		path = home
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("路径无效: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("路径不可用: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("不是目录: %s", abs)
	}

	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("读取目录失败: %w", err)
	}
	listing := &Listing{Path: abs, Home: home, Crumbs: crumbsOf(abs), Entries: []Entry{}}
	for _, e := range entries {
		// 隐藏文件默认返回，让客户端自己开关（DSH 也是"Show hidden 在前端过滤"）
		item := Entry{Name: e.Name(), Path: filepath.Join(abs, e.Name()), IsDir: e.IsDir()}
		if !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				item.Size = fi.Size()
				item.ModTime = fi.ModTime().UnixMilli()
			}
		}
		listing.Entries = append(listing.Entries, item)
		if len(listing.Entries) >= MaxEntries {
			listing.Truncated = true
			break
		}
	}
	sort.SliceStable(listing.Entries, func(i, j int) bool {
		if listing.Entries[i].IsDir != listing.Entries[j].IsDir {
			return listing.Entries[i].IsDir
		}
		return strings.ToLower(listing.Entries[i].Name) < strings.ToLower(listing.Entries[j].Name)
	})
	return listing, nil
}

// crumbsOf 生成面包屑。
func crumbsOf(abs string) []Crumb {
	out := []Crumb{}
	cur := abs
	for {
		name := filepath.Base(cur)
		if cur == string(filepath.Separator) {
			name = "/"
		}
		out = append([]Crumb{{Name: name, Path: cur}}, out...)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return out
}

// Roots 返回"盘符层"候选（对齐 DSH 的 directory/roots）。
//
// Linux 上没有盘符概念，返回根与主目录两个常用起点。
func Roots() ([]map[string]any, error) {
	home, _ := os.UserHomeDir()
	out := []map[string]any{
		{"name": "/", "path": "/"},
	}
	if home != "" {
		out = append(out, map[string]any{"name": "主目录", "path": home})
	}
	// 顺手把 /mnt 下的挂载点列出来（本机是机械盘挂载点）
	if entries, err := os.ReadDir("/mnt"); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				out = append(out, map[string]any{"name": "/mnt/" + e.Name(), "path": "/mnt/" + e.Name()})
			}
		}
	}
	return out, nil
}

// CreateDirectory 在 parent 下建目录。
func CreateDirectory(parent, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("目录名不能为空")
	}
	if strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("目录名不能包含斜杠")
	}
	parent = strings.TrimSpace(parent)
	if parent == "" {
		home, _ := os.UserHomeDir()
		parent = home
	}
	target := filepath.Join(parent, name)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return "", fmt.Errorf("创建失败: %w", err)
	}
	return target, nil
}
