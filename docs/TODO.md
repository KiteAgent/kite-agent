# kite-agent TODO

> 最后更新：2026-12-31（第 7 轮）。状态标记：`[x]` 完成、`[~]` 部分、`[ ]` 未做。
> 优先级：**P0** 阻塞可用 / **P1** 显著影响体验 / **P2** 锦上添花。

## 一、本轮已完成

- [x] **会话标题**：首轮自动生成，之后每 6 轮刷新（跟随话题演进）
- [x] **对话删除**：单条 / 批量，带确认，不依赖 API key
- [x] **外部插件接口**：MCP stdio 协议，不重新编译即可加工具
- [x] 三档权限 + 审批 + fail closed
- [x] 模型 / provider 切换
- [x] 子代理（并行 + 深度限制）
- [x] 任务清单（todo_write / todo_read）
- [x] 上下文压缩（发送侧）
- [x] 模式注入系统提示
- [x] **会话搜索**：标题与内容检索，支持归档过滤（DSH: `session-search-sqlite`）
- [x] **会话归档**：默认隐藏、`-all` 可见、可取消（DSH: `workspace/archive-session`）
- [x] **压缩摘要落盘**：重启后直接复用，不再重复压缩
- [x] **上下文预算**：进度条 + 剩余量 + 累计用量 + 缓存命中率
- [x] **压缩阈值 90%**：对齐 DSH 的 `thresholdRatio=0.9` + `headroomTokens=32768`
- [x] **LLM 自动重试**：指数退避 + 抖动 + Retry-After，对齐 DSH `dsh-llm` 默认策略
- [x] **会话 fork / 分支**：从任意消息点分叉，血缘可持久化

## 一·五、本轮（2026-12-31）

- [x] **手机配对打通**：`dshpair://` scheme + 6 位配对码 + `__lan_pair` 别名 + 票据持久化
- [x] **公网 IPv6 直连**：监听 `[::]` 双栈，绕开挂掉的 MEFrp 隧道
- [x] **工作区自动生成 + 会话回填**（27 个会话归入默认工作区）
- [x] **`localOnly` 安全约束**：`/api/relay/*` 只允许本机/局域网
- [x] **`connection-info` / `monitor` / `tunnel` / `p2p/rendezvous` / `stats/overview`**
- [x] **流式事件 + 事件总线**（`session/stream`、`events/stream`）
- [x] **`/` 斜杠命令**（命令目录 + 派发）
- [x] **`@` 文件引用**（候选搜索 + 发送时展开）
- [x] **照片/附件输入**（多模态 content parts）
- [x] **用 DSH 当基准做字段 diff**（见 `protocol-baseline-diff.md`）

## 一·六、本轮（2026-12-31 第 3 轮）

- [x] **`/session/stats` 改成 DSH 的 `projections` 形状**（26 键）：权限、状态栏、token 用量都靠它
- [x] **三档权限**：`read-only` / `workspace-write` / `danger-full-access` + `GET/POST /session/permissions`
- [x] **多 provider**：`longcat` / `longcat2` / `csdn`（21 个模型），会话级记 `(provider, model)`
- [x] **SSE 六处对齐**：`X-Dsh-Proto: 2`、`: connected` 首帧、`id:` 字段、`turn/*` 包成 `session/event`、
  `tool/call` + `tool/result`、`assistant/chunk` 的 `data.chunk`
- [x] **`/session/messages` 过滤 `role: tool`**（工具结果只走事件，不进历史）
- [x] **实时 reasoning**：`llm.Event` → `agent.Event` → `assistant/chunk(reasoning-delta)`
- [x] **模型失败推送到手机**（`friendlyModelError` 归类 API Key / 额度 / 端点 / 超时）
- [x] **网页控制台换回 DSH 原版**（4.27 MB），并修好 iOS 15.8 白屏
- [x] **`/api/relay/status` 深度对齐**（45 字段 + 嵌套对象，0 处 `null` 差异）

