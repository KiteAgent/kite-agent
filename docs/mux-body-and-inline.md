# mux 的 body 帧与内联响应

> 日期：2026-12-31。用户反馈：「需要 content 数组」+「仔细看 DSH 代码」。

## 问题一：`session/send` 报「需要 content 数组」

### 根因：只实现了 `req` 帧，漏了 `body` / `bodyEnd`

DSH 的 mux 协议里，一个请求由**三个独立帧**组成（`lib/mobile/mux.js` 的 `onFrame`）：

```js
case 'req':     startRequest(frame); break;
case 'body':    entry.req.write(Buffer.from(frame.text, 'utf8')); break;
case 'bodyEnd': entry.req.end(); break;
case 'cancel':  dropStream(frame.id); break;
case 'ping':    send({ t: 'pong', ... }); break;
```

我们原来只处理 `req`，用 `frame["text"]` 当 body —— 但 App 是**先发 `req`（不带 body），再用 `body` 帧传内容**。
于是 `session/send` 收到空 body，直接报「需要 content 数组」。

### 修复：完全照 DSH 的流式转发

不是一次性收齐再发，而是**边收边喂**：

```
req     → 立即发起上游请求，body 用 io.Pipe
body    → 边收边写进 pipe（不攒）
bodyEnd → 关闭 pipe
```

实现（`internal/aihub/mux.go`）：

```go
pr, pw := io.Pipe()
st.attachPipe(pw)
req, _ := http.NewRequest(method, path, pr)   // body 是流
...
go inner.ServeHTTP(sw, req)
<-done
sw.finish()
```

`muxStream` 增加 `writeBody` / `closeBody`，帧分发里对应调用。

**为什么必须流式而不是收齐**：App 若不发 `bodyEnd`（老版本），一次性收齐的实现会永久卡住。

## 问题二：响应只有流式一种模式

### 根因

DSH 的响应有**两种模式**（`res.on('data')` / `res.on('end')`）：

```js
if (!entry.inlineEligible || declared > INLINE_RESPONSE_MAX_BYTES)
    send({ t: 'resp', id, status, headers });     // 流式：先发头
else
    entry.inlineText = '';                        // 内联：先攒着
...
// end 时：
if (inlineText 且 ≤ 8KB) {
    // 一条 resp 带完整正文，**隐含结束，不再发 end**
    finishStream(id, entry, { t: 'resp', id, status, headers, text });
} else {
    send({ t: 'resp', ... }); send({ t: 'chunk', ... }); finishStream(id, entry, { t: 'end', id });
}
```

我们原来只有流式。新 App（`req` 帧带 `end: true`）期望内联响应 —— 收不到就会一直等。

### 修复

`muxStreamWriter` 加 `inlineEligible`：

| 模式 | 条件 | 发的帧 |
|---|---|---|
| **内联** | `end:true` 且正文 ≤ 8KB | 1 帧：`{t:"resp", status, headers, text}`（**不发 end**） |
| **流式** | 否则（或正文超 8KB 自动降级） | `resp` + `chunk×N` + `end` |

### 实测

```
内联模式(end:true):  1 帧 -> [('resp', 162)]
流式模式(end:false): 3 帧 -> [('resp', 0), ('chunk', 158), ('end', 0)]
```

两种都正确。

### 解密验证

用请求时的 `ts`/`nonce` 解响应信封，确认业务成功：

```
✅ 解密成功: {"accepted":true,"handledAs":"prompt","mode":"queue","ok":true,"text":""}
```

## 还有哪些 DSH 机制没实现

逐条比对 `lib/mobile/mux.js` 后：

| DSH 机制 | 常量 | 我们的状态 |
|---|---|---|
| 单帧上限 | `MAX_MESSAGE_BYTES = 8 MiB` | ✅ 有 |
| 并行流上限 | `MAX_STREAMS_PER_CONNECTION = 64` | ✅ 有 |
| 内联响应阈值 | `INLINE_RESPONSE_MAX_BYTES = 8 KiB` | ✅ **本轮补上** |
| **背压（paused/drain）** | `SEND_HIGH_WATER_BYTES = 4 MiB`、`SEND_LOW_WATER_BYTES = 1 MiB` | ❌ **没有** |
| **上游 header 超时** | `UPSTREAM_HEADER_TIMEOUT_MS = 30s` | ❌ **没有** |
| 单连接上限 | `MAX_CONNECTIONS = 32` | ❌ 没有（影响小） |
| 吊销时优雅关闭 | `gracefulId` | ❌ 没有（影响小） |

### 背压为什么重要

DSH 的注释：

> `ws.bufferedAmount > SEND_HIGH_WATER_BYTES` 时 `res.pause()`，
> 降到 `SEND_LOW_WATER_BYTES` 再 `scheduleResume`

没有这个机制时，如果**客户端读得慢**（手机切后台、网络抖动），
服务端的 `chunk` 会在 Go 的 socket 缓冲里堆积，最坏情况把内存吃光。
短会话看不出来，长会话 + 大输出才暴露。

Go 侧对应做法：给 `net.Conn` 设 `SetWriteDeadline`，
或者用一个有界缓冲 + 条件变量（`wsConn` 已经加了写锁 `wmu`，可以在此基础上做水位）。

### header 超时为什么重要

上游（我们的 `handleGuarded`）如果因为某个 bug 永不返回，
DSH 会在 30s 后 `dropStream` 并给客户端发 `err`；
我们没有这个超时，客户端会一直挂着。

## 权限问题仍未定位

用户反馈「权限切换不行」，但：

- 日志里 **没有 `mux req`**（说明 App 没走 mux）
- 也**没有 `host-settings` / `host-settings/mutate`** 的请求
- 只有 `health` / `sessions` / `monitor` / `messages` 这类轮询

说明**用户点权限时 App 没有发出任何请求** —— UI 层面就没触发。

下一步靠新加的 `mux req:` 日志（如果 App 走 mux）和完整请求日志来定位。
