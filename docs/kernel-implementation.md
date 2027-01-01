# 内核实现：llm / tool / agent / session / perm

> 日期：2026-12-30。状态：**已跑通真实模型 + 工具调用 + 权限 + 模型切换 + 子代理 + 任务清单 + 压缩**。
> 对应验收指标见 [language-decision.md](language-decision.md) 第 4 节。

## 一、能力总览

| 能力 | 状态 | 位置 |
| --- | --- | --- |
| 模型对话 + 流式 | ✅ 实测 | `llm/` |
| 工具调用（7 内置 + 3 agent 级） | ✅ 实测 | `tool/`、`agent/todo.go`、`agent/subagent.go` |
| **三档权限** | ✅ 实测 | `perm/`、`agent/mode.go` |
| **模型/provider 切换** | ✅ 实测 | `config/`、`/model` `/provider` |
| **子代理（并行 + 深度限制）** | ✅ 实测 | `agent/subagent.go` |
| **任务清单** | ✅ 实测 | `agent/todo.go` |
| **上下文压缩** | ✅ 已实现 | `agent/compact.go` |
| **模式注入系统提示** | ✅ 实测 | `agent/mode.go` |
| 会话持久化与恢复 | ✅ 实测 | `session/` |

```
src/
├── main.go                        CLI：单轮 / 交互 / 会话列表 / 恢复
└── internal/
    ├── perm/                       ★ 三档权限 + 审批
    ├── llm/                       模型接入
    │   ├── types.go                内部消息与工具声明
    │   ├── wire.go                 ★ 线上形状转换（踩坑点）
    │   └── client.go               SSE 流式解析 + 分片合并
    ├── tool/                      工具
    │   ├── tool.go                 Tool 接口 + Registry
    │   └── builtin.go              read/write/edit/glob/grep/list/shell
    ├── agent/
    │   ├── agent.go                消息循环 + 工具编排 + 事件广播
    │   ├── mode.go                 ★ 运行模式注入系统提示
    │   ├── subagent.go             ★ task 工具（子代理）
    │   ├── todo.go                 ★ 任务清单工具
    │   └── compact.go              ★ 上下文压缩
    ├── session/
    │   └── session.go              JSONL 持久化与恢复
    └── config/
        └── config.go               配置加载（环境变量 > 文件 > 默认）
```

### 分层约定

| 层 | 依赖 | 不该做什么 |
| --- | --- | --- |
| `agent` | llm、tool | 不该知道配置从哪来、会话怎么存 |
| `llm` | 仅标准库 | 不该知道工具有哪些 |
| `tool` | 仅标准库 + llm（为了 ToolSpec） | 不该知道会话与模型 |
| `session` | llm | 不该关心循环逻辑 |
| `main` | 全部 | 装配 + CLI 渲染 |

`agent.Run` 返回 `(result, messages, error)`，**持久化由调用方负责**——这样 CLI 与未来的 HTTP 层都能共用循环逻辑。

## 二、踩到并已修正的坑

### 坑 1：assistant 的 tool_calls 线上形状

第一版把内部结构直接序列化发给服务端，得到：

```
HTTP 400: Failed to deserialize the JSON body into the target type:
missing field `function` at line 1 column 4831
```

原因：内部结构是扁平的 `{id, name, arguments}`，
而 OpenAI wire 要求**嵌套**：

```json
{"id":"...","type":"function","function":{"name":"...","arguments":"..."}}
```

**修法**：新增 `internal/llm/wire.go`，用 `wireMessage` / `wireToolCall` 做显式转换，
`Chat` 一律走 wire 形状。内部结构保持扁平（处理起来方便），两者不混用。

> 教训：**内部表示与线上表示必须分开定义**。这类错误只在真实请求时暴露，
> 单元测试（不联网）发现不了——所以必须先跑一次真实模型。

### 坑 2：向量里的 hex 不是 base64（协议层）

见 [aihub-compat-plan.md](aihub-compat-plan.md) 第二节。两边都踩过，
统一记一条：**离线样本里的编码（hex）与线上编码（base64/base64url）不同**，
不要图省事混用。

### 坑 3：签名算的是紧凑 JSON

契约示例带空格，实际签名用紧凑形式。以测试向量为准。

### 坑 4：模型不知道自己的权限档位（本轮修复）

第一版系统提示里没写权限档位。实测 view 档下让模型改文件，它的行为是：