## 一·七、本轮（2026-12-31 第 4 轮）

### 流式与聊天

- [x] **WebSocket mux**（聊天主通道）：`/api/mobile/v1/mux` 从 404 到 101 握手成功。
  帧协议 `{t:req|resp|chunk|end}` 与 DSH 一致；转发复用 `handleGuarded`（鉴权/E2EE/权限沿用）
- [x] **mux 签名不匹配**：内部免签通道（回环地址 + 进程内随机密钥 + 常量时间比较）
- [x] **mux 的 `aes-gcm: invalid tag`**：`x-dsh-ts` / `x-dsh-nonce` 必须保留（响应 AAD 用请求那一对）
- [x] **mux 的明文 body**：帧里的 `text` 是明文不是信封，走独立通道
- [x] **`frameBatch=1` 合帧**：`{type:"batch", events:[…]}`，否则 App 收不到收尾信号
- [x] **`afterSeq` / `beforeSeq` / `limit` 分页**：原来全部忽略，长会话首屏会卡死
- [x] **`turn/start` + `turn/end` 回放**：App 在 send 之后才订阅时，「正在处理」不会结束
- [x] **seq 命名空间统一**：消息与流事件共用一个持久化计数器（`Meta.LastSeq`）
- [x] **`running` 标记提前**：消除「send 已返回但 IsRunning 还是 false」的窗口

### 提示词与工具

- [x] **提示词移植**（DSH 是 MIT）：`shell` 工具描述按 DSH 密度重写；
  系统提示词从 6 行扩到 4 段（给理由、写失败模式）
- [x] **新增 `apply_patch`**：跨多文件原子改动，全部 hunk 校验通过才落盘
- [x] **工具兼容审查**：提示词提到的每条能力都核对过工具是否真实存在（12 个工具全覆盖）
- [x] **4 个聊天端点**：`session/rename`、`session/fork`、`session/queue/update`、`session/artifacts`

### 面板与端点

- [x] **`host-settings` 权限命名空间**：App 切「默认权限预设」走这条，不是 `/session/permissions`
- [x] **`/session/step`**：公开阶段状态、筛选后的工具字段与日志；位置不可用返回 `step-not-found`，不发思考原文。
- [x] **`toolResults` 改成数组**：对象会导致 App 崩溃 `iterator method is not callable`
- [x] **`turnProcess` 挂在 user 消息上**：挂在 assistant 上 App 完全不读
- [x] **6 个高频端点**：`schedule/list`、`host-notice`、`skills`、`extension/cards`、`plugin/self`、`host-settings`
- [x] **4 个端点**：`git/worktree/state`、`subagents`、`voice/speak-capabilities`、`session/children`
- [x] **字段级审计**：`/sessions`、`/workspaces`、`/monitor`、`/session/stats` 全部 0 缺失

## 一·八、本轮（2026-12-31 第 5 轮）

### 流式（真根因）

- [x] **mux 流式响应**：`serveMuxStream` 原来等 handler 返回才响应，
  而 `session/stream` 是 SSE **永不返回** → App 通过 mux 订阅永远收不到第一帧。
  改成 `muxStreamWriter`，`Write` 的字节立刻变 `chunk` 帧，并实现 `http.Flusher`（SSE 依赖它）
- [x] **`handleStreamed` 接入免签通道**：mux 走 SSE 时是 `handleStreamed` 鉴权，
  那里写死了 `OpenRequest`，导致 mux 握手成功但立刻报「签名三件套不全」
- [x] 实测：`resp.status=200` + 3 个 chunk（首块 `: connected`）

### 权限

- [x] `host-settings` 的 `writable` 从数组 `["permission"]` 改成**布尔 `true`**（对齐 DSH）
- [x] 移除 `permission.currentValue`（DSH 的 `value` 里没有这格）
- [~] **会话级权限切换的端点仍未确认**（见 P0）

