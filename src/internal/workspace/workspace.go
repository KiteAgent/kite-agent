// Package workspace 实现 DSH 的工作区模型。
//
// 语义**逐条对齐** `@deepseek-ai/dsh-workspace`：
//
//   - 工作区由**显式归属**决定（`sessions` 挂在某个 workspace 的 account 上），
//     **不是**按 cwd 推断（DSH 原文："A Session's directory decides nothing here."）
//   - 新会话 **prepend** 到 account 头部；顺序只由 `insertSessionBefore` 改变，
//     "活动"永远不会重排
//   - pin 是**注册表全局**集合，**最近 pin 的在前**；归档时同一写入里去掉 pin
//     （两者互斥）
//   - `delete` 只删注册与 environment，**保留所有目录与会话日志**
//   - 归档的会话仍占据 account 里的槽位（unarchive 恢复原位）
//
// 持久化是单个 JSON（DSH 用 KV table，语义等价）。
package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Workspace 是一个工作区。
type Workspace struct {
	// ID 是稳定标识（uuid 风格的十六进制）
	ID string `json:"id"`
	// Title 是显示名，默认取目录最后一段
	Title string `json:"title"`
	// Directories 是该工作区的目录（第一个是"主目录"，新会话起始处）
	Directories []string `json:"directories"`
	// SessionIDs 是**显式归属**的会话，按手动顺序
	SessionIDs []string `json:"sessionIds"`
	// CreatedAt / UpdatedAt
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// MainDirectory 返回主目录（没有则空串）。
func (w *Workspace) MainDirectory() string {
	if len(w.Directories) == 0 {
		return ""
	}
	return w.Directories[0]
}

// Has 判断会话是否属于该工作区。
func (w *Workspace) Has(sessionID string) bool {
	for _, id := range w.SessionIDs {
		if id == sessionID {
			return true
		}
	}
	return false
}

// Registry 是工作区注册表。
type Registry struct {
	mu         sync.Mutex
	path       string
	order      []string
	workspaces map[string]*Workspace
	// pinned 是全局置顶集合，最近 pin 的在前
	pinned []string
	// archived 是归档集合，按归档顺序
	archived []string
}

// file 是盘上的结构。
type file struct {
	Version    int                   `json:"version"`
	Order      []string              `json:"order"`
	Workspaces map[string]*Workspace `json:"workspaces"`
	Pinned     []string              `json:"pinned"`
	Archived   []string              `json:"archived"`
}

// Open 打开（或创建）工作区注册表。
func Open(path string) (*Registry, error) {
	r := &Registry{path: path, workspaces: map[string]*Workspace{}}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("workspace: 创建目录失败: %w", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return r, nil
		}
		return nil, fmt.Errorf("workspace: 读取失败: %w", err)
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		// 坏了就备份重建，不能让宿主起不来
		_ = os.Rename(path, path+".bad")
		return r, nil
	}
	r.order = f.Order
	r.pinned = f.Pinned
	r.archived = f.Archived
	if f.Workspaces != nil {
		r.workspaces = f.Workspaces
	}
	return r, nil
}

