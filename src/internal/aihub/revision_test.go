package aihub

import (
	"encoding/json"
	"net/url"
	"testing"

	"kite-agent/internal/workspace"
)

// TestContentRevisionStableAndChanges：revision 是清单内容的稳定指纹（内容不变 →
// 不变；任一字段变化 → 变化），对齐 DSH shared/list-revision.js 的 stableRevision。
func TestContentRevisionStableAndChanges(t *testing.T) {
	srv, _ := newTestServer(t)
	items := []map[string]any{
		{"sessionId": "s1", "title": "会话一", "updatedAt": int64(1000), "archived": false},
		{"sessionId": "s2", "title": "会话二", "updatedAt": int64(2000), "archived": false},
	}
	r1 := srv.contentRevision(items)
	r2 := srv.contentRevision(items)
	if r1 == "" || r1 != r2 {
		t.Fatalf("内容不变 revision 应相同: %q vs %q", r1, r2)
	}
	// 时间戳漂移但内容不变 → 仍相同（这里不传时间戳字段，等价于 generatedAt 变化）
	if got := srv.contentRevision(items); got != r1 {
		t.Fatalf("稳定指纹变了: %q vs %q", got, r1)
	}
	// 改标题（内容变化）→ revision 变
	changed := []map[string]any{
		{"sessionId": "s1", "title": "改了标题", "updatedAt": int64(1000), "archived": false},
		{"sessionId": "s2", "title": "会话二", "updatedAt": int64(2000), "archived": false},
	}
	if r3 := srv.contentRevision(changed); r3 == r1 {
		t.Errorf("标题变化后 revision 不应相同: %q", r3)
	}
	// 改 updatedAt → 变
	changed2 := []map[string]any{
		{"sessionId": "s1", "title": "会话一", "updatedAt": int64(1001), "archived": false},
		{"sessionId": "s2", "title": "会话二", "updatedAt": int64(2000), "archived": false},
	}
	if r4 := srv.contentRevision(changed2); r4 == r1 {
		t.Errorf("updatedAt 变化后 revision 不应相同: %q", r4)
	}
}

type workspaceRevisionAgent struct {
	*wsAgent
	items []workspace.Item
}

func (a *workspaceRevisionAgent) WorkspaceItems() (any, error) { return a.items, nil }

func TestWorkspacesRevisionConditionalAndEmpty(t *testing.T) {
	srv, _ := newTestServer(t)
	a := &workspaceRevisionAgent{wsAgent: &wsAgent{testAgent: &testAgent{}}, items: []workspace.Item{
		{WorkspaceID: "w1", Path: "/project", Directories: []string{"/project"}, SessionIDs: []string{"s1"}},
		{WorkspaceID: "w2", Path: "/other"},
	}}
	srv.Agent = a
	call := func(q string) map[string]any {
		t.Helper()
		params, err := url.ParseQuery(q)
		if err != nil {
			t.Fatal(err)
		}
		status, payload := srv.handleWorkspaces(&Ctx{Params: params})
		if status != 200 {
			t.Fatalf("status=%d payload=%v", status, payload)
		}
		return payload.(map[string]any)
	}
	full := func(q string, count int) map[string]any {
		t.Helper()
		body := call(q)
		list, ok := body["items"].([]json.RawMessage)
		if !ok || len(list) != count || body["unchanged"] == true || body["emptyConfirmed"] != (count == 0) {
			t.Fatalf("expected full list count=%d: %v", count, body)
		}
		return body
	}
	initial := full("", 2)["revision"].(string)
	if initial == "" || initial == "static" {
		t.Fatalf("invalid revision %q", initial)
	}
	if got := full("", 2)["revision"]; got != initial {
		t.Fatalf("unstable revision %v", got)
	}
	full("rev=static", 2)
	u := call("rev=" + initial)
	if u["unchanged"] != true || u["items"] != nil {
		t.Fatalf("unchanged response: %v", u)
	}
	full("rev="+initial+"&fresh=1", 2)
	a.items = a.items[:1]
	deleted := full("rev="+initial, 1)["revision"].(string)
	if deleted == initial {
		t.Fatal("deletion did not change revision")
	}
	a.items = []workspace.Item{}
	full("rev="+deleted, 0)
	// A nil slice must have the same empty-array wire shape and revision.
	empty := full("", 0)["revision"]
	a.items = nil
	if full("fresh=1", 0)["revision"] != empty {
		t.Fatal("nil and empty list revisions differ")
	}
	a.items = []workspace.Item{{WorkspaceID: "invalid", Git: workspace.GitInfo{Branch: make(chan int)}}}
	status, payload := srv.handleWorkspaces(&Ctx{Params: url.Values{}})
	if status != 500 || payload.(map[string]any)["ok"] != false {
		t.Fatalf("serialization failure must reject the list: status=%d payload=%v", status, payload)
	}
}

