#!/usr/bin/env bash
# kite-agent 构建脚本
#
# 职责：
#   - 在容器（编辑环境）里交叉编译 arm64 静态二进制
#   - 产物落在 src/bin/kite-agent，可直接拷到目标机器运行
#
# 用法：
#   bash scripts/build.sh              # 构建
#   bash scripts/build.sh --size       # 构建并打印体积
#
# 设计说明见 docs/language-decision.md 第 3 节。
set -euo pipefail

PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SRC_DIR="$PROJECT_DIR/src"

# 工具链优先级：$GOROOT/bin/go → PATH 里的 go
# （不写死任何本机绝对路径，换台机器照样能构建）
if [[ -n "${GOROOT:-}" && -x "$GOROOT/bin/go" ]]; then
  GO="$GOROOT/bin/go"
else
  GO="$(command -v go || true)"
  if [[ -z "$GO" ]]; then
    echo "错误：找不到 go 工具链" >&2
    echo "请安装 Go（见 src/go.mod 里的版本要求），或设置 GOROOT 指向工具链目录。" >&2
    exit 1
  fi
fi

# 缓存与模块目录留在工作区内，不写 ~/.cache
export GOCACHE="${GOCACHE:-$PROJECT_DIR/tmp/gocache}"
export GOMODCACHE="${GOMODCACHE:-$PROJECT_DIR/tmp/gomodcache}"
export GOPATH="${GOPATH:-$PROJECT_DIR/tmp/gopath}"
export GOFLAGS="${GOFLAGS:-}"
export GOOS=linux
export GOARCH=arm64
export CGO_ENABLED=0
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOTOOLCHAIN=local

mkdir -p "$GOCACHE" "$GOMODCACHE" "$GOPATH" "$SRC_DIR/bin"

VERSION="${VERSION:-$(date +%Y%m%d)}"
OUT="$SRC_DIR/bin/kite-agent"

echo "go:        $($GO version)"
echo "target:    $GOOS/$GOARCH (CGO_ENABLED=$CGO_ENABLED)"
echo "output:    $OUT"

cd "$SRC_DIR"
"$GO" build \
  -trimpath \
  -ldflags "-s -w -X main.version=$VERSION" \
  -o "$OUT" \
  .

echo
echo "=== 产物 ==="
ls -lh "$OUT"
echo "体积：$(du -h "$OUT" | cut -f1)（strip 后）"

if [[ "${1:-}" == "--size" ]]; then
  echo
  echo "=== 对比 DSH ==="
  echo "kite-agent : $(du -h "$OUT" | cut -f1)"
  echo "DSH        : 290 MB (node_modules) + 56 KB 核心"
fi
