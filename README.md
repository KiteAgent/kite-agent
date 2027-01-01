# kite-agent

一个用 Go 写的**轻量级自托管 AI Agent 运行时**：单二进制、内存占用十 MB 级，
把「模型 ↔ 工具」的消息循环、会话持久化、权限闸门和移动端接入打包在一起。

它兼容 **AI-HUB 手机端 App** 的宿主侧协议（`/api/mobile/v1/*`），
已在 **ARM64 电视盒子 / 小主机**上实际部署运行。

> 本项目是**独立第三方实现**，与 DeepSeek、AI-HUB 均无官方隶属关系。
> 详见 [免责声明](#免责声明)。

---

## 目录

- [它是什么](#它是什么)
- [核心特性](#核心特性)
- [架构简述](#架构简述)
- [快速开始](#快速开始)
- [手机端配对](#手机端配对)
- [配置说明](#配置说明)
- [目录结构](#目录结构)
- [开发与测试](#开发与测试)
- [许可证](#许可证)
- [免责声明](#免责声明)

---

## 它是什么

一句话：**把 agent 内核跑在小内存设备上，用手机当入口。**

- **单二进制**：Go 静态编译，`CGO_ENABLED=0`，交叉编译即可部署到 ARM64 小盒子。
- **实测内存**：启动后 RSS 约 **11 MB**（对照同类 Node.js 方案的四百余 MB）。
- **两种运行形态**：
  - `kite-agent serve` —— 常驻宿主进程，手机 App 通过 `/api/mobile/v1/*` 接入（**主入口**）；
  - `kite-agent` / `kite-agent -p "..."` —— 终端交互与单轮模式，调试用。
- **移动端优先**：无参数启动时默认进入 `serve` 模式，因为手机 App 是主入口，终端只是调试通道。

## 核心特性

| 能力 | 说明 |
| --- | --- |
| **对话链路** | OpenAI 兼容端点 + SSE 流式输出 + 工具调用分片合并 |
| **工具循环** | 内置 `read` / `write` / `edit` / `glob` / `grep` / `list` / `shell` / `task` / `todo_write` / `todo_read` / `ask_user_question` / `read_image` / `apply_patch` |
| **三档权限** | `view`（仅可查看）/ `workspace`（工作区内可写，执行需审批）/ `full`（完全权限）；按**工具自声明的风险等级**判定，非工具名；无审批通道时 **fail closed**（一律拒绝） |
| **审批卡** | 越权操作推 `approval/requested`，手机端批准或拒绝后才执行 |
| **提问卡** | 模型可反问用户（单选 / 多选 / 自定义答案），支持超时 |
| **会话持久化** | JSONL 落盘，可恢复 / 搜索 / 归档 / 置顶 / fork 分支 / 单条与批量删除（删除前自动备份） |
| **上下文压缩** | 超过阈值自动摘要，只压缩发送侧，不动原始记录 |
| **子代理** | `task` 工具并行派生，独立历史 + 最大深度限制 |
| **任务清单** | `todo_write` / `todo_read`，会话内状态 |
| **多 provider** | 配置里定义多个服务商，运行时 `-provider` / `/provider` 切换 |
| **外部插件** | MCP stdio 协议，写任意语言的 MCP server 即可加工具，**不必重新编译主二进制** |
| **网页控制台** | 内置静态控制台（`src/internal/panel/assets/console.html`），配合 `/api/relay/*` 接口 |
| **移动端协议** | AI-HUB 移动端 v2 协议（配对密钥 / 会话密钥 / 信封 / 规范串 / HMAC 签名）已逐字节复刻并通过官方测试向量 |

### 已知限制

如实列出，避免期待落差：

- **`web_search` / `web_fetch` 未包含**：本实现没有内置联网检索工具。
- **`read_image` 模型侧看不到像素**：图片只下发给界面，模型仅收到文本摘要（路径 / 格式 / 尺寸 / 字节）。
- **`shell` 没有系统级沙箱**：靠权限闸门 + 审批约束，**不是**进程隔离。请以 `workspace` 档位运行，不要轻易用 `full`。
- **提问 / 审批卡不在重连时补发**：卡只在事件发生时推一次，断线后需刷新对话才能再看。
- **附件以内联 base64 存于会话日志**：单张上限 8 MB，会显著增大日志体积。
- **备份无恢复 UI**：删除前的备份与每小时快照只能手工解包恢复。
- **AI-HUB 协议覆盖**：已覆盖对话主链路与移动端核心端点（100+ 条），管理端点（如 `jobs/kill`、`devices/revoke`）未实现。

## 架构简述

```
kite-agent（单二进制）
├── internal/llm         OpenAI 兼容客户端：SSE 流式 + 工具调用
├── internal/tool        工具接口 + 注册表 + 路径逃逸防护 + 内置工具
├── internal/agent       消息循环、工具编排、事件广播、子代理、标题生成
├── internal/session     JSONL 持久化、恢复、压缩、搜索、归档
├── internal/perm        三档权限闸门 + 可插拔审批回调（fail closed）
├── internal/plugin      MCP stdio 外部插件宿主
├── internal/aihub       移动端协议：配对 / 信封加解密 / 签名 / 路由 / 流式事件
├── internal/panel       内置网页控制台（embed 静态文件）
├── internal/command     斜杠命令
└── internal/stats / workspace / backup   用量账本、工作区注册、删除前备份
```

**几条关键设计决定**（都踩过坑，详见 `docs/`）：

1. **内部表示与线上表示分开**：内存里的消息是扁平的，线上是嵌套结构，混用会报 `missing field 'function'`。
2. **权限按风险等级而非工具名判定**：新增工具必须显式声明 `Risk()`，三档 × 三风险的裁决表是核心不变量，有测试钉住。
3. **模式必须对模型可见**：当前权限档位写进系统提示，否则模型会反复尝试被禁止的操作。
4. **循环与持久化解耦**：`agent.Run` 只返回消息，落盘由调用方做，CLI 与 HTTP 层共用同一份逻辑。
5. **协议层以测试向量为准**：契约文档与官方向量冲突时，以向量为准（签名算的是线上那串密文字节的确切形状）。

## 快速开始

### 1. 构建

需要 **Go 1.27 或更高版本**（见 `src/go.mod`）。

```bash
# 交叉编译 linux/arm64（产物在 src/bin/kite-agent）
bash scripts/build.sh --size

# 或者直接用 go 构建本机平台
cd src && go build -trimpath -ldflags "-s -w" -o bin/kite-agent .
```

`scripts/build.sh` 会把 Go 缓存写到项目内 `tmp/`，不污染 `~/.cache`。

### 2. 配置

```bash
cp config/config.example.json config/config.json
# 编辑 config/config.json：填 providers[].baseUrl、model、workDir 等
```

**密钥只走环境变量，配置里只写变量名**（`apiKeyEnv`）：

```bash
export LONGCAT_API_KEY="你的密钥"    # 名字要和你配置里 apiKeyEnv 写的一致
```

> ⚠️ `config/config.json` 已被 `.gitignore` 排除，不会入库。
> 请始终使用 `config/config.example.json` 作为模板，不要把真实密钥写进任何文件。

配置字段含义见 [`config/config.example.json`](config/config.example.json) 里的 `_comment_*` 说明。

### 3. 运行

```bash
# 宿主模式（默认）：监听 [::]:3081，手机可接入
./src/bin/kite-agent serve

# 指定监听地址与配对策略
./src/bin/kite-agent serve -addr "[::]:3081" -pairing allow -perm workspace

# 终端交互模式
./src/bin/kite-agent

# 单轮问答
./src/bin/kite-agent -p "你好"

# 会话管理
./src/bin/kite-agent -sessions              # 列出会话
./src/bin/kite-agent -search "关键词"        # 搜索会话
./src/bin/kite-agent -session <id> -p "继续" # 恢复会话
```

`serve` 常用参数：`-addr`（默认 `[::]:3081` 双栈）、`-pairing allow|deny`、
`-perm view|workspace|full`、`-data`（数据目录，默认 `data/aihub`）、`-config`。

### 4. 冒烟验证

```bash
curl -s http://127.0.0.1:3081/api/mobile/v1/health   # 健康检查（公开端点）
```

`/health` 是**唯一不需要设备凭据**的公开端点，用于探活。

## 手机端配对

手机 App 通过二维码或局域网地址完成配对，**配对成功后才会下发设备凭据**。

1. 确保 `serve` 正在运行，且手机与主机网络可达（局域网 IPv4 或公网 IPv6 直连均可）。
2. 在主机上打开网页控制台（监听端口上的 `/api/relay/panel/console`），
   控制台会显示当前配对二维码（`dshpair://` scheme + 配对票据 + 6 位配对码）。
3. 用手机 App 扫描该二维码。
4. **局域网场景**：App 对局域网地址配对时打的是 `/__lan_pair` 别名，
   该别名已注册，与 `/api/mobile/v1/pair` 等价。
5. 配对完成后，凭据会持久化到数据目录（`data/aihub/credentials.json`，权限 0600），
   之后重启不需要重新配对——配对票据与配对码也会落盘复用。

安全相关行为：

- **一张二维码只绑定它自己那台机器的实例号**，截图外流也不能配到别的实例。
- 配对码可**作废重生成**（控制台「重新生成」），旧二维码立即失效。
- 配对失败一律返回模糊错误（「配对码错误」），不泄露细节，不给探测空间。
- `-pairing deny` 可拒绝一切新配对，适合日常关闭、需要时再开。

> ⚠️ **不要把数据目录（`data/aihub/`）提交到版本库**：里面有真实配对凭据。
> `.gitignore` 已排除，请保持一致。

## 配置说明

`config/config.json` 的主要字段（完整注释见模板）：

| 字段 | 含义 |
| --- | --- |
| `providers` | 服务商集合，键为自定义名字；每项含 `baseUrl` / `apiKeyEnv` / `model` / `models` / `contextWindow` / `reasoningEffort` |
| `active` | 启动时使用的 provider 名 |
| `model` | 启动时使用的模型 id |
| `workDir` | 工具工作目录，也是路径逃逸防护边界 |
| `sessionDir` | 会话 JSONL 存储目录 |
| `maxSteps` | 单轮最大模型回合数 |
| `maxOutput` | 单次工具输出上限（字节） |
| `compactionThreshold` / `compactionKeepLast` | 上下文压缩阈值与保留条数 |
| `permission` | 默认权限档位：`view` / `workspace` / `full` |
| `maxSubagentDepth` | 子代理最大嵌套深度 |
| `systemPromptFile` | 自定义系统提示文件（留空用内置） |
| `plugins` | 外部 MCP 插件声明（`name` / `command` / `args` / `risk`） |

**优先级**：环境变量 > 配置文件 > 内置默认值。

### 外部插件示例

```json
{
  "plugins": [
    { "name": "demo", "command": "python3", "args": ["tests/plugins/mcp-demo.py"], "risk": "read" }
  ]
}
```

工具会以 `demo.roll_dice` 形式注册。`risk` 不填时**按 `execute` 从严处理**
（外部插件是任意代码）。示例插件见 [tests/plugins/mcp-demo.py](tests/plugins/mcp-demo.py)。

## 目录结构

```
kite-agent/
├── src/            Go 源码（module 根，go.mod 在此）
├── config/         配置模板与 systemd unit 源文件
├── scripts/        构建、部署脚本
├── tests/          测试与示例插件
├── docs/           架构决策、协议规范、实测数据
├── data/           运行期数据（**不提交**）
└── tmp/            临时文件与构建缓存（**不提交**）
```

## 开发与测试

```bash
cd src
go vet ./...
go test ./...
```

CI 在推 PR / main 时执行上述两条命令（见 [`.github/workflows/ci.yml`](.github/workflows/ci.yml)）。
打 tag 时自动交叉编译 `linux/arm64` 与 `linux/amd64` 并创建 Release
（见 [`.github/workflows/release.yml`](.github/workflows/release.yml)）。

## 许可证

[MIT](LICENSE) —— Copyright (c) 2027 KiteAgent。

本项目参考了 MIT 许可的开源实现（DeepSeek Harness、dsh-mobile-plugin），
以及 MIT 许可的第三方库。完整声明与许可要点见
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
**本仓库中的网页控制台静态文件（`src/internal/panel/assets/console.html`）
来自第三方 MIT 项目**（`dsh-mobile-plugin` 的 `lib/panel/index.html`，
仅把内联 module 脚本改为经典脚本以兼容 iOS 15.8），
随本仓库以 MIT 许可分发，版权归各自作者所有。出处、字节级差异与处置理由
见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) 第 2 节。

## 面向维护者的内部记录

本 README 是面向公开仓库的版本。项目早期的**内部工作记录**（立项背景、与同类方案的内存对比实测、
目标环境硬约束、逐项状态清单）保留在 [docs/internal-status.md](docs/internal-status.md)，
其中包含部署环境与对照数据，供维护者参考；那份记录里的「未完成」勾选项早于本 README 的状态，
以本 README 与 [docs/alpha.md](docs/alpha.md) 为准。

## 免责声明

- 本项目是**独立第三方项目**，与 **DeepSeek**、**AI-HUB** 及其关联公司
  **没有任何官方隶属、合作或背书关系**。
- 项目中出现的相关名称、商标与协议标识均归各自权利人所有，仅用于说明兼容性与来源。
- 本项目**按「原样」提供，不提供任何担保**。作者不对任何直接或间接损失承担责任。
- 你将本工具暴露到公网（例如开启 IPv6 直连或反向代理）前，请自行评估风险：
  建议保持 `-pairing deny`、使用 `workspace` 权限档位、并在反向代理层加访问控制。
- 使用本工具产生的 API 费用、合规义务与数据处理责任，由使用者自行承担。

---

<details>
<summary>相关文档</summary>

- [docs/kernel-implementation.md](docs/kernel-implementation.md) —— 内核实现与踩坑记录
- [docs/aihub-compat-plan.md](docs/aihub-compat-plan.md) —— 移动端协议与兼容计划
- [docs/language-decision.md](docs/language-decision.md) —— 为什么选 Go
- [docs/alpha.md](docs/alpha.md) —— 当前版本能力与验收步骤
- [docs/open-source-checklist.md](docs/open-source-checklist.md) —— 推送前人工确认清单

</details>
