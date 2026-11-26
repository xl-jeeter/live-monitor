#!/usr/bin/env bash
# 真机探针：对四个范例房间各查询一次，打印解析结果。
#
# 用法：
#   ./scripts/probe.sh                 # 自动编译并调用 cmd/probe
#   PROBE_BIN=/path/to/probe ./scripts/probe.sh   # 用已编译好的二进制
#   ./scripts/probe.sh bilibili huya   # 只测指定平台
#
# 依赖：Go 1.22+（无 CGO）
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

# 国内网络默认走 goproxy.cn
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

BIN="${PROBE_BIN:-}"
if [[ -z "$BIN" ]]; then
  echo "==> 编译探针工具 cmd/probe"
  BIN="$(mktemp -d)/probe"
  go build -o "$BIN" ./cmd/probe
fi

# 四个范例房间（来自需求文档）
declare -A ROOMS=(
  [bilibili]="1883358196"
  [douyin]="768392702185"
  [huya]="10188"
  [douyu]="9263298"
)
ORDER=(bilibili douyin huya douyu)

if [[ $# -gt 0 ]]; then
  ORDER=("$@")
fi

echo
echo "直播监控 · 真机探测  $(date '+%Y-%m-%d %H:%M:%S %Z')"
echo "=========================================="
"$BIN" -platforms "$(IFS=,; echo "${ORDER[*]}")" \
  -bilibili "${ROOMS[bilibili]}" \
  -douyin "${ROOMS[douyin]}" \
  -huya "${ROOMS[huya]}" \
  -douyu "${ROOMS[douyu]}"