// Save 落盘（调用方持锁）。
func (r *Registry) Save() error {
	body, err := json.MarshalIndent(file{
		Version:    1,
		Order:      r.order,
		Workspaces: r.workspaces,
		Pinned:     r.pinned,
		Archived:   r.archived,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// List 返回有序的工作区列表。
func (r *Registry) List() []*Workspace {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Workspace, 0, len(r.order))
	for _, id := range r.order {
		if w, ok := r.workspaces[id]; ok {
			out = append(out, w)
		}
	}
	return out
}

// Get 取一个工作区。
func (r *Registry) Get(id string) (*Workspace, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workspaces[id]
	return w, ok
}

// Create 建工作区。title 为空时取目录最后一段（对齐 DSH 的默认命名）。
func (r *Registry) Create(title string, dirs ...string) (*Workspace, error) {
	title = strings.TrimSpace(title)
	if title == "" && len(dirs) > 0 {
		title = filepath.Base(strings.TrimRight(dirs[0], "/"))
	}
	if title == "" {
		title = "工作区"
	}
	w := &Workspace{
		ID:          newID(),
		Title:       title,
		Directories: dirs,
		SessionIDs:  []string{},
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	r.mu.Lock()
	r.workspaces[w.ID] = w
	r.order = append(r.order, w.ID)
	err := r.Save()
	r.mu.Unlock()
	return w, err
}

// Rename 改标题。
func (r *Registry) Rename(id, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("标题不能为空")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workspaces[id]
	if !ok {
		return fmt.Errorf("工作区不存在: %s", id)
	}
	w.Title = title
	w.UpdatedAt = time.Now()
	return r.Save()
}

// Delete 删除注册（**保留目录与会话日志**，对齐 DSH）。
func (r *Registry) Delete(id string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.workspaces[id]; !ok {
		return false, nil
	}
	delete(r.workspaces, id)
	// 从顺序里摘掉
	out := r.order[:0]
	for _, x := range r.order {
		if x != id {
			out = append(out, x)
		}
	}
	r.order = out
	return true, r.Save()
}

// MoveWorkspace 调整工作区顺序：把 id 移到 anchor 之前（anchor 为空则移到最后）。
func (r *Registry) MoveWorkspace(id, anchor string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := -1
	for i, x := range r.order {
		if x == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("工作区不存在: %s", id)
	}
	r.order = append(r.order[:idx], r.order[idx+1:]...)
	pos := len(r.order)
	if anchor != "" {
		for i, x := range r.order {
			if x == anchor {
				pos = i
				break
			}
		}
	}
	r.order = append(r.order[:pos], append([]string{id}, r.order[pos:]...)...)
	return r.Save()
}

// Attach 把会话挂到工作区：**prepend** 到 account 头部。
//
// 若会话已在别的工作区，先摘掉（DSH 会报 WORKSPACE_SESSION_OWNED；
// 这里选择自动迁移，因为移动端"移动会话"就是这个语义）。
func (r *Registry) Attach(workspaceID, sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workspaces[workspaceID]
	if !ok {
		return fmt.Errorf("工作区不存在: %s", workspaceID)
	}
	// 从其它工作区摘掉
	for _, other := range r.workspaces {
		if other.ID == workspaceID {
			continue
		}
		other.SessionIDs = remove(other.SessionIDs, sessionID)
	}
	// 已在本工作区则不重复
	if w.Has(sessionID) {
		w.SessionIDs = remove(w.SessionIDs, sessionID)
	}
	w.SessionIDs = append([]string{sessionID}, w.SessionIDs...)
	w.UpdatedAt = time.Now()
	return r.Save()
}

// Detach 从工作区摘掉会话（幂等）。
func (r *Registry) Detach(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, w := range r.workspaces {
		if w.Has(sessionID) {
			w.SessionIDs = remove(w.SessionIDs, sessionID)
			w.UpdatedAt = time.Now()
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.Save()
}

// InsertSessionBefore 把会话插到 anchor 之前（anchor 为空则追加到末尾）。
func (r *Registry) InsertSessionBefore(workspaceID, sessionID, anchor string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workspaces[workspaceID]
	if !ok {
		return fmt.Errorf("工作区不存在: %s", workspaceID)
	}
	if !w.Has(sessionID) {
		return fmt.Errorf("会话 %s 不属于该工作区", sessionID)
	}
	w.SessionIDs = remove(w.SessionIDs, sessionID)
	pos := len(w.SessionIDs)
	if anchor != "" {
		for i, x := range w.SessionIDs {
			if x == anchor {
				pos = i
				break
			}
		}
	}
	w.SessionIDs = append(w.SessionIDs[:pos], append([]string{sessionID}, w.SessionIDs[pos:]...)...)
	w.UpdatedAt = time.Now()
	return r.Save()
}

// WorkspaceOf 返回会话所属工作区。
func (r *Registry) WorkspaceOf(sessionID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.workspaces {
		if w.Has(sessionID) {
			return w.ID, true
		}
	}
	return "", false
}

// EnsureSession 保证会话归属于某个工作区；不属于任何工作区时挂到第一个（或按 cwd 找一个）。
func (r *Registry) EnsureSession(sessionID, cwd string) (string, error) {
	r.mu.Lock()
	// 已在某个工作区
	for _, w := range r.workspaces {
		if w.Has(sessionID) {
			id := w.ID
			r.mu.Unlock()
			return id, nil
		}
	}
	// 按 cwd 匹配
	if cwd != "" {
		for _, w := range r.workspaces {
			for _, d := range w.Directories {
				if d == cwd {
					id := w.ID
					r.mu.Unlock()
					return id, r.Attach(id, sessionID)
				}
			}
		}
	}
	r.mu.Unlock()

	// 没有匹配：建一个
	w, err := r.Create("", cwd)
	if err != nil {
		return "", err
	}
	return w.ID, r.Attach(w.ID, sessionID)
}

// Pin 置顶（全局，最近 pin 的在前）。归档的会话不能置顶。
func (r *Registry) Pin(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isArchivedLocked(sessionID) {
		return fmt.Errorf("已归档的会话不能置顶")
	}
	if contains(r.pinned, sessionID) {
		return nil
	}
	r.pinned = append([]string{sessionID}, r.pinned...)
	return r.Save()
}

// Unpin 取消置顶（幂等）。
func (r *Registry) Unpin(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !contains(r.pinned, sessionID) {
		return nil
	}
	r.pinned = remove(r.pinned, sessionID)
	return r.Save()
}

// Archive 归档：同一写入里去掉 pin（两者互斥）。
func (r *Registry) Archive(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.isArchivedLocked(sessionID) {
		return nil
	}
	r.archived = append(r.archived, sessionID)
	r.pinned = remove(r.pinned, sessionID)
	return r.Save()
}

// Unarchive 取消归档。
func (r *Registry) Unarchive(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.isArchivedLocked(sessionID) {
		return nil
	}
	r.archived = remove(r.archived, sessionID)
	return r.Save()
}

// ClearArchived 清空归档集合，返回清掉的条数。
func (r *Registry) ClearArchived() (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.archived)
	if n == 0 {
		return 0, nil
	}
	r.archived = nil
	return n, r.Save()
}

// IsArchived 判断是否归档。
func (r *Registry) IsArchived(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isArchivedLocked(sessionID)
}

// isArchivedLocked 内部判断（调用方持锁）。
func (r *Registry) isArchivedLocked(sessionID string) bool {
	return contains(r.archived, sessionID)
}

// Pinned 返回置顶集合（最近在前）。
func (r *Registry) Pinned() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.pinned))
	copy(out, r.pinned)
	return out
}

// Archived 返回归档集合。
func (r *Registry) Archived() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.archived))
	copy(out, r.archived)
	return out
}

