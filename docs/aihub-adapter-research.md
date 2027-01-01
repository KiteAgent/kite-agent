# 参考项目调研与 AI-HUB 适配面

> 调研日期：2026-12-30。用户定调：**不要 GUI，只适配手机（AI-HUB），响应要快**。
> 本文回答两件事：① 参考哪些现有项目；② 适配 AI-HUB 到底要付多少成本。

## 一、参考项目（已逐个核实，非搜索摘要）

用户说"找不到理想的，DSH 最理想"——DSH 的**架构**确实是最理想的，但它 **56 万行 / 290 MB**
不是可复制的形态。真正值得扒的是它的**分层**，以及下面这几个同形态的小项目。

| 项目 | 语言 | 规模 | ★ | 参考价值 | 何时看 |
| --- | --- | --- | --- | --- | --- |
| **[keyle/valen](https://github.com/keyle/valen)** | Go | **61 文件 / 约 1.9 万行** | 2 | **首选全文通读**。单二进制、无服务端、无运行时依赖；4 个直接依赖（toml、go-openai、mcp-go、x/net/html）；自带 `SPEC.md` 逐文件职责表，等于把架构写成了文档 | 作为 `kite-agent` 的骨架蓝本 |
| **[sausheong/harness](https://github.com/sausheong/harness)** | Go | **139 文件 / 约 2 万行** | 29 | 次选。主打**可复用平台**：流式 agent loop、工具注册表、会话存储、压缩、token 预算、多 provider | 需要"平台化"抽象时参考 |
| **[patriceckhart/zot](https://github.com/patriceckhart/zot)** | Go | **466 文件 / 约 9.9 万行** | 381 | 功能最全（★最多），但 9.9 万行已接近半个 DSH，**不适合当骨架** | 只查具体功能怎么实现 |
| **[openai/mcp-go](https://github.com/modelcontextprotocol/go-sdk)** | Go | 官方 SDK | — | stdio MCP 客户端/服务端实现 | 插件与工具协议直接复用 |

### 为什么 valen 是首选

它的 `SPEC.md` 把每个文件的职责写清楚了，这比读代码快得多。几个直接可用的设计：

| valen 的设计 | kite-agent 能不能用 |
| --- | --- |
| 只依赖 4 个库，`go-openai` 走任意 OpenAI 兼容端点 | ✅ 直接沿用，LongCat 就是 OpenAI 兼容 |
| **fail soft**：坏掉的 MCP server 不中止整轮 | ✅ 必须照抄，这是稳定性的关键 |
| 工具循环 + stdio MCP server | ✅ 就是我们的插件协议 |
| JSONL 会话日志，**每个 workdir 一个目录**，可 resume | ✅ 直接沿用格式 |
| 摘要式自动压缩（send-side only） | ✅ 沿用，上下文压力靠它 |
| 无服务端（`no server`） | ⚠️ **我们要破这条**——手机入口必须有个 HTTP/WS 服务端 |

**valen 唯一不适用的是"无服务端"**：它把 TUI 和 agent loop 放同一进程。而我们要手机入口，
所以 agent loop 必须是库、HTTP 适配层是它的**客户端**，两者通过进程内接口通信。

### 一个必须说的反证

`valen` 的 README 自称 "about **50 MB** of RAM in use"。这**远高于本项目的目标（≤ 20 MB）**，
原因应该是它把 Bubble Tea TUI 整棵树编进了二进制。

> **对本项目的含义**：参考 valen 的**分层和工具循环**，但**不要**把 TUI 那部分一起搬——
> 我们要"无 GUI"，正好可以砍掉这块，这是它能做到比 valen 更省的空间。
> 50 MB 这个数也说明：**Go 单二进制不等于低内存**，TUI 库、SSE 缓冲、会话日志常驻都会吃。

## 二、AI-HUB 适配面（已实测，不是估计）

手机 App 的契约在 `dsh-mobile-plugin` 里，路由表在
`lib/routes/mobile-api.js`（`route(path, handler)` 共 **239 处调用**，去重后 **244 条唯一路径**）。

### 244 条路径的分布

| 域 | 条数 | 域 | 条数 |
| --- | --- | --- | --- |
| `session` | **108** | `voice` | 22 |
| `git` | 87 | `skill` | 21 |
| `plugin` | 50 | `health` | 20 |
| `workspace` | 32 | `file` | 15 |
| `schedule` | 30 | `agent-presets` | 15 |
| `extension` | 30 | `upload` / `directory` / `channels` | 各 12 |
| `relay` | 28 | 其他小域 | 各 ≤ 10 |

> 注意：**不是每条都要实现**。这个数是"插件能提供的全部能力"，不是"App 冷启动就需要的能力"。
> 实际要按 App 的首屏链路裁剪。

### 会话链路（MVP 必须的最小集）

```
/api/mobile/v1/sessions               列会话
/api/mobile/v1/session/new            建会话
/api/mobile/v1/session/select-model   选模型
/api/mobile/v1/session/send           发消息
/api/mobile/v1/session/stream         流式回包（长连接）
/api/mobile/v1/session/stop           中断
/api/mobile/v1/session/stats          统计
/api/mobile/v1/session/step           单步
/api/mobile/v1/session/children       子会话（团队）
/api/mobile/v1/session/stop-summary   中断摘要
/api/mobile/v1/status                 状态/心跳
```

**只有这 11 条能跑通，手机上就是一个能对话的 App。**

### 一个反直觉的发现：语音最贵，但最容易砍

`lib/mobile/voice/` 一个目录 **9,096 行**，占整个 `mobile/` 的 **23%**（4 万行）。
它是 `voice/stream` 的 WebSocket 升级路由 + 语音编解码 + 多个 provider。

> **决策建议**：MVP **明确不实现** `voice/*`（22 条路径、9 千行）。手机 App 的语音入口
> 在没实现时应该是"按钮置灰"而不是崩溃——这一点要在适配层明确处理，否则会 404 崩。

### 另外两条 WebSocket 升级路由（不是普通 HTTP）

| 路径 | 作用 |
| --- | --- |
| `/api/mobile/v1/preview` | 内置浏览器预览（手机看 localhost 链接） |
| `/api/mobile/v1/mux` | 对话页长连接，一条 WS 上多路复用 |

**MVP 不需要这两条**。`session/stream` 用普通 SSE 就够，`mux` 是性能优化。

### 一个历史教训，直接抄

`mobile-api.js` 的文件头注释写道：

> 历史上 `workspace/rename` 与 `workspace/archive-session` 就是 App 一直在打、
> 插件从来没注册，手机端必然 404；这张表也能直接对着 App 侧 `apiPaths.ts` 核对。

> **含义**：路由表必须**有一份能反向核对 App 常量表的测试**（`test/mobile-routes.test.cjs`
> 就是这么做的）。适配层如果靠"记得注册"，一定会漏。

## 三、由此确定的项目形态

```
┌──────────────────────────────────────────────────┐
│ kite-agent 主进程（Go 单二进制，目标 ≤ 20 MB）    │
│  ├─ llm/          OpenAI 兼容传输（抄 valen）     │
│  ├─ loop/         工具循环 + fail soft            │
│  ├─ session/      JSONL 日志 + resume + 压缩      │
│  ├─ tools/        内置工具（shell/read/write/…）  │
│  └─ api/          ★ 新增：AI-HUB 适配层           │
│       ├─ session/*   11 条最小集                  │
│       └─ stream      SSE                          │
└───────────┬──────────────────────────────────────┘
            │ stdio JSON（对齐 MCP）
     ┌──────┼──────┬─────────┐
   工具   协议   存储      通知
```

**与 valen 的唯一结构差异**：valen 是"library + TUI"，我们是"library + **HTTP/WS 适配层**"。
而这个差异恰恰是 DSH 臃肿的地方（`api-gateway` 一个包 8,273 行）——**所以适配层必须克制**，
只实现 11 条核心路径，不做通用网关。

## 四、工作量估算

| 阶段 | 内容 | 估计 |
| --- | --- | --- |
| P0 | 骨架 + Go 工具链（**已完成**） | — |
| P1 | LLM 往返 + 工具循环 + 一个独立进程工具（验证"不重编译可加工具"） | 3–5 天 |
| P2 | JSONL 会话 + resume + 压缩 | 2–3 天 |
| P3 | AI-HUB 11 条最小集 + SSE 流式 | 3–5 天 |
| P4 | 手机端联通实测 + 修 404 | 2–5 天（**取决于 App 实际打哪些地址**） |
| P5 | 音量裁剪的后果处理（voice 入口置灰） | 0.5–1 天 |

**总量约 2–3 周**，P1 结束就能见到"手机端能对话"的雏形。

> P4 是最大不确定项：Adapt 层要按 App 实际请求逐条补。这也是为什么路由表测试必须最早建。

## 五、未验证项与风险

| 项 | 状态 |
| --- | --- |
| App 冷启动到底打哪几条 | **未验证**。需要抓一次 App 的首屏请求，或通过 AI-HUB 源码的 `apiPaths.ts` 核对 |
| 244 条路径中哪些是 App 必需的 | **未验证**。本文只给出了"会话链路"这一组 |
| AI-HUB 鉴权细节（配对、设备凭据、`device-credential`） | **未验证**。这是手机连上的前置，P3 前必须先弄清 |
| valen 的 50 MB 具体构成 | 未实测，仅为 README 自述 |
| `patriceckhart/zot` 的架构是否适合拆分参考 | 未深读（9.9 万行，成本高） |

## 六、关联

- 项目说明：[../README.md](../README.md)
- 语言选型：[language-decision.md](language-decision.md)
- 参考的手机插件版本：**0.5.233**，`lib/` 共 7.8 万行（源码来自其上游发布包，非本仓库内容）