### 运维（重启后离线暴露的问题）

- [x] **数据目录移出 `/tmp`**：临时目录 → 持久数据目录（默认 `/var/lib/kite-agent`，示例路径）
  （原来重启就丢，手机凭据全没 —— 这是「离线」的真根因）
- [x] **注册 systemd 服务** `kite-agent.service`，`enabled` + `Restart=on-failure`
- [x] 密钥落 `/etc/kite-agent.env`（600）
- [x] 移除面板上的版本横幅与 `kite r3` 水印（用户要求）

### 诊断

- [x] **`mux req:` 日志**：App 通过 mux 发的每个请求（之前完全看不到，是最大盲区）
- [x] `stream …: seal=… frameBatch=…`：加密协商
- [x] `[event] … subscribers=N`：事件投递给几个订阅者

## 一·九、本轮（2026-12-31 第 6 轮）

### mux「需要 content 数组」三连根因（逐个用日志证伪）

1. **req 帧 body 字段名**：DSH `startRequest` 读 `frame.body`，`body` 帧才用 `frame.text`。
   我们一直读 `frame["text"]` → 拿到空 body。日志证据：
   `mux req id=1 end=true inlineBody=0B` → 改后 `mux req id=1 end=true body=151B`
2. **attachPipe 死锁**：inline 模式在 `inner.ServeHTTP` 之前同步写 `io.Pipe`（无 reader 永远阻塞），
   handler 永远不被调用。改为 pump 协程 + queue + sync.Cond 顺序投递。
3. **mux body 是 v2 加密信封**（真正的最后一层）：
   日志里 App 发来的 body 是 `{"c":"…","v":2}`，不是明文 JSON。
   原先我们写死 `muxPlainHeader:1` + 删 `X-Dsh-Proto` 当明文解析 → content 恒空。
   改为按 body 内容判定：`looksLikeEnvelope(raw)` → 走 `OpenRequestNoSig`（免签解密），
   否则走 `openPlainRequest`。

### 验证

- E2E（加密信封经 mux → session/send）：`accepted:true`
- E2E（明文 JSON 经 mux）：`accepted:true`
- 138 项测试、`go vet`、`gofmt` 全绿
- 版本：20:07:28 部署

## 一·十、本轮（2026-12-31 第 7 轮）

### 流式（真根因，靠反编译 App 定案）

- [x] **SSE `data:` 改成内层事件**：原来是 `{type:'session/event',sessionId,event}` 外壳，
  App 的 `deliverFrame` 按扁平 type 分派 → 外壳成了未知类型，增量全不渲染（「无法流」）
- [x] **合帧只并 `assistant/chunk`**：原来所有帧都攒，凑不满 8 条要等 15s 心跳才 flush，
  `assistant/message` / `turn/end` 被拖住 → 加上 40ms 窗口
- [x] **`turn/*` 各有自己的 seq**（转圈根因）：App 的 `shouldApplyLiveFrame` 要求
  `seq > receivedSeq`、`frameDedupKeys` 含 `'seq:'+seq`；我们原来把 turn/start 复用
  user/message 的号、turn/end 复用 assistant/message 的号 → turn/end 被当重复帧丢掉
  - 序号持久化 `session.Meta.TurnEvents`
  - 老会话用 `AllocTurnEndSeq` 现场补号并落盘
- [x] **去掉 2048B SSE padding**：App 用原生 `NativeModules.DSHStream` 解析 SSE，不需要
- [x] `reasoning-delta` 实时不发（对齐 DSH「推理不出本机」）
- [x] `events/stream` 包 `device/event` 信封 + 只转发低频事件轻量版
- [x] 续传支持 `lastSeq` / `Last-Event-ID`

### 验证

- 新会话回放 `turn/start 1 → user 3 → assistant 16 → turn/end 17`，严格递增
- 138 项测试、`go vet`、`gofmt` 全绿

