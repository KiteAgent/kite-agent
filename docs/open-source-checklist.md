# 开源推送前检查清单（open-source-checklist）

> 用途：把 `KiteAgent/kite-agent` 推送到 GitHub **之前**，逐项人工确认。
> 本清单对应的仓库内容由 `repo-prep` 在 2027-01-01 准备，**尚未 commit、尚未 push**。
>
> 核对方式：每一项都给出**可执行的命令**与**预期结果**。命令在 `/workspace/kite-agent/` 下执行。
> 只有「预期结果」与实际一致才算通过；不一致就先修，不要带着疑问推送。

---

## 0. 当前状态（基线事实）

| 项 | 状态 |
| --- | --- |
| 本地 git 仓库 | 已 `git init -b main`，**0 个 commit**，未配置任何 remote |
| 待提交文件 | **135 个**（src 93、docs 30、config 5、.github 2、其余 5） |
| 已被忽略 | `config/config.json`、`data/`、`src/bin/`、`src/probe`、`tmp/` |
| 推送 | **未执行**。远程仓库是否存在、CI 能否跑通，均**未验证** |

**尚未验证的事项（不要当成已通过）**：

1. **远程仓库 `KiteAgent/kite-agent` 是否存在** —— 未验证。组织 `KiteAgent` 存在但仓库数为 0，
   且当前 token **没有**在该组织下创建仓库的权限（报 `You need admin access to the organization`）。
   需要人工在 GitHub 网页上创建，或提升 token 的组织权限。
2. **CI / Release workflow 能否跑通** —— **未验证**。只在本地验证了等价的构建命令
   （见第 4 节），GitHub Actions 环境（`ubuntu-latest` + `actions/setup-go`）未实际执行过。
3. **Go 1.27 在 GitHub Actions 上是否可用** —— **未验证**。`go.mod` 声明 `go 1.27`，
   本地工具链是 go1.27.5。workflow 里写的是 `go-version: '1.27.x'`，
   若 Actions 镜像尚未提供该版本，首次运行会失败，届时需改为具体可用版本。

---

## 1. 凭据与密钥

### 1.1 推送用的 token 已轮换或仅限最小权限

- [ ] 用于推送的 token **不在本仓库任何文件中出现**（包括 workflow、脚本、文档、注释）。
- [ ] 推送认证使用 `GIT_ASKPASS` 或环境变量方式读取，**不把 token 拼进 remote URL**
      （拼进 URL 会留在 `.git/config` 里，`git remote -v` 直接可见）。
- [ ] 推送完成后**轮换该 token**，或确认其权限范围仅限本仓库。

核对命令与预期：

```bash
# 预期：无任何输出
grep -rn -E "ghtok|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}" \
  --exclude-dir=.git .

# 预期：无 remote（推送前本就没有）
git remote -v

# 预期：不包含任何 token 明文
git config --local --list
```

### 1.2 本仓库内没有密钥文件

- [ ] 无 `.env`、`*.pem`、`*.key`、`id_rsa`、`id_ed25519` 等文件入库。

```bash
# 预期：无输出
git ls-files | grep -E '(^|/)(\.env|\.env\..*|.*\.(pem|key)|id_rsa|id_ed25519)$'
```

### 1.3 真实配置未入库

- [ ] `config/config.json`（含真实 provider 端点与本地绝对路径）**未被跟踪**。
- [ ] 入库的配置模板里，密钥一律是**环境变量名**（如 `LONGCAT_API_KEY`），无明文密钥。

```bash
# 预期：两行都被忽略，且给出命中的规则行号
git check-ignore -v config/config.json

# 预期：命中 .gitignore 中 config/config.json 那条
git status --short --ignored | grep config/config.json

# 预期：只有环境变量名，没有形如 sk-xxx 的明文
grep -n -E 'apiKey|api_key' config/config.example.json config/config.json.example
```

### 1.4 真实运行期数据未入库

- [ ] 会话历史（`data/sessions/*.jsonl`，含真实对话内容）未被跟踪。
- [ ] 配对凭据（`data/aihub/credentials.json`）与实例号未被跟踪。
- [ ] 删除前备份与每小时快照（`data/backups/`）未被跟踪。

```bash
# 预期：全部被忽略，逐条打印命中的规则
git check-ignore -v \
  data/sessions/20261231-191748-245c.jsonl \
  data/aihub/credentials.json \
  data/backups

# 预期：只列出被忽略的目录名，没有任何 data/ 下的文件进入待提交清单
git ls-files -o --exclude-standard | grep -E '^data/' ; echo "exit=$?（1=干净）"
```

### 1.5 构建产物与缓存未入库

- [ ] `src/bin/`（编译输出）未入库。
- [ ] `src/probe`（`go build ./cmd/probe` 的产物，9 MB 未 strip ELF）未入库。
      注意它的**源码** `src/cmd/probe/main.go` **必须保留**。
- [ ] `tmp/`（含 `dsh-mobile-plugin` 上游副本、GOCACHE/GOMODCACHE、历史 alpha 二进制）未入库。

