# 安全对齐：与 DSH 的一致性说明

> 日期：2026-12-30。结论：**本项目的权限模型与 DSH 对齐，不额外追 OS 级沙箱。**
> 用户判断"安全对齐 DSH 所以没关系"，本文补齐核对依据。

## 一、DSH 的三档与我们的三档

DSH `dsh-permission-presets` 的配置（`--dump-config` 实测）：

```yaml
presets:
  read-only:
    sandbox: read-only
    approval: ask
  workspace-write:
    sandbox: workspace-write
    approval: ask
  danger-full-access:
    sandbox: danger-full-access
    approval: never
```

对应关系：

| DSH | kite-agent | 行为 |
| --- | --- | --- |
| `read-only` | `view` 仅可查看 | 只读；写操作拒绝 |
| `workspace-write` | `workspace` 工作区内修改 | 文件限 WorkDir；命令需审批 |
| `danger-full-access` | `full` 完全权限 | **无沙箱 + 无需审批** |

**关键点**：DSH 的最高档名字就叫 `danger-full-access`，且 `approval: never`。
也就是说 **DSH 的满权限档本来就没有隔离**——我们的 `full` 与它一致，没有差距。

## 二、DSH 的 workspace-write 沙箱在这台机器上是否生效

DSH 的沙箱实现靠外部工具：

| 平台 | 实现链 |
| --- | --- |
| Linux | `bwrap` → `landlock` |
| macOS | `seatbelt` |
| Windows | `windows-acl` |

`dsh-sandbox-local` 的文档写明：平台链探测失败时 **`confine()` fail closed**。

但实测这台机器：

| 检查 | 结果 |
| --- | --- |
| 宿主机 `bwrap` / `bubblewrap` / `firejail` | **全部缺失** |
| 容器内 `bwrap` / `bubblewrap` | **全部缺失** |
| `@deepseek-ai/dsh-landlock` 包 | **不存在** |
| `dsh-tool-bash`（带沙箱的 bash 工具） | **`disabled: true`** |
| 容器日志里的 sandbox / bwrap / landlock 记录 | **无** |

而 DSH 的 shell 命令在本会话中一直正常执行（我连续用了几十次 `bash`）。

> **推断**：`tool-bash`（沙箱版）被禁用后，命令走的是 `tool-registry-native` 的原生执行，
> **不经过 sandbox-policy**。所以这台机器上 DSH 的 shell 实际是**无隔离**的。

## 三、对齐结论

| 维度 | DSH（本机实测） | kite-agent | 对比 |
| --- | --- | --- | --- |
| 满权限档隔离 | 无 | 无 | 一致 |
| 满权限档审批 | 不需要（`never`） | 不需要 | 一致 |
| 工作区档文件边界 | `workspace-write` 沙箱（本机不可用 → 实际无） | **WorkDir 路径守卫**（`filepath.Rel` 判定，硬拒绝） | **我们更严** |
| 工作区档命令审批 | `approval: ask` | `ask`（无审批通道则 fail closed） | 一致 |
| 只读档 | 拒绝写 | 拒绝写 | 一致 |

**所以"对齐 DSH"是成立的，而且我们在文件边界上比 DSH 本机实际状态更严格。**

## 四、决定与复查条件

**决定**：不实现 OS 级沙箱（bwrap / landlock）。理由：

1. 目标机器的 DSH 本身就没有沙箱，追平即可
2. 本机缺 `bwrap`，自己实现要引入新的外部依赖，与"零运行时"目标冲突
3. 我们已经有三档 + 审批 + fail closed + 路径守卫，比 DSH 本机实际执行更保守

**复查条件**（满足任一再评估）：

- 部署目标换成装了 `bwrap` 的机器，且 DSH 的 `tool-bash` 启用
- 需要把 agent 暴露给不受信任的输入（当前只服务本机用户）
- 出现"agent 误删工作区外文件"的实际事件

## 五、仍然存在的真实风险

对齐 DSH 不等于没有风险，以下几条**依然成立**并记录在案：

| 风险 | 当前处置 | 残余 |
| --- | --- | --- |
| `full` 档可执行任意命令 | 与 DSH 一致，无隔离 | 接受 |
| `workspace` 档命令审批可被绕过？ | 不能：`shell` 是唯一的命令入口，闸门在工具层 | 无 |
| 插件工具是任意代码 | 默认按 `execute` 处理，需审批 | 接受（与 DSH 插件同风险） |
| 工作区外**读** | `full` 档可读 | 接受 |

## 六、关联

- 项目说明：[../README.md](../README.md)
- 权限实现：[kernel-implementation.md](kernel-implementation.md) 第三·五节
- DSH 插件清单：[dsh-feature-gap.md](dsh-feature-gap.md)
- 工作区规则：[../../rules.md](../../rules.md)
