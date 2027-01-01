# 步骤详情对齐：`/session/step`

> 日期：2026-12-31。承接 `turn-process-parity.md`。

## 症状

用户截图显示：

```
📄 读取 · /workspace/kite-agent/README.md
   ⚠ 这一步的内容取不到   重试
💭 思考 · Summarize in one sentence.
   ⚠ 这一步的内容取不到   重试
已完成，用时 1 秒
```

**步骤清单能出来了**（上一轮修的 `turnProcess`），但**点开每一步都取不到详情**。

## 根因：端点名是 `/session/step`，不是 `/session/turn-steps`

`turnProcess.steps[]` 只带**摘要与位置**，DSH 的原话：

> 过程清单按轮回填：`steps` 只带摘要与位置，正文要用户点开某一步时再去取。

详情走的是 **`GET /api/mobile/v1/session/step`**（`lib/mobile/session-step.js`）。

我们之前只实现了 `/session/turn-steps`（而且回的是 `turn-not-found` 占位），
**`/session/step` 根本没注册**，落在 `not-implemented` 兜底里 →
App 拿不到详情，显示「这一步的内容取不到」。

## 响应形状（对齐 DSH）

### 工具步骤

```json
{
  "ok": true,
  "step": {
    "kind": "tool",
    "name": "read",
    "state": "ok",
    "argsRaw": "{\"path\":\"/workspace/kite-agent/README.md\",\"limit\":3}",
    "output": "     1\t# kite-agent\n…",
    "diffs": [],
    "truncated": true
  }
}
```

### 思考步骤

```json
{
  "ok": true,
  "step": {"kind": "think", "state": "ok", "text": "…"}
}
```

### 取不到

```json
{"ok": false, "error": {"code": "step-not-found", "message": "这一步的过程已经不在电脑上了"}}
```

**错误码必须是 `step-not-found`**（不是 `turn-not-found`），HTTP 状态 404。

## 参数

| 参数 | 用途 |
|---|---|
| `sessionId` | 必填 |
| `kind` | `tool` / `think` |
| `callId` | tool 步骤必填 |
| `seq` | 产生该步骤的事件序号（think 必填） |
| `index` | think 步骤的块内序号 |
| `resultSeq` | 工具结果的位置（DSH 用它收窄回拉窗口） |

我们没存事件流，所以：
- `think`：按 `seq` 定位消息，取 `Reasoning` 全文
- `tool`：按 `callId` 找 `ToolCalls` 拿 `Arguments`，再找 role=tool 消息拿输出

## 实现要点

`agentAPI.Step(sessionID, kind, callID, seq, index)` 返回 `map[string]any` 或 `nil`：

```go
if kind == "think" {
    if seq > 0 && int(seq) <= len(sess.Messages) {
        if m := sess.Messages[seq-1]; m.Reasoning != "" {
            return map[string]any{"kind":"think","state":"ok","text": …}
        }
    }
    // 兜底：按 index 顺序找第 N 条带思考的消息
}
// tool：先扫 ToolCalls 拿 name + arguments，再扫 role=tool 拿 output
```

单段文本上限 200000 字符（对齐 DSH 的 `DETAIL_MAX_CHARS`）。

## 实测

```
=== tool 步骤详情 ===
HTTP 200
{"ok":true,"step":{
  "argsRaw":"{\"path\":\"/workspace/kite-agent/README.md\",\"limit\":3,\"description\":\"Read first 3 lines of README\"}",
  "kind":"tool","name":"read",
  "output":"     1\t# kite-agent\n     2\t\n     3\t一个运行在 ARM 小盒子上的…",
  "state":"ok"}}

=== think 步骤详情 ===
HTTP 200
{"ok":true,"step":{"kind":"think","state":"ok","text":"\nThree lines: title, blank, description. Summarize."}}
```

## 附带说明

2027-01-01 更正：`/session/turn-steps` 还供首次展开空行补拉，不需要单独存档。
[主会话清单与分页](turn-process-parity.md#单轮清单补拉2027-01-01) 已部署。
该路径不提供单步正文；上文是此前历史实现的验证记录，当前行为以下节为准。

## 运行中详情与重试（2027-01-01）

2027-01-01 11:34:19 UTC+8 部署后，已完成测试轮 4/4 详情通过线上 POST 只读探针。11:40 UTC+8 用户另行确认真机运行中点思考不再报错、工具详情与输出可看、重试不再提示失败。见[部署和真机验收记录](turn-process-parity.md#单轮清单补拉2027-01-01)。

App `app.js:1843915–1843917,1843981–1844001` 依赖非空 text、live 与 state；`1847180–1847234,1847265–1847306,937345–937469` 展开与重试都走 GET `/session/step`，不带 turn。只有运行中的 think 在读成功且状态仍为 running 或缺失时约每秒续读，不能假定工具自动刷新。原来无 seq 的 index 会扫描全会话，第二轮首步可能误取首轮第二条思考，也可能返回 404；历史工具只按 callId 也会串轮。

- 当前无 seq / resultSeq 只认本会话当前直播身份：think 的 index 与现有 Go 帧一致，从 1 起；tool 按 callId。带持久位置的请求只认精确记录，历史 think 的 index 为 0；工具的 seq、resultSeq 都给时须同时匹配，只给其一也要验证同一模型调用与连续工具结果，不能跨轮。重复 callId 的顶层全局补丁不再下发，步骤用各自结果位置。
- 与 DSH 0.5.237 的 `session-step.js:98–170,201–228`、`live-steps.js:515–541` 对照：2027-01-01 后续修复后，think 详情返回该步真实 reasoning 正文（历史取落盘 `Reasoning`，运行中取实时累积），按 UTF-16 字符上限 200000 截断并标 `truncated`；空正文只回空 `text`，不再用占位文案；工具输出的 `privateLog` 脱敏保持不变。工具只投影短描述/定位字段，疑似凭据整段隐藏，不新增正文日志。运行期间每轮至多 32 份工具详情、单份输出至多 16 KiB；结束释放正文，90 秒内仅用本轮实际直播身份→已写入位置重试（最多 64 会话、每轮 256 条），换轮先失效。缺映射、歧义、过期拒绝，不猜前轮。普通文本启发式过滤不能保证识别任意无标记的敏感值。未改变其它流或消息接口既有正文策略。
- 局限：不支持子会话地址；请求本身不带轮号，若新旧轮直播身份相同，只能解释为当前轮。无持久位置且服务重启或超时，须重新取历史步骤。未改会话头、图片或结束事件顺序。

在 `src` 使用 [隔离测试环境](turn-process-parity.md#单轮清单补拉2027-01-01)，`go test . ./internal/aihub -run '^Test(Step|TurnSteps)' -count=1 -v`、`go test -count=1 ./... && go vet ./...`。修前 `TestStepLiveDoesNotReadPreviousTurn` 失败；修后 5 项单步与原 10 项整轮通过，含回环假模型两轮同号、实际发布点查详情和重试、过期与迟到收尾、会话隔离、长度与脱敏；全套测试及 vet 通过。无真实模型或生产会话操作。