## 一·十一、2026-12-31 深夜（第 8 轮）

- [x] **审批弹窗打通**：`approvalBroker`（`approval/requested` 顶层帧）+ `POST /approval/respond` + `perm.Gate.Approver` 改走 HTTP（原来读 stdin，systemd 下必然被当拒绝）
- [x] **推理参数对齐 DSH**：`provider.reasoningEffort` → `Runner` → `llm.ChatRequest` → `wireRequest.reasoning_effort`；三个 provider 设 `medium`，实测连「1+1」都有思考
- [x] **会话统计**：`sessionStats` 从 Meta 读真实累计（`decodeMs/decodeTokens/ttftMs/llmMs/toolMs/steps`），tok/s 不再恒 0
- [x] **消息与轮次的 seq 对齐**：user 消息复用预留 seq、`assistant/message` 用落盘 seq、`turn/*` 各有独立 seq 并持久化 `Meta.TurnEvents`（含起止时间）

## 一·十二、Alpha 已交付（2027-01-01 02:05）

**状态**：`go vet` 干净、`go test` **171 全绿**、服务 active、内存 15 MB、二进制留档 `tmp/kite-agent.alpha`（sha256 `763f1078…`）。
**说明**：见 [alpha.md](alpha.md)（能做什么 / 已知限制 / 验收步骤 / 回滚方式）。

本轮补齐：`ask_user_question`、`read_image`、`apply_patch Move to`、归档真删 + 删除前备份 + 小时快照、
过程区闭环（reasoning 只进 turnProcess / `turnProcess` 按 seq 交错 / `afterSeq` 按 `turnLifecycle.seq` 带回整轮 / `clientMessageId`）。

**原 alpha 明确不含**：`web_search`/`web_fetch`、`/session/turn-steps` 分页（后续已部署）、图片多模态、提问/审批卡重连补发。

## 二、P0：阻塞"能当主力用"

### 会话与上下文

- [ ] **会话导出 / 分享**
  把一段会话导出成 markdown 或单文件 HTML，便于归档与他人阅读。

### 权限

- [x] **会话级权限切换**（已落地）：App 走 `/permission <tier>` 斜杠命令（不是 `/session/permissions`），
  档位按会话存 `sessionPerm[sessionID]`，`/session/stats` 的 `permissions.currentValue` 读本会话；
  `ParseLevel` 同时认 `read-only/workspace-write/danger-full-access`。实测 A=workspace-write、B=read-only 互不影响
  现状：`host-settings` 只读（App 请求 14 次，`mutate` 0 次），说明用户点的是**会话内权限**
  （输入框左边的盾牌图标），不是设置页的「默认权限预设」。
  已加 `mux req:` 日志，**下一步靠日志确认 App 点的到底是哪个端点**，再决定补哪条。
  候选：`session/permissions`（我们已实现但 App 从未调用）、或某个还没实现的端点。

### 工具与权限

- [x] ~~**`shell` 系统级沙箱**~~ **决定不做**：DSH 本机实际也是无隔离执行
  （`bwrap`/`landlock` 缺失、`tool-bash` 被禁用）。详见
  [security-alignment.md](security-alignment.md)。
- [ ] **审批记忆**（DSH 的 `workspace-write` 也是每次 ask，属可选增强）
  同一命令重复审批很烦。可做"本次会话内允许同类操作"。
- [ ] **`ask_user_question`（DSH 工具，最高优先）**
  让 agent 能主动向用户提问而不是猜。**审批卡片通道已经留好**（`perm.Approver` 接口），
  只差把它接到移动端。DSH 的 51 个工具里这是最值得补的一个。
- [~] **`read_image`**（工具结果图片已修，模型仍只看文本摘要）：
  工具结果图片已按 DSH 形状发出（`tool/result.message.source.callId` + `image` 块）；
  模型仍只收到文本摘要，尚无多模态输入。见本文件下方 P1 验收项。
