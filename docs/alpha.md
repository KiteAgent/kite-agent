# kite-agent Alpha（2027-01-01）

> 交付状态：已构建部署（`kite-agent.service` active），`go vet ./...` 干净，`go test ./...` **206 项通过**（11 个包）。
> **交付快照（2027-01-01 02:05 CST）**：构建 `sha256 763f1078…`，测试 171 项全绿，服务 active，内存 15 MB，路由 124 条。
> **P1 修复部署（2027-01-01 12:09 CST）**：构建 `sha256 4471fec2…`（13,041,824 B，ARM64），测试 206 项全绿，
> 服务 active/running（`NRestarts=0`）、3081 监听、`/health` 200，启动后 RSS **11 MB**。
> 本次**未备份旧二进制**（用户明确指示），旧构建 `c047d06e…` 仅可从源码重建。
>
> 本文档面向验收：**能做什么 / 已知限制 / 可照做的验收步骤 / 回滚方式**。

---

## 一、本版本能做什么

### 1. 对话链路
- 手机发送（普通 / queue / steer）、SSE 流式返回、回合生命周期（`turn/start` → 工具步骤 → `assistant/message` → `turn/end`）。
- **过程（步骤）**：
  - 实时：`session/live-steps` 帧（think / tool 步骤，running→ok）。
  - 结束后：`/session/messages` 的 `turnProcess.steps`（Think 步来自落盘 reasoning，Tool 步含 `callId/seq/resultSeq/state`；上限 24 步内联，超出标 `stepsTruncated`）。
  - 思考（reasoning）只出现在 `turnProcess.steps`，不再重复出现在 `blocks`。
  - 增量拉取（`afterSeq`）会带回「游标之后才收尾」的那一轮（含 opener 的 `turnProcess`）；这并不能保证手机在完成时一定发起增量请求。
- **斜杠命令**：`command/run` → `command/done` 独立落盘，不进模型消息，不生成回合/标题；重进和增量按同一 `commandId` 合并，断线重连只补缺失的 done。
- **会话标题**：首轮和每 6 轮由当前会话实际使用的 provider/model 生成；成功/手动改名通过 `session/title` 事件通知，列表与详情一致，旧异步结果和来源不明标题不会被覆盖。
- 消息身份：`user-<seq>` / `assistant-<seq>` 在流事件与 `/session/messages` 中一致；用户消息回带 `clientMessageId`（App 用它认领本地乐观气泡）。
- 上下文压缩、会话标题、模型 / provider 切换、权限三档、会话搜索、会话 fork / 分支、todo / subagent 等既有能力保留。

### 2. 提问卡（`ask_user_question`）
- 工具 `ask_user_question`：模型可提出一题/多题（单选、多选、选项说明、header），参数与结果形状对齐 DSH（`questions[]` + `timeout` 秒，默认 120，`-1` 不限时）。
- 服务端推**顶层帧** `question/requested`（`sessionId/rpcId/questions`），`POST /question/respond` 收答案（`{rpcId, sessionId, answer:{answers:[{id, selected, custom?}]}}`），收尾帧 `question/resolved`（`questionRpcId`，超时/取消带 `expired:true`）。
- **超时/取消按「跳过」处理**（每題 `selected:[]`）；答案以 `{"answers":[...]}` 作为工具结果交回模型。

### 3. 审批卡
- 工具越权（如 `shell` 在 `workspace-write` 档位下）→ 顶层帧 `approval/requested`（`rpcId/approvalId/toolName`），`POST /approval/respond`（`{rpcId, outcome:"allowed-once"|"rejected"}`），`approval/resolved` 收尾；允许后工具才执行。

### 4. 权限切换
- `POST /session/permissions` 支持 `read-only` / `workspace-write` / `danger-full-access`（会话级，响应回 `currentValue`）；App 的盾牌切换走这条。

