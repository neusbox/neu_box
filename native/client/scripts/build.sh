#!/bin/sh
# neubox 的独立构建入口（随源码构建，不进发布包）。
# 产物: ./neubox（不入库，不生成校验和）。
#
#   ./scripts/build.sh                  本机架构
#   GOARCH=arm64 ./scripts/build.sh     交叉构建
#   NEUBOX_GO=$HOME/go/bin/go ./scripts/build.sh
#   NEUBOX_VERSION=0.6.0 ./scripts/build.sh
#
# 客户端不需要 Worker 源码树才能编译：版本字符串只用于展示与排错。默认取
# `build.sh` 旁边的 git 描述；没有 git 时退化为 dev。顶层构建
# （deploy/build_release.py）仍可显式注入同一个展示值，但任何一方都不因业务
# 版本字符串不同而拒绝构建或工作 —— 兼容性由 API 版本和真实能力决定。
#
# 工具链要求由 go.mod 的 go 指令保证；GOTOOLCHAIN=local 禁止自动下载新工具链，
# 所以过旧的 go 会直接构建失败，而不是悄悄换一个版本去编译。
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "$ROOT/../.." && pwd)"
cd "$ROOT"

GO_BIN="${NEUBOX_GO:-go}"
TARGET=./cmd/neubox

if ! command -v "$GO_BIN" >/dev/null 2>&1; then
    echo "error: 找不到 $GO_BIN（可用 NEUBOX_GO 指定路径）" >&2
    exit 1
fi

VERSION="${NEUBOX_VERSION:-}"
if [ -z "$VERSION" ]; then
    VERSION="$(git -C "$REPO_ROOT" describe --tags --always --dirty 2>/dev/null || true)"
fi
if [ -z "$VERSION" ]; then
    VERSION="dev"
fi

ARCH="${GOARCH:-$("$GO_BIN" env GOARCH)}"
# version 变量住在 internal/cli，-X 必须给完整 import 路径。
VERSION_SYMBOL=github.com/neusbox/neu_box/native/client/internal/cli.version

CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" GOTOOLCHAIN=local \
    "$GO_BIN" build -trimpath -buildvcs=false -tags=netgo,osusergo \
    -ldflags "-s -w -X $VERSION_SYMBOL=$VERSION" \
    -o neubox "$TARGET"
