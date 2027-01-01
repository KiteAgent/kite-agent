# kite-agent

一个运行在 ARM 小盒子上的**轻量 agent harness**：模型 ↔ 工具的消息循环 + 会话持久化 + 标准输入输出，
用 Go 单二进制实现。目标是替代 DSH 在本机的运行位，**内存占用压到数十 MB 级**。

> 立项日期：2026-12-30。当前状态：**agent 内核已跑通**（真实模型 + 工具 + 三档权限 + 子代理 +
> 会话标题 + 删除 + 外部插件），
> 协议层已通过官方测试向量（10/10）。手机入口尚未接线。
> 主文档：[kernel-implementation.md](kernel-implementation.md)（内核）、
> [aihub-compat-plan.md](aihub-compat-plan.md)（协议与手机接入）。
> 语言选型见 [language-decision.md](language-decision.md)。

## 为什么要重写

DSH 在一台 1.7 GB 内存的 ARM64 设备上实测（2026-12-30）：

| 项 | 实测 |
| --- | --- |
| 主进程 RSS | 425 MB（挂长会话后达 606 MB） |
| 容器总足迹 | ~590 MB / 可用 875 MB |
| 安装体积 | 290 MB / 20,084 个文件，其中 391 个包 |
| 核心代码 | `lib/` 仅 **56 KB**；`agent-loop`+`agent`+`session-store` 合计约 **4,700 行** |

**臃肿不在核心逻辑，在生态**：391 个包里 102 个是 UI/桌面类，无头盒子上根本用不上。
而 DSH 自己的骨架——消息循环、会话存储、工具调度——只有不到 5,000 行。

## 项目职责

- 实现一个可独立运行的 agent 运行时：LLM 调用、工具循环、会话存储、插件宿主
- 沉淀本项目的架构决策、协议文档与实测数据
- 构建环境只用来编辑与交叉编译，产物拷到目标机运行

## 目录说明

| 目录 | 职责 |
| --- | --- |
| `docs/` | 架构决策、协议规范、实测数据 |
| `src/` | Go 源码（按 Go 惯例：`src/` 下即 module 根） |
| `tests/` | 测试文件 |
| `scripts/` | 构建、部署、交叉编译脚本 |
| `config/` | `config/systemd/` 放 unit 源文件 |
| `data/` | 运行时数据（会话库、日志） |
| `tmp/` | 临时文件，不提交 |

## 硬约束

| 约束 | 内容 | 来源 |
| --- | --- | --- |
| 架构 | `aarch64`，Cortex-A53 ×4 @ 2.016 GHz | 目标设备规格（示例环境） |
| 内存 | 1.7 GB，可用约 875 MB，swap 为 zram 1 GB | 同上 |
| 宿主工具链 | 无 Go / Rust / Node / pip；有 `gcc 12.2`、`git 2.39`、`python3.11` | 2026-12-30 实测 |
| 磁盘 | eMMC 6.7 GB（`/`，剩 5.1 GB）；数据盘 466 GB（挂载点示例 `/mnt/data`，剩 461 GB） | 2026-12-30 实测 |
| 部署 | 单二进制拷到目标机运行；数据目录默认 `/var/lib/kite-agent`（示例路径，可改） | 见 [config/systemd/](../config/systemd/) |
| 手机入口 | **硬需求**：实现 AI-HUB `/api/mobile/v1/*` 宿主侧。协议 v2 已在 Go 中逐字节复刻并验证 ✅ | [aihub-compat-plan.md](aihub-compat-plan.md) |
| 网页控制台 | **复用** AI-HUB 的（`lib/panel/index.html`，4.1 MB 单文件静态 HTML + 6 条 `/api/relay/*`） | 同上 |
| 明确排除 | DSH 的扩展插件安装/管理功能（用户要求） | 同上 |

## 关键设计决定

1. **内部表示与线上表示分开**：`llm.Message` 扁平、`wireMessage` 嵌套。混用会触发
   `missing field 'function'`（已踩）。
