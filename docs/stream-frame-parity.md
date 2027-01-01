# 流式帧形状对齐（内层事件 / seq 唯一 / 无 padding）

> 2026-12-31 第 7 轮。用户反馈：「依旧无法流」「点进对话会莫名其妙开始转圈」。
> 依据：反编译 App（0.5.272）的 Hermes bundle + DSH 插件源码。

## 一、`data:` 必须是内层事件，不是 `session/event` 外壳

我们原来发：

```json
{"type":"session/event","sessionId":"…","event":{"type":"assistant/chunk","data":{…}}}
```

App 的 `deliverFrame` 按**扁平顶层 type** 分派：

```js
r7 = r3.type; r6 = 'batch';      // 只认 batch
r6 = r3.type; r5 = 'session/heartbeat';  // 心跳直接丢
...
sink(r13)                        // 其余整体交给会话 sink
```

`consumeStreamBaseline` 判定 `type === 'assistant/chunk'`，`reduceFrame` 读
`frame.type / frame.data / frame.seq / frame.time`。**全 101MB bundle 里
`session/event` 字面量只出现 1 次**（设备流的 `deviceTurnRunningSignalOf`）。

后果：`session/event` 外壳 → 未知 type → 增量不渲染。这正是「无法流」。

DSH 侧同构：`stream.js` 写 SSE 时传的是 `event`（内层），
`{type:'session/event', sessionId, event}` 只用于算 SSE 的 `id:`。

## 二、`batch` 里也是内层事件

App 的 `deliverFrame`：`type === 'batch' && Array.isArray(frame.events)` →
逐元素走与单帧完全相同的路径。所以 `events` 里放内层事件。

合帧规则（对齐 `lib/shared/sse-write.js`）：

| 规则 | 值 |
|---|---|
| 只并 `assistant/chunk` | 其余帧先 flush 再直发 |
| 窗口 | `BATCH_WINDOW_MS = 40ms` |
| 上限 | `BATCH_MAX_EVENTS = 8` |

我们原来把**所有**帧都攒进 pending，攒不满 8 条要等到 15s 心跳才 flush ——
`assistant/message` / `turn/end` 被拖住，手机上表现为「一直在处理」。

## 三、每个事件必须有唯一且递增的 `seq`（转圈的根因）

App 的实时门限与去重：

```js
// shouldApplyLiveFrame
if (typeof seq !== 'number') return true;
return seq > receivedSeq;          // 不严格大于就丢

// frameDedupKeys
if (Number.isSafeInteger(seq)) keys.push('seq:' + seq);
```

我们原来回放时把 `turn/start` 复用 **user/message** 的 seq、`turn/end` 复用
**assistant/message** 的 seq：

```
turn/start(3) → user/message(3)  被丢
assistant/message(78) → turn/end(78)  被丢   ← 于是永远不结束 → 转圈
```

修法：

1. `turn/start` / `turn/end` **各自**从统一分配器取号；
2. 序号持久化到 `session.Meta.TurnEvents`（`{turn,start,end}`）；
3. 回放时原样重放这两个号；
4. 老会话没有记录 → `AllocTurnEndSeq` 现场补号（必须大于消息号）并落盘。

实测（新会话）：`turn/start 1 → user 3 → assistant 16 → turn/end 17`，严格递增。

## 四、不补 DSH 的 2048 字节 padding

DSH 补 `: ` + 2048 空格是为了让自家 RN 的 XHR 越过 `onprogress` 阈值。
AI-HUB App 用原生模块 `NativeModules.DSHStream` 解析 SSE，JS 层没有任何
SSE 文本解析，也不看 XHR 进度。每条记录白送 2KB 在长回复下是纯浪费 —— 去掉。

## 五、其它对齐项

| 项 | 做法 |
|---|---|
| `reasoning-delta` | 实时流**不发**（对齐 `stream.js`「推理不出本机」），完整推理随 `assistant/message` 给 |
| 续传 | 支持 `lastSeq=N` 与 `Last-Event-ID: <sessionId>:<seq>`（App 两者都发） |
| `events/stream` | 包成 `{type:'device/event',version:1,payload:…}`；只转发 `turn/start`/`turn/end`/`session/title`/`session/disposed` 的**轻量版**（去掉正文），避免高频 chunk 灌爆设备流 |
| 心跳 | 保留（App 自己会丢），用于传输层 liveness |
