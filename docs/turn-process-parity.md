# 「工作过程」对齐：turnProcess

> 日期：2026-12-31。用户反馈：「工作过程目前还是没有」。

## 症状

App 里「已完成，用时 N 秒」那条折叠条**展开是空的**。
消息正文、思考内容都能显示，只有「过程」里的步骤清单出不来。

## 根因：缺 `item.turnProcess`

DSH 的 `/session/messages` 里，**user 消息上带一个 `turnProcess` 字段**：

```json
{
  "role": "user",
  "turn": 1,
  "seq": 8432,
  "blocks": [{"type": "text", "text": "…"}],
  "turnProcess": {
    "count": 46,
    "startSeq": 8432,
    "steps": [
      {"callId": "call_88f1…", "kind": "tool", "name": "bash",
       "resultSeq": 8493, "seq": 8489, "state": "ok", "summary": "Check our messages endpoint…"},
      {"index": 0, "kind": "think", "seq": 8490, "summary": "…"}
    ]
  }
}
```

来源是 `lib/mobile/history-derive.js`：

```js
collectSteps(msg.content, e)        // 从 assistant/message 的 content[] 折步骤
  → stepsByTurn.set(turn, list)
…
opener.turnProcess = { count, steps, stepsTruncated?, startSeq? }
```

**App 的已完成行使用 `item.turnProcess.steps`，缺失时还有携带步骤及按轮补拉**。我们以前只在 `blocks` 里给了
`reasoning` / `tool-call`，没有 `turnProcess`，所以折叠条展开是空的。

## 三个坑

### 1. 挂载位置：**user 消息**，不是 assistant

最初实现挂在「该轮最后一条 assistant 消息」上，App 完全不读。

`turnProcess` 挂在 **该轮第一条 `role=user`** 上 ——
这与 App 的布局一致：「已完成，用时 N 秒」就夹在用户气泡与助手回复之间。

### 2. `turn` 字段：保留实际轮号

早期笔记中的 `turn=null` 不是通用规则。当前 user 与同轮 assistant 使用同一个数字轮号；同轮插话不再新建过程行。

### 3. 轮次计算：不能用 `i/2+1`

原来 `turn: i/2 + 1`。过滤掉 `role=tool` 的消息后索引与轮次错位，
assistant 消息会被算到下一轮，导致步骤归错轮。

当前以 `turn/start` 的 seq 边界为准；没有边界时才按 user 行兜底。

## 单轮清单补拉（2027-01-01）

**已部署，主会话两轮场景真机验收通过。** 已确认的是服务端确定性失败路径，不断言每次空行都走它。

- App `app.js:1727466–1727547` 的 `startTurn` 用触发项 id 建过程行，步骤却可来自同轮 opener。不同轮 user 到来与数组结束且不再运行都调用 `flush`（1729142–1729193、1729494–1729499），不会凭空生成步骤。`sameRow` 比较步骤引用及 running（1726811–1726819）。
- `useChatTurnProcess` 只在运行行 id 非空→空时保存一份直播清单，已完成行只在 id 相符且步骤为 nullish 时借用（1778982–1779013、1781192–1781207）。因此携带不是保证；下一条 user 本身也不保证恢复。
- `TurnProcessRow` 首次展开有有效目标但无内联步骤时，同样会置 `hasMore=true` 并取第一页（1838614–1838685、1838420–1838440、937751–937779）。原 stub 即使有 1 步也回 HTTP 200 / `ok:false` / `turn-not-found`，这和运行中展开某一步内容的 `/session/step` 是两件事。
- 对齐 DSH mobile plugin 0.5.237 `turn-step-pages.js:188–221,230–267`：`GET /session/turn-steps?sessionId=…&turn=N[&cursor=…&limit=…]`，limit 默认 24、范围 1..200。返回 `ok, steps, count, hasMore, bytes` 和非空页的 `nextCursor`；游标是最老一步 `[kind,callId或空串,seq或空串,index或空串]` 的 JSON，往前翻不重复游标本身。`bytes` 为页面步骤 JSON 的 JS 字符串长度。空轮 200/空数组，未知轮 404，参数或游标非法 400。
- 运行中只在所属会话活动轮维护摘要，独立于 SSE 连接数量；保持当前 Go live 帧的轮内 index（从 1 起，DSH 从 0 起）。退出时清理，`turn/end` 发布前即可读持久消息。历史在同一份只读快照按轮折 think/tool，先生成完整清单再分页，不经消息页 24 步裁剪，不回填旧元数据。响应不含工具输入输出、模型正文或图片。无独立步骤档案，已压缩掉的正文无法重建，子会话地址不支持，运行中游标不要跨到持久身份继续使用。

在 `src` 执行，全部使用临时目录、回环假模型或内存夹具，不调用真实模型：

```sh
export GOCACHE="$PWD/tmp/gocache" GOMODCACHE="$PWD/tmp/gomodcache" GOPROXY=off GOTELEMETRY=off
go test . ./internal/aihub -run '^TestTurnSteps' -count=1 -v
go test ./internal/aihub -run '^TestTurnStepsConcurrentSnapshot$' -cpu=1,2,4 -count=10
go test -count=1 ./... && go vet ./...
```

