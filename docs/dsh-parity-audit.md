# 与 DSH 的字段级差异审计

> 日期：2026-12-31。方法：用 `probe` 分别打 DSH 与我们的服务，对每个端点的**全部嵌套键路径**做差集。

## 审计方法

```bash
# 1) 拉双方响应（同一个端点的同形参数）
probe -load /tmp/pair3.json -call <ep> -query "sessionId=<ours>"  > ours.json
probe -load /tmp/dsh.json   -call <ep> -query "sessionId=<dsh>"   > dsh.json

# 2) 把所有键路径（含数组元素的 `[]`）摊平后做差集
paths(o) = 递归收集 "a.b[].c" 形式的路径
miss = paths(dsh) - paths(ours)
```

**为什么比读源码快**：App 是闭源的，服务端字段形状就是它的规格。差集直接给出「缺哪些键」。

## 审计结果（补齐前 → 补齐后）

| 端点 | 补齐前缺 | 补齐后缺 |
|---|---|---|
| `/sessions` | 0 | **0 ✅** |
| `/workspaces` | 0 | **0 ✅** |
| `/monitor` | 1（`items[].pendingCard`） | **0 ✅** |
| `/session/stats` | 18 | **0 ✅** |
| `/session/models` | 25 | 25（见下） |
| `/status` | 89 | 89（见下） |

### `/session/stats` 补的 18 个键

```
projections.contextPressure.{contextWindow,pressureTokens,projectedTokens}
projections.imageLimits.{maxImageBytes,maxMessageImageBytes,maxImageDimension,
                          maxImagePixels,maxImagesPerMessage,mediaTypes}
projections.inbox.{next-step,next-turn}
projections.modelSelection.lastUsed.{provider,model}
projections.turnOutline[].{prompt,response,seq,turn}
```

`contextPressure` 的字段名特别坑：原来用自创的 `used` / `limit`，
App 读 `pressureTokens` / `contextWindow` 全是 undefined，底部状态栏的百分比永远是 0。

### `/session/models` 缺的 25 个

`meta` / `vendors`（各厂商的 SVG 图标）。这是**纯展示**字段：
App 用 `vendors[vendor].icon` 画模型旁边的厂商图标。

我们只有 1 个真实 provider，没有厂商图标资源，**决定不补**（见下）。

### `/status` 缺的 89 个

主要是 `addressConfig` / `agent` / `cloudflare` 细项 / `frp` 细项 / `tailcat` 细项 /
`p2p` 细项 / `selfCheck` 细项。

**核心 45 个键已全对齐**（此前审计确认 0 缺失），这 89 个是各隧道的**子对象细节**，
对应的功能我们明确不做（见 `TODO.md` 的「明确不做」）。

## 新补的 4 个端点

App 打过、DSH 有、我们原来 404 的：

| 端点 | 现在返回 |
|---|---|
| `GET /git/worktree/state` | `{ok:true, capabilities:{available:false,…}, worktree:null}` |
| `GET /subagents` | `{ok:true, entries:[], capabilities:{queue:true}, parentAvailable:true,…}` |
| `GET /voice/speak-capabilities` | `{ok:true, available:false, reason:"…"}` |
| `GET /session/children` | `{ok:true, children:[], sessionId:""}` |

**回空状态而不是 404**：404 会让 App 判定「宿主不支持该能力」并反复重试/报错；
`200 + available:false` 是 DSH 自己的降级口径。

## 一个关键教训：替换没生效时要看实际结果

`turnOutline` 补了两次都不生效，最后发现是**字符串替换的锚点没匹配上**
（代码里是 `"turnOutline":   []any{},`，我替换的是 `"turnOutline":  []any{},` —— 空格数不同）。

**教训**：改完必须**实测字段是否真的出现**，不能只看 build 通过。
`grep` 确认调用点已经接上，比相信脚本输出可靠。