- [ ] **`web_search` / `web_fetch`**
  让模型能查外部资料。运行环境里已有搜索通道（DSH 的 free-search 那套可复用）。
- [ ] **`apply_patch` 的 `*** Move to:` 支持**
  现在只支持增/删/改，不支持改名移动。DSH 的完整格式有 `Move to:`。

### 稳定性

- [x] 2027-01-01 **P1：命令历史 / `/status` / 缩略图**：
  - 斜杠命令终态独立落盘，重进与 `afterSeq` 增量不重复；`command/run`→`command/done` 在命令执行中断线重连后仍补一条 done。
  - `/status` 与 `/session/stats` 同源读取当前会话模型/渠道/权限/工具集/窗口，并区分估算上下文与累计 token。
  - `tool/result` 补齐 `message.source.callId`，修复手机端丢弃工具图片块；历史仍由 assistant item 的 `images` 投影。
  隔离测试：`serve_commands_test.go`、`serve_title_test.go`、`serve_image_result_test.go`。

- [~] **流式中断恢复**（部分）：断线会退避重试并**重发整个请求**（与 DSH 行为一致）。
  真正的"续写"需要服务端支持 continuation，当前协议没有该能力。

## 三、P1：显著影响体验

### 接入 AI-HUB（已完成，仅剩增量）

- [x] **配对握手**：`dshpair://` + 6 位码 + `__lan_pair` + 票据持久化
- [x] **核心端点**：108 条路由 + 2 条流
- [x] **控制台托管**：DSH 原版 4.27 MB 页面 + `/api/relay/*` 62 端点
- [x] **事件流**：`agent.Event` → SSE（见 `sse-and-panel-parity.md`）
- [~] **审批卡片**：`perm.Approver` 接口已留，但 `approval/asked` / `approval/decided` **事件未推**
  （三档权限下 `workspace` 档的 `Ask` 会走本地拒绝，手机侧看不到审批卡）

### 能力补齐

- [ ] **指令文件**（DSH: `agent-instructions`）
  自动读 `AGENTS.md` / `CLAUDE.md`，让 agent 遵守仓库约定。成本低收益高。
- [ ] **Web 搜索 / 抓取**（DSH: `tool-web`、`web-search`、`web-fetch-http`）
  目前模型查不了外部资料。
- [ ] **MCP 服务端能力扩展**
  现在只实现 `tools`；`resources` / `prompts` 未支持。
- [ ] **技能系统**（DSH: `skill`、`tool-skill`）
  可复用流程按需加载。
- [ ] **计划模式**（DSH: `plan-mode`）
  调研→确认→执行两段式。可用 view 档近似，但没有自动切换。

### 体验

- [ ] **工具并行执行**
  一次模型回合里的多个工具调用应并行（DSH 支持）。子代理内部已并行。
- [ ] **工具结果溢出**（DSH: `spill-local`）
  大输出落盘，只把摘要和路径给模型。
- [ ] **图片 / 附件输入**（DSH: `attachment-local`、`image-offload`）
- [ ] **会话标题手动编辑**
  `/title <文本>` 已支持设置，但手机端还没有入口。

## 四、P2：锦上添花

- [ ] **目标驱动**（DSH: `goal`、`goal-round-driver`）
  长时间目标自动多轮推进。
- [ ] **会话模板 / 预设**
- [ ] **多模型对比**（同一问题问多个模型）
- [ ] **用量统计**（DSH: `token-meter`，已有 `Usage` 累加但未展示）
- [ ] **遥测**（DSH: `otel`）—— 明确**不做**，见下
- [ ] **自动 review**（DSH: `auxiliary-model-auto-review`）

## 四·五、未实现的占位功能（客户端会调，我们回空壳 / not-found）

> 这一节是「能跑但没真做」的清单。每条都标注了**现在的行为**，
> 避免以后误以为「返回 200 就是实现了」。