```bash
# 预期：逐条被忽略
git check-ignore -v src/bin/kite-agent src/probe tmp/gocache

# 预期：仓库内不存在名为 probe 的可执行文件被跟踪
git ls-files | grep -E '(^|/)probe$' ; echo "exit=$?（1=干净）"
```

---

## 2. 反编译产物

- [ ] **未**上传任何 app-apk 反编译产物。
- [ ] 仓库内**没有**任何指向反编译产物的路径、说明或引用。

```bash
# 预期：无输出
git ls-files | grep -i -E 'apk|decompil|jadx|apktool'
grep -rni -E 'app-apk|反编译|jadx|apktool' --exclude-dir=.git . | grep -v '^\./docs/open-source-checklist.md'
```

> 说明：本清单文件自身会提到这些关键词，所以上面的 grep 排除了本文件。

---

## 3. 第三方许可

- [ ] [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md) 已包含以下三方的声明：
  - **DeepSeek Harness** —— Copyright (c) 2026 DeepSeek，MIT
  - **dsh-mobile-plugin** —— Copyright (c) 2026 WNLUO，MIT
  - **`github.com/skip2/go-qrcode`** —— MIT（`go.mod` 里唯一的外部依赖）
- [ ] 每处都附了 **MIT 许可要点全文**（不只是名字）。
- [ ] 明确写了「本项目是**独立实现**，与上述项目无隶属/合作关系」。
- [ ] **网页控制台静态文件**的来源、字节级差异与处置理由已写清
      （`src/internal/panel/assets/console.html` ← 上游 `lib/panel/index.html`，
      唯一差异是把内联 `type="module"` 脚本改为经典脚本）。

```bash
# 预期：三处版权行都能搜到
grep -n "Copyright (c) 2026 DeepSeek\|Copyright (c) 2026 WNLUO\|Copyright (c) 2027 KiteAgent" \
  LICENSE THIRD_PARTY_NOTICES.md

# 预期：go.mod 只有这一个外部依赖（若有新增，必须补进 NOTICES）
cd src && go list -m all
```

> ⚠️ **新增依赖时**必须回到本清单补登，并确认其许可与 MIT 兼容；
> 引入 GPL / AGPL 等强 copyleft 依赖需要重新评估许可策略。

---

## 4. README 与实际一致

README 写的是**对外承诺**，必须与代码实际能力一致。逐条核对：

- [ ] **Go 版本**：README 写「需要 Go 1.27 或更高」，与 `src/go.mod` 的 `go 1.27` 一致。
- [ ] **内存数据**：README 写「启动后 RSS 约 11 MB」，来源是 `docs/alpha.md` 的实测记录；
      若后续版本性能变化，需要同步更新。
- [ ] **工具清单**：README 列出的工具与 `src/internal/tool/` 里的实际工具一致
      （`read` / `write` / `edit` / `glob` / `grep` / `list` / `shell` / `task` /
      `todo_write` / `todo_read` / `ask_user_question` / `read_image` / `apply_patch`）。
- [ ] **已知限制**：README 的「已知限制」段落**没有删减**，尤其是
      `web_search`/`web_fetch` 未包含、`read_image` 模型看不到像素、`shell` 无系统级沙箱。
- [ ] **配对说明**：配对流程与代码一致（`POST /api/mobile/v1/pair` 与别名 `/__lan_pair`、
      `dshpair://` 二维码、6 位配对码、凭据落盘 `data/aihub/credentials.json`、
      `-pairing deny` 可拒绝新配对）。
- [ ] **免责声明**：明确写了与 DeepSeek / AI-HUB **无官方隶属关系**、按「原样」提供。
- [ ] **健康检查端点**：README 里写的是 `/api/mobile/v1/health`（公开、无需凭据），
      与 `src/internal/aihub/server.go` 的注册一致。

核对命令与预期：

