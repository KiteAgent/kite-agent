package aihub

// workspace/clear-archived 的契约（App clearArchivedSessions / DSH archive-clean.js）：
// body {confirm:true} → {ok:true, deleted:N}；缺 confirm 回 confirm-required；
// 可选 sessionIds 透传给真删能力；范围只允许归档集合（由 agent 侧保证，这里验证传参）。

import (
	"fmt"
	"testing"

	"kite-agent/internal/backup"
)

type wsAgent struct {
	*testAgent
	archived []string
	cleared  []string
	deleted  int
}

func (a *wsAgent) ClearArchivedSessions(ids []string) (int, error) {
	a.cleared = append([]string{}, ids...)
	return a.deleted, nil
}
func (a *wsAgent) WorkspaceItems() (any, error)                     { return []any{}, nil }
func (a *wsAgent) CreateWorkspace(string, []string) (string, error) { return "w", nil }
func (a *wsAgent) RenameWorkspace(string, string) error             { return nil }
func (a *wsAgent) DeleteWorkspace(string) (bool, error)             { return true, nil }
func (a *wsAgent) MoveWorkspace(string, string) error               { return nil }
func (a *wsAgent) MoveSession(string, string, string) error         { return nil }
func (a *wsAgent) PinSession(string) error                          { return nil }
func (a *wsAgent) UnpinSession(string) error                        { return nil }
func (a *wsAgent) ArchiveSession(string) error                      { return nil }
func (a *wsAgent) UnarchiveSession(string) error                    { return nil }
func (a *wsAgent) ClearArchived() (int, error)                      { return 0, nil }
func (a *wsAgent) AddDirectory(string, string) error                { return nil }
func (a *wsAgent) ListDirectory(string) (any, error)                { return []any{}, nil }
func (a *wsAgent) DirectoryRoots() (any, error)                     { return []any{}, nil }
func (a *wsAgent) CreateDirectory(string, string) (string, error)   { return "", nil }
func (a *wsAgent) ArchivedSessionIDs() []string                     { return a.archived }

func TestClearArchivedRouteContract(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	agent := &wsAgent{testAgent: &testAgent{}, archived: []string{"s1", "s2"}, deleted: 2}
	srv.Agent = agent
	errCode := func(body map[string]any) string {
		e, _ := body["error"].(map[string]any)
		if e == nil {
			return ""
		}
		c, _ := e["code"].(string)
		return c
	}

	// 缺 confirm → 拒绝
	_, body := c.call("POST", "workspace/clear-archived", "", map[string]any{})
	if body["ok"] != false || errCode(body) != "confirm-required" {
		t.Fatalf("缺 confirm 应 confirm-required: %v", body)
	}
	// App 形态：{confirm:true} 无 sessionIds 全清 → 允许（靠删除前自动备份兜底）
	_, body = c.call("POST", "workspace/clear-archived", "", map[string]any{"confirm": true})
	if body["ok"] != true || body["deleted"] != float64(2) {
		t.Fatalf("App 形态 confirm:true 全清应允许: %v", body)
	}
	if len(agent.cleared) != 0 {
		t.Errorf("全清不应带 sessionIds: %v", agent.cleared)
	}
	// 归档 > 5 条也可全清（不再按数量拒绝）
	agent.archived = []string{"a", "b", "c", "d", "e", "f"}
	_, body = c.call("POST", "workspace/clear-archived", "", map[string]any{"confirm": true})
	if body["ok"] != true {
		t.Fatalf("归档>5 时 confirm:true 全清也应允许（有备份）: %v", body)
	}
	// 可选 sessionIds 定向删除
	agent.archived = []string{"s1", "s2"}
	_, body = c.call("POST", "workspace/clear-archived", "", map[string]any{
		"confirm": true, "sessionIds": []any{"s1"},
	})
	if body["ok"] != true {
		t.Fatalf("带 sessionIds 的定向删除应允许: %v", body)
	}
	if len(agent.cleared) != 1 || agent.cleared[0] != "s1" {
		t.Errorf("sessionIds 透传 = %v", agent.cleared)
	}
}

// 备份失败 → 端点回 backup-failed（不谎报删除）。
type backupFailAgent struct {
	*wsAgent
}

func (a *backupFailAgent) ClearArchivedSessions(ids []string) (int, error) {
	return 0, fmt.Errorf("%w: 磁盘只读", backup.ErrBackupFailed)
}

func TestClearArchivedBackupFailed(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	agent := &backupFailAgent{wsAgent: &wsAgent{testAgent: &testAgent{}, archived: []string{"s1"}}}
	srv.Agent = agent
	_, body := c.call("POST", "workspace/clear-archived", "", map[string]any{"confirm": true})
	if e, _ := body["error"].(map[string]any); body["ok"] != false || e["code"] != "backup-failed" {
		t.Fatalf("备份失败应回 backup-failed: %v", body)
	}
}

// session/delete 也要确认位（删除会话文件不可恢复）。
func TestSessionDeleteRequiresConfirm(t *testing.T) {
	srv, _ := newTestServer(t)
	c := newTestClient(t, srv)
	c.pair()
	_, body := c.call("POST", "session/delete", "", map[string]any{"sessionId": "s1"})
	if body["ok"] != false {
		t.Fatalf("缺 confirm 应拒绝: %v", body)
	}
	if e, _ := body["error"].(map[string]any); e["code"] != "confirm-required" {
		t.Errorf("error.code = %v, want confirm-required", e["code"])
	}
	_, body = c.call("POST", "session/delete", "", map[string]any{"sessionId": "s1", "confirm": true})
	if body["ok"] != true {
		t.Fatalf("带 confirm 应通过: %v", body)
	}
}
