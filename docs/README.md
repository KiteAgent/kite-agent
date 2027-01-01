# docs/

`kite-agent` 的文档目录。

## 职责

- 架构决策记录（ADR）：为什么选这个语言、这个协议、这个存储
- 协议规范：宿主与插件之间的契约（**v1 冻结后不得随意破坏**）
- 实测数据：内存、延迟、体积的测量方法与结果
- 部署与运维记录：改了什么、为什么、怎么验证、怎么回滚

## 存放规则

| 放 | 不放 |
| --- | --- |
| 决策记录、设计稿、协议规范、实测报告 | 源码 → `../src/` |
| 排错过程与被否决的方案（**这类比结论更值钱**） | 临时输出 → `../tmp/` |
| 与本文档相关的配置文件样例 | 实际配置 → `../config/` |

文档要写清四件事：**做了什么、为什么、怎么验证（命令 + 预期结果）、已知限制**。

## 现有文档

| 文件 | 内容 |
| --- | --- |
| `language-decision.md` | 语言选型（Go）、架构分层、插件契约设计、验收指标、被否决方案 |
| `aihub-adapter-research.md` | 参考项目核实（valen / harness / zot）、AI-HUB 244 条路径分布、会话链路 11 条最小集、工作量估算 |
| `aihub-compat-plan.md` | **当前主文档**：AI-HUB 开源事实、协议逐字节验证结果、目标架构、端点三档划分、工作量 |
| `kernel-implementation.md` | 内核实现：llm/tool/agent/session 分层、踩坑记录、内置工具清单、实测数据、验收对照 |
| `dsh-feature-gap.md` | DSH 109 个插件的能力归类、已实现/部分实现/未实现对照 |
| `TODO.md` | **任务清单**：P0/P1/P2 分级、完成定义（DoD）、明确不做的项 |
| `prompt-borrowing.md` | **提示词移植与工具兼容**：DSH(MIT) 的提示词怎么搬、搬了什么、工具逐条核对 |
| `mux-body-and-inline.md` | **mux 的 body 帧与内联响应**：「需要 content 数组」的根因 + 两种响应模式 |
| `mux-streaming-fix.md` | **mux 流式响应**（SSE 永不返回导致挂死）+ writable 类型修正 + mux req 日志 |
| `mux-websocket.md` | **WebSocket mux（聊天主通道）**：「流」问题的真正根因 + 签名不匹配的免签通道 |
| `chat-path-review.md` | **聊天链路审查**：各环节实测结论 + 补的 4 个端点 + `limit` 被忽略的坑 |
| `dsh-parity-audit.md` | **字段级差异审计**：8 个核心端点的嵌套键路径差集（4 个已 0 缺失）+ 新补的 4 个端点 |
| `seq-namespace-alignment.md` | **消息与流事件的 seq 统一**（`afterSeq` 永远为空的根因）+ 订阅者诊断 |
| `frame-batch-and-afterseq.md` | **合帧 + 增量轮询 + 权限端点**：`frameBatch=1`、`afterSeq`、`host-settings` |
| `turn-lifecycle-and-permission.md` | **权限走 host-settings** + **回放补 turn/start 与 turn/end**（「正在处理」不结束的根因） |
| `tool-results-array-crash.md` | **toolResults 必须是数组**：对象会导致 App 整块崩溃 `iterator method is not callable` |
| `session-step-parity.md` | **步骤详情**：`/session/step` 端点、参数/输出/思考全文 |
| `turn-process-parity.md` | **「工作过程」对齐**：`turnProcess` 挂 user 消息、步骤字段、设备去重 |
| `sse-and-panel-parity.md` | **SSE 6 个根因 + DSH 原版面板换回**：proto 头、事件名、chunk 形状、iOS 15.8 修复 |
| `mobile-parity-gap.md` | **移动端对齐缺口（第 2 轮）**：status 投影、权限、多 provider、实时流 reasoning |
| `protocol-baseline-diff.md` | **用 DSH 当基准做字段 diff**：排查「全 200 但不渲染」的唯一有效方法 |
| `security-alignment.md` | 安全对齐说明：三档与 DSH 的逐项对照、沙箱为何不做、残余风险 |
| `workspace-revision.md` | 工作区列表内容版本、条件刷新与空态修复；既有回归验证及结论边界 |
| `internal-status.md` | **早期内部工作记录**：立项背景、与同类方案的内存对比实测、目标环境硬约束、逐项状态（早于当前 README 的状态） |
| `open-source-checklist.md` | **开源推送前人工确认清单**：凭据、真实数据、反编译产物、第三方许可、README 一致性、推送步骤 |

## 关联

- 项目说明：[../README.md](../README.md)
