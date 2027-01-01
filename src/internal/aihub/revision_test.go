package aihub

import (
	"net/url"
	"testing"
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

// TestSessionsRevisionAndConditionalRefresh：/sessions 返回稳定的 revision；
// 带相同 ?rev= 时回 unchanged（不带 items），fresh=1 / archived=1 不走条件刷新。
// 注意：外层信封（ok/revision/generatedAt）由 SealResponse 放到明文外层，App 会把
// 它们合回结果（app.js:785554）；这里直接测 handler 的 payload。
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
