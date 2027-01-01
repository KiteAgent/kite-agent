# 兼容 AI-HUB：可行性验证与实施计划

> 日期：2026-12-30。用户定调：**重写一个 agent harness，兼容 AI-HUB 手机 App，保留 AI-HUB 的网页控制台**。
> 状态：**协议已逐字节验证通过**，方案成立。

## 一、AI-HUB 是什么（已核实，全部开源）

用户最初不知道 AI-HUB 开源。实测：整套东西都在 GitHub 上，MIT 许可。

| 仓库 | ★ | 内容 |
| --- | --- | --- |
| [WNLUO/dsh-mobile-plugin](https://github.com/WNLUO/dsh-mobile-plugin) | **1188** | 手机 App 的宿主半身（`/api/mobile/v1/*`）+ **网页控制台** + 协议契约 + 测试向量 |
| [WNLUO/dsh-mobile-server](https://github.com/WNLUO/dsh-mobile-server) | 53 | 中转服务器（Rust），手机端外网访问用的隧道 |
| [WNLUO/dsh-mobile-network-routing](https://github.com/WNLUO/dsh-mobile-network-routing) | 0 | 网络选路核心（探测/排序/滞回/换网/P2P） |
| [WNLUO/dsh-directory](https://github.com/WNLUO/dsh-directory) | 1 | 地址目录（Rust），设备上报地址、App 查询 |

### 三个关键发现

**① 协议是写成文档的，而且官方支持"独立实现"。**

`docs/mobile-api-contract.md`（474 行）标题直接写着面向：

> 要对接本插件宿主的所有移动客户端开发者——包括官方 App，**以及计划自行实现鸿蒙（HarmonyOS）或其它平台的第三方客户端**。目标是让**一条独立的实现只依据这份契约和测试向量**，就能与宿主完成配对、建立加密会话、调用移动 API。

**② 有跨端测试向量。**

`test/e2ee-vectors.json` 给出了固定输入下的全部期望输出（密钥、密文、规范串、签名）。
契约原话：「两端（宿主与客户端）各自用固定输入重算，**输出与 `expect` 逐字节一致才算实现正确**」。

**③ 网页控制台是单文件静态 HTML。**

```
React/  →  pnpm build  →  lib/panel/index.html   （4.1 MB，单文件）
```

它挂在 `/api/relay/panel/console`，只依赖 `/api/relay/*` 这组接口
（`status` / `pairing` / `toggle` / `regenerate` / `config` / `reconnect`，共 6 条）。

> **这条最重要**：控制台不需要 DSH 的 Web UI，也不依赖 React 运行时环境——
> 就是一个静态文件 + 6 条本机接口。**Go 二进制可以直接吐这个文件。**

## 二、协议已逐字节验证（本项目最重要的证据）

用 Go 实现了契约里的全部加密原语，跑官方向量：

```
PASS  TestDerivePairKey          §1.3 配对密钥 HKDF-SHA256(ticket, salt=instanceId)
PASS  TestDeriveSessionKeys      §2.3 up/down/sig 三把会话密钥
PASS  TestPairSealed             §1.4/§1.5 配对信封 AES-256-GCM
PASS  TestUpSealed               请求信封（AAD v2|up|METHOD|PATH）
PASS  TestDownSealed             响应信封（AAD 绑定本次请求 ts+nonce）
PASS  TestParamsSealed           私密查询参数信封
PASS  TestCanonicalAndSignature  §2.3 规范串 + HMAC 签名
PASS  TestRequestBodyShape       线上请求体形状锁定
PASS  TestOpenRejectsTampering   认证失败必须整条失败
PASS  TestSealedBase64RoundTrip  线上 base64 编码
```

**结论：整套 v2 协议可以在 Go 里精确复刻，手机 App 不需要改一行代码。**

### 过程中踩到并已修正的一个坑

契约 §2.3 写的请求体示例是 `{ "v": 2, "c": "<base64>" }`（带空格），
但签名实际算的是**紧凑形式** `{"v":2,"c":"<base64>"}`。

第一次实现用裸密文算 sha256，签名对不上；换成带空格的 JSON 也不对；
最后用紧凑 JSON 才与 `expect.canonical` 逐字节一致。

> 这正是契约自己警告的那类陷阱：**「签名对象是线上那串密文请求体字节」**——
> 而"线上那串字节"的确切形状只有测试向量能裁定。凡是契约与向量冲突，**以向量为准**。

## 三、目标架构

```
                  手机 AI-HUB App              浏览器
                        │                        │
                        │  /api/mobile/v1/*      │  /api/relay/panel/console
                        │  (协议 v2，已复刻)      │  (4.1 MB 静态 HTML)
                        ▼                        ▼
        ┌─────────────────────────────────────────────────┐
        │              kite-agent（Go 单二进制）           │
        │  ┌─────────────────────────────────────────┐    │
        │  │ aihub/  协议层（已验证）                 │    │
        │  │   ├─ crypto.go  配对/信封/签名 ✅        │    │
        │  │   ├─ pairing.go 配对握手与凭据库         │    │
        │  │   ├─ envelope.go v2 请求/响应信封        │    │
        │  │   └─ routes.go  244 条端点（核心 11 条） │    │
        │  ├─────────────────────────────────────────┤    │
        │  │ harness/  agent 内核                     │    │
        │  │   ├─ llm/       OpenAI 兼容              │    │
        │  │   ├─ loop/      工具循环                 │    │
        │  │   ├─ session/   JSONL + resume + 压缩    │    │
        │  │   └─ tools/     shell/read/write/…       │    │
        │  ├─────────────────────────────────────────┤    │
        │  │ panel/  控制台（静态文件 + /api/relay/*）│    │
        │  └─────────────────────────────────────────┘    │
        └──────────────────────┬──────────────────────────┘
                               │  stdio JSON（对齐 MCP）
                        ┌──────┼──────┐
                      工具   存储   通知

        外网访问：复用 dsh-mobile-server（Rust 中转），不改
```

### 三条不变的东西

| 组件 | 处置 | 理由 |
| --- | --- | --- |
| 手机 App | **一行不改** | 协议已复刻，它是纯客户端 |
| AI-HUB 网页控制台 | **直接复用** | 单文件静态 HTML + 6 条接口 |
| `dsh-mobile-server` 中转 | **直接复用** | 独立 Rust 服务，与 harness 无关 |

### 砍掉的东西

| 组件 | 处置 |
| --- | --- |
| DSH Web UI（React 那一整套） | 砍。手机 App 自己渲染 |
| DSH 81 个 `dsh-client-*` 包（**61 MB**） | 砍。纯浏览器端组件 |
| DSH 插件安装/管理（`plugin-manager`） | 砍。用户明确要求排除 |
| DSH 的 `api-gateway`（8,273 行） | 不写通用网关，只做移动契约需要的路由 |

## 四、端点范围：244 条，但分三档

来源：`lib/routes/mobile-api.js` 的 `route(path, handler)` 去重后 244 条唯一路径。

| 档 | 域 | 条数 | 处置 |
| --- | --- | --- | --- |
| **P1 核心** | `session` 会话链路 + `status` | **11** | 首版必须实现，手机上能对话 |
| P2 主体 | `workspace`(32) `git`(87) `file`(15) `directory`(12) `schedule`(30) `skill`(21) `agent-presets`(15) `upload`(12) `channels`(12) `inbox`(10) `job`(6) `subagents`(9) `approval`(6) `extension`(30) `voice`(22) | ~320 处（含子路径） | 按用户可见功能逐域补 |
| P3 排除 | `plugin`(50) | 50 | **用户明确要求排除**（DSH 扩展插件功能） |

### 核心 11 条（P1）

```
/api/mobile/v1/sessions                列会话
/api/mobile/v1/session/new             建会话
/api/mobile/v1/session/select-model    选模型
/api/mobile/v1/session/send            发消息
/api/mobile/v1/session/stream          流式回包（SSE）
/api/mobile/v1/session/stop            中断
/api/mobile/v1/session/stats           统计
/api/mobile/v1/session/step            单步
/api/mobile/v1/session/children        子会话
/api/mobile/v1/session/stop-summary    中断摘要
/api/mobile/v1/status                  状态/心跳
```

### 历史教训：路由表必须有反向核对测试

`lib/routes/mobile-api.js` 文件头注释：

> 历史上 `workspace/rename` 与 `workspace/archive-session` 就是 App 一直在打、
> 插件从来没注册，手机端必然 404；这张表也能直接对着 App 侧 `apiPaths.ts` 核对。

> **做法**：路由表必须有一份能反向核对 App 常量表的测试，靠"记得注册"一定会漏。

## 五、工作量估算（已按实际证据修正）

| 阶段 | 内容 | 状态/估计 |
| --- | --- | --- |
| P0 | 立项、环境、语言选型 | ✅ 完成 |
| P0.5 | **协议加密实现 + 向量验证** | ✅ **完成**（10/10 通过） |
| P1 | 配对握手（HTTPS 端点、凭据库、限流） | 2–3 天 |
| P2 | agent 内核（llm/loop/session/tools） | 5–7 天 |
| P3 | 核心 11 条端点 + SSE 流式 | 3–5 天 |
| P4 | 控制台静态托管 + `/api/relay/*` 6 条 | 1–2 天 |
| P5 | 手机端联通实测 + 修 404 | 2–5 天 |
| P6 | 其余域逐域补齐（git/workspace/…） | 视范围，每域 0.5–2 天 |

**手机端能对话的雏形：约 3–4 周**（P1–P5）。
"全部功能可用"（除插件安装）：**再加 4–8 周**。

## 六、风险与未决

| 项 | 状态 |
| --- | --- |
| 协议加密 | ✅ 已验证，风险消除 |
| 控制台复用 | ✅ 已确认是静态单文件 |
| 中转复用 | ⚠️ 未验证 `dsh-mobile-server` 与自研宿主的兼容性 |
| 244 条端点的**具体语义** | ⚠️ 需从 `lib/routes/mobile-api.js` 逐个读，无机器可校验的契约 |
| App 冷启动实际打哪几条 | ⚠️ 未抓包 |
| `X-Dsh-Device-Credential` 凭据库格式 | ⚠️ 需读 `lib/mobile/pairing.js` |
| 信任边界 | ⚠️ 宿主需自己管 TLS/配对限流，不能照抄 |

> **最大剩余风险不是技术，是语义**：端点怎么实现才"行为正确"，契约只定义了外壳，
> 内层语义在 `lib/` 的 7.8 万行里。这部分只能逐个读、逐个测。

## 七、关联

- 项目说明：[../README.md](../README.md)
- 语言选型：[language-decision.md](language-decision.md)
- 前期调研：[aihub-adapter-research.md](aihub-adapter-research.md)
- 源码参考：`tmp/dsh-mobile-plugin/`（已下载，854 文件）