```
⚙ write   → ⛔ 被拒绝
⚙ shell   → ⛔ 被拒绝（想绕）
（最后才放弃）
```

**白烧 2 个回合**，而且模型会误以为"是工具坏了"而不是"配置如此"。

**修法**：`agent/mode.go` 把当前模式注入系统提示，每次 `Run` 都重新组装
（这样 `/perm` 切换后立刻生效）。注入后的行为：

```
我已读取 tmp/permtest/f.txt… 要把内容改成 abc，需要先把权限切换到
「工作区内修改」或「完全权限」。请切换权限后告诉我，我再执行修改。
```

> 教训：**权限这类约束必须对模型可见**。隐藏约束会让模型空转，
> 而它会把"被拒"理解成"操作失败"而不是"策略不允许"，进而尝试绕过。

## 二·五、会话管理：搜索 / 归档 / 压缩落盘

### 为什么需要这三个

原始实现只能按 id 打开会话。历史一多就找不到，也不想删但想藏起来，
而且每次重启都要重新压缩一遍上下文——三项都是"用着用着才发现必需"的。

### 存储格式的变化

一行 JSONL 现在有三种类型（互斥）：

| 字段 | 含义 |
| --- | --- |
| `meta` | 会话元信息。**追加式更新**，后面的覆盖前面的 |
| `message` | 一条对话消息 |
| `compact` | 压缩摘要记录（`summary` / `cut` / `tokensBefore` / `tokensAfter`） |

`meta` 追加式更新带来一个约束：**归档标记写在文件末尾**，
所以 `isArchived` 必须扫完整个文件，不能在第一条消息处提前停（已踩，见下）。

### 压缩落盘怎么工作

```
压缩发生时：
  1. Compactor 生成摘要，返回 CompactInfo{Summary, Cut, TokensBefore, TokensAfter}
  2. agent 通过 OnCompact 回调交给调用方
  3. main 写一行 {"compact": {...}} 到会话文件
  4. 同时 applyCompact 更新内存里的 Messages

重启读取时：
  1. 顺序读每一行
  2. 遇到 compact 记录 → 把 Messages[Cut:] 留下，前面换成摘要
  3. 后续消息继续 append 在后面
```

**效果**：`cut=6` 表示"前 6 条已被摘要取代"。重启后不用再花一次 LLM 调用重新压缩。

### 踩到的三个 bug

**bug 1：`cut` 超范围会 panic 或丢数据。**
`applyCompact` 里必须夹紧 `cut`：`if cut > len(s.Messages) { cut = len(s.Messages) }`。
有测试覆盖（`TestCompactCutOutOfRange`）。

**bug 2：归档后会话仍出现在默认列表里。**
`ListWith` 的过滤条件写成了 `if opts.IncludeArchived || opts.OnlyArchived { ... }`——
默认两者都为 false 时**整个检查被跳过**，等于不过滤。

**bug 3：`OnlyArchived` 与 `IncludeArchived` 语义打架。**
`OnlyArchived=true` 时仍被 `!IncludeArchived && archived` 这条过滤掉，结果恒为空。
正确写法是 `!opts.OnlyArchived && !opts.IncludeArchived && archived`。

> 三个 bug 都在单元测试里钉住了（归档/取消/搜索/压缩各有用例）。

### 上下文预算

数据来源三块，统一由 `agent.Budget` 暴露，CLI 与将来的手机端共用：

| 字段 | 来源 |
| --- | --- |
| `Used` | `CountMessages(sess.Messages) + EstimateTokens(系统提示)` |
| `Window` | provider 的 `contextWindow`（未声明时回落 1M） |
| `TotalCachedTokens` | LongCat 的 `prompt_tokens_details.cached_tokens` |

显示效果：

```
▶ 上下文 [███░░░░░░░░░░░░░░░░░] 15%（157K）
           157286 / 1048576 token（剩余 891.3K）
  用量     输入 36.9M · 输出 645K · 缓存 36.7M
  缓存命中 99.5%
  规模     9 轮 · 223 步
状态行  9 轮 · 223 步 · 37.5M tok · 缓存命中 99.5% · 15%
```

> `EstimateTokens` 是保守估法（CJK 按 1:1，其他按 4 字节 1 token），
> 不调用分词器。误差可能让百分比偏大，但不影响正确性。

## 二·六、重试、压缩阈值与分叉（对齐 DSH 实现）

