# WebSocket mux：聊天页的主通道

> 日期：2026-12-31。这是「流」问题的真正根因。

## 用户的原话是线索

> 「那三个问题是流、时间，重点是流啊」

之前我一直在优化 `session/stream`（SSE），方向错了。

## 根因：App 聊天用 `/mux`（WebSocket），不是 SSE

DSH 的 `lib/mobile/mux.js` 文件头原文：

> 对话页长连接（mux）：一条 WebSocket 上的双向多路复用服务（宿主侧）。
> App 握住一条持久 WS，把「发送」「实时事件」及其它文本类请求变成按 id 并行的逻辑流；
> 宿主按 id 转成本地回环 HTTP 打到既有移动 API。
> …… **连不上仍走 HTTPS+SSE**。

**mux 是首选，SSE 只是降级。**

我们原来对 `/api/mobile/v1/mux` 回 **404**，App 于是长期降级到轮询 `session/messages` ——
表现就是：消息隔几秒蹦出来、「正在处理」的计时对不上。

## 帧契约（从 DSH 源码抄的）

客户端 → 宿主：

```json
{"t":"req","id":1,"method":"POST","path":"/api/mobile/v1/session/send","headers":{…},"text":"{…}","end":true}
```

宿主 → 客户端（三段式）：

```json
{"t":"resp","id":1,"status":200,"headers":{…}}   首帧
{"t":"chunk","id":1,"text":"…"}                  正文分片（32 KB）
{"t":"end","id":1}                               收尾（老 App 靠它）
{"t":"err","id":1,"message":"…"}                 失败
```

## 实现要点

### ① 挂载位置：精确路径，不是 `/`

```go
mux.Handle(APIBase+"mux", s.MuxHandler(muxInner(s)))
```

ServeMux 按最长前缀匹配，挂在 `/` 上会被 `APIBase` 前缀先吃掉 —— 实测一直 404。

### ② 中间件必须透传 `Hijacker`

`TrafficMiddleware` 把 `ResponseWriter` 包了一层，如果不实现 `Hijack()`，
`w.(http.Hijacker)` 会失败 → 握手回 500。

```go
func (w *countingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("mux: 底层连接不支持 Hijack")
}
```

### ③ 转发复用 `handleGuarded`

```go
func muxInner(s *Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleGuarded(w, r)
	})
}
```

这样鉴权、E2EE、权限、信封全部沿用，与 DSH「按 id 转成本地回环 HTTP」同构。

### ④ 最小 WebSocket 实现（无第三方依赖）

- 握手：`SHA1(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")` 做 base64
- 读帧：客户端帧必须带掩码，解掩码
- 写帧：服务端帧不掩码
- 只处理文本帧（契约如此）；`ping/pong`、`close` 都处理
- 并发：每个逻辑流一个 goroutine，单连接上限 64（与 DSH 一致）

## 实测

```
=== 非 WS 请求 ===
GET /mux -> 426 {"error":{"code":"upgrade-required"}}

=== WS 握手 + req 帧 ===
握手: HTTP/1.1 101 Switching Protocols
已发 req → /health
收到: {"t":"resp","id":1,"status":200,"headers":{…}}
收到: {"t":"chunk","id":1,"text":"{\"apiVersion\":\"1\",\"instanceId\":\"a64e7b99\",…}"}
收到: {"t":"end","id":1}
```

三段式齐全，与 DSH 协议一致。

## 为什么这解释了「时间不对」

App 在 mux 上发消息时，**发送与事件在同一条连接上按 id 并行**：
`resp` 首帧立刻回来 → App 立刻知道「发出去了」；
后续 `chunk` 持续推 → 计时器按真实事件推进。

降级到轮询时，发送和事件要各自等一个 HTTP 往返（日志里 `monitor?fresh=1` 每 3 秒一次），
「正在处理」的计时自然对不上。

## 签名不匹配：mux 转发的必经之坑

用户实测报「签名不匹配」。原因是：

签名（`X-Dsh-Sig`）绑定了 `canonical = v2 \n METHOD \n PATH \n QUERY \n TS \n NONCE \n sha256(body)`，
其中 PATH/QUERY/BODY 都是 **App → mux 那一跳**的原样字节。

我们在 mux 内部**重新构造**请求（`http.NewRequest(method, path, body)`），只要
query 顺序、body 编码、header 有任何一处不同，`VerifySignature` 必然失败。

DSH 的做法：宿主用 `trustedHeaders` **重新生成**凭据，不转发 App 的签名头。

### 我们的做法：内部免签通道

```go
// mux 转发的请求带上这个头（值是进程内随机密钥）
req.Header.Set(muxBypassHeader, s.muxSecret())

// handleGuarded 里判定
if s.isMuxInternal(r) {
	res, err = s.OpenRequestNoSig(r, raw)   // skipSig=true
} else {
	res, err = s.OpenRequest(r, raw)
}
```

`isMuxInternal` 要求**两个条件同时满足**：

1. 来源是回环地址（`127.0.0.1` / `::1` / `localhost`）
2. 头里的密钥与本次运行的随机密钥一致（常量时间比较）

**为什么需要随机密钥**：光靠「来自 127.0.0.1」不够——本机任何进程都能伪造。

### `skipSig` 跳过的四项

| 检查 | 为什么可以跳 |
|---|---|
| 签名比对 | 签名绑的是 App→mux 那一跳的字节 |
| 三件套完整性 | 同上（mux 帧里可能不带） |
| 时钟偏差 | 跨通道转发时 App 的时钟没有意义 |
| nonce 重放 | WS 连接在握手阶段已鉴权 |

**保留的**：设备凭据鉴权（`authOutcome`）、信封解密（`UpAAD` 用原始 ts/nonce）。

### 一个连带 bug：凭据头被一起过滤

最初我把 `x-dsh-device-credential` / `authorization` 也一起过滤掉了，
结果 `authOutcome` 认不出设备，回 401「缺少或无效的移动凭据」。

**凭据头必须保留** —— 只挡 hop-by-hop 与签名三件套。

## 实测（完整链路）

```
握手: HTTP/1.1 101 Switching Protocols

req → /api/mobile/v1/sessions（带真凭据 + 假签名）
  {"t":"resp","id":13,"status":200,"headers":{"Content-Type":"application/json; charset=utf-8"}}
  {"t":"chunk","id":13,"text":"{\"env\":{\"c\":\"TPmvLgjOADQx85rn3tIuwt4uz4vsS/QCJ5YXVlWQqdum7LZBnZBOTFlVLHgRknZz1jZU1wn2gaCkdwpEk1qtedmI4ZnhkLLkudH+dyqNN2NnnDgKDZ1Hvi3cg9FJkVi44YgZLBJRm5vqdi65gpzzkmtBR6HMPnHcsLCpWbG+9Tnvkg9ZJvDulno…\"}"}
  {"t":"end","id":13}
```

**响应是加密信封**（`{"env":{"c":…}}`），说明内层请求正确走了 E2EE 出口——
App 能用自己的密钥解开。这正是 DSH 的行为。
