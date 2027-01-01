# DSH 能力对照与缺口

> 日期：2026-12-30。来源：`@deepseek-ai/dsh-base` 的 `cordis.patch.yml`（109 个插件行，97 启用）。
> 用途：确认 kite-agent 还缺什么，避免"以为做完了"。

## 一、DSH 的能力分布

从 109 个插件按职能归类：

| 职能域 | 插件数 | 代表插件 |
| --- | --- | --- |
| 会话与存储 | 15 | session-store、session-projection、session-query-sqlite、session-search-sqlite、storage-* |
| 工具 | 13 | tool-fs、tool-fs-search、tool-bash、tool-web、tool-todo、tool-goal、tool-skill、tool-jobs |
| 子代理与团队 | 8 | subagent、agent-team、tool-subagent、tool-subagent-fork、subagent-spawn-in-process |
| 上下文与压缩 | 6 | compaction-basic、tool-result-pruner、image-offload、token-meter、spill-local |
| 权限与安全 | 6 | sandbox-local、sandbox-policy、fs-sandbox、bash-sandbox、approval、permission-presets |
| 模型接入 | 6 | llm、agent-default-model、llm-retry、auxiliary-model、llm-deepseek |
| 技能与指令 | 5 | skill、skill-filesystem、tool-skill、upstream-skills、agent-instructions |
| 目标与计划 | 4 | goal、goal-round-driver、command-goal、plan-mode |
| 网络与搜索 | 4 | web、web-search-deepseek、web-fetch-http、tool-web |
| MCP | 2 | mcp-resources、mcp-manager |
| 基础设施 | 其余 | commands、jobs、authorization、settings、credentials、otel、typert |

## 二、已实现 / 未实现

### ✅ 已实现（有实测或单元测试）

| 能力 | DSH 对应 | kite-agent |
| --- | --- | --- |
| 消息循环 | agent-loop | `agent/agent.go` |
| 工具注册表 | tools、tool-registry-native | `tool/tool.go` |
| 读文件 | tool-fs | `read` |
| 写/改文件 | tool-fs | `write`、`edit` |
| 文件搜索 | tool-fs-search | `glob`、`grep` |
| 执行命令 | tool-bash | `shell` |
| 会话持久化 | session-store、session-persistence-jsonl | `session/`（JSONL） |
| 会话恢复 | — | `session.Open` |
| 权限档位 | permission-presets、sandbox-policy | `perm/` 三档 |
| 审批 | approval | `perm.Approver` |
| 子代理 | subagent、subagent-spawn-in-process | `agent/subagent.go` |
| 任务清单 | tool-todo | `agent/todo.go` |
| 上下文压缩 | compaction-basic | `agent/compact.go` |
| 模型切换 | agent-default-model | `config` + `/model` |
| 流式输出 | — | `llm/client.go`（SSE） |

### ⚠️ 部分实现

| 能力 | 差距 |
| --- | --- |
| 压缩 | DSH 有 tool-result-pruner / image-offload / spill，我们只有"摘要替换" |
| 权限 | DSH 有 fs-sandbox / bash-sandbox 真正的沙箱；我们只有闸门 + 审批 |
| 会话 | DSH 有 SQLite 索引 + 搜索；我们只有 JSONL 顺序读 |
| 工具 | DSH 一次回合可并行执行工具；我们是串行 |

### ❌ 未实现

| 能力 | DSH 对应 | 说明 | 优先级 |
| --- | --- | --- | --- |
| **Web 搜索/抓取** | web-search、web-fetch-http、tool-web | 模型不能上网查资料 | 高 |
| **系统提示之外的指令文件** | agent-instructions | 读 `AGENTS.md` / `CLAUDE.md` 式的项目约定 | 高 |
| **技能系统** | skill、tool-skill | 可复用的流程说明，按需加载 | 中 |
| **计划模式** | plan-mode | 只读调研，不改文件（我们可用 view 档近似） | 中 |
| **目标驱动** | goal、goal-round-driver | 长时间目标，自动多轮推进 | 中 |
| **MCP 客户端** | mcp-resources、mcp-manager | 接第三方工具的标准协议 | 中 |
| **自动重试** | llm-retry | 瞬时错误重试 | 中 |
| **会话标题** | session-title | 自动生成标题（列表更好认） | 低 |
| **图片/附件** | attachment-local、image-offload | 多模态输入 | 低 |
| **工具结果溢出** | spill-local、spill-policy | 大输出落盘而不是塞上下文 | 低 |
| **遥测** | otel | 我们不追这个 | — |

## 三、`view` 档与 plan-mode 的关系

DSH 的 plan-mode 是"只读调研，不改文件"。我们的 `view` 档等价于 plan-mode 的权限面，
但语义不同：

- plan-mode：**先调研，用户批准后自动切回执行**
- view 档：**整个会话都只读**，要执行得手动切档

> 不建议把 view 档当 plan-mode 用。若需要 plan-mode 的流程（调研→确认→执行），
> 应做成两段式：第一段 view，人工确认后切 workspace 跑第二段。
> 手机端已经有审批卡片，这套流程可以复用。

## 四、下一步建议顺序

1. **指令文件**（`AGENTS.md`）——成本低、收益高：让 agent 自动遵守仓库约定
2. **Web 搜索/抓取**——目前模型查不了外部资料，实用性缺口
3. **llm 自动重试**——长连接下瞬时错误会让整轮失败
4. **MCP 客户端**——扩展生态的入口
5. **计划模式 / 目标驱动**——自动化程度提升

## 五、关联

- 项目说明：[../README.md](../README.md)
- 内核实现：[kernel-implementation.md](kernel-implementation.md)
