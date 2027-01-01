# 提示词移植与工具兼容

> 日期：2026-12-31。DSH 是 **MIT 许可**，可自由使用/修改/再分发，条件是保留版权与许可声明。

## 前提：DSH 的提示词不是一段文本

直接找「DSH 的系统提示词」会扑空，因为它是**运行时按 section 拼装**的：

```js
// dsh-persona/lib/index.js —— 只是个框架，文本来自用户配置
ctx.systemPrompt.section({ name: PERSONA_PREFIX_SECTION, order: …, text: config.prefix })
ctx.systemPrompt.section({ name: PERSONA_SUFFIX_SECTION, order: …, text: config.suffix })
```

- 身份段（`DEPLOYMENT_PERSONA_PREFIX/SUFFIX`）在 `dsh-persona`，**文本是配置项**
- 各能力段由各插件注册：`dsh-session-environment`、`dsh-sandbox-policy`、
  `dsh-plan-mode`、`dsh-progress-updates`、`dsh-tool-*` …
- 段内容是 `text: (context) => …` 的**函数**，运行时按会话状态生成，**不落盘**

所以「整段抄」在物理上做不到。能搬的是**成文的那些**：工具描述、以及写死的段落。

## 搬了什么

### ① 工具描述（最有价值的部分）

DSH 的 `bashDescription()` 原文（`dsh-tool-bash`）：

```
Execute a bash command (`bash -c`) and return its stdout/stderr. Each call runs in a fresh
shell; pass `workdir` instead of using `cd`. Managed `$DSH_*` variables expose current harness
environment facts. Long output is truncated to its tail; the full output is saved to a file
whose path is reported when available. Provide `description` before `command` in the arguments.
Before any delete or move, verify that the resolved absolute target path is the intended one;
never run it against a computed path you have not checked. An unset variable expands to an
empty string, so guard variables in such paths with `${VAR:?}`.
```

**它写得好在哪**（这几条我们以前都没有）：

| 要素 | 作用 |
|---|---|
| 「每次都是新 shell」 | 模型不会以为 `cd` 会跨调用保留 |
| 「用 workdir 不要 cd」 | 避免相对路径出错 |
| 「输出截断到尾部 + 全文落盘」 | 模型知道长输出该去哪找 |
| 「先写 description 再写 command」 | 参数顺序影响移动端的步骤标题 |
| 「删除/移动前验证绝对路径」 | 安全约束 |
| 「未定义变量展开成空串，用 `${VAR:?}`」 | 踩坑预防 |

已按同样密度重写我们的 `shell` 描述，并补全三个参数说明。

### ② 系统提示词

从 6 行扩到 4 个段落：与环境的关系 / 怎么做事 / 怎么组织长任务 / 怎么回答。
写法上借 DSH 的两个习惯：

1. **给出理由**，而不只是命令。例如「不要从路径推断工作目录，用 `pwd` 确认」
   后面紧跟「它和 git 仓库根、项目根都不一定是同一个路径」
2. **把失败模式写进去**。例如「同一个错误连续三次说明思路不对，退一步重新定位」

### ③ 新增 apply_patch（DSH 提示词里反复强调）

DSH 的提示词多次要求用 `apply_patch`，因为它能**一次改多个文件/多处且原子生效**。
我们没有这个工具，提示词里提了也是空的 —— 所以补齐：

- 格式与 DSH / Codex 一致（`*** Begin Patch` / `*** Update File:` / `@@` / `+/-`）
- **先整体校验再落盘**：任一 hunk 匹配不上，整个补丁不生效（不落半个补丁）
- 注册进内置工具表

## 工具兼容性审查

搬提示词的前提是**提示词提到的能力，工具必须真实存在**。逐条核对：

| 提示词提到 | 工具 | 状态 |
|---|---|---|
| `pwd` | 走 `shell` | ✅ |
| 读文件 | `read` | ✅ |
| 找文件 | `glob` | ✅ |
| 搜内容 | `grep` | ✅ |
| 看目录 | `list` | ✅ |
| 改单处 | `edit` | ✅ |
| 改多处/多文件 | `apply_patch` | ✅ **本轮新增** |
| 任务清单 | `todo_write` / `todo_read` | ✅（在 `internal/agent`） |
| 派子代理 | `task` | ✅（在 `internal/agent`） |

### DSH 有、我们没有的（51 vs 12）

DSH 共 28 个 `dsh-tool-*` 包，注册出 51 个工具。逐项评估：

| 类别 | DSH 工具 | 我们的态度 |
|---|---|---|
| 文件 | `read` `write` `edit` `glob` `grep` `apply_patch` | ✅ 全覆盖 |
| 图片 | `read_image` | ⏸ 需扩展工具接口（工具结果目前是纯文本，要支持图片得改 `agent.Run` 的消息循环） |
| 网页 | `web_search` `web_fetch` | ⏸ 未做（需要搜索/抓取通道） |
| 终端 | `terminal_*`（7 个）、`bash-persistent`、`pwsh*` | ❌ 不做（项目无 GUI，不需要常驻终端） |
| 任务 | `job_*`、`todo_*` | ✅ 已覆盖（`todo_read/write`、后台任务用进程管理） |
| 子代理 | `task`、`send_message`、`list_agents`、`wait_agent` | 部分：`task` 有；跨代理通信未做 |
| 会话 | `session_search`、`session_event_*`、`session_send_message` | ❌ 不做 |
| 定时 | `schedule_*`（4 个） | ❌ 不做（见 TODO.md） |
| 目标 | `create_goal` / `get_goal` / `update_goal` | ❌ 不做 |
| 文档 | `document_render` / `convert` / `recalculate` | ❌ 不做 |
| 其他 | `present`、`ask_user_question`、`skill`、`team_task_*`、`cordis_inspect` | ❌ 不做（DSH 专有） |

**`ask_user_question`** 是最值得补的下一个：它让 agent 能主动问用户，
但我们已经有审批卡片通道（`perm.Approver`），接口是留好的。

## 实测：apply_patch 真的能用

让模型「一次调用改两个文件」：

```
tool-call: read            {"path":"tmp/patchtest/a.txt"}
tool-call: read            {"path":"tmp/patchtest/b.txt"}
text: 两个文件都确认存在，内容分别是 `hello` 和 `world`。现在用一次 apply_patch 同时改两处
tool-call: apply_patch     {"input":"*** Begin Patch\n*** Update File: tmp/patchtest/a.txt\n@@\n-hello\n+HELLO\n*** Update File: tmp/patchtest/b.txt\n@@\n-world\n+WORLD\n*** End Patch"}
text: 验证一下结果
tool-call: read ×2
```

**一次调用改两个文件**，并且自觉地「先读 → 改 → 再读验证」——
这正是 DSH 提示词想要的行为模式。

## 一个意外的验证：权限与提示词一致

第一次测试时模型拒绝了，因为它要写 `/tmp/patchtest`（在工作区外）：

> 无法执行这个 apply_patch 修改。原因：当前权限档位为「工作区内修改」，只能读写 `/workspace/kite-agent`…

**这不是 bug**，而是权限系统和提示词配合正确的证据：
模型理解了「工作区内修改」的边界，没有硬闯，还准确说明了原因。