### 5. `read_image`
- 工具 `read_image`（参数 `path` 或 `file_path`）：按 magic bytes 识别 PNG/JPEG/GIF/WebP，读取尺寸与大小（上限 8 MB，工作目录外拒绝）。
- 图片以 **内联 data URL** 形式下发：
  - 流：`tool/result` 事件的 `message.source` 带 `kind/callId`，`message.content` 追加 `{type:"image", mediaType, data, name}`；
  - 历史：`/session/messages` 中**含该 tool-call 的 assistant 条目**带 `images:[{mediaType, data}]`（App 画在气泡上方）。
- 模型收到文本摘要（路径/格式/尺寸/字节）。

### 6. `apply_patch` 的 `*** Move to:`
- `*** Update File: 旧路径` 后紧跟 `*** Move to: 新路径`（可选带 hunk 修改内容）：先校验整份补丁 → 应用到源内容 → 写目标 → 删源；目标已存在 / 源=目标 / 越界 / hunk 不匹配都会拒绝且**整份补丁不生效**。
- 输出 `R 旧 → 新`。

### 7. 归档与删除（含安全备份）
- 归档加载：`GET /sessions?archived=1`（归档视图）、`POST /workspace/archive-session` / `unarchive-session`。
- **清理已归档**：`POST /workspace/clear-archived` 支持 App 的 `{confirm:true}`（全清）与可选 `sessionIds`（定向，只删归档集合内的）；**删除前自动备份**，真正删除 `.jsonl` + 移出工作区注册/归档/置顶 + 账本 `Gone` 标记；响应 `{ok:true, deleted:N}`。
- 单条删除 `POST /session/delete`：必须 `confirm:true`；同样先备份再删。
- 备份（删除前）：`<数据目录>/backups/sessions-<YYYYmmdd-HHMMSS>.tar.gz`，包内含 `manifest.json`（`deletedAt/ids/reason/count`）+ 全部待删 `<id>.jsonl`；备份失败 → 拒绝删除并回 `backup-failed`。保留 **7 天**（启动时清理）。
- 每小时快照：systemd timer `kite-agent-backup.timer` → `kite-agent-backup-hourly.sh`（脚本源文件在 `config/systemd/`）→ `<数据目录>/backups/hourly/sessions-<ts>.tar.gz`，保留 **24 小时**。
- 删除日志：`clear-archived: backup=… count=… ids=…` / `clear-archived: deleted count=… ids=…` / `session-delete: backup=…`（journald）。

---

## 二、已知限制（Alpha 明确不含）

