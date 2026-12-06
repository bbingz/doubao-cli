#!/bin/bash

# 定义颜色
RED='\033[0;31m'
GREEN='\033[0;32m'
WHITE='\033[0;37m'
NC='\033[0m' # 无颜色

# 定义操作系统和架构列表
OS_LIST=("windows" "linux" "darwin" "freebsd")
ARCH_LIST=("amd64" "arm64" "386" "arm" "loong64")

# 创建构建目录
mkdir -p ./build

# 混淆构建：garble 会把包路径、符号名和字符串字面量一起打散，
# 编译产物里不再出现 github.com/komari-monitor/... 这类可归因字符串。
# GARBLE=0 可关闭，便于本地调试。
GARBLE_BIN="${GARBLE_BIN:-$(command -v garble 2>/dev/null || true)}"
USE_GARBLE="${GARBLE:-1}"
if [ "$USE_GARBLE" = "1" ] && [ -n "$GARBLE_BIN" ]; then
  BUILD_CMD="$GARBLE_BIN -literals -tiny"
else
  BUILD_CMD="go"
  echo "NOTE: garble not found or disabled; building without obfuscation."
fi

# 获取当前版本
VERSION=$(git describe --tags --abbrev=0 2>/dev/null || echo "dev")

# 发布产物前缀与仓库：fork 用同名产物发布，自动更新才不会断
ASSET_PREFIX="${ASSET_PREFIX:-doubao-cli}"
FORK_REPO="${FORK_REPO:-bbingz/doubao-cli}"
if [ -z "$FORK_REPO" ]; then
  echo "WARNING: FORK_REPO is empty; auto-update will be disabled in this build."
fi
LDFLAGS="-s -w -X github.com/komari-monitor/komari-agent/update.CurrentVersion=${VERSION} -X github.com/komari-monitor/komari-agent/update.AssetPrefix=${ASSET_PREFIX} -X github.com/komari-monitor/komari-agent/update.Repo=${FORK_REPO}"

# 初始化失败列表
FAILED_BUILDS=()

# 遍历操作系统和架构组合
for GOOS in "${OS_LIST[@]}"; do
  for GOARCH in "${ARCH_LIST[@]}"; do
    # 排除仅由 Linux 支持的 loong64，以及 windows/arm、darwin/386 和 darwin/arm
    if { [ "$GOOS" = "windows" ] && [ "$GOARCH" = "arm" ]; } || \
       { [ "$GOOS" = "darwin" ] && { [ "$GOARCH" = "386" ] || [ "$GOARCH" = "arm" ]; }; } || \
       { [ "$GOOS" != "linux" ] && [ "$GOARCH" = "loong64" ]; }; then
      continue
    fi

    echo -e "Building for $GOOS/$GOARCH..."

    # 设置输出二进制文件名
    BINARY_NAME="${ASSET_PREFIX}-${GOOS}-${GOARCH}"
    if [ "$GOOS" = "windows" ]; then
      BINARY_NAME="${BINARY_NAME}.exe"
    fi

    # 构建二进制文件
    env GOOS=$GOOS GOARCH=$GOARCH CGO_ENABLED=0 ${BUILD_CMD} build -buildvcs=false -trimpath -ldflags="$LDFLAGS" -o "./build/$BINARY_NAME"

    if [ $? -ne 0 ]; then
      echo -e "${RED}Failed to build for $GOOS/$GOARCH${NC}"
      FAILED_BUILDS+=("$GOOS/$GOARCH")
    else
      echo -e "${GREEN}Successfully built $BINARY_NAME${NC}"
    fi
  done
done

# 输出失败的构建
if [ ${#FAILED_BUILDS[@]} -ne 0 ]; then
  echo -e "\n${RED}The following builds failed:${NC}"
  for BUILD in "${FAILED_BUILDS[@]}"; do
    echo -e "${RED}- $BUILD${NC}"
  done
else
  echo -e "\n${GREEN}All builds completed successfully.${NC}"
fi

# 提示构建完成
echo -e "\nBinaries are in the ./build directory."