// AddDirectory 给工作区加目录。
func (r *Registry) AddDirectory(workspaceID, dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("目录不能为空")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w, ok := r.workspaces[workspaceID]
	if !ok {
		return fmt.Errorf("工作区不存在: %s", workspaceID)
	}
	for _, d := range w.Directories {
		if d == dir {
			return nil
		}
	}
	w.Directories = append(w.Directories, dir)
	w.UpdatedAt = time.Now()
	return r.Save()
}

// Item 是给手机的条目。
//
// ★ 字段名逐条对齐 DSH 的真实响应（用 probe 直接打 DSH 的 /workspaces 取基准得到）：
//
//	{"createdAt":"...","defaultEnvironmentId":"...","directories":["/workspace"],
//	 "git":{"branch":null,"isRepo":false,"root":null},"path":"/workspace",
//	 "sessionIds":[...],"title":"workspace","updatedAt":"...",
//	 "workspaceId":"ws-default-workspace"}
//
// 踩过的坑：**主键是 `workspaceId`，不是 `id`**（和 sessions 用 `sessionId` 同一个坑）。
// 只返回 `id` 时手机拿 200 却一条都关联不上，表现是「设备卡片点进去是空的」。
type Item struct {
	// WorkspaceID 是主键（对齐 DSH）
	WorkspaceID string `json:"workspaceId"`
	// Title 是显示名
	Title string `json:"title"`
	// Path 是主目录
	Path string `json:"path"`
	// Paths 是全部目录（DSH 在 0.4 里用 directories；paths 保留兼容）
	Paths []string `json:"paths"`
	// Directories 是全部目录（DSH 0.4 的字段名，手机优先读它）
	Directories []string `json:"directories"`
	// DefaultEnvironmentID 是默认环境 id（DSH 0.4 结构，手机不依赖其值，但字段要在）
	DefaultEnvironmentID string `json:"defaultEnvironmentId"`
	// Git 是仓库信息（手机可能展示分支；没有就回 isRepo=false 的空壳）
	Git GitInfo `json:"git"`
	// SessionIDs 是显式归属的会话
	SessionIDs []string `json:"sessionIds"`
	// PinnedIDs / ArchivedIDs 置顶与归档集合
	PinnedIDs   []string `json:"pinnedSessionIds"`
	ArchivedIDs []string `json:"archivedSessionIds"`
	CreatedAt   string   `json:"createdAt"`
	UpdatedAt   string   `json:"updatedAt"`
}

