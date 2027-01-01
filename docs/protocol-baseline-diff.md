# 用 DSH 当基准做字段 diff（排查「200 但不渲染」）

> 日期：2026-12-31。方法已验证有效，**比读客户端源码快一个数量级**。

## 问题特征

服务端一切正常：

- HTTP 全 200
- 数据完整（工作区、27 个会话都在）
- 日志无报错、无 404

但客户端**什么都不渲染**（白屏 / 侧边栏空 / 设备卡片点进去空）。

## 为什么服务端看不出问题

因为这类 bug 的根因在**字段名**，而服务端「发得出去」≠「对端认得」。

最坑的是：响应外层会走「`ok`/`revision`/`generatedAt` 留明文、正文进 `env` 信封」的形状，
所以连错误都看不见，客户端也**静默降级**（不报错，只退回轮询 `/health`）。

## 方法：拿 DSH 当基准

**关键洞察**：DSH 自己就在同一台机器上跑着移动 API（端口 `51887`）。它是唯一可信的基准。

### 步骤

1. **拿 DSH 的配对票据**（在其数据目录下的 `relay.json` 里找 `pairingTicket` + `instanceId`；
   具体路径按目标机器的实际部署位置确定）
2. **用自己的 probe 配对它**——这一步同时验证了协议实现与 DSH 兼容
3. **逐字段 diff**

```bash
# 配对 DSH
go run ./cmd/probe -addr http://127.0.0.1:51887 \
  -instance <instanceId> -ticket <pairingTicket> -pair -save /tmp/dsh.json

# 拉基准响应
go run ./cmd/probe -load /tmp/dsh.json -call workspaces
go run ./cmd/probe -load /tmp/dsh.json -call sessions
go run ./cmd/probe -load /tmp/dsh.json -call monitor
```

再写个脚本对比两边 JSON 的**所有键路径**（含嵌套），差集就是答案。

## 实测结果：三个键名全错

| 端点 | 我的实现 | DSH 实际 | 后果 |
| --- | --- | --- | --- |
| `/sessions` 条目主键 | `id` | **`sessionId`** | 关联不上 |
| `/workspaces` 条目主键 | `id` | **`workspaceId`** | 关联不上 |
| `/sessions` 响应外层 | `sessions` | **`items`** | 整列表读不到 |

三处都是同一个模式：**按自己直觉起名，而客户端按 DSH 的名字读**。

## DSH 的真实形状（供后续参照）

### `/sessions`

```json
{
  "emptyConfirmed": false,
  "hasMore": false,
  "includesChildren": true,
  "items": [{
    "sessionId": "session-…",
    "title": "讨论dsh臃肿问题",
    "cwd": "/workspace",
    "updatedAt": 1798688699288,
    "running": true,
    "completed": false,
    "blank": false,
    "lastMessage": {"role":"user","text":"…","at":1798688699288},
    "lastTurn": {"status":"completed","turn":31,"endedAt":…,"readAt":…}
  }]
}
```

注意：**外层是 `items`**，条目主键是 `sessionId`。

### `/workspaces`

```json
{
  "emptyConfirmed": false,
  "items": [{
    "workspaceId": "ws-default-workspace",
    "title": "workspace",
    "path": "/workspace",
    "directories": ["/workspace"],
    "defaultEnvironmentId": "…",
    "git": {"branch":null,"isRepo":false,"root":null},
    "sessionIds": ["session-…"],
    "createdAt": "2026-12-28T13:01:44.941Z",
    "updatedAt": "2026-12-30T13:49:02.126Z"
  }]
}
```

主键是 `workspaceId`（不是 `id`），目录字段是 `directories`（不是 `paths`）。

### `/monitor`

```json
{"items":[{"sessionId":"…","title":"…","workspaceId":"…",
  "running":true,"completed":false,"pendingCard":null,
  "lastTurn":{"status":"completed","turn":31,"endedAt":…,"readAt":…}}]}
```

同样是 `sessionId` 作主键。

### `/health`（**公开**，不需要凭据）

```json
{"ok":true,"service":"dsh-mobile-plugin","instanceId":"…","apiVersion":"1"}
```

## 其他踩过的「App 提前放弃」

按发现顺序，全部属于「App 有前置探测，任一步不满足就静默降级」：

| # | 症状 | 根因 |
| --- | --- | --- |
| 1 | 二维码失效 | 每次重启换票（→ 票据持久化） |
| 2 | 只有 `/health` 无 `/pair` | `/health` 要凭据（应公开） |
| 3 | health 200 仍不配对 | 手机打 `/__lan_pair` 别名 |
| 4 | 配对成功但侧边栏空 | 工作区注册表为空（→ 自动建 + 回填） |
| 5 | 侧边栏空但全 200 | `archivedSessionIds` 是 `null`（→ 空数组） |
| 6 | **设备卡片点进去空** | **`sessionId` / `workspaceId` / `items` 三处键名** |

## 一条判据

> **客户端连不上、白屏、空白，而服务端全 200 时：不要去读服务端代码，去和 DSH 的真实响应做 diff。**

服务端 200 只证明「发出去了」，不证明「对端认得」。
