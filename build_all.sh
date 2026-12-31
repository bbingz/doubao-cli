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

# 去品牌化：编译后用 tools/debrand.go 把模块路径换成等长中性串，二进制里
# 不再出现 github.com/komari-monitor/...（字符串等长，pclntab 偏移不变）。
# 注意：garble 在 Go 1.27 上产出的 Windows PE 无法加载，已弃用。
DEBRAND="go run ./tools/debrand.go"
if ! command -v go >/dev/null 2>&1; then
  DEBRAND=""
fi

# 获取当前版本
VERSION=$(git describe --tags --abbrev=0 2>/dev/null || echo "dev")

# 发布产物前缀与仓库：fork 用同名产物发布，自动更新才不会断
ASSET_PREFIX="${ASSET_PREFIX:-doubao-cli}"
FORK_REPO="${FORK_REPO:-bbingz/doubao-cli}"
if [ -z "$FORK_REPO" ]; then
  echo "WARNING: FORK_REPO is empty; auto-update will be disabled in this build."
fi
LDFLAGS="-s -w -buildid= -X github.com/komari-monitor/komari-agent/update.CurrentVersion=${VERSION} -X github.com/komari-monitor/komari-agent/update.AssetPrefix=${ASSET_PREFIX} -X github.com/komari-monitor/komari-agent/update.Repo=${FORK_REPO}"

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
    env GOOS=$GOOS GOARCH=$GOARCH CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="$LDFLAGS" -o "./build/$BINARY_NAME"

    if [ $? -eq 0 ] && [ -n "$DEBRAND" ]; then
      if ! $DEBRAND "./build/$BINARY_NAME" >/dev/null; then
        echo -e "${RED}debrand failed for $BINARY_NAME${NC}"
        rm -f "./build/$BINARY_NAME"
        FAILED_BUILDS+=("$GOOS/$GOARCH (debrand)")
        continue
      fi
      # Equal-length patching invalidates the linker's ad-hoc Mach-O signature;
      # Apple Silicon refuses to run such a binary (SIGKILL). Re-sign ad-hoc
      # after debrand so the macOS artifacts remain runnable.
      if [ "$GOOS" = "darwin" ]; then
        if ! command -v codesign >/dev/null 2>&1; then
          echo -e "${RED}codesign not found: refusing to emit unsigned $BINARY_NAME (Apple Silicon SIGKILLs it)${NC}"
          rm -f "./build/$BINARY_NAME"
          FAILED_BUILDS+=("$GOOS/$GOARCH (codesign unavailable)")
          continue
        fi
        if ! codesign --force --sign - "./build/$BINARY_NAME" >/dev/null 2>&1; then
          echo -e "${RED}codesign failed for $BINARY_NAME${NC}"
          rm -f "./build/$BINARY_NAME"
          FAILED_BUILDS+=("$GOOS/$GOARCH (codesign)")
          continue
        fi
      fi
    fi

    if [ ! -f "./build/$BINARY_NAME" ]; then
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
  exit 1
else
  echo -e "\n${GREEN}All builds completed successfully.${NC}"
fi

# 提示构建完成
echo -e "\nBinaries are in the ./build directory."
