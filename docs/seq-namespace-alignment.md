# seq 编号统一（消息 vs 流事件）

> 日期：2026-12-31。这轮的关键突破：**用诊断日志拿到了证据**。

## 先排除的假设：App 没收到流

加了订阅者日志后（`publishSessionEvent` 里打 `subscribers=N`）：

```
09:01:31 [event] … turn/start subscribers=1
09:01:31 [event] … request/header subscribers=1
09:01:31 [event] … user/message subscribers=1
09:01:33 [event] … assistant/chunk subscribers=1
09:01:33 [event] … assistant/message subscribers=1
09:01:33 [event] … turn/end subscribers=1
```

**`subscribers=1`，事件完整投递。** 之前几轮一直怀疑的「App 没连上」被排除。

## 真正的根因：两套 seq 编号

日志里 App 的轮询长这样：

```
GET /session/messages?sessionId=…&afterSeq=17&limit=200
```

而我们的会话**只有 2-4 条消息**。

### 矛盾

| 数据源 | seq 来源 | 实际值 |
|---|---|---|
| 流事件 | `nextSeq()` 从 1 累加 | 跑到 **32** |
| `/session/messages` | `i+1`（消息索引） | **1..6** |

App 从流里拿到 `seq=32`，转手当 `afterSeq` 传给轮询 →
我们按 `seq > 32` 过滤 → **恒为空** → App 永远拿不到新消息，
也就永远不知道这一轮结束了。

### DSH 为什么没这个问题

DSH 的 `seq` 是**会话日志的全局序号**，消息与事件共享同一套。

## 修复：让流事件的 seq 复用消息序号

| 事件 | seq |
|---|---|
| `turn/start` | `len(messages)+1`（即将写入的 user 消息序号） |
| `user/message` | 同上 |
| `assistant/chunk` | `len(messages)`（草稿，本来就可丢） |
| `assistant/message` | `len(messages)`（收尾那条的序号） |
| `turn/end` | `len(messages)` |

实测：

```
=== 流事件 ===
turn/start         seq=1
assistant/chunk    seq=2

=== 消息 ===
lastSeq: 2
  role=user       seq=1
  role=assistant  seq=2

=== 用流的最后 seq 当 afterSeq ===
流里最大 seq = 2
用 afterSeq=2 轮询 → items: 0   ← 自洽
```

## 顺带修的竞态：`running` 标记太晚

`active[sessionID] = true` 原来在异步 goroutine **内部**，而 `session/send` 是立即返回的：

```
1. App POST /session/send → 立刻回 200
2. App 订阅流
3. 我们回放历史 → IsRunning() 还是 false
4. 给最后一轮补发 turn/end
5. App 认为空闲
6. goroutine 这时才置 true
```

新增 `MarkRunning(sessionID)`，在**启动 goroutine 之前**标记。

## 诊断日志本身也是产出

这轮能突破，靠的是**加了 `subscribers=N` 这条日志**。
之前所有日志只能证明「我们发布了事件」，不能证明「有人收到」——
这是排查「客户端收不到」时最容易踩的盲区。