这三项都是先读 DSH 源码再实现的，**参数不是自己拍的**。
来源：`@deepseek-ai/dsh-llm`、`@deepseek-ai/dsh-compaction-basic`、
`@deepseek-ai/dsh-llm-retry` 0.4.0-rc.2。

### 压缩阈值：90% 窗口 + 32K 余量

DSH 的常量：

| 常量 | 值 |
| --- | --- |
| `DEFAULT_THRESHOLD_RATIO` | **0.9** |
| `DEFAULT_HEADROOM_TOKENS` | **32768** |

公式（`resolveCompactSpec`）：

```
thresholdTokens = floor(min(contextWindow * ratio, contextWindow - headroomTokens))
```

实现（`agent.Compactor.ThresholdTokens`）逐字对齐，并加了一条 DSH 没遇到的问题的处理：
**当 `headroom >= window` 时不能用 `window-headroom` 封顶**（会得到负数，
导致阈值 0、永远不压缩）。小窗口测试里踩到，已修。

### 重试：DSH 的完整策略

默认参数（`dsh-llm`）：

| 参数 | 值 |
| --- | --- |
| `maxRetries` | **5** |
| `initialDelayMs` | **500** |
| `maxDelayMs` | **10000** |
| `jitterRatio` | **0.1** |
| 可重试码 | `EMPTY_RESPONSE` `RATE_LIMIT` `SERVER` `TIMEOUT` `TRANSPORT` |

退避公式（`dsh-llm-retry` 的 `localDelay`）：

```
exponential = min(initial * 2^min(retry-1, 1024), max)
jitter      = 1 - jitterRatio + 2 * jitterRatio * random()
delay       = min(exponential * jitter, max)
```

三种模式：`normal`（受 maxRetries 限制）、`always`（不限次数）。本实现支持两者。

`Retry-After` 的处理与 DSH 一致：服务端给了就优先用，
但**超过 maxDelayMs 且是 normal 模式就放弃**（避免等一个不切实际的长时间）。

失败码映射（`classifyHTTP` / `classifyTransport`）：

| 场景 | 码 |
| --- | --- |
| 429 | `RATE_LIMIT` |
| 5xx | `SERVER` |
| 408 / 超时 | `TIMEOUT` |
| 401 / 403 | `AUTH`（不重试） |
| 400 / 404 | `INVALID_REQUEST`（不重试） |
| 连接被拒 / DNS / EOF / reset | `TRANSPORT` |
| 调用方取消 | `ABORTED`（不重试） |
| 200 但无文本无工具调用 | `EMPTY_RESPONSE` |

**实测**（连不上的端点）：

```
⚠ 请求失败，488ms 后重试（第 1 次）：TRANSPORT: connection refused
⚠ 请求失败，908ms 后重试（第 2 次）
⚠ 请求失败，1.838s 后重试（第 3 次）
⚠ 请求失败，4.211s 后重试（第 4 次）
⚠ 请求失败，8.599s 后重试（第 5 次）
[错误] TRANSPORT: ...
总耗时 16 秒
```

**实测**（错误 key）：401 立刻失败，**1 秒内**，不重试。

### 流式中断恢复：能做到什么程度

**当前行为（与 DSH 一致）**：流中途断开 → 归类为 `TRANSPORT` → 退避重试 → **重发整个请求**。

**做不到的**：真正的"续写"。OpenAI 兼容的 `chat/completions` 没有 continuation 游标，
SSE 断掉后服务端不会保留进度。要续写必须服务端支持（例如 Anthropic 的
`continue_from_message` 一类能力），当前协议没有。

> 因此标记为**部分完成**。文档里如实写明，不假装已经能续。

一个副作用：如果第一段已经流出了部分文本，重试后这些文本会被新内容替换。
CLI 会在重试前打印 `⚠ 请求失败…`，提示用户前面那段作废。

### 会话 fork

`-fork <源id>[:消息序号]`，`upTo` 省略表示复制全部。

语义：

- 复制源会话指定条数之前的消息到新会话，之后两条会话**互不影响**
- meta 记 `forkedFrom` / `forkedFromMessage`，列表里用 ⑂ 标记
- **不复制压缩摘要**：摘要描述的是源会话的上下文，带到新分支会让模型误以为
  前面还有未显示的内容（测试 `TestForkSkipsCompaction` 抓到的真问题）

实现上 `Session` 记了 `summaryPrefix`（摘要占几条），分叉时跳过。

## 三、内置工具

