# App 相关排查的固定分工

> 2026-12-31 用户指定，长期有效。

以后凡是需要分析 AI-HUB 移动端 App（反编译产物、帧协议、权限、流式、审批等），
**只复用下面两个 agent，不要新开**：

| agent | 负责 |
|---|---|
| `perm-analyst` | 权限档位、审批卡片（approval/requested ↔ /approval/respond）、宿主机设置 |
| `app-stream-analyst` | 流式帧消费（batch / live-steps / seq / lastSeq / 渲染顺序） |

反编译产物在 `/workspace/app-apk/out/`：

- `app.js`：Hermes 字节码反编译出的伪 JS（约 100MB，grep 时注意行超长，必要时先 `cut -c1-200`）
- `app.hasm`：反汇编（每条指令一行，适合按字符串常量定位）
- 工具：`/workspace/app-apk/tools/hermes-dec-main`（`PYTHONPATH=src`，纯标准库）

关键结论（已核对，别再重复调研）：

- 会话流 `data:` 是**内层事件**；`session/event` 只出现在设备流辅助函数里
- App 固定带 `frameBatch=1`、`lastSeq=N`、`Last-Event-ID: <sessionId>:<seq>`
- 实时门限 `seq > receivedSeq`；去重键含 `'seq:'+seq`（序号重复会被丢）
- App 用原生 `NativeModules.DSHStream` 解析 SSE，**不需要** DSH 那种 2048B padding
- 权限切换走斜杠命令 `/permission <tier>`，不是 `/session/permissions`
