package aihub

// turnProcess 相关：把一轮里的思考 / 工具调用折成 App 认的步骤清单。
//
// 依据：DSH 的 lib/mobile/history-derive.js
//
//	collectSteps(msg.content, e) → stepsByTurn.set(turn, list)
//	opener.turnProcess = { count, steps, stepsTruncated?, startSeq? }
//
// App 的已完成行优先读内联步骤；没有内联/携带步骤时展开会请求 /session/turn-steps。

import (
	"encoding/json"
	"sort"
	"strings"
)

// attachTurnProcess 给每一轮的「载体消息」补上 turnProcess。
//
// DSH 的 history-derive.js 里：
//
//	collectSteps(msg.content, e)  →  stepsByTurn.set(turn, list)
//	...
//	opener.turnProcess = { count, steps, stepsTruncated?, startSeq? }
//
// 实测踩过：我们只在 blocks 里给了 reasoning / tool-call，**没有 turnProcess**，
// App 拿不到 steps → 折叠条展开是空的（用户反馈「工作过程目前还是没有」）。
//
// 挂载位置对齐 DSH 的 `opener`：该轮**第一条 user 消息**（`startSeq` = 它自己的 seq），
// user 行**保留** turn（与同轮 assistant 同一个值），不删。
func attachTurnProcess(items []map[string]any, toolResults []any) {
	foldTurnProcess(items, toolResults, 24)
}