| 工具 | 作用 | 风险等级 | 安全边界 |
| --- | --- | --- | --- |
| `read` | 读文件，可指定行范围，输出带行号 | Read | ✅ 限制在 WorkDir 内 |
| `write` | 写文件（覆盖），自动建父目录 | Write | ✅ 限制在 WorkDir 内 |
| `edit` | 精确字符串替换；匹配不唯一时拒绝 | Write | ✅ 限制在 WorkDir 内 |
| `glob` | 按模式找文件（`**` 可展开） | Read | ✅ 跳过 `.git`/`node_modules`/`.venv`/`__pycache__` |
| `grep` | 内容正则搜索，最多 50 条 | Read | ✅ 跳过二进制与 >2 MB 文件 |
| `list` | 列目录 | Read | ✅ 限制在 WorkDir 内 |
| `shell` | 执行命令，带超时与输出上限 | **Execute** | ⚠️ 受权限闸门管；本身无沙箱 |
| `task` | 派子代理（可并行），独立历史 | Read | ✅ 受深度限制；子代理继承权限档位 |
| `todo_write` | 写入任务清单（整体覆盖） | Read | 会话内状态 |
| `todo_read` | 读取任务清单 | Read | 会话内状态 |

## 三·五、权限模型

三档，用户定义：

| 档位 | Read | Write | Execute | 说明 |
| --- | --- | --- | --- | --- |
| `view` 仅可查看 | allow | **deny** | **deny** | 只读，不能改任何文件 |
| `workspace` 工作区内修改 | allow | allow | **ask** | 文件限制在 WorkDir；命令要审批 |
| `full` 完全权限 | allow | allow | allow | 不限制 |

判断依据是**工具自己声明的 `Risk()`**，不是工具名。新增工具必须显式声明风险等级。

**fail closed**：`Ask` 且没有审批通道时一律拒绝（`perm.Approver == nil`）。
这是安全属性，有测试覆盖（`TestNilApproverFailsClosed`）。

审批通道可插拔：CLI 用 stdin 问；以后 HTTP 层用同一个 `Approver` 接口向手机推审批卡。

**实测**：

| 场景 | 结果 |
| --- | --- |
| view 档写文件 | ⛔ 拒绝，磁盘内容未变，模型直接说明需切档 |
| workspace 档 shell，审批答 n | ⛔ 拒绝，模型**自动改用 `list`** 完成同一任务 |
| workspace 档 shell，审批答 y | ✅ 放行执行 |
| full 档 | 直接放行，不调用审批器 |

### ⚠️ shell 工具的安全缺口（实测确认）

`read` 正确拒绝了 `../etc/passwd`：

```
resolve("../etc/passwd") → 拒绝访问工作目录之外的路径
```

但模型**换用 shell 就绕过去了**：

```
⚙ shell → root:x:0:0:root:/root:/bin/bash      # cat /etc/passwd 成功
```

**这是已知且有意保留的现状**：`shell` 以进程权限执行，没有沙箱。
接手机入口之前必须处理，方案备选：

1. 命令审批（执行前询问，手机上弹卡）
2. 系统级沙箱（`bubblewrap`，即 valen 的做法）
3. 只读挂载 + 独立低权用户

> 在补上之前，**不要把带 shell 的版本暴露到外网**。

## 四、实测证据（2026-12-30）

### 环境

| 项 | 值 |
| --- | --- |
| 模型 | `LongCat-2.6-Flash-Preview` |
| 端点 | `https://api.longcat.com/openai/v1` |
| 上下文窗口 | 1,048,576 |

### 功能验证

| # | 测试 | 结果 |
| --- | --- | --- |
| 1 | 纯对话（不调工具） | ✅ 1 回合，888 prompt / 37 completion |
| 2 | `read` + 回答 | ✅ 2 回合，1943 / 208 |
| 3 | `write` → `edit` → `read` 串联 | ✅ 4 回合，4035 / 312；**磁盘内容核对为「第二版」** |
| 4 | 会话恢复 | ✅ 8 条历史读回，凭上下文答出「第二版」，未再调工具 |
| 5 | `shell` 统计文件数 | ✅ 2 回合，1895 / 237，结果正确（11 个 .go） |
| 6 | 安全边界 | ✅ `read` 拒绝越权；`shell` 现在受权限闸门管 |
| 7 | **view 档禁止写入** | ✅ 磁盘未变，模型直接说明需切档 |
| 8 | **workspace 档审批（n）** | ✅ 拒绝，模型自动降级用 `list` |
| 9 | **workspace 档审批（y）** | ✅ 放行并执行 |
| 10 | **子代理并行 2 任务** | ✅ 汇总正确；报 18 个 .go，**实测核对为 18** |
| 11 | **任务清单** | ✅ 写入 3 项，完成状态正确 |
| 12 | **模式注入** | ✅ view 档不再空转尝试写入 |