2. **工具是接口 + 注册表**：新增工具不改 agent 循环；工具自己声明 `Risk()`，权限自动生效。
3. **外部插件走 MCP stdio**：不重新编译主二进制即可增加工具；默认按最高风险处理。
4. **权限按风险等级判定，不按工具名**：三档 × 三风险的裁决表是核心不变量，有测试钉住。
5. **模式必须对模型可见**：当前档位写进系统提示，否则模型会空转尝试被禁止的操作（已实测）。
6. **循环与持久化解耦**：`agent.Run` 只返回消息，落盘由调用方做，CLI 与 HTTP 层共用。
7. **协议层自研并验证**：AI-HUB 协议 v2 在 Go 中逐字节复刻，10 项官方向量全过。手机 App 一行不改。
8. **控制台与中转直接复用**：控制台是 4.1 MB 单文件静态 HTML；中转是独立的 Rust 服务。

详见 [language-decision.md](language-decision.md) 第 3 节。

## 状态与下一步

- [x] 立项、环境探测
- [x] 语言选型（Go 1.27.5）
- [x] 工具链落位（Go 1.27.5 装在工作区内，未碰系统路径）
- [x] 构建链路打通（`scripts/build.sh` → 1.6 MB 静态 arm64 二进制，宿主直接可运行）
- [x] **协议层：配对密钥 / 会话密钥 / 配对信封 / 请求信封 / 响应信封 / 参数信封 / 规范串 / 签名**
- [x] **官方 `test/e2ee-vectors.json` 10/10 逐字节通过**（`go test ./internal/aihub/`）
- [x] **llm：OpenAI 兼容 + SSE 流式 + 工具调用分片合并**
- [x] **tool：7 个内置工具 + 路径逃逸防护 + 注册表**
- [x] **agent：消息循环 + 工具编排 + 事件广播**
- [x] **session：JSONL 持久化 + 恢复**
- [x] **权限：三档（仅可查看 / 工作区内修改 / 完全权限）+ 审批回调 + fail closed**
- [x] **模型切换：多 provider + /model /provider 命令**
- [x] **子代理：task 工具，并行派生 + 深度限制 + 隔离历史**
- [x] **任务清单：todo_write / todo_read**
- [x] **上下文压缩：超阈值自动摘要，发送侧压缩不动原始记录**
- [x] **模式注入：把当前权限档位写进系统提示，消除模型空转**
+- [x] **会话标题：首轮自动生成，每 6 轮跟随话题刷新**
+- [x] **对话删除：单条/批量，带确认，无密钥可用**
+- [x] **外部插件接口：MCP stdio 协议，不重编译即可加工具**
- [x] **真实模型端到端验证**，42 项单元测试通过
- [x] **实测 RSS 3.4 MB**（对照 DSH 425 MB）
- [ ] 配对握手端点（`POST /api/mobile/v1/pair`、凭据库、限流）
- [ ] **`shell` 补系统级沙箱**（现靠权限闸门 + 审批，非隔离）
- [ ] 核心 11 条端点 + SSE 流式
- [ ] 控制台托管 + `/api/relay/*` 6 条
- [ ] 手机端联通实测

## 扩展

### 外部工具插件

写一个 MCP server（任意语言），在 `config/config.json` 注册即可，**主二进制不用重新编译**：

```json
{
  "plugins": [
    { "name": "demo", "command": "python3",
      "args": ["tests/plugins/mcp-demo.py"],
      "risk": "read" }
  ]
}
```

工具会以 `demo.roll_dice` 形式注册。`risk` 不填时按 `execute` 处理（外部插件是任意代码，从严）。
示例插件见 [../tests/plugins/mcp-demo.py](../tests/plugins/mcp-demo.py)。

### 内置插件式扩展

`tool.Tool` 接口只有五个方法（Name / Description / Parameters / Risk / Run），
实现后 `reg.Register()` 即可。权限、事件广播、测试全部复用。

## 构建

```bash
bash scripts/build.sh --size    # 交叉编译 arm64，产物在 src/bin/kite-agent
```

只需 `PATH` 里有 Go，或设置 `GOROOT` 指向工具链目录（脚本不写死本机绝对路径）。

## 关联

- 项目说明：[../README.md](../README.md)
- 内核实现：[kernel-implementation.md](kernel-implementation.md)
- 移动端协议：[aihub-compat-plan.md](aihub-compat-plan.md)
