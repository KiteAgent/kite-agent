package main

// 图片落盘为「引用」的端到端测试（2027-01 对齐 DSH 附件库模型）。
//
// 关键口径（DSH history-derive.js:781-820）：
//   - item.images 里有 attachmentId 就**不给 data**（互斥，懒加载靠它）
//   - 宽高必须给（否则手机先占 240 方盒、解码后再改高，列表会跳）
//   - 字节取不到 → 降级成 unavailableImages，不丢整条、不回 500

import (
	"encoding/json"
	"testing"

	"kite-agent/internal/llm"
)

// attRef 造一条引用（attachmentId 用真实 sha256 形状）。
func attRef(id string, w, h int) llm.AttachmentRef {
	return llm.AttachmentRef{AttachmentID: id, MediaType: "image/png", Name: "a.png", Width: w, Height: h, Bytes: 123}
}

// TestProjectUserImagesUseAttachmentRef 是本轮的核心验收：
// **重新 Open 会话**后，user item 带 images，有 attachmentId、无 data、有宽高。
func TestProjectUserImagesUseAttachmentRef(t *testing.T) {
	store, s := newTestStore(t)
	defer s.Close()
	const aid = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := s.Append(llm.Message{
		Role: llm.RoleUser, Content: "能看见吗", Seq: 1,
		Images:      []string{"data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="}, // 只进 wire，不落盘
		Attachments: []llm.AttachmentRef{attRef(aid, 640, 480)},
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	// ★ 重新 Open：模拟重启后从 JSONL 读回。
	reopened, err := store.Open(s.Meta.ID)
	if err != nil {
		t.Fatalf("重新 Open: %v", err)
	}
	defer reopened.Close()
	if len(reopened.Messages) != 1 {
		t.Fatalf("重新 Open 后消息数 = %d", len(reopened.Messages))
	}
	got := reopened.Messages[0]
	if len(got.Attachments) != 1 || got.Attachments[0].AttachmentID != aid {
		t.Fatalf("引用没落盘：%+v", got.Attachments)
	}
	if len(got.Images) != 0 {
		t.Errorf("Images 不该落盘（json:\"-\"）：%v", got.Images)
	}

	items, _ := projectMessages(reopened, 0)
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	item := items[0].(map[string]any)
	images, _ := item["images"].([]any)
	if len(images) != 1 {
		t.Fatalf("user item 应带 1 张图：%v", item)
	}
	img := images[0].(map[string]any)
	if img["attachmentId"] != aid {
		t.Errorf("attachmentId = %v", img["attachmentId"])
	}
	// ★ 互斥：有引用就不给 data。
	if _, leaked := img["data"]; leaked {
		t.Errorf("有 attachmentId 时不应再给 data（懒加载白做了）：%v", img)
	}
	// ★ 宽高必须成对且 > 0。
	w, wok := img["width"].(int)
	h, hok := img["height"].(int)
	if !wok || !hok || w <= 0 || h <= 0 {
		t.Errorf("width/height 必须成对且 > 0：%v", img)
	}
	if _, bad := item["unavailableImages"]; bad {
		t.Errorf("字节还在时不该有 unavailableImages：%v", item)
	}
	t.Logf("投影产出：%s", mustJSON(t, img))
}

// TestProjectImagesUnavailableDegrades 校验引用失效时的降级：
// 不报错、不丢整条、产出 unavailableImages。
func TestProjectImagesUnavailableDegrades(t *testing.T) {
	_, s := newTestStore(t)
	defer s.Close()
	const gone = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const keep = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if err := s.Append(llm.Message{
		Role: llm.RoleUser, Content: "两张图", Seq: 1,
		Attachments: []llm.AttachmentRef{attRef(gone, 100, 200), attRef(keep, 300, 400)},
	}); err != nil {
		t.Fatal(err)
	}
	// available 只认 keep：模拟 gone 的文件已被清理。
	available := func(id string) bool { return id == keep }

	items, _ := projectMessagesWith(available, s, 0)
	item := items[0].(map[string]any)
	images, _ := item["images"].([]any)
	if len(images) != 1 {
		t.Fatalf("只剩一张可读图，实得 %v", item["images"])
	}
	if images[0].(map[string]any)["attachmentId"] != keep {
		t.Errorf("留下的应是 keep：%v", images[0])
	}
	un, _ := item["unavailableImages"].([]any)
	if len(un) != 1 {
		t.Fatalf("失效的图应进 unavailableImages：%v", item)
	}
	entry := un[0].(map[string]any)
	if entry["attachmentId"] != gone {
		t.Errorf("unavailableImages 的 attachmentId 不对：%v", entry)
	}
	if entry["mediaType"] != "image/png" || entry["name"] != "a.png" {
		t.Errorf("unavailableImages 应带 mediaType/name 供重试：%v", entry)
	}
	// 整条消息不能丢
	if item["role"] != "user" || item["text"] != "两张图" {
		t.Errorf("消息本体不该被丢弃：%v", item)
	}
	t.Logf("unavailableImages 产出：%s", mustJSON(t, entry))
}

// TestProjectInlineImagesFallback 校验老数据兜底：没有引用的行仍按内联 data 投影。
//
// 这是 DSH 口径里「无 attachmentId 才给 data」的出口，不能删 —— 老日志里就有
// 直接带字节的块。
func TestProjectInlineImagesFallback(t *testing.T) {
	_, s := newTestStore(t)
	defer s.Close()
	if err := s.Append(llm.Message{
		Role: llm.RoleUser, Content: "老消息", Seq: 1,
		Attachments: []llm.AttachmentRef{},
	}); err != nil {
		t.Fatal(err)
	}
	// 老行没有 Attachments；用内存里的 Images 模拟「历史行里带字节」的兜底。
	s.Messages[0].Images = []string{"data:image/jpeg;base64,AAAA"}
	items, _ := projectMessages(s, 0)
	img := items[0].(map[string]any)["images"].([]any)[0].(map[string]any)
	if _, has := img["attachmentId"]; has {
		t.Errorf("内联兜底不该有 attachmentId：%v", img)
	}
	// ★ 必须是裸 base64（App 自己拼 data: 前缀，塞完整 data URL 会拼成两段）。
	if img["data"] != "AAAA" {
		t.Errorf("data 应为裸 base64，实得 %v", img["data"])
	}
	if img["mediaType"] != "image/jpeg" {
		t.Errorf("mediaType = %v", img["mediaType"])
	}
}

// TestProjectToolImagesNotRegressed 校验 read_image 工具图不回归。
//
// 工具图没有附件引用，走的正是 DSH 的内联出口（与 user 图同一种 shapes）。
// 注意来源：图挂在 **tool 消息**（RoleTool + ToolCallID + ToolImages）上，
// 投影再把它挂回含该 tool-call 的 assistant 条目。
func TestProjectToolImagesNotRegressed(t *testing.T) {
	_, s := newTestStore(t)
	defer s.Close()
	if err := s.Append(llm.Message{Role: llm.RoleUser, Content: "看图", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{
		Role: llm.RoleAssistant, Seq: 2,
		ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "read_image"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{
		Role: llm.RoleTool, ToolCallID: "call_1", Seq: 3, Content: "图已读取",
		ToolImages: []string{"data:image/png;base64,BBBB"},
	}); err != nil {
		t.Fatal(err)
	}
	items, _ := projectMessages(s, 0)
	// 找到带 images 的那条（投影把工具图挂回 assistant 条目）。
	var img map[string]any
	for _, it := range items {
		m := it.(map[string]any)
		if list, ok := m["images"].([]any); ok && len(list) > 0 {
			img = list[0].(map[string]any)
			break
		}
	}
	if img == nil {
		t.Fatalf("工具图没被投影出来：%v", items)
	}
	if img["data"] != "BBBB" || img["mediaType"] != "image/png" {
		t.Errorf("工具图投影变了：%v", img)
	}
	if _, has := img["attachmentId"]; has {
		t.Errorf("工具图（无引用）不该有 attachmentId：%v", img)
	}
}

// TestProjectMessagesWithoutCheckerKeepsRefs 说明便捷入口不做可用性检查。
func TestProjectMessagesWithoutCheckerKeepsRefs(t *testing.T) {
	_, s := newTestStore(t)
	defer s.Close()
	const aid = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	if err := s.Append(llm.Message{
		Role: llm.RoleUser, Content: "图", Seq: 1, Attachments: []llm.AttachmentRef{attRef(aid, 1, 2)},
	}); err != nil {
		t.Fatal(err)
	}
	items, _ := projectMessages(s, 0)
	img := items[0].(map[string]any)["images"].([]any)[0].(map[string]any)
	if img["attachmentId"] != aid {
		t.Errorf("便捷入口应保留引用：%v", img)
	}
	if _, bad := items[0].(map[string]any)["unavailableImages"]; bad {
		t.Error("不做检查时不该有 unavailableImages")
	}
}

// mustJSON 把值折成紧凑 JSON 便于断言日志。
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