func TestWorkspacesRevisionIncludesAllVisibleFieldsAndOrder(t *testing.T) {
	srv, _ := newTestServer(t)
	base := []workspace.Item{
		{WorkspaceID: "w1", Title: "Project", Path: "/project", Paths: []string{"/project"}, Directories: []string{"/project"}, DefaultEnvironmentID: "env1", SessionIDs: []string{}, PinnedIDs: []string{}, ArchivedIDs: []string{}, CreatedAt: "1", UpdatedAt: "2"},
		{WorkspaceID: "w2", Path: "/other"},
	}
	a := &workspaceRevisionAgent{wsAgent: &wsAgent{testAgent: &testAgent{}}, items: base}
	srv.Agent = a
	revision := func() string {
		_, p := srv.handleWorkspaces(&Ctx{Params: url.Values{}})
		return p.(map[string]any)["revision"].(string)
	}
	initial := revision()
	_, payload := srv.handleWorkspaces(&Ctx{Params: url.Values{}})
	wire, err := json.Marshal(payload.(map[string]any)["items"])
	if err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal(base)
	if err != nil || string(wire) != string(expected) {
		t.Fatalf("workspace wire fields changed: got=%s want=%s err=%v", wire, expected, err)
	}
	changes := map[string]func([]workspace.Item){
		"id":          func(x []workspace.Item) { x[0].WorkspaceID = "changed" },
		"title":       func(x []workspace.Item) { x[0].Title = "changed" },
		"path":        func(x []workspace.Item) { x[0].Path = "/changed" },
		"paths":       func(x []workspace.Item) { x[0].Paths = []string{"/changed"} },
		"directories": func(x []workspace.Item) { x[0].Directories = []string{"/changed"} },
		"environment": func(x []workspace.Item) { x[0].DefaultEnvironmentID = "changed" },
		"git":         func(x []workspace.Item) { x[0].Git.Branch = "main" },
		"sessions":    func(x []workspace.Item) { x[0].SessionIDs = []string{"s1"} },
		"pinned":      func(x []workspace.Item) { x[0].PinnedIDs = []string{"s1"} },
		"archived":    func(x []workspace.Item) { x[0].ArchivedIDs = []string{"s1"} },
		"created":     func(x []workspace.Item) { x[0].CreatedAt = "3" },
		"updated":     func(x []workspace.Item) { x[0].UpdatedAt = "3" },
		"order":       func(x []workspace.Item) { x[0], x[1] = x[1], x[0] },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			a.items = append([]workspace.Item(nil), base...)
			change(a.items)
			if revision() == initial {
				t.Fatal("visible change did not change revision")
			}
		})
	}
}

// TestSessionsRevisionAndConditionalRefresh：/sessions 返回稳定的 revision；
// 带相同 ?rev= 时回 unchanged（不带 items），fresh=1 / archived=1 不走条件刷新。
// 注意：外层信封（ok/revision/generatedAt）由 SealResponse 放到明文外层，App 会把
// 它们合回结果；这里直接测 handler 的 payload。
func TestSessionsRevisionAndConditionalRefresh(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.Agent = &testAgent{sessions: []map[string]any{
		{"id": "s1", "title": "示例会话", "turns": 3, "sessionId": "s1", "updatedAt": int64(111), "archived": false},
	}}
	call := func(q string) map[string]any {
		params, _ := url.ParseQuery(q)
		_, payload := srv.handleSessions(&Ctx{Params: params})
		return payload.(map[string]any)
	}
	body := call("")
	rev, _ := body["revision"].(string)
	if rev == "" {
		t.Fatalf("revision 必须存在且非空: %v", body)
	}
	if _, ok := body["items"]; !ok {
		t.Errorf("首屏应带 items: %v", body)
	}
	// 连续请求：revision 稳定相同
	if b2 := call(""); b2["revision"] != rev {
		t.Errorf("两次请求 revision 漂了: %v vs %v", b2["revision"], rev)
	}
	// ?rev= 相同 → unchanged（不带 items）
	u := call("rev=" + rev)
	if u["unchanged"] != true || u["revision"] != rev {
		t.Errorf("相同 rev 应 unchanged: %v", u)
	}
	if _, ok := u["items"]; ok {
		t.Errorf("unchanged 不应带 items: %v", u)
	}
	// 不同 rev → 全量
	u2 := call("rev=deadbeef")
	if u2["unchanged"] == true || u2["items"] == nil {
		t.Errorf("不同 rev 应回全量: %v", u2)
	}
	// fresh=1 不走条件刷新（写后必须拿到真数据）
	f := call("rev=" + rev + "&fresh=1")
	if f["unchanged"] == true || f["items"] == nil {
		t.Errorf("fresh=1 应回全量: %v", f)
	}
	// archived=1 不走条件刷新
	a := call("rev=" + rev + "&archived=1")
	if a["unchanged"] == true || a["items"] == nil {
		t.Errorf("archived=1 应回全量: %v", a)
	}
}
