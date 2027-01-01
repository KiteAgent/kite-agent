# 移动端对齐缺口清单（第 2 轮）

> 日期：2026-12-31。方法仍是「拿 DSH 当基准做字段 diff」，见 `protocol-baseline-diff.md`。

## 本轮修掉的 6 个缺口

### 1. `/session/stats` 形状完全错

| | |
|---|---|
| 症状 | 三种权限切不了、底部状态栏空着 |
| 根因 | 我们返回扁平字段（`turns`/`tokens`/`cwd`），DSH 返回 `{ok, projections:{…}}` |
| 后果 | App 读 `projections.permissions.currentValue`、`projections.tokenUsage` 全拿到 `undefined` |

现在返回的 `projections` 覆盖 26 个键，关键的几个：

```
permissions.currentValue   read-only / workspace-write / danger-full-access
tokenUsage                 {cacheRead, cacheWrite, output, uncachedInput}
contextBreakdown           {messageTokens, systemTokens, toolsTokens}
sessionStats               {turns, steps, ttftMs, llmMs, toolMs, decodeMs, decodeTokens}
modelSelection             {lastUsed, next:{provider, model}}
agentPreset                "standard"（+ agentPresetSelectable: true）
workingDirectory           会话目录
```

### 2. 权限档位用错了名字

DSH 移动端只认三个值：`read-only` / `workspace-write` / `danger-full-access`。
我们内部是 `view` / `workspace` / `full` —— 直接把内部名字回给 App，它认不出当前档。

加了 `perm.Level.DSHValue()` / `perm.FromDSHValue()` 做映射，`Gate` 也补了
`SetLevel` / `CurrentLevel`（并发安全：回合进行中允许切档）。

### 3. `/session/models` 的 `current.provider` 是空串

`Server.ModelProvider` 从来没被赋值。App 按 provider 匹配选中项，拿到空串就
既不高亮当前档、也切不动。

顺带补了 `routable` / `routableProviders` —— App 靠它们判断哪些 provider 可以选。

### 4. 切模型只记 model，不记 provider

`longcat` 与 `longcat2` 提供**同名模型** `LongCat-2.6-Flash-Preview`，只有 model
无法区分端点与密钥。

- `session.Meta` 加 `Provider`
- `SetSessionModel(sessionID, provider, model)`
- `newRunner(sessionID)` 按会话的 `(provider, model)` 选 baseUrl + 环境变量密钥

### 5. 实时流缺 reasoning

`llm.Event` / `agent.Event` 都没有 reasoning 类型，思考内容只能等回合结束才拿到，
实时 SSE 里推不出去。

补齐链路：`client.go` emit `{Kind:"reasoning"}` → `agent` 转发
`{Type:"reasoning"}` → `serve.go` 累积进 `accReasoning` → 随 `assistant/message` 推。

### 6. 模型调用失败时手机侧完全无感

`send` 是异步的，后台失败只写日志，App 侧表现为「消息发出去永远没回复」。

现在失败时推一条 `assistant/message`，内容由 `friendlyModelError` 归类
（API Key / 额度限流 / 端点不存在 / 超时 / 连不上）。

## 本轮新增端点

| 端点 | 用途 | 形状来源 |
|---|---|---|
| `GET/POST /session/permissions` | 三档权限读与切 | DSH `projections.permissions` |
| `GET /session/head` | 会话存在 + 最新 seq | DSH 实测 `{known, ok, seq}` |
| `GET /agent-presets` | 预设名单（只有 standard） | DSH 实测 |
| `GET /session/turn-outline` | 轮次大纲（问 + 答） | DSH 实测 |
| `GET /session/turn-steps` | 主会话单轮步骤首开补拉及分页（已部署，两轮过程真机验收通过，分页仅隔离验证） | DSH 0.5.237 `turn-step-pages.js` |

## 多 provider 配置

`config/config.json` 现在有 3 个 provider（密钥全部走环境变量，不落盘）：

| provider | baseUrl | 密钥变量 | 模型数 |
|---|---|---|---|
| `longcat` | `https://api.longcat.com/openai/v1` | `LONGCAT_API_KEY` | 1 |
| `longcat2` | 同上 | `LONGCAT2_API_KEY` | 1 |
| `csdn` | `https://ai.csdn.net/api/model/v1` | `CSDN_API_KEY` | 19 |

注意：实测 `csdn` 的 key 当前**额度已用尽**（HTTP 429 `Free quota exceeded`），
这是账户问题不是实现问题；失败会以可读文案推给手机。

## 已知限制

- `/session/turn-steps` 不支持子会话地址；[主会话实现与验证](turn-process-parity.md#单轮清单补拉2027-01-01)。
- `/session/delivery` 未实现：需要 `{sessionId, clientMessageId}` 的发送回执。
- `git/*` 一组端点未实现（worktree、forge 等）。
