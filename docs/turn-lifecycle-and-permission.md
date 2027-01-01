# 回合生命周期与权限切换

> 日期：2026-12-31。用户反馈：「无法切换权限」「输出不是流，会出现这个问题（正在处理 2 分 44 秒）」。

## 问题一：无法切换权限

### 根因：权限不走在 `/session/permissions`

App 里「默认权限预设」那一行的**数据源是 `GET /api/mobile/v1/host-settings`**，
写走 **`POST /api/mobile/v1/host-settings/mutate`** —— 跟 `/session/permissions` 没关系。

DSH 的 `permission` 命名空间长这样（probe 取基准）：

```json
{
  "applies": "live",
  "base": {},
  "fields": [{"key": "defaultPreset", "type": "string"}],
  "ns": "permission",
  "revision": 0,
  "secrets": [],
  "user": {},
  "value": {
    "presets": {
      "danger-full-access": {"name": "danger-full-access"},
      "read-only": {"name": "read-only"},
      "workspace-write": {"name": "workspace-write"}
    }
  }
}
```

顶层还必须有 `hasDocument` / `writable` / `namespaces` / `webProviders`。

实测踩过：只回 `{"ok":true,"settings":{}}` 时 App 找不到 `permission` 命名空间，
「默认权限预设」整行不画 —— 表现为「无法切换权限」（日志里连一次请求都没有）。

### 修复

- `GET /host-settings` 返回完整的 `permission` 命名空间（含三档 `presets`）
- `POST /host-settings/mutate` 接受 `{"ns":"permission","ops":[{"op":"set","path":["defaultPreset"],"value":"read-only"}]}`

实测：

```
=== host-settings ===
"ns": "permission", "value": {"defaultPreset": "workspace-write", "presets": {…三档…}}

=== mutate → read-only ===
{"applied":[{"op":"set","path":["defaultPreset"],"value":"read-only"}],
 "currentValue":"read-only","ok":true}
```

## 问题二：「正在处理，用时 2 分 44 秒」不结束

### 根因：历史回放缺 `turn/start` 与 `turn/end`

App 的 `lib/mobile/completion.js` 判断一轮结束的逻辑：

```js
turn/start        → collect.turns.set(sessionId, { turn, assistant: null })
assistant/message → if (state.turn === turn) state.assistant = event
turn/end          → 只有 state 存在且 assistant 匹配时才记录「这一轮完成了」
                   否则 if (!assistant && kind === 'completed') return;  // ← 当没发生
```

**App 在 `send` 之后才订阅流**（`turn/start` 已经过去了），而我们的历史回放**只发消息**。

结果：`collect.turns.get(sessionId)` 恒为 `undefined` → `turn/end` 被直接 return 掉 →
**手机一直显示「正在处理」**，正文其实早就到了。

### 修复

回放按 user 消息分轮，**补发 `turn/start` 与 `turn/end`**：

- 每轮开头补 `turn/start`
- 每轮末尾补 `turn/end`（条件：这一轮后面还有别的轮，或会话当前没在跑）

顺带修掉一个隐藏 bug：`historyEvent` 里的 `m["turn"].(int)` 断言
—— JSON 解码出来的是 `int64`/`float64`，断言永远失败、`turn` 恒为 1，
导致所有历史消息都算到第一轮，`state.turn === turn` 匹配不上。

### 实测

```
=== 回放序列（两轮） ===
  turn/start         seq=1   turn=1
  user/message       seq=1   turn=1
  assistant/message  seq=2   turn=1
  turn/end           seq=2   turn=1 reason=completed
  turn/start         seq=3   turn=2
  user/message       seq=3   turn=2
  assistant/message  seq=4   turn=2
  turn/end           seq=4   turn=2 reason=completed

  turn/start: 2 个, turn/end: 2 个
  配平: ✅
```

## 诊断小记

`handleGuarded` 的请求日志原来只打 path、不打 query。
排查「流为什么收不到」时 `resumeSeq` / `sessionId` 是关键字段，只打 path 等于把最重要的信息丢了。
现在带 query：`GET /api/mobile/v1/session/stream?sessionId=…&resumeSeq=…`。