### 关于 shell 的重要修正

上一版文档记录过 `shell` 能绕过路径限制（`cat /etc/passwd` 成功）。现在这条**仍然成立**——
`shell` 本身没有沙箱，只是**被权限闸门管住了**：

- `view` 档：`shell` 直接拒绝
- `workspace` 档：`shell` 需要审批
- `full` 档：放行（此时才有风险）

> 所以默认档位设成 `workspace` 而不是 `full`。
> 要在 `full` 档安全执行命令，仍需补系统级沙箱（`bubblewrap`）或低权用户。

### 体积与内存

| 指标 | kite-agent | DSH（对照） | 倍数 |
| --- | --- | --- | --- |
| 二进制 | **6.4 MB**（strip 后） | 290 MB（安装体积） | 1/45 |
| 运行 RSS | **3.4 MB** | 425 MB | **1/125** |
| 线程数 | 1 | — | — |

> RSS 是在交互模式（进程常驻）下采的 `VmRSS` 与 `VmHWM`，均为 3.4 MB。
> 这是**单次采样**，随时间增长的稳定性尚未验证。

### 测试套件

```
ok  kite-agent/internal/aihub    10 项（协议向量）
ok  kite-agent/internal/perm     10 项（三档裁决表/审批/fail closed/别名）
ok  kite-agent/internal/agent     9 项（模式注入/token 估算）
ok  kite-agent/internal/session   5 项（持久化往返/坏行/排序）
ok  kite-agent/internal/tool     15 项（路径逃逸/glob/edit/shell/schema）
```

共 **42 项通过**，`go vet` 与 `gofmt` 干净。

代码规模：源码 **3,345 行**，测试 **913 行**。

## 五、验收指标对照

| # | 指标 | 目标 | 实测 | 状态 |
| --- | --- | --- | --- | --- |
| 1 | 空载 RSS | ≤ 20 MB | **3.4 MB** | ✅ |
| 2 | 二进制体积 | ≤ 15 MB | **6.4 MB** | ✅ |
| 3 | 新增工具不需重编译主二进制 | 是 | ❌ 工具仍编译进去（`Risk()` 已声明，外移只差进程化） | ❌ |
| 4 | 新增协议不需重编译主二进制 | 是 | 未实现 | ⏳ |
| 5 | 单轮延迟开销 | ≤ 50 ms | 未测 | ⏳ |
| 6 | 会话重启后可恢复 | 是 | ✅ 已验证 | ✅ |
| 7 | 宿主内存余量 | ≥ 1.2 GB | 未测（需部署后） | ⏳ |

> **指标 3 目前不达标**：工具是编译进主二进制的。这是有意的顺序——先把循环跑对，
> 再把工具外移成进程。契约（Tool 接口）已经就位，外移时不用改 `agent` 与 `tool` 的接口。

## 六、已知限制

1. **压缩阈值是粗估的**。`EstimateTokens` 不调用分词器，中文按 1:1、其他按 4 字节 1 token 估，
   刻意偏保守。误差可能导致提前或推迟压缩，但不影响正确性。
2. **工具串行执行**。一次模型回合里的多个工具调用是一个个跑的（子代理内部才是并行的）。
3. **`shell` 无系统级沙箱**。靠权限闸门 + 审批控制，不是隔离。
4. **没有 mock 覆盖 agent 循环**。`llm.Client` 是具体类型，循环级测试需要抽接口。
5. **`findProjectDir()` 靠启发式找项目根**，在 `src/` 里跑时会往上找一个带 `README.md` 的父目录。
6. **`/compact` 只影响后续请求**，不重写已持久化的会话。这是有意的（原始记录可查），但意味着
   重启后历史仍是全量——每次新回合都会重新触发压缩。

## 七、关联

- 项目说明：[../README.md](../README.md)
- 协议实现：[aihub-compat-plan.md](aihub-compat-plan.md)
- 语言选型：[language-decision.md](language-decision.md)
