package workspace

import (
	"path/filepath"
	"testing"
)

// TestCreateDefaultTitle 校验标题默认取目录最后一段。
func TestCreateDefaultTitle(t *testing.T) {
	r, err := Open(filepath.Join(t.TempDir(), "ws.json"))
	if err != nil {
		t.Fatal(err)
	}
	w, err := r.Create("", "/tmp/myproject")
	if err != nil {
		t.Fatal(err)
	}
	if w.Title != "myproject" {
		t.Fatalf("默认标题应为 myproject，实得 %q", w.Title)
	}
	if w.MainDirectory() != "/tmp/myproject" {
		t.Fatalf("主目录不对: %q", w.MainDirectory())
	}
}

// TestAttachPrepends 校验新会话 prepend 到头部。
func TestAttachPrepends(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	w, _ := r.Create("w", "/tmp/w")
	r.Attach(w.ID, "s1")
	r.Attach(w.ID, "s2")
	r.Attach(w.ID, "s3")

	got, _ := r.Get(w.ID)
	want := []string{"s3", "s2", "s1"}
	if len(got.SessionIDs) != 3 {
		t.Fatalf("应有 3 条，实得 %v", got.SessionIDs)
	}
	for i := range want {
		if got.SessionIDs[i] != want[i] {
			t.Fatalf("顺序应为 %v，实得 %v", want, got.SessionIDs)
		}
	}
}

// TestInsertSessionBefore 校验显式重排。
func TestInsertSessionBefore(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	w, _ := r.Create("w", "/tmp/w")
	for _, id := range []string{"s1", "s2", "s3"} {
		r.Attach(w.ID, id)
	}
	// 当前 [s3, s2, s1]；把 s1 插到 s3 前面 → [s1, s3, s2]
	if err := r.InsertSessionBefore(w.ID, "s1", "s3"); err != nil {
		t.Fatal(err)
	}
	got, _ := r.Get(w.ID)
	if got.SessionIDs[0] != "s1" || got.SessionIDs[1] != "s3" {
		t.Fatalf("重排不对: %v", got.SessionIDs)
	}
}

// TestAttachMovesAcrossWorkspaces 校验跨工作区移动会先摘掉旧的。
func TestAttachMovesAcrossWorkspaces(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	a, _ := r.Create("a", "/tmp/a")
	b, _ := r.Create("b", "/tmp/b")
	r.Attach(a.ID, "s1")

	if err := r.Attach(b.ID, "s1"); err != nil {
		t.Fatal(err)
	}
	wa, _ := r.Get(a.ID)
	wb, _ := r.Get(b.ID)
	if wa.Has("s1") {
		t.Fatal("旧工作区应已摘掉 s1")
	}
	if !wb.Has("s1") {
		t.Fatal("新工作区应有 s1")
	}
}

// TestPinIsGlobalAndRecentFirst 校验 pin 是全局的且最近在前。
func TestPinIsGlobalAndRecentFirst(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	r.Pin("s1")
	r.Pin("s2")
	r.Pin("s3")
	got := r.Pinned()
	want := []string{"s3", "s2", "s1"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pin 顺序应为 %v，实得 %v", want, got)
		}
	}
}

// TestPinIdempotent 校验重复 pin 不重排。

// TestPinIdempotentOrder 校验重复 pin 不重排。
//
// DSH 原文："An already pinned id resolves without writing or reordering."
// 所以 [s2, s1] 再 pin("s1") 之后顺序不变。
func TestPinIdempotentOrder(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	r.Pin("s1")
	r.Pin("s2")
	before := r.Pinned()
	r.Pin("s1") // 再次 pin 同一个：应 no-op
	got := r.Pinned()

	if len(got) != 2 {
		t.Fatalf("不应重复记账，实得 %v", got)
	}
	for i := range before {
		if got[i] != before[i] {
			t.Fatalf("重复 pin 不应重排：before %v, after %v", before, got)
		}
	}
}

