# mux 流式响应 + 权限对比修正

> 日期：2026-12-31。用户反馈：「流还是不行，权限切换也是」。

## 问题一：mux 不支持流式响应（「流不行」的真根因）

### 根因

早期 `serveMuxStream` 的实现是：

```go
rec := newMuxRecorder()
inner.ServeHTTP(rec, req)   // ← 阻塞，直到 handler 返回
ws.send(resp); ws.send(chunk); ws.send(end)
```

对**普通请求**没问题，但 **`/session/stream` 是 SSE，handler 永不返回** ——
结果：App 通过 mux 订阅流时**永远收不到第一帧**。

而 DSH 是边收边发（`lib/mobile/mux.js`）：

```js
res.on('data', (buf) => {
  const text = entry.decoder.write(buf);
  if (text) send({ t: 'chunk', id, text });
});
```

### 修复

引入 `muxStreamWriter`，`Write` 的字节立刻变成 `chunk` 帧：

```go
func (m *muxStreamWriter) Write(b []byte) (int, error) {
	if !m.sent { m.sendRespLocked() }   // 首帧声明 status+headers
	m.ws.send(map[string]any{"t":"chunk","id":m.id,"text":string(b)})
	return len(b), nil
}
```

**关键细节**：
1. 必须实现 `http.Flusher` —— SSE 的 `StartSSE` 会断言 `w.(http.Flusher)`，不实现会直接报错
2. handler 在独立 goroutine 里跑，读完 `done` 通道才 `finish()`（发 `end` 帧）
3. 首帧只发一次（`sent` 标记），之后每个 Write 都是 chunk

### 连带修复：`handleStreamed` 漏了免签判定

mux 走 SSE 时，`handleStreamed`（不是 `handleGuarded`）负责鉴权，
它里面写死了 `OpenRequest`，没有 mux 免签分支。

表现：**mux → SSE 握手成功，但立刻报 `签名三件套不全`**。

修法与 `handleGuarded` 对齐（三分支：明文 / 免签 / 正常）。

### 实测

```
握手: HTTP/1.1 101 Switching Protocols
req → /api/mobile/v1/session/stream?sessionId=…&frameBatch=1
resp.status = 200
chunk 数 = 3
首块: ': connected\n\n'

✅ mux → SSE 流式链路全通
```

## 问题二：权限对比修正

### 两个结构差异

| 字段 | DSH | 我们（改前） | 改后 |
|---|---|---|---|
| `writable` | **布尔 `true`** | 数组 `["permission"]` | ✅ 布尔 `true` |
| `permission.currentValue` | **没有这格** | 多了 `"workspace-write"` | ✅ 已移除 |

**为什么重要**：App 的 `writable` 判定如果是 `if (writable)`，布尔和数组都 truthy；
但如果是 `writable.includes(ns)` 或严格类型判断，数组/布尔的差异就会让它认为「不可写」，
于是**不显示编辑入口** —— 表现为「无法切换权限」。

### 一个认知修正

之前以为「权限切换走 `host-settings/mutate`」，日志显示 App：

```
GET /api/mobile/v1/host-settings        × 14   ← 读
POST /api/mobile/v1/host-settings/mutate × 0    ← 从没写过
```

**App 只读不写**，说明用户点的不是「默认权限预设」那一行（那是全局设置），
而是**会话内的权限**（输入框左边的盾牌图标）。

会话级权限走哪个端点还没确认 —— 已加诊断日志。

## 新增诊断日志

### ① mux req 帧日志（之前完全看不到）

```go
s.log("mux req: %s %s", frame["method"], path)
```

**这是关键盲区**：只记 HTTP 请求时，App 通过 mux 发的所有调用都看不见，
「App 有没有切权限」这个问题根本没法回答。

### ② 已有的诊断

| 日志 | 用途 |
|---|---|
| `stream <sid>: seal=%v keys.down=%v frameBatch=%v` | 加密协商 |
| `[event] <sid> <type> subscribers=N` | 事件投递了几个人 |
| `mux: 客户端已连接 from …` | WS 建立 |
| **`mux req: <METHOD> <path>`** | **mux 通道上的请求（新）** |
| `seal AAD="…" keyPrefix=…` | 信封 AAD |
