# 聊天链路审查

> 日期：2026-12-31。范围：从「发消息」到「看到回复」的整条路径。

## 已验证正常的环节

| 环节 | 验证方式 | 结果 |
|---|---|---|
| 发消息（异步） | `POST /session/send` → 200 + `accepted` | ✅ |
| 实时事件（合帧） | `frameBatch=1` → `batch` 帧含完整序列 | ✅ |
| 过程折叠 | `turnProcess` 挂在 user 消息上，3 步齐全 | ✅ |
| 步骤详情 | `GET /session/step?kind=tool/think` | ✅ |
| 打断 | 发消息 → `POST /session/stop` → `turn/end reason=interrupted` | ✅ |
| 增量轮询 | `?afterSeq=N` 正确过滤 | ✅ |
| 历史分页 | `?beforeSeq=N` 拉更早的 | ✅ |

打断实测：

```
assistant/chunk    seq=39
tool/call          seq=40
tool/result        seq=41
assistant/message  seq=44
turn/end           seq=45 reason=interrupted   ← App 靠这个收尾
```

## 本轮补的 4 个端点

App 打过、DSH 有、我们原来 404 的：

| 端点 | 用途 | 现在 |
|---|---|---|
| `POST /session/rename` | 重命名会话 | `{ok:true,title}` |
| `POST /session/fork` | **从某条消息分叉**（消息旁那个按钮） | `{ok:true,sessionId:新}` |
| `POST /session/queue/update` | 编辑待发队列 | `{ok:true,items:[]}` |
| `GET /session/artifacts` | 会话产物 | `{ok:true,artifacts:[]}` |

## 本轮修的一个真问题：`limit` 被忽略

```
=== 修复前 ===
?limit=2 → 6 条（全量），hasMore=false
           ↑ App 打开长会话时一次拉几百条，首屏卡死

=== 修复后 ===
?limit=2 → 2 条（seq=[5,6]），hasMore=true
```

`hasMore` 原来恒为 `false`，App 会认为「到底了」不再往上翻 —— 长会话滚不到早期内容。

现在：`hasMore = 被 limit 截断过 || 还有更早的消息没发出去`。

## 仍然缺的（按聊天价值排序）

| 端点 | 用途 | 影响 |
|---|---|---|
| `GET/POST /session/file` | 读文件正文（@ 引用展开后点链接查看） | 中 |
| `GET /session/attachment` | 图片附件下载 | 中 |
| `GET /session/local-image` | 本机图片读取 | 中 |
| `GET /session/search` | 会话内搜索 | 低 |
| `GET /session/changes` | 单轮文件变更集 | 低 |
| `POST /session/delivery` | 发送回执去重 | 低 |
| `GET /session/model-option` | 模型级选项（如推理强度） | 低 |
| `POST /session/side-question` | 侧问（不打断主线的追问） | 低 |

`session/file` 与 `session/attachment` 是聊天里最有用的两个：
App 里点了 `@ 文件` 或者想看工具读过的文件内容时会用。

## 一个观察：`stop` 的语义与 DSH 略有差异

DSH 的 `stop-summary` 是「打断后告诉手机做到了哪」；
我们复用 `Interrupt()` 返回已生成的部分文本，**两个端点都会触发一次打断**。

如果 App 先调 `stop` 再调 `stop-summary`，第二次会拿到空串（因为已经不打断了）。
**结果正确**（用户看到的是「已停止」+ 部分内容），但语义上不够严谨。
