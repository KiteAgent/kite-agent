# 第三方声明（THIRD_PARTY_NOTICES）

本项目 **kite-agent** 是独立实现，但参考了以下 MIT 许可的开源项目，并在仓库中包含了
其中一份项目的静态资源。为遵守 MIT 许可「保留版权声明与许可全文」的要求，
在此逐项声明。

本项目自身以 MIT 许可发布，见 [LICENSE](LICENSE)。

---

## 1. DeepSeek Harness（简称 DSH）

| 项 | 内容 |
| --- | --- |
| 版权 | Copyright (c) 2026 DeepSeek |
| 许可 | MIT |
| 参考方式 | 参考其架构与提示词设计 |

**本项目的做法**：参考了 DSH 的整体分层（模型调用 / 工具循环 / 会话存储 / 权限闸门）、
以及系统提示的写法。**没有复制其代码**，agent 内核是用 Go 从零实现的独立代码库。
详细的逐条对照见 [docs/prompt-borrowing.md](docs/prompt-borrowing.md)。

### MIT 许可要点（DSH）

> MIT License
>
> Copyright (c) 2026 DeepSeek
>
> Permission is hereby granted, free of charge, to any person obtaining a copy
> of this software and associated documentation files (the "Software"), to deal
> in the Software without restriction, including without limitation the rights
> to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
> copies of the Software, and to permit persons to whom the Software is
> furnished to do so, subject to the following conditions:
>
> The above copyright notice and this permission notice shall be included in all
> copies or substantial portions of the Software.
>
> THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
> IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
> FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
> AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
> LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
> OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
> SOFTWARE.

---

## 2. dsh-mobile-plugin

| 项 | 内容 |
| --- | --- |
| 版权 | Copyright (c) 2026 WNLUO |
| 许可 | MIT |
| 参考方式 | 参考其移动端协议契约；并包含其网页控制台静态资源 |

**本项目的做法**：

1. **协议复刻**：AI-HUB 移动端 v2 协议（配对密钥 HKDF-SHA256、会话密钥派生、
   AES-256-GCM 信封、规范串与 HMAC 签名）是用 Go **独立重写**的，
   以对方公开的协议契约与官方测试向量为依据。用官方向量逐字节验证通过后，
   手机端无需修改即可对接。这是**独立实现**，不是对原实现的移植或包装。
2. **静态资源（网页控制台）**：仓库中的 `src/internal/panel/assets/console.html`
   是对方的网页控制台**构建产物**，被 `go:embed` 打包进二进制一起分发。

   **来源与差异（已核实）**：

   | 项 | 内容 |
   | --- | --- |
   | 上游产物 | `dsh-mobile-plugin` 的 `lib/panel/index.html`（由该项目的 `React/` 源码经 `pnpm build` 生成） |
   | 本仓库文件 | `src/internal/panel/assets/console.html` |
   | 上游大小 | 4,270,599 字节 |
   | 本仓库大小 | 4,273,444 字节（相差 2,845 字节） |
   | 差异内容 | **唯一功能性差异**：把上游的 `<script type="module">` 改为经典 `<script>`，并把内联脚本从 `<head>` 挪到 `</body>` 之前 |
   | 改差原因 | 内联 module 脚本在 iOS 15.8 Safari 上不执行，且 module 的错误不进 `window.onerror`，表现为「控制台白屏、静默失败」。详见 [docs/sse-and-panel-parity.md](docs/sse-and-panel-parity.md) 第四节 |
   | 打包痕迹 | 文件内可见 `tailwindcss`、`dsh-mobile-plugin`、`WNLUO`、`ai-hub.wnluo.com` 等上游构建标识 |

   **已做的安全检查**：扫描过 API key / token 特征，**未发现**；
   文件中唯一的内网地址是 `192.168.1.20`，经核实是**界面占位文案**
   （`panel.address.lanPlaceholder`，即「例如 192.168.1.20」），不是真实部署地址。

   **能否由本仓库重新生成**：**不能**。本仓库不含该控制台的 `React/` 源码与前端构建链
   （无 `package.json` / 构建脚本），它只能从上游项目的构建产物复制而来。

   **处置建议**：**保留现状**（复制进来的产物 + 随仓库分发），理由：
   `src/internal/panel/*.go` 用 `//go:embed assets/console.html` 在**编译期**嵌入该文件，
   删掉会直接编译失败；改为构建期下载/生成会引入网络依赖与供应链风险，
   也会让「`go build` 即可产出可运行二进制」这个特性失效。
   若将来想摆脱这个第三方产物，正确做法是**在本仓库内自建一套控制台前端**
   （引入源码与构建链），而不是删掉这个文件。

### MIT 许可要点（dsh-mobile-plugin）

> MIT License
>
> Copyright (c) 2026 WNLUO
>
> Permission is hereby granted, free of charge, to any person obtaining a copy
> of this software and associated documentation files (the "Software"), to deal
> in the Software without restriction, including without limitation the rights
> to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
> copies of the Software, and to permit persons to whom the Software is
> furnished to do so, subject to the following conditions:
>
> The above copyright notice and this permission notice shall be included in all
> copies or substantial portions of the Software.
>
> THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
> IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
> FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
> AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
> LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
> OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
> SOFTWARE.

---

## 3. 第三方 Go 依赖

以下依赖通过 Go module 引入，随二进制一起编译分发。各依赖的版权与许可文本以其
源码仓库中的 `LICENSE` 文件为准（可用 `go mod graph` 或 `go list -m all` 复核）。

| 模块 | 用途 | 许可 |
| --- | --- | --- |
| `github.com/skip2/go-qrcode` | 生成配对二维码（服务端把二维码画成 SVG 交给控制台显示） | MIT |

### 如何复核

```bash
cd src
go list -m all                # 列出全部模块依赖
go mod graph                  # 查看依赖关系
```

> ⚠️ 新增依赖时请同步更新本文件。发布前请确认每个依赖的许可与 MIT 兼容；
> 若引入 GPL / AGPL 等强 copyleft 依赖，需要重新评估本项目的许可策略。

---

## 独立性说明

本项目**不是**上述任一项目的官方组成部分、分支或衍生发行版，与
**DeepSeek**、**AI-HUB**、**dsh-mobile-plugin** 的作者及关联方
**不存在任何隶属、合作或背书关系**。

上述项目的名称与商标归各自权利人所有，本文件中的引用仅为履行 MIT 许可的署名要求
并说明兼容性来源。本项目的实现、缺陷与兼容性声明均由本项目维护者独立负责。