### A. 返回空壳但形状对齐（页面不崩，功能不可用）

| 端点 / 字段 | 现在的行为 | 为什么这样 |
| --- | --- | --- |
| `status.cloudflare` / `cloudflareNamed` | `{available:false, running:false, ...}` | 不支持 cloudflared；**必须给空壳**，否则页面读 `.running` 抛错白屏 |
| `status.frp` | 同上 | 不支持 frp |
| `status.zeroNews` | 同上 | 不支持 ZeroNews |
| `status.p2p` | 空对象（`available:false`） | P2P 需要 `dsh-mobile-server`（Rust）先跑起来 |
| `status.tailcat` | 空对象 | Tailcat 助手二进制只有产物无源码，IPC 首帧字段名反推失败 |
| `status.publicRelay` | 空对象（`phase:"off"`） | 不走公网中转（走 IPv6 直连） |
| `status.selfCheck.hostProcess` | 全 0 | 不采集进程内存 |
| `status.selfCheck.sidecarProcess` | `{state:"off"}` | 无 sidecar 进程 |
| `status.interactions` | 空对象 | 不跟踪设备交互时间 |
| `/api/relay/traffic` | 全 0 | 不统计字节流量 |
| `/api/relay/public-ip` | `{ipv4:"",ipv6:""}` | 不查公网 IP |
| `/api/relay/selfcheck` | 只有 credentials 数 | 不做自检 |

### B. 明确回 not-found 的（DSH 有，我们没有数据）

| 端点 | 现在的行为 | 原因 |
| --- | --- | --- |
| `/session/delivery` | 未注册（404） | 发送回执需要 `{sessionId, clientMessageId}` 的去重表 |
| `/session/side-question` | 未注册（404） | 侧问（不打断主线的追问） |
| `/session/artifacts` | 未注册（404） | 产物列表 |
| `/session/changes` | 未注册（404） | 文件变更集 |
| `/session/attachment` / `/session/file` / `/session/local-image` | 未注册（404） | 附件读写 |
| `/session/write-body` | 未注册（404） | 正文改写 |
| `/session/goal` | 未注册（404） | 目标驱动 |
| `/session/team-mode` | 未注册（404） | 多智能体团队 |
| `/session/queue/update` | 未注册（404） | 队列编辑 |
| `/session/model-option` | 未注册（404） | 模型选项行（如 Codex 快速模式） |

### C. 完全没做的端点组

| 端点组 | 数量 | 用途 |
| --- | --- | --- |
| `git/*` | 30+ | worktree、forge（PR/review/checks）、commit、diff、branches |
| `schedule/*` | 9 | 定时任务（list/create/pause/run/history） |
| `plugin/market/*` | 12 | 插件市场（搜索/安装/更新/卸载） |
| `skill/*` | 8 | 技能系统（create/list/delete/trash） |
| `extension/*` | 12 | 扩展卡片与目录 |
| `file/*` + `directory/*` | 10 | 文件读写（`file-references` 已做） |
| `voice/*` | 5 | 语音（播报/听写/词表） |
| `network-*` | 15 | 网络引导（Tailcat 隧道配置） |
| `upload/*` | 4 | 分片上传 |
| `credentials*` | 3 | 宿主凭据管理 |
| `inbox/*` | 3 | 收件箱 |
| `relay/zeronews/*` | 5 | ZeroNews 隧道 |
| `cloudflare/*` | 6 | cloudflared 隧道 |
| `relay/agent/setup-*` | 12 | 引导式部署（阿里云/frp/实名） |
| `relay/ai-diagnosis/*` | 2 | AI 诊断 |
| `relay/update/*` | 6 | 插件自更新 |

### D. 事件流缺口

