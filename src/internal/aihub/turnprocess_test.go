package aihub

// attachTurnProcess 的回归（口径按 DSH probe 基准：user 行**带** turn，与同轮 assistant
// 同值；turnProcess 只挂每一轮的第一条 user（opener），startSeq = 它自己的 seq；
// 同轮第二条 user 没有 turnProcess）。
//
// DSH 会在下发前把 assistant content 里的 reasoning 块裁掉（wire-cut.js
// cutAssistantBlock），思考只通过 turnProcess.steps 出现。因此这里的 fixture 是：
// think 步由 Messages() 预先折好挂在 opener 上（steps 里已有 think），tools 步由
// attachTurnProcess 从 blocks 里补，合并后按 seq 排序（与 DSH collectSteps 的事件顺序一致）。

import "testing"

func textItem(id, role string, seq int64, turn int64, blocks ...map[string]any) map[string]any {
	bs := make([]any, 0, len(blocks))
	for _, b := range blocks {
		bs = append(bs, b)
	}
	return map[string]any{"id": id, "role": role, "seq": seq, "turn": turn, "blocks": bs}
}

// withThinkSteps 模拟 Messages()：给 opener 挂上本轮的 think 步（seq 为对应 assistant 消息）。
func withThinkSteps(item map[string]any, thinkSeqs ...int64) map[string]any {
	steps := make([]any, 0, len(thinkSeqs))
	for _, s := range thinkSeqs {
		steps = append(steps, map[string]any{"kind": "think", "index": 0, "seq": s, "summary": "想一下"})
	}
	item["turnProcess"] = map[string]any{
		"count": len(steps), "startSeq": item["seq"], "steps": steps,
	}
	return item
}

func TestAttachTurnProcessKeepsUserTurnAndOpenerSteps(t *testing.T) {
	// 一轮里有 3 条 user（第 2/3 条是同轮排队/插话），think 步（seq 5 / 11）已由
	// Messages() 挂在 opener 上，tool 步（seq 5）由这里补；合并后顺序必须是
	// think(5) → tool(5) → think(11)，与 DSH 按 seq 追加的原顺序一致。
	items := []map[string]any{
		withThinkSteps(
			textItem("u1", "user", 2, 1, map[string]any{"type": "text", "text": "问"}),
			5, 11),
		textItem("a1", "assistant", 5, 1,
			map[string]any{"type": "tool-call", "id": "call_1", "callId": "call_1", "name": "read",
				"arguments": `{"path":"/a.go"}`, "argsRaw": `{"path":"/a.go"}`, "state": "ok"}),
		textItem("u2", "user", 8, 1, map[string]any{"type": "text", "text": "插话"}),
		textItem("a2", "assistant", 9, 1, map[string]any{"type": "text", "text": "答"}),
		textItem("u3", "user", 10, 1, map[string]any{"type": "text", "text": "再说"}),
		textItem("a3", "assistant", 11, 1, map[string]any{"type": "text", "text": "再答"}),
	}
	toolResults := []any{map[string]any{"callId": "call_1", "state": "ok", "seq": 6}}
	attachTurnProcess(items, toolResults)

	// user 行保留 turn（与同轮 assistant 同值），不删
	for _, i := range []int{0, 2, 4} {
		if got, _ := toInt64(items[i]["turn"]); got != 1 {
			t.Errorf("user item %d turn = %v, want 1", i, items[i]["turn"])
		}
	}
	// assistant 不挂 turnProcess
	for _, i := range []int{1, 3, 5} {
		if _, ok := items[i]["turnProcess"]; ok {
			t.Errorf("assistant item %d 不应带 turnProcess", i)
		}
	}
	// 只有这一轮的第一条 user（opener）挂 turnProcess，startSeq = 它自己的 seq
	tp := items[0]["turnProcess"].(map[string]any)
	if got, _ := toInt64(tp["startSeq"]); got != 2 {
		t.Errorf("opener.startSeq = %v, want 2", tp["startSeq"])
	}
	if got, _ := toInt64(tp["count"]); got != 3 {
		t.Fatalf("opener.count = %v, want 3", tp["count"])
	}
	steps := tp["steps"].([]any)
	if len(steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(steps))
	}
	// ★ 顺序：think(5) → tool(5) → think(11)。以前「think 全在前、tool 全在后」是错的。
	wantKinds := []string{"think", "tool", "think"}
	wantSeqs := []int64{5, 5, 11}
	for i, st := range steps {
		m := st.(map[string]any)
		if m["kind"] != wantKinds[i] {
			t.Errorf("steps[%d].kind = %v, want %s", i, m["kind"], wantKinds[i])
		}
		if got, _ := toInt64(m["seq"]); got != wantSeqs[i] {
			t.Errorf("steps[%d].seq = %v, want %d", i, m["seq"], wantSeqs[i])
		}
	}
	tool := steps[1].(map[string]any)
	if tool["callId"] != "call_1" || tool["state"] != "ok" || tool["name"] != "read" {
		t.Errorf("tool step = %v", tool)
	}
	if got, _ := toInt64(tool["resultSeq"]); got != 6 {
		t.Errorf("tool.resultSeq = %v, want 6", tool["resultSeq"])
	}
	// think 步没有 state（DSH 的 think step 只有 kind/index/seq/summary）
	if _, ok := steps[0].(map[string]any)["state"]; ok {
		t.Errorf("think step 不应带 state: %v", steps[0])
	}
	// 同轮的第二/三条 user 不挂 turnProcess
	for _, i := range []int{2, 4} {
		if _, ok := items[i]["turnProcess"]; ok {
			t.Errorf("同轮的第 %d 条 user 不应带 turnProcess", i)
		}
	}
}

