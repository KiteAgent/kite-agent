package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kite-agent/internal/backup"
	"kite-agent/internal/session"
	"kite-agent/internal/stats"
	"kite-agent/internal/workspace"
)

// readBackup 解开 tar.gz，返回 manifest 与文件名→内容。
func readBackup(t *testing.T, path string) (backup.Manifest, map[string]string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开备份失败: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	tarReader := tar.NewReader(gz)
	files := map[string]string{}
	for {
		h, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("读 tar 失败: %v", err)
		}
		data, _ := io.ReadAll(tarReader)
		files[h.Name] = string(data)
	}
	var m backup.Manifest
	if err := json.Unmarshal([]byte(files["manifest.json"]), &m); err != nil {
		t.Fatalf("manifest 解析失败: %v (%q)", err, files["manifest.json"])
	}
	return m, files
}

func listBackups(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "sessions-") && strings.HasSuffix(e.Name(), ".tar.gz") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// TestClearArchivedSessionsDeletesFiles：真删归档会话 —— 先备份（manifest + 全部待删
// 文件），再删文件；归档集合清空、工作区注册移出、账本 MarkGone；普通会话不受影响；
// 只允许删归档集合内的。
func TestClearArchivedSessionsDeletesFiles(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewStore(dir + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2", "s3", "s4"} {
		if _, err := store.Create(id, "m", "/tmp"); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := workspace.Open(dir + "/workspaces.json")
	if err != nil {
		t.Fatal(err)
	}
	w, err := ws.Create("默认", "/tmp")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2", "s3"} {
		if err := ws.MoveSession(id, w.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"s1", "s2"} {
		if err := ws.Archive(id); err != nil {
			t.Fatal(err)
		}
	}
	st, err := stats.OpenStore(dir + "/stats.json")
	if err != nil {
		t.Fatal(err)
	}
	st.Record(stats.Event{SessionID: "s1", Usage: stats.Usage{OutputTokens: 5}})
	a := &agentAPI{store: store, ws: ws, stats: st, logFn: func(string, ...any) {}}

	n, err := a.ClearArchivedSessions(nil)
	if err != nil {
		t.Fatalf("ClearArchivedSessions: %v", err)
	}
	if n != 2 {
		t.Fatalf("deleted = %d, want 2", n)
	}
	// ★ 删除前必须生成备份：manifest 含全部待删 id + 文件内容
	backups := listBackups(t, dir+"/backups")
	if len(backups) != 1 {
		t.Fatalf("备份文件数 = %d, want 1 (%v)", len(backups), backups)
	}
	m, files := readBackup(t, backups[0])
	if m.Reason != "clear-archived" || m.Count != 2 || len(m.IDs) != 2 || m.DeletedAt == "" {
		t.Errorf("manifest = %+v", m)
	}
	for _, id := range []string{"s1", "s2"} {
		if _, ok := files[id+".jsonl"]; !ok {
			t.Errorf("备份里缺 %s.jsonl: %v", id, keys(files))
		}
	}
	for _, id := range []string{"s1", "s2"} {
		if _, err := os.Stat(store.Path(id)); !os.IsNotExist(err) {
			t.Errorf("归档会话 %s 的文件还在（应真删）: %v", id, err)
		}
	}
	// 普通会话不受影响
	for _, id := range []string{"s3", "s4"} {
		if _, err := os.Stat(store.Path(id)); err != nil {
			t.Errorf("普通会话 %s 被误删: %v", id, err)
		}
	}
	if got := ws.Archived(); len(got) != 0 {
		t.Errorf("归档集合应清空，实得 %v", got)
	}
	for _, w := range ws.List() {
		for _, v := range w.SessionIDs {
			if v == "s1" || v == "s2" {
				t.Errorf("已删会话仍在工作区注册表: %v", w.SessionIDs)
			}
		}
	}
	gone := false
	for _, se := range st.Sessions(50) {
		if se.ID == "s1" && se.Gone {
			gone = true
		}
	}
	if !gone {
		t.Error("账本应把 s1 标记为 Gone")
	}

	// 批量参数：只允许删归档集合内的（s3 归档；s4 未归档 → 跳过）
	if err := ws.Archive("s3"); err != nil {
		t.Fatal(err)
	}
	n, err = a.ClearArchivedSessions([]string{"s3", "s4"})
	if err != nil {
		t.Fatalf("ClearArchivedSessions(batch): %v", err)
	}
	if n != 1 {
		t.Fatalf("批量 deleted = %d, want 1（只删归档的 s3）", n)
	}
	if _, err := os.Stat(store.Path("s3")); !os.IsNotExist(err) {
		t.Error("s3 应被删除")
	}
	if _, err := os.Stat(store.Path("s4")); err != nil {
		t.Errorf("未归档的 s4 被误删: %v", err)
	}
	if got := listBackups(t, dir+"/backups"); len(got) != 2 {
		t.Errorf("第二次删除应再生成一份备份，实得 %d", len(got))
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestDeleteSessionBackupAndRefusal：单条删除也要先备份；备份失败必须拒绝删除且文件保留。
func TestDeleteSessionBackupAndRefusal(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewStore(dir + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("s1", "m", "/tmp"); err != nil {
		t.Fatal(err)
	}
	a := &agentAPI{store: store, logFn: func(string, ...any) {}}
	if err := a.DeleteSession("s1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	backups := listBackups(t, dir+"/backups")
	if len(backups) != 1 {
		t.Fatalf("单条删除应生成备份，实得 %d", len(backups))
	}
	m, _ := readBackup(t, backups[0])
	if m.Reason != "session-delete" || len(m.IDs) != 1 || m.IDs[0] != "s1" {
		t.Errorf("manifest = %+v", m)
	}

	// 备份失败：backupDir 指向一个普通文件 → 无法建目录 → 必须拒绝删除
	if _, err := store.Create("s2", "m", "/tmp"); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a2 := &agentAPI{store: store, backupDir: blocked, logFn: func(string, ...any) {}}
	err = a2.DeleteSession("s2")
	if !errors.Is(err, backup.ErrBackupFailed) {
		t.Fatalf("备份失败应返回 ErrBackupFailed，实得 %v", err)
	}
	if _, err := os.Stat(store.Path("s2")); err != nil {
		t.Errorf("备份失败时不应删除 s2: %v", err)
	}
}
