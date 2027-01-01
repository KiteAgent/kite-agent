# 合帧、增量轮询与权限对齐

> 日期：2026-12-31。用户反馈：「输出不是流」「时间记时不正确」「无法切换权限」。

## 问题一：输出不是流 / 计时不正确

### 根因 A：`frameBatch=1` 完全没实现

实测日志里 App 订阅流带的就是它：

```
GET /api/mobile/v1/session/stream?sessionId=…&frameBatch=1
```

DSH 在这个模式下把攒下的事件合成**一帧**（`lib/shared/sse-write.js` 的 `flushFrameBatch`）：

```js
const events = state.items.splice(0);
return writeSse(res, { type: 'batch', events }, { ...options, batch: false });
```

我们原来完全忽略这个参数、一条事件一帧。App 侧的合帧解析器等不到 `batch` 帧 →
「正在处理」的计时器收不到收尾信号，转个不停。

**修复**：`frameBatch=1` 时攒批（≥8 条或遇到控制帧时 flush），发 `{type:"batch", events:[…]}`。

实测：

```
session/queue
session/heartbeat
batch: 6 个事件 -> ['turn/start','request/header','user/message',
                    'assistant/chunk','assistant/message','turn/end']
session/heartbeat

turn/start=1 turn/end=1 ✅ 配平
```

### 根因 B：`afterSeq` 完全没实现

App **明确在用**增量轮询：

```
GET /api/mobile/v1/session/messages?sessionId=…&afterSeq=4&limit=200
```

原来我们忽略 `afterSeq` / `beforeSeq`，每次都回全量 ——
App 拿到的永远是同一批，无法判断「有没有新东西」。

**修复**：按 `seq > afterSeq`（或 `< beforeSeq`）过滤。

实测：全量 2 条，`?afterSeq=2` → 0 条 ✅

### 根因 C：`running` 硬编码 false

`ListSessions` 里 `"running": false` 是写死的。
App 判断「是否还在处理」时，`monitor.running` 是信号源之一。改成 `a.IsRunning(sess.Meta.ID)`。

## 问题二：无法切换权限

### 数据源搞错了

App 里「默认权限预设」走的是 **`GET /api/mobile/v1/host-settings`**，
写走 **`POST /host-settings/mutate`** —— 跟 `/session/permissions` 没关系。

### 响应缺 `permission` 命名空间

原来只回 `{"ok":true,"settings":{}}`，App 找不到 `permission` 命名空间，
「默认权限预设」整行不画。

### `value` 里多了 `defaultPreset`

对齐 DSH 后发现唯一差异：

```json
// DSH
"value": {"presets": {…三档…}}

// 我们（错的）
"value": {"defaultPreset": "workspace-write", "presets": {…三档…}}
```

DSH 的 `defaultPreset` 是 **volatile 字段**（`settings.describe` 下发时只投影 volatile），
实测它回的 `value` 只有 `presets`。App 的 `mapPointerTarget` 按 `fields[].key` + `value`
构造编辑指针，value 里多出来的键会让它把「当前值」也算成可编辑项，选择器状态就乱了。

**修复**：`value` 只放 `presets`；当前档位单独给一格 `currentValue`。

## 三个问题的共同教训

这三个都是**「服务端 200 但字段/协议没对上」**：

| 问题 | 表面现象 | 实际根因 |
|---|---|---|
| 输出不是流 | 消息能显示 | 缺 `batch` 帧格式 |
| 计时不正确 | 一直「正在处理」 | `turn/end` 没被认 + `afterSeq` 失效 |
| 无法切换权限 | 选择器不出现 | 端点不是 `/session/permissions` |

**判断依据**：App 闭源，但**插件源码就是它的规格说明书**；
再叠加 `probe` 打 DSH 取真实响应做字段 diff，比读服务端代码快一个数量级。