| 事件 | 状态 | 说明 |
| --- | --- | --- |
| `approval/asked` | ❌ 未推 | 审批卡所需；`Ask` 档目前本地拒绝 |
| `approval/decided` | ❌ 未推 | 审批结果回执 |
| `compaction/summary` | ❌ 未推 | 上下文压缩摘要（`history-derive` 会读 `data.summary`） |
| `deliverables/presented` | ❌ 未推 | 文件交付展示 |
| `session/disposed` | ❌ 未推 | 会话被回收 |
| `session/title` | ⚠️ 间接 | 标题走 `/sessions` 的 `title` 字段，事件未推 |
| `request/header` | ✅ 已推 | 模型身份（本轮补） |
| `tool/call` / `tool/result` | ✅ 已推 | 名字曾是 `tool/start`/`tool/end`（错的） |

### E. 面板功能可用性盘点（`/api/relay/*`）

面板（DSH 原版 4.27 MB）共引用 **62 个 `/api/relay/*` 端点**：**14 个有真实数据，48 个回 `unsupported`**。

**✅ 真实可用的 14 条**（也是用户实际会用到的）：

| 端点 | 面板上的作用 |
|---|---|
| `status` | 主面板全部信息（45 字段）：实例号、在线设备、监听状态、流量、自检 |
| `pairing` | 配对二维码（33 KB，含内联 SVG） |
| `traffic` | 实时流量卡片 |
| `devices` + `devices/revoke` | 设备列表 + **解除绑定** |
| `config` / `toggle` / `regenerate` | 连接配置、启停、换配对码 |
| `addresses` / `loopback` / `public-ip` | 可达地址 |
| `onboarded` / `selfcheck` | 引导状态、自检 |

**❌ 不可用的 48 条**，按分组：

| 分组 | 条数 | 为什么不做 |
|---|---|---|
| `agent/*` | 14 | 阿里云 ECS 一键部署向导（我们的场景不需要） |
| `update/*` | 7 | 插件自更新（源码构建，不走插件市场） |
| `zeronews/*` | 5 | ZeroNews 隧道（改走 IPv6 + EdgeOne） |
| `frp/*` | 3 | frp 隧道（同上） |
| `tailcat/*` | 3 | Tailcat 隧道（助手二进制只有产物无源码） |
| `inbox/*` | 3 | 收件箱 |
| `p2p/*` | 2 | P2P 直连（需要 Rust 侧服务端） |
| `ai-diagnosis/*` | 2 | AI 诊断 |
| `panel/*` | 2 | 面板网络设置 |
| 其他 | 7 | 设备历史清理、反馈、探测、远端电脑、重启 sidecar、语音 |

**唯一要补的**：`pairing-check` 现在返回 `ok=false`（占位），应改成 `ok:true` + 空检查项。

### F. 已知限制

| 限制 | 说明 |
| --- | --- |
| `/session/stream` 回放策略 | 只按 `resumeSeq` 回放；未实现 DSH 的「最后一轮 + 字节封顶」 |
| SSE 背压 | 未实现 DSH 的软/硬水位丢帧（`assistant/chunk` 可丢、控制帧不可丢） |
| SSE 合帧 | 未实现 `frameBatch=1` 的批量帧 |
| 断线续传 | 依赖 `resumeSeq`；`Last-Event-ID` 头未读 |
| 面板 iOS 兼容 | 已把 `<script type="module">` 改成经典脚本；未实测真机 |

## 五、明确不做

| 项 | 理由 |
| --- | --- |
| DSH 的扩展插件安装/管理 | 用户明确要求排除 |
| 遥测上报（otel） | 本机是小盒子，不需要往外部发日志 |
| OS 级沙箱（bwrap/landlock） | 与 DSH 本机实际执行对齐，追平即可；见 `security-alignment.md` |
| 通用 API 网关 | DSH 的 `api-gateway` 8,273 行，臃肿源之一。只做移动契约需要的路由 |
| Web GUI | 手机 App 自带界面 |
| 多 provider 全量抽象 | 只支持 OpenAI 兼容，够用 |

## 六、完成定义（DoD）