// GitInfo 是工作区的仓库信息。
type GitInfo struct {
	Branch any  `json:"branch"`
	IsRepo bool `json:"isRepo"`
	Root   any  `json:"root"`
}

// Items 返回给手机的条目列表（按注册表顺序）。
func (r *Registry) Items() []Item {
	r.mu.Lock()
	defer r.mu.Unlock()
	pinned := append([]string(nil), r.pinned...)
	archived := append([]string(nil), r.archived...)
	out := make([]Item, 0, len(r.order))
	for _, id := range r.order {
		w, ok := r.workspaces[id]
		if !ok {
			continue
		}
		paths := w.Directories
		if paths == nil {
			paths = []string{}
		}
		// 三个 ID 数组必须是 [] 而不是 null：
		// 手机侧会直接 .map()，null 会抛错，表现是「配上了但侧边栏空白」。
		// 实测踩过：手机只调一次 /workspaces 之后就每 5 秒刷 /health，
		// 因为它解析失败了。
		sessionIDs := w.SessionIDs
		if sessionIDs == nil {
			sessionIDs = []string{}
		}
		pinnedIDs := pinned
		if pinnedIDs == nil {
			pinnedIDs = []string{}
		}
		archivedIDs := archived
		if archivedIDs == nil {
			archivedIDs = []string{}
		}
		out = append(out, Item{
			WorkspaceID:          w.ID,
			Git:                  GitInfo{Branch: nil, IsRepo: false, Root: nil},
			Title:                w.Title,
			Path:                 w.MainDirectory(),
			Directories:          paths,
			DefaultEnvironmentID: "env-" + w.ID,
			Paths:                paths,
			SessionIDs:           sessionIDs,
			PinnedIDs:            pinnedIDs,
			ArchivedIDs:          archivedIDs,
			CreatedAt:            w.CreatedAt.Format(time.RFC3339),
			UpdatedAt:            w.UpdatedAt.Format(time.RFC3339),
		})
	}
	return out
}

// newID 生成 16 字节十六进制 id（uuid 风格，够用且短）。
func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func remove(list []string, v string) []string {
	out := make([]string, 0, len(list))
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// MoveSession 把会话移到目标工作区（anchor 非空时插到它前面）。
//
// 与 Attach 的区别：Attach 永远 prepend，MoveSession 允许指定插入位置
// （对齐 DSH 的 insertSessionBefore）。
func (r *Registry) MoveSession(sessionID, workspaceID, anchor string) error {
	if err := r.Attach(workspaceID, sessionID); err != nil {
		return err
	}
	if anchor == "" {
		return nil
	}
	return r.InsertSessionBefore(workspaceID, sessionID, anchor)
}