// TestArchiveDropsPin 校验归档与置顶互斥（同一写入去掉 pin）。
func TestArchiveDropsPin(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	r.Pin("s1")
	if err := r.Archive("s1"); err != nil {
		t.Fatal(err)
	}
	if len(r.Pinned()) != 0 {
		t.Fatalf("归档后应去掉 pin，实得 %v", r.Pinned())
	}
	if !r.IsArchived("s1") {
		t.Fatal("应标记为归档")
	}
}

// TestPinArchivedRejected 校验归档的会话不能置顶。
func TestPinArchivedRejected(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	r.Archive("s1")
	if err := r.Pin("s1"); err == nil {
		t.Fatal("归档的会话应不能置顶")
	}
}

// TestUnarchive 校验取消归档后能重新置顶。
func TestUnarchive(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	r.Archive("s1")
	if err := r.Unarchive("s1"); err != nil {
		t.Fatal(err)
	}
	if r.IsArchived("s1") {
		t.Fatal("应已取消归档")
	}
	if err := r.Pin("s1"); err != nil {
		t.Fatalf("取消归档后应能置顶: %v", err)
	}
}

// TestDeleteKeepsSessions 校验 delete 只删注册（不碰会话日志）。
func TestDeleteKeepsSessions(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	w, _ := r.Create("w", "/tmp/w")
	r.Attach(w.ID, "s1")

	deleted, err := r.Delete(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("应返回 true")
	}
	if _, ok := r.Get(w.ID); ok {
		t.Fatal("工作区应已删除")
	}
	// 会话本身没被碰（这里只验证注册表层面不再记账）
	if _, ok := r.WorkspaceOf("s1"); ok {
		t.Fatal("删除后不应再归属")
	}
}

// TestDeleteUnknownIdempotent 校验删除不存在的工作区是 no-op。
func TestDeleteUnknownIdempotent(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	deleted, err := r.Delete("nope")
	if err != nil {
		t.Fatal(err)
	}
	if deleted {
		t.Fatal("未知 id 应返回 false")
	}
}

// TestPersist 校验落盘与重开。
func TestPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ws.json")
	r, _ := Open(path)
	w, _ := r.Create("持久", "/tmp/p")
	r.Attach(w.ID, "s1")
	r.Pin("s1")
	r.Archive("s2")

	re, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := re.Get(w.ID)
	if !ok || got.Title != "持久" {
		t.Fatalf("标题未持久化: %+v", got)
	}
	if !got.Has("s1") {
		t.Fatal("会话归属未持久化")
	}
	if len(re.Pinned()) != 1 || re.Pinned()[0] != "s1" {
		t.Fatalf("pin 未持久化: %v", re.Pinned())
	}
	if !re.IsArchived("s2") {
		t.Fatal("归档未持久化")
	}
}

// TestEnsureSessionByCwd 校验按 cwd 匹配已有工作区。
func TestEnsureSessionByCwd(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	w, _ := r.Create("proj", "/tmp/proj")

	id, err := r.EnsureSession("s9", "/tmp/proj")
	if err != nil {
		t.Fatal(err)
	}
	if id != w.ID {
		t.Fatalf("应按 cwd 匹配到已有工作区，实得 %s", id)
	}
}

// TestEnsureSessionCreatesNew 校验无匹配时建新工作区。
func TestEnsureSessionCreatesNew(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	id, err := r.EnsureSession("s1", "/tmp/brand-new")
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("应返回新工作区 id")
	}
	if len(r.List()) != 1 {
		t.Fatalf("应新建 1 个工作区，实得 %d", len(r.List()))
	}
}

// TestClearArchived 校验清空归档。
func TestClearArchived(t *testing.T) {
	r, _ := Open(filepath.Join(t.TempDir(), "ws.json"))
	r.Archive("s1")
	r.Archive("s2")
	n, err := r.ClearArchived()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应清 2 条，实得 %d", n)
	}
	if len(r.Archived()) != 0 {
		t.Fatal("归档集合应为空")
	}
}