// 步骤页用 0 保留完整清单，先定位游标再分页，不能从已裁剪的消息反推更早步骤。
func foldTurnProcess(items []map[string]any, toolResults []any, inlineLimit int) {
	type step struct {
		Kind      string
		CallID    string
		Name      string
		Summary   string
		State     string
		Index     int
		Seq       int64
		ResultSeq int64
	}

	// 先看清楚 DSH 把 turnProcess 挂在**哪条消息**上（probe 打 DSH 基准：
	// session-28c0f7bf…，22 条 user 全带 turn，与相邻 assistant 同值）：
	//
	//	role=user       turn=82  seq=13319  ★ turnProcess: count=18 startSeq=13319
	//	role=assistant  turn=82  seq=13320
	//	role=user       turn=82  seq=13355  （同轮排队/插话，**没有** turnProcess）
	//	role=user       turn=83  seq=13408  ★ turnProcess: startSeq=13408
	//
	// 结论：user 行**保留** turn（与同轮 assistant 同一套，App 的 user 分支靠
	// `item.turn === lastUser.turn` 判断「同一轮→不 flush、不同轮→flush+新 opener」）；
	// 同一轮的多条 user 共享这个 turn，只有**这一轮第一条 user（opener）**挂
	// turnProcess，`startSeq` = 它自己的 seq。
	type turnData struct {
		turn     int64
		opener   int // 这一轮第一条 user 在 items 里的下标；-1 表示窗口里没有 opener
		startSeq int64
		steps    []step
	}

	// 先按 toolResults 建 callId → resultSeq 的索引（DSH 的 step 带 resultSeq）。
	//
	// toolResults 是**数组**（见 handleSessionMessages 里的形状说明）：
	//   [{"callId":"…","state":"ok","seq":5}, …]
	resultSeq := map[string]int64{}
	resultState := map[string]string{}
	for _, v := range toolResults {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		callID, _ := m["callId"].(string)
		if callID == "" {
			continue
		}
		if seq, ok := toInt64(m["seq"]); ok && seq > 0 {
			resultSeq[callID] = seq
		}
		if st, _ := m["state"].(string); st != "" {
			resultState[callID] = st
		}
	}
	// 消息 blocks 里的 tool-result 也当结果序号来源（老数据/折叠路径）。
	// 先扫一遍，避免同一 item 里 tool-call 排在 tool-result 之前时漏配。
	blockResult := map[string]int64{}
	for _, it := range items {
		seq, _ := toInt64(it["seq"])
		if seq <= 0 {
			continue
		}
		blocks, _ := it["blocks"].([]any)
		for _, b := range blocks {
			bm, ok := b.(map[string]any)
			if !ok || bm["type"] != "tool-result" {
				continue
			}
			id, _ := bm["id"].(string)
			if id == "" {
				id, _ = bm["callId"].(string)
			}
			if id != "" {
				blockResult[id] = seq
			}
		}
	}

	// 每条 item 的轮号：优先用 item 上的 turn（Messages() 已按 turn/start 的 seq 边界
	// 推出，同轮排队/插话的 user 与 assistant 同值）；老数据没有 turn 时退回
	// 「遇 user 开新一轮」，与 Messages() 的兜底同一口径。
	itemTurn := make([]int64, len(items))
	fallbackTurn := int64(1)
	for idx, it := range items {
		role, _ := it["role"].(string)
		if t, ok := toInt64(it["turn"]); ok && t > 0 {
			itemTurn[idx] = t
			continue
		}
		if role == "user" && idx > 0 {
			fallbackTurn++
		}
		itemTurn[idx] = fallbackTurn
	}

	// 单遍扫描：按轮收步骤 + 记 opener（每轮第一条 user）。
	turns := map[int64]*turnData{}
	order := []int64{}
	for idx, it := range items {
		role, _ := it["role"].(string)
		seq, _ := toInt64(it["seq"])
		t := itemTurn[idx]
		td := turns[t]
		if td == nil {
			td = &turnData{turn: t, opener: -1}
			turns[t] = td
			order = append(order, t)
		}
		if role == "user" {
			if td.opener < 0 {
				td.opener = idx
				td.startSeq = seq
			}
			continue
		}
		if role != "assistant" {
			continue
		}
		// 逐块收步骤：思考步已由 Messages() 直接折进 opener 的 turnProcess（DSH 会在
		// 下发前把 blocks 里的 reasoning 裁掉，思考只出现在 turnProcess.steps），这里
		// 只补 tool 步；原 `case "reasoning"` 已按 DSH 的 cutAssistantBlock 去掉。
		blocks, _ := it["blocks"].([]any)
		for _, b := range blocks {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			switch bm["type"] {
			case "tool-call":
				callID, _ := bm["id"].(string)
				if callID == "" {
					callID, _ = bm["callId"].(string)
				}
				name, _ := bm["name"].(string)
				state, _ := bm["state"].(string)
				if state == "" {
					state = resultState[callID]
				}
				if state == "" {
					// 没有结果块的调用：DSH 的 toolResultState(undefined) = running
					state = "running"
				}
				st := step{
					Kind: "tool", CallID: callID, Name: name,
					Summary: toolStepSummary(name, bm["arguments"]), State: state, Seq: seq,
				}
				if rs, ok := toInt64(bm["resultSeq"]); ok && rs > seq {
					st.ResultSeq = rs
				} else if rs, ok := resultSeq[callID]; ok {
					st.ResultSeq = rs
				} else if rs, ok := blockResult[callID]; ok {
					st.ResultSeq = rs
				}
				td.steps = append(td.steps, st)
			}
		}
	}

	for _, t := range order {
		td := turns[t]
		if td == nil || td.opener < 0 {
			continue
		}
		// 已有（Messages() 折好的 think 步）+ 本轮 blocks 里收的 tool 步，合并后截断。
		all := []any{}
		prevStartSeq := int64(0)
		if prev, ok := items[td.opener]["turnProcess"].(map[string]any); ok {
			if ps, ok := prev["steps"].([]any); ok {
				all = append(all, ps...)
			}
			if s, ok := toInt64(prev["startSeq"]); ok {
				prevStartSeq = s
			}
		}
		for _, st := range td.steps {
			m := map[string]any{"kind": st.Kind, "summary": st.Summary}
			if st.Kind == "tool" {
				if st.CallID != "" {
					m["callId"] = st.CallID
				}
				if st.Name != "" {
					m["name"] = st.Name
				}
				m["state"] = st.State
				if st.ResultSeq > 0 {
					m["resultSeq"] = st.ResultSeq
				}
			} else {
				m["index"] = st.Index
			}
			if st.Seq > 0 {
				m["seq"] = st.Seq
			}
			all = append(all, m)
		}
		if len(all) == 0 {
			continue
		}
		// ★ 合并后必须按 seq 稳定排序。
		//
		// DSH 的 collectSteps 是**按事件（seq）顺序**逐条追加：同一条 assistant 消息里
		// reasoning 块在前、tool-call 在后（如 13320 think → 13320 tool → 13327 tool
		// → 13334 think …，见真实 /session/messages 的 turnProcess）。我们的 think 步
		// 由 Messages() 先收好放在 opener 上、tool 步在这里补，直接 append 会把所有
		// think 顶到最前（顺序错乱：过程面板里「先想 4 次再调工具」）。
		// 同 seq 时保持稳定：think 原本在前，tool 在后，与 DSH 的块顺序一致。
		sort.SliceStable(all, func(i, j int) bool {
			a, _ := all[i].(map[string]any)
			b, _ := all[j].(map[string]any)
			ai, _ := toInt64(a["seq"])
			bj, _ := toInt64(b["seq"])
			return ai < bj
		})
		inline := all
		truncated := false
		if inlineLimit > 0 && len(all) > inlineLimit {
			inline = all[len(all)-inlineLimit:]
			truncated = true
		}
		tp := map[string]any{
			"count": len(all),
			"steps": inline,
		}
		if truncated {
			tp["stepsTruncated"] = true
		}
		if td.startSeq > 0 {
			tp["startSeq"] = td.startSeq
		} else if prevStartSeq > 0 {
			tp["startSeq"] = prevStartSeq
		}
		items[td.opener]["turnProcess"] = tp
	}
}

// reasoningSummary 是思考步骤的摘要（对齐 DSH 的 reasoningStepSummary）。
func reasoningSummary(text string) string {
	t := strings.Join(strings.Fields(text), " ")
	return truncateRunes(t, 80)
}

// toolStepSummary 是工具步骤的摘要。
//
// 对齐 DSH 的 lib/mobile/step-index.js 的 toolStepSummary：
// 按工具名挑一个「人看得懂」的参数当标题。
func toolStepSummary(name string, rawArgs any) string {
	args := map[string]any{}
	switch v := rawArgs.(type) {
	case string:
		if v != "" {
			_ = json.Unmarshal([]byte(v), &args)
		}
	case map[string]any:
		args = v
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := args[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	var summary string
	switch name {
	case "shell", "bash", "pwsh", "terminal_send":
		summary = first("description", "command", "cmd")
	case "read", "write", "edit", "read_image", "str_replace_editor":
		summary = first("file_path", "path", "description")
	case "grep", "glob":
		summary = first("pattern", "query", "path")
	case "web_search":
		summary = first("query", "q")
	default:
		summary = first("description", "path", "file_path", "command", "query")
	}
	if summary == "" {
		return name
	}
	return truncateRunes(strings.Join(strings.Fields(summary), " "), 80)
}
