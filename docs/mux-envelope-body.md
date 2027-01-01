# mux 的三个「空 body」根因

> 2026-12-31 第 6 轮。症状：App 点发送后报「需要 content 数组」。

DSH 的 mux 通道上，App 发来的 body 和我们的预期**不一样**，一共三层，逐层剥：

## ① req 帧的 body 在 `frame.body` 字段，不是 `frame.text`

DSH `lib/mobile/mux.js` 的 `startRequest`：

```js
if (frame.body !== undefined && frame.body !== null) {
  req.write(Buffer.from(frame.body, 'utf8'));
}
if (frame.end === true) { req.end(); }
```

而 `body` 帧用 `frame.text`：

```js
case 'body': entry.req.write(Buffer.from(frame.text, 'utf8')); break;
```

我们原来统一读 `frame["text"]`，App 用 `end:true` + `body` 字段 → 读到空。

**诊断日志**：`mux req id=%d end=%v body=%dB`。

## ② attachPipe 在 inline 模式下死锁

`attachPipe` 发生在 `inner.ServeHTTP` 之前，此时 `io.Pipe` 没有 reader；
inline 分支同步 `io.WriteString(pw, pre)` 会永久阻塞 → handler 永远不被调用，
客户端收不到任何帧（表现：日志有 `mux req … body=151B`，但没有 `POST … -> 200`）。

修法：`muxStream` 用队列 + `sync.Cond` + pump 协程顺序写入 pipe。

## ③ mux 里的 body 是 v2 加密信封（最后一层）

日志直接看到：

```
send req: sid="" textLen=0 content=<nil> body={"c":"rmaYhm…","v":2}
```

App 通过 mux 发的 body 是 **E2EE 信封**（`{"c":"…","v":2}`），不是明文 JSON。
我们原先在 `serveMuxStream` 里写死：

```go
req.Header.Set(muxPlainHeader, "1")
req.Header.Del("X-Dsh-Proto")
```

于是 `handleGuarded` 走 `openPlainRequest`（当明文 JSON 解析），`content` 恒空。

修法：按 body 内容判定（`server.go` 的 `looksLikeEnvelope`）：

```go
if s.isMuxInternal(r) {
    if looksLikeEnvelope(raw) {
        res, err = s.OpenRequestNoSig(r, raw)   // 免签 + v2 解密
    } else {
        res, err = s.openPlainRequest(r, raw)   // 明文（自研工具）
    }
}
```

mux 里不再设 `muxPlainHeader`、不再删 `X-Dsh-Proto`。

## 验证

| 场景 | 结果 |
|---|---|
| 明文 JSON 经 mux | `accepted:true`（内联 resp 单帧） |
| v2 加密信封经 mux | `accepted:true`（解密响应） |
| App 实测 | 待验证（本次部署 20:07:28） |