1. **`web_search` / `web_fetch` 未包含**：容器网络受限，且 App 的「来源」卡协议尚未对齐。需要时应作为下一版独立功能。
2. **原 alpha 的 `/session/turn-steps` 是占位接口**。少至 1 步的轮也可能在首次展开时补拉，不限于超过 24 步。2027-01-01 已部署主会话清单与分页，手机两轮场景验收通过；长轮分页仅做过[隔离测试](turn-process-parity.md#单轮清单补拉2027-01-01)。
3. **`read_image` 模型侧看不到像素**：只把图片交给界面；模型仅收到文本摘要（路径/格式/尺寸/字节），不能回答图片内容细节；WebP 只识别格式、不读尺寸。
4. **提问超时语义**：DSH 的限时提问超时返回 `{pending:true}`（题仍可答）；本实现按「超时/取消=跳过」处理（返回空选择）。`-1` 不限时。
5. **提问/审批卡不在重连时重发**：卡只在事件发生时推一次；若 App 在推卡后才订阅流，需要刷新/重发对话才能再看到（DSH 会在 attach 时补发未结算的卡）。
6. **附件存储**：图片用内联 base64（data URL）而非宿主附件库，因此会话日志会随图片变大（单张上限 8 MB）；历史回放依赖日志里的 data URL。
7. **备份恢复无 UI**：删除备份/小时快照只能手工解包恢复（见下）；恢复后的会话会重新归档为普通会话（归档状态不随备份恢复），启动时会自动回填到工作区。
8. **通知推送、面板全量接口、jobs/devices 等管理端点**：不在本 alpha 范围（`jobs/kill`、`devices/revoke` 无路由）。
9. 已留档 alpha 二进制：`tmp/kite-agent.alpha`（sha256 `763f1078…`），回滚时可用它，或按「先备份当前二进制」手工操作。
10. `apply_patch` 的 `*** End of File` 标记未支持；`*** Move to:` 允许不带 hunk（纯移动，DSH 当前要求至少 1 个 hunk——此处为超集）。

---

## 三、验收步骤（可直接照着点）

> 前置：手机已配对（`/api/relay/panel/console` 或已有配对凭据），`systemctl is-active kite-agent` 返回 `active`。
> 服务地址：`http://<本机>:3081`；数据目录默认为 `/var/lib/kite-agent`（示例路径，以你部署时 `-data` 或 `KITE_DATA_DIR` 的实际设置为准）。

### A. 基本发送 / 流式 / 过程（实时 + 结束后）
1. 新开对话，发送：`先想一下，再只回复：甲`。
2. 生成过程中：过程区出现「思考」步骤（running→ok）。
3. 回合结束后：「已完成，用时 N 秒」展开，仍能看到该轮思考步骤（不应消失、不应重复出现在正文上方）。
4. 发送：`用 list 工具列出 /workspace/kite-agent/src，再回复：乙`。
5. 过程中：思考+工具步骤出现；结束后：过程清单保留，工具步带 `callId`/结果状态。
6. 连续发两轮（第一轮结束再发第二轮），确认**第二轮**结束后过程仍在。

### B. 提问卡
1. 发送：`请调用 ask_user_question 工具问我：要喝什么？选项只有两个：咖啡、茶，单选，等我回答后只回复：你选了X`。
2. 弹出提问卡（问题/两个选项），点「咖啡」提交。
3. 工具继续执行，最终回复「你选了咖啡」；卡消失（`question/resolved`）。
4. （超时）可端点验证：不回答等待 `timeout` 秒后，工具按跳过继续（返回空 `selected`）。

### C. 审批卡
1. 会话内把权限切到「workspace-write」（盾牌）。
2. 发送：`请用 shell 工具执行命令：echo approve-ok，然后把输出告诉我`。
3. 出现审批卡（toolName=shell）；点「允许一次」。
4. 命令执行，回复包含 `approve-ok`；拒绝则显示被权限拒绝。

### D. 权限切换
1. 盾牌里切到 `read-only`，再让它改文件 / 跑 shell → 应被拒绝（view 档）。
2. 切回 `workspace-write` 或 `danger-full-access`，同样请求应可用。
3. 切到 `danger-full-access` 后 shell 应不再弹审批。

### E. `read_image`
1. 往工作目录放一张 PNG（如 `tmp/readimage-test.png`）。
2. 发送：`请调用 read_image 工具读取 tmp/readimage-test.png，然后告诉我这张图的尺寸`。
3. 过程中：`read_image` 工具步；历史消息里该助手条目带图片（在气泡上方）。
4. 模型回复尺寸（它只能读文本摘要，属已知限制）。

### F. `apply_patch` 移动
1. 在工作目录建 `tmp/a.txt`（内容随意）。
2. 发送：`用 apply_patch 把 tmp/a.txt 移动到 tmp/b.txt（内容不变）`。
3. 确认 `tmp/a.txt` 消失、`tmp/b.txt` 存在且内容一致。
4. 再让它「移动并改内容」（`Move to` + hunk），确认目标内容更新、源消失。

### G. 归档加载 / 清理（含备份）
> 删除不可恢复（有备份兜底）。建议先在可丢弃的会话上验收。
1. 归档两条会话：`POST /workspace/archive-session {"sessionId":"…"}`；`GET /sessions?archived=1` 能看到它们；普通列表不显示。
2. App「删除已归档对话」→ 确认（App 发送 `{confirm:true}`）。
3. 预期：`{ok:true, deleted:N}`；`archived=1` 列表为空；被删会话不再出现在普通列表；`<数据目录>/sessions/<id>.jsonl` 消失。
4. 备份：`ls <数据目录>/backups/` 出现 `sessions-<ts>.tar.gz`；`tar -tzf` 能看到 `manifest.json` 与全部被删 `<id>.jsonl`。
5. 未归档会话不受影响。
6. 单条删除：`POST /session/delete {"sessionId":"…"}`（缺 `confirm:true` → `confirm-required`；带上则删并先备份）。
7. 小时快照：`systemctl list-timers kite-agent-backup.timer` 有下一次触发；`<数据目录>/backups/hourly/` 有 `sessions-*.tar.gz`。

### H. 服务健康
- `systemctl is-active kite-agent` → `active`。
- `systemctl is-enabled kite-agent-backup.timer` → `enabled`、`is-active` → `active`。
- `journalctl -u kite-agent --since "1 hour ago" | grep -E "clear-archived|session-delete|backup="` 可查删除/备份日志。

---

## 四、回滚方式

### 二进制回滚（发布前先留档）
```bash
# 发布前（每次）：
cp src/bin/kite-agent tmp/kite-agent.prev
# 回滚：
systemctl stop kite-agent
cp tmp/kite-agent.prev src/bin/kite-agent
systemctl start kite-agent
systemctl is-active kite-agent
```
（发布前仍必须执行上面第一行更新 `.prev`。源码回滚依赖发布者本地备份/版本库。）

### 数据回滚（会话被删）
```bash
# 以某次删除备份为例（manifest.json 里有 deletedAt/ids/reason/count）
cd /var/lib/kite-agent/backups          # 示例路径，按你的数据目录改
tar -xzf sessions-<YYYYmmdd-HHMMSS>.tar.gz -C /tmp/restore
# 只挑 manifest.ids 里的文件，不要覆盖现有会话：
for f in /tmp/restore/*.jsonl; do
  id=$(basename "$f" .jsonl)
  test -e /var/lib/kite-agent/sessions/$id.jsonl || cp "$f" /var/lib/kite-agent/sessions/
done
systemctl restart kite-agent
```
说明：
- 备份只包含会话 `.jsonl`，不含 `workspaces.json`；恢复后会话在启动时会被自动回填到工作区（`EnsureSession`），但**归档状态会丢失**（变回普通会话）。
- 小时快照恢复同理（把解包出的 `.jsonl` 放回 `sessions/` 后重启）。
- 清空归档/单条删除的删除前备份保留 7 天、小时快照保留 24 小时（启动时清理过期文件；小时快照由 timer 脚本清理）。

### 回滚已部署的备份 timer/脚本（如需）
```bash
systemctl disable --now kite-agent-backup.timer
rm -f /etc/systemd/system/kite-agent-backup.timer /etc/systemd/system/kite-agent-backup.service
rm -f /usr/local/sbin/kite-agent-backup-hourly.sh
systemctl daemon-reload
```
（源文件仍在 `config/systemd/`。）

---

## 五、本轮验证记录（摘要）

| 项目 | 结果 |
| --- | --- |
| `go vet ./...` | 干净 |
| `go test ./...` | 171 PASS / 0 FAIL |
| 构建 | `scripts/build.sh` 成功（13 MB） |
| 部署 | `systemctl restart kite-agent`，active |
| 提问卡端到端 | 会话 20270101-005904-a8e2：requested→respond→resolved→tool/result→「你选了咖啡」 |
| 思考/过程 | 修复后 `blocks` 无 reasoning；`turnProcess` 交错有序；最后一轮增量可保留 |
| 审批+权限 | 会话 20270101-014934-5b4d：workspace-write → shell 审批卡 → allowed-once → `approve-ok`；切档回显 `currentValue` |
| 图片 | 会话 20270101-014449-00a5：流 `tool/result` 带 image 块；历史 assistant item 带 `images`；模型答 1×1 |
| 归档删除+备份 | 临时数据目录实例：confirm:true 全清 → 备份含 manifest+2 文件 → 文件消失、归档空、未归档保留 |
| 小时快照 | timer enabled/active；手动跑 `kite-agent-backup.service` Result=success；tar 可解压（18 个文件） |
| 归档集合现状 | 0 条（此前一次误操作已清理；备份机制从此生效） |
