# SSE 与网页控制台全面对齐 DSH

> 日期：2026-12-31。承接 `mobile-parity-gap.md`，主题是「手机 SSE 不显示」与「面板换回 DSH 原版」。

## 一、SSE 不显示的 6 个根因

用户反馈「手机 SSE 还是不显示」。逐项排查后，一共 6 处与 DSH 不一致，**任何一处都足以让 App 静默失败**。

### 1. 缺 `X-Dsh-Proto: 2` 响应头（最关键）

DSH 的原话：

> `X-Dsh-Proto: 2` 只能在头发出去之前声明，写过头再 `setHeader` 是无效的，客户端就永远不知道帧是信封。

App 靠这个头判断「每帧都要走信封解密」。没有它，App 把密文当明文 JSON 解析，全程静默失败。

```go
func StartSSEWithProto(w http.ResponseWriter, proto2 bool) error {
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Content-Encoding", "identity")   // 明确告诉中间层别 gzip
	...
	if proto2 { h.Set("X-Dsh-Proto", "2") }
}
```

### 2. 缺首帧 `: connected`

DSH 写完头第一件事是 `res.write(': connected\n\n')` —— 这是 SSE **注释帧**（不是 data）。缺了它 App 会一直等第一条 data。

### 3. 缺 `id:` 字段

DSH 每帧带 `id: <sessionId>:<seq>`，App 用它做断线续传（`Last-Event-ID`）。

### 4. `turn/start` / `turn/end` 推成了裸帧

App 的入口是 `ctx.on('session/event', (session, event) => …)`，**只认包了 `session/event` 的帧**。

而且 `completion.js` 的 `observeCompletionEvent` 第一张就要求 `typeof event.data.turn === 'number'`。

裸帧 → 整轮被当没发生 → 「发送中…」永远不结束。

```json
{"type":"session/event","sessionId":"…","event":{
  "type":"turn/start","seq":1,"data":{"turn":1}}}
```

### 5. `tool/start` / `tool/end` 名字错了

DSH 认的是 **`tool/call`** 与 **`tool/result`**（不是 start/end）。data 形状也不同：

| 事件 | data |
|---|---|
| `tool/call` | `{turn, step, callId, name, arguments}` |
| `tool/result` | `{turn, step, toolCallId, message:{source:{kind:"tool",callId},content:[{type:"text",text} | {type:"image",mediaType,data,name}]}}` |

`tool/result` 的 callId 取值顺序是 `data.toolCallId ?? message.toolCallId ?? message.source.callId`。

### 6. `assistant/chunk` 的 data 形状错了

DSH 读 `data.chunk`，不是顶层 `text`：

```json
{"type":"session/event","event":{
  "type":"assistant/chunk","seq":4,
  "data":{"turn":1,"chunk":{"type":"reasoning-delta","index":0,"text":"…"}}}}
```

`chunk.type` 认的是 `text-delta` / `reasoning-delta` / `tool-call-delta` / `block-end`。
`reasoning-delta` 的 `index` 必须是数字（`Number.isSafeInteger` 判定），否则整帧被丢。

## 二、对齐后的事件序列（实测）

```
turn/start           seq=1    {turn:1}
request/header       seq=2    {header:{config:{provider,model}}}
user/message         seq=3    {turn, message}
assistant/chunk      seq=4-9  reasoning-delta   ← 实时思考
tool/call            seq=10   {callId, name, arguments}
tool/result          seq=11   {toolCallId, message}
assistant/chunk      seq=12-14 reasoning-delta
assistant/chunk      seq=15-24 text-delta
assistant/message    seq=25   {blocks:[reasoning, tool-call, tool-result, text]}
turn/end             seq=26   {turn, reason:{kind:"completed"}}
```

`turn/end` 的 `reason.kind` 取 `completed` / `interrupted` / `error`，App 据此区分「正常完成」与「被撇下」。

## 三、`/session/messages` 里不该有 `role: tool`

用户反馈「复制工作那部分变成了一次对话，复制出来是工具输出」。

DSH 的真实形状（用 probe 统计 30 条）：

```
role 分布: {assistant: 28, user: 2}
block 分布: {tool-call: 28, text: 14}
```

**没有 `role: "tool"`，也没有 `tool-result` 块**。工具结果只走 `tool/result` **事件**，不进历史消息列表。

我们原来把 `role: tool` 也返回，App 就把它当普通气泡渲染了。已改为 `continue` 跳过。

## 四、网页控制台换回 DSH 原版

### 背景

早前自研过 14 KB vanilla 页（`console-lite.html`），理由记录在 `panel.go`：

> iPhone iOS 15.8 Safari：脚本既不执行也不报错，`#root` 一直为空。

### 真正的根因

那份 4.27 MB 的 bundle **本身没有问题**：

- 没有任何 `export` / `import` 语句（CommonJS 自包含）
- `new Function(bundle)` 能正常解析（无顶层 await/import/export）
- 用到的 `??=`（Safari 15.4+）、顶层 await（15+）iOS 15.8 都支持

问题是它被包在 **`<script type="module">`** 里 —— **内联 module 脚本在 iOS 15.8 Safari 上不执行**，而 module 的错误不进 `window.onerror`，所以静默失败。

### 修复

把内联 module 脚本从 `<head>` 挪到 `</body>` 之前、去掉 `type="module"`，变成**经典脚本**：

```
head 里 script 数: 0
body 里 script 数: 1（经典脚本）
type="module": 无
#root: 有
加载占位: 有（「正在加载控制台…」）
```

自研 lite 页保留在 `/api/relay/panel/console-lite` 作为回退。

### 面板接口对齐

页面用到 62 个 `/api/relay/` 端点，全部非 404。`/api/relay/status` 与 DSH 逐字段对比：

```
共有的: 45 个
仍缺的字段: 无
```

补齐的：`cloudflare` / `cloudflareNamed` / `frp` / `zeroNews`（隧道空壳，`available:false`）
以及 `interactions` / `ipVersionPolicy` / `lastMobileAt` / `quicPilotEnabled` /
`shellChanged` / `firstInstallPendingRestart`。

**为什么不支持也要给空壳**：页面渲染隧道卡片时会读 `cloudflare.running` 这类字段，
`undefined` 直接抛错白屏——不是「少一张卡」而是整页崩。

## 五、实测数据

| 项 | 值 |
|---|---|
| 单元测试 | 138 项通过（10 个包） |
| 二进制 | 12 MB（含 4.27 MB 面板） |
| 内存 RSS | 10.2 MB（目标 ≤20 MB） |
| SSE 响应头 | 含 `X-Dsh-Proto: 2`、`Content-Encoding: identity` |
| `/session/messages` role | 只有 `user` / `assistant` |
| `/api/relay/status` | 45 字段全对齐，0 缺失 |

## 六、方法论

同样是「拿 DSH 当基准」，但这次更狠的一步是：**直接读 DSH 插件的 JS 源码找 App 的消费逻辑**。

因为 App 是闭源的，服务端实现（插件）是唯一能看到的「App 期望什么」的规格说明。
比如 `live-steps.js` 里 `chunk.type === 'reasoning-delta'` 一行，就抵得上十次猜测。