func TestAttachTurnProcessTwoTurns(t *testing.T) {
	items := []map[string]any{
		withThinkSteps(textItem("u1", "user", 2, 1, map[string]any{"type": "text", "text": "问一"}), 5),
		textItem("a1", "assistant", 5, 1, map[string]any{"type": "text", "text": "答一"}),
		withThinkSteps(textItem("u2", "user", 12, 2, map[string]any{"type": "text", "text": "问二"}), 15),
		textItem("a2", "assistant", 15, 2, map[string]any{"type": "text", "text": "答二"}),
	}
	attachTurnProcess(items, nil)

	if got, _ := toInt64(items[0]["turn"]); got != 1 {
		t.Errorf("u1.turn = %v, want 1", items[0]["turn"])
	}
	if got, _ := toInt64(items[2]["turn"]); got != 2 {
		t.Errorf("u2.turn = %v, want 2", items[2]["turn"])
	}
	for _, i := range []int{0, 2} {
		tp, ok := items[i]["turnProcess"].(map[string]any)
		if !ok {
			t.Fatalf("item %d 缺 turnProcess", i)
		}
		wantSeq, _ := toInt64(items[i]["seq"])
		if got, _ := toInt64(tp["startSeq"]); got != wantSeq {
			t.Errorf("item %d opener.startSeq = %v, want %v", i, tp["startSeq"], items[i]["seq"])
		}
		if got, _ := toInt64(tp["count"]); got != 1 {
			t.Errorf("item %d opener.count = %v, want 1", i, tp["count"])
		}
	}
}

func TestAttachTurnProcessTruncatesInlineSteps(t *testing.T) {
	// 30 个 think 步（已由 Messages() 挂在 opener 上）：下发的 steps 只留最近 24 条，
	// count 仍是 30，stepsTruncated=true（对齐 DSH 的 INLINE_STEP_LIMIT = 24）。
	thinkSeqs := make([]int64, 0, 30)
	for i := 0; i < 30; i++ {
		thinkSeqs = append(thinkSeqs, int64(i+1))
	}
	items := []map[string]any{
		withThinkSteps(textItem("u", "user", 2, 1, map[string]any{"type": "text", "text": "问"}), thinkSeqs...),
		textItem("a", "assistant", 31, 1, map[string]any{"type": "text", "text": "答"}),
	}
	attachTurnProcess(items, nil)
	tp := items[0]["turnProcess"].(map[string]any)
	if got, _ := toInt64(tp["count"]); got != 30 {
		t.Errorf("count = %v, want 30", tp["count"])
	}
	inline := tp["steps"].([]any)
	if len(inline) != 24 {
		t.Fatalf("inline steps = %d, want 24", len(inline))
	}
	if got, _ := toInt64(inline[0].(map[string]any)["seq"]); got != 7 { // 最近 24 条从第 7 步开始
		t.Errorf("inline steps[0].seq = %v, want 7", inline[0])
	}
	if tp["stepsTruncated"] != true {
		t.Errorf("stepsTruncated = %v, want true", tp["stepsTruncated"])
	}
}