`TestTurnStepsLatestFirstOpen` 修前同一隔离 GET 为 0 步、`turn-not-found`，修后 1 步、`index=0`、`seq=18`。另覆盖 26 步分成 24+2、错误游标、空轮与未知轮、同 callId 跨轮、无订阅时实际发布点、旧文件清单和字节不变。并发读写用例通过，但本环境 `CGO_ENABLED=0` 且缺少 C 编译器，不能替代 `-race`。未改会话头或收尾顺序。

### 部署记录（2027-01-01 11:34:19 UTC+8）

- 发布前 `monitor` 11 行、运行中 0，旧进程 6 次开始和 6 次结束。检查过既有备份无到期项、工作区无须回填。`bash scripts/build.sh` 成功，Linux ARM64 静态构建 13,041,824 字节，仅替换 `src/bin/kite-agent`。按授权只重启 `kite-agent.service` 一次，PID 106913 → 111413，active/running、自动重启次数 0，3081 由新进程监听。
- 产物与宿主 `/proc/111413/exe` 的 SHA256 均为 `c047d06ebb9d4923e98661f20d8a42151927ee3c296272d61111fc22e0ca241c`。GET `/api/mobile/v1/health` HTTP 200、ok=true。用现有配对 probe **POST** 只读核验指定已完成的测试轮：`/session/turn-steps` HTTP 200、4 步、无下一页；`/session/step` 4/4 HTTP 200，均终态且有展示字段。未发新消息，未调用真实模型。线上探针不能替代真机 GET 和首开、直播、重试验收。
- 按用户要求**不备份旧二进制**，未动原有备份；部署前后两类备份数均为 3、11。无本次可直接恢复的旧二进制。如需回退，需另获授权并提供已知正常的旧产物或可重建的源码版本，不使用业务数据备份恢复程序。

### 真机验收（2027-01-01 11:40 UTC+8）

用户按顺序反馈 `N/Y/Y/Y/N`，五项均通过：运行中点思考不再提示「这一步的内容取不到」；工具详情与输出可查看；第二轮结束后最后一轮过程仍在；切走重进两轮都能展开；重试不再提示「重试失败」。这是手机界面结果，不是 POST 探针结果；未据此推断实际 GET 补拉路径、响应计数或长轮分页表现。

## 步骤字段（对齐 DSH）

| 字段 | 说明 |
|---|---|
| `kind` | `think` / `tool` |
| `summary` | 人看得懂的一句话（DSH 的 `toolStepSummary` / `reasoningStepSummary`） |
| `seq` | 产生该步骤的事件序号 |
| `callId` | tool 步骤：工具调用 id（App 靠它与结果配对） |
| `name` | tool 步骤：工具名 |
| `state` | tool 步骤：`ok` / `error` |
| `resultSeq` | tool 步骤：结果所在的事件序号（从 `toolResults` 查） |
| `index` | think 步骤：块内序号 |

**顺序很重要**：先算 `toolResults`（提供 `resultSeq`），再折 `turnProcess`。

## 顶层三格

DSH 的 `/session/messages` 顶层有 6 个键，我们原来只有 3 个：

```
DSH : ['hasMore', 'items', 'lastSeq', 'ok', 'oldestSeq', 'toolResults']
我们: ['hasMore', 'items', 'lastSeq', 'ok', 'oldestSeq', 'toolResults']   ← 现在一致
```

`toolResults` 的形状是 `{ "<callId>": {isError, output, seq} }`。
因为**工具消息不作为 item 返回**（会变成对话气泡），这些内容只能从这一格拿。

## 实测结果

```
顶层键  我们: ['hasMore', 'items', 'lastSeq', 'ok', 'oldestSeq', 'toolResults']
顶层键  DSH : ['hasMore', 'items', 'lastSeq', 'ok', 'oldestSeq', 'toolResults']
缺: 无 ✅

★ role=user       turn=None seq=1
     count=2 startSeq=1
       {"callId":"call_2b7b…","kind":"tool","name":"read","resultSeq":3,
        "seq":2,"state":"ok","summary":"/workspace/kite-agent/README.md"}
       {"index":0,"kind":"think","seq":4,"summary":"Summarize in one sentence."}
  role=assistant  turn=1 seq=2
  role=assistant  turn=1 seq=4
```

与 DSH 的步骤字段逐个一致。

## 附带修掉的设备问题

用户同时反馈「解绑了为什么显示还在」：

1. **`Issue()` 无条件 append** → 同一台 iPhone 存了 4 条记录。改成按 `deviceId` **upsert**。
2. **`List()` 不去重** → 读取侧也做 `dedupeByDevice`（保留 `CreatedAt` 最大的），老脏数据自愈。
3. **缺 `kind` 字段** → 面板用 `e.kind === 'revoked'` 判断，只给布尔 `revoked` 时恒为 undefined。
4. **不支持 `?history=1`** → 面板用这个参数拉「历史 · 已解绑」，我们返回了全部设备。
5. **缺顶层 `revokedCount`** → 面板靠它判断「解绑数变没变」来决定是否刷新历史。