一个功能算"完成"必须同时满足：

1. 有单元测试或实测证据（命令 + 预期结果）
2. `go test ./...` 全绿，`go vet` 干净，`gofmt` 无差异
3. 文档更新（`docs/` 与本文）
4. 已知限制写清楚，不留"能跑但不知道哪里会坏"

> 改动完成即同步文档，不留「已做但没记」的状态。

## 七、当前指标

| 指标 | 实测 |
| --- | --- |
| 单元测试 | **138 项通过**（10 个包） |
| 内置工具 | **12 个**（read/write/edit/glob/grep/list/shell/apply_patch + task/todo_read/todo_write） |
| 源码行数 | 约 13,000 行 |
| 二进制 | 12 MB（含 4.27 MB 面板） |
| 运行 RSS | 10.2 MB（DSH 425 MB 的 1/42） |
| HTTP 路由 | 122 条 + 2 条 SSE 流 |
| 面板端点 | 14 真 / 62 总（其余回 unsupported） |
| 内置工具 | 10 个 |
| 外部插件工具 | 2 个（demo 插件） |

## 七·五、协作约定

- **App 相关排查固定用 `perm-analyst` / `app-stream-analyst` 两个 agent，不要新开**
  （用户 2026-12-31 指定）。分工与已核对结论见 [agent-usage.md](agent-usage.md)。

## 八、关联

- 项目说明：[../README.md](../README.md)
- 内核实现：[kernel-implementation.md](kernel-implementation.md)
- DSH 能力缺口：[dsh-feature-gap.md](dsh-feature-gap.md)
- 协议与手机接入：[aihub-compat-plan.md](aihub-compat-plan.md)

## 九、待排查（2026-12-31 记录）

### B 类：最后一轮「过程」在 turn/end 后消失（实时过程中可见）
- [x] 2027-01-01 11:34:19 UTC+8 已部署 `/session/turn-steps`：最新轮没有内联/携带步骤时，App **首次展开也会请求**，不是仅 >24 步才请求。旧接口对存在的轮恒报错，单补 `full:true` 实测仍复现。详见 [首开补拉、测试和部署记录](turn-process-parity.md#单轮清单补拉2027-01-01)。
- [x] 2027-01-01 11:40 UTC+8 用户真机反馈 `N/Y/Y/Y/N`，五项通过：第二轮结束后最后一轮过程仍在，切走重进两轮都能展开；未据界面结果推断补拉请求及计数。
- [x] `/session/step` 同次真机验收通过：运行中点思考不再提示取不到，工具详情与输出可看，重试不再提示失败。见[实现与限制](session-step-parity.md#运行中详情与重试2027-01-01)。
- [x] 2027-01-01 后续修复 think 详情正文：不再显示「本步分析已结束。」占位；历史取落盘 `Reasoning`，运行中取累积正文，200000 字符截断并标 `truncated`；测试见 `serve_step_test.go` 的 `TestThinkDetailReturnsRealReasoning`、`TestThinkDetailTruncatesAndEmpty`。
- [ ] 邻近差异暂未改：`sendTurn` 先发布 `turn/end` 再写结束元数据；`SessionHead` 用消息条数而非 DSH 的最大可见 item.seq；运行中 lifecycle 缺 `seq=startSeq`。不能据此断定本次命中。

### 待证假设：图片消息的 user/message 可能因序号逆序被过滤

- [ ] `src/serve.go:849–855,880–896` `sendTurn` 在图片分支预留 userSeq、清空 text，再发一个更大 seq 的 request/header，之后才发 user/message。`src/internal/aihub/stream.go:809–815` `handleSessionStream` 会丢弃 `seq <= lastDelivered`。本次未改图片发送；后续用隔离模型、已订阅的内存 SSE、非敏感测试图对比纯文本/图片＋文字，断言实际到达的事件顺序、user 计数和关联键是否存在，不打印正文或图像。不能只凭截图时间归因。