```bash
# 预期：go 指令为 1.27
grep -n '^go ' src/go.mod

# 预期：README 提到的工具都能在源码里找到
grep -o '`[a-z_]*`' README.md | tr -d '`' | sort -u | while read t; do
  grep -q "\"$t\"" src/internal/tool/*.go && echo "OK   $t" || echo "CHECK $t"
done

# 预期：健康检查端点确实注册为公开路由
grep -n 'APIBase+"health"' src/internal/aihub/server.go
grep -n 'PublicRoutes\[APIBase+"health"\]' src/internal/aihub/server.go
```

### 4.1 本地等价验证（CI 命令）

CI 跑的是 `go vet ./...` 与 `go test ./...`。推送前可在本地跑一遍等价命令：

```bash
cd src
go vet ./...     # 预期：无输出（0 退出码）
go test ./...    # 预期：全部 ok，无 FAIL
```

**已验证**（2027-01-01，go1.27.5 linux/arm64）：`go vet ./...` 无输出、退出码 0。

### 4.2 Release workflow 的构建命令

workflow 的交叉编译命令已在本地用同等参数验证过：

```bash
cd src
for ARCH in arm64 amd64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH \
    go build -trimpath -ldflags "-s -w -X main.version=0.1.0" \
    -o /tmp/kite-agent-linux-$ARCH .
done
sha256sum /tmp/kite-agent-linux-* > /tmp/sha256sums.txt && sha256sum -c /tmp/sha256sums.txt
```

**已验证**（2027-01-01）：两个架构均构建成功（arm64 13 MB、amd64 14 MB），
`sha256sum -c` 输出两个 `OK`。

> 未验证：workflow **在 GitHub Actions 环境中**能否跑通（见第 0 节第 2、3 条）。

---

## 5. 其他确认项

- [ ] **`config/systemd/` 下的 unit 与备份脚本随仓库分发**（这是有意为之）。
      里面**只有通用路径**（数据目录默认 `/var/lib/kite-agent`，可用 `KITE_DATA_DIR` 覆盖），
      **没有密钥、没有内网地址、没有主机名**。这条已核对通过。
- [ ] **`docs/internal-status.md`** 是保留的早期内部记录（含与同类方案的内存对比实测、
      目标环境硬约束）。确认其内容可以公开；若不妥，删除该文件并同步 README 的引用。
- [ ] **`docs/` 里的其他文档**（架构决策、协议规范、排错记录）确认可以公开。
      其中可能包含与第三方实现的逐字段对照，属于技术兼容性讨论，但请自行复核措辞。
- [ ] **`.gitignore` 中已排除**：`bin/`、`tmp/`、`data/`、`config/config.json`、
      `*.env`、`*credentials*`、`pair*.json`、`node_modules/`、编辑器配置、macOS/Windows 垃圾文件。
- [ ] **未初始化远程、未 commit、未 push** —— 本清单执行完毕后再决定何时 commit。

### 5.1 当前被忽略的完整清单

```bash
# 预期：恰好 5 行
git status --short --ignored | grep '^!!'
```

```
!! config/config.json
!! data/
!! src/bin/
!! src/probe
!! tmp/
```

### 5.2 当前待提交清单

```bash
# 预期：135 个文件
git ls-files -o --exclude-standard | wc -l
```

| 目录 | 数量 |
| --- | --- |
| `src/` | 93 |
| `docs/` | 30 |
| `config/` | 5 |
| `.github/` | 2 |
| 根目录（README / LICENSE / .gitignore / THIRD_PARTY_NOTICES） | 4 |
| `scripts/` | 1 |
| `tests/` | 1 |
| **合计** | **135** |

`config/` 下的 5 个文件（均已扫描，无密钥）：

| 文件 | 说明 |
| --- | --- |
| `config/config.example.json` | 新建的配置模板（密钥用环境变量名占位，带 `_comment_*` 字段说明） |
| `config/config.json.example` | 项目早期就有的示例配置 |
| `config/systemd/kite-agent-backup-hourly.sh` | 每小时会话快照脚本（无密钥） |
| `config/systemd/kite-agent-backup.service` | 快照服务的 systemd unit |
| `config/systemd/kite-agent-backup.timer` | 对应的 timer |

---

## 6. 推送步骤（确认以上全部通过后）

1. 在 GitHub 网页上创建仓库 `KiteAgent/kite-agent`（私有），**不要**勾选初始化 README / .gitignore
   （避免与本地历史分叉）。
2. 本地提交：

   ```bash
   git add -A
   git status --short          # 再确认一次：不应出现 config.json / data/ / tmp/ / src/bin/ / src/probe
   git commit -m "chore: 开源仓库结构（README、LICENSE、配置模板、CI/Release workflow）"
   ```

   > 提交前务必确认 `git status --short` 里**没有** `config/config.json`、`data/`、`tmp/`、
   > `src/bin/`、`src/probe`。若出现，先查 `.gitignore` 是否被改坏。

3. 推送认证用环境变量方式，**不要**把 token 写进 URL：

   ```bash
   # 方式一：GIT_ASKPASS 脚本从环境变量读
   export GIT_ASKPASS=/path/to/askpass.sh   # 脚本内容：echo "$GH_TOKEN"
   export GH_TOKEN=...                      # 只在当前 shell 环境里，不落盘
   git remote add origin https://github.com/KiteAgent/kite-agent.git
   git push -u origin main

   # 方式二：禁用 credential helper，避免 token 被写进任何配置文件
   git -c credential.helper= push -u origin main
   ```

4. 推送后核对：

   ```bash
   git remote -v        # 预期：URL 中不含 token
   git config --local --list | grep -i -E 'token|password'   # 预期：无输出
   ```

5. 到 GitHub 网页确认：仓库文件列表中**没有** `config/config.json`、`data/`、`tmp/`、
   `src/bin/`、`src/probe`；Action 首次运行结果符合预期。

---

## 7. 推送后

- [ ] **轮换推送用的 token**（或确认其权限已收窄到本仓库）。
- [ ] 确认 GitHub 上仓库可见性符合预期（预期为私有）。
- [ ] 观察首次 CI 运行结果；若 `go-version: '1.27.x'` 不可用，改为实际可用版本并更新本文件第 0 节。
- [ ] 把本次开源准备的过程与结论补记到 `docs/`（按 `rules.md` 第六节第 5 条）。
