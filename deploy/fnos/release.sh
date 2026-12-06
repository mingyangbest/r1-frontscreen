#!/bin/bash
# 飞牛官方形式打包：开发者证书签名 → 打包 → 解包校验 → 输出上架用文件。
#
# 前置（一次性）：
#   1. developer.fnnas.com 注册开发者账号，申请开发者证书
#   2. fnpack cert import -key developer.key -crt developer.crt
#   3. fnpack cert status  应当不再是 "not configured"
#
# 用法：
#   ./release.sh              # 正式签名包（上架用）
#   NOSIGN=1 ./release.sh     # 未签名本地包（仅自测，不可上架）
set -euo pipefail

cd "$(dirname "$0")"

VERSION=$(awk -F'=' '/^version/{gsub(/[[:space:]]/,"",$2); print $2}' manifest)
# 允许外部注入（CI/rsync 到无 .git 的构建目录时用 COMMIT=xxx ./release.sh）
COMMIT="${COMMIT:-$(git -C ../.. rev-parse --short HEAD 2>/dev/null || echo unknown)}"

echo "==> 版本 $VERSION · 提交 $COMMIT"

if [ "${NOSIGN:-0}" = "1" ]; then
  echo "==> NOSIGN=1：生成未签名包（仅本地自测，禁止上架）"
else
  STATUS=$(fnpack cert status 2>&1 || true)
  if echo "$STATUS" | grep -q "not configured"; then
    cat >&2 <<'EOF'
✗ 缺少开发者证书，无法生成可上架的签名包。

  1. 打开 https://developer.fnnas.com 注册/登录开发者账号
  2. 申请开发者证书，下载 developer.key 与 developer.crt
  3. 导入：
       fnpack cert import -key ./developer.key -crt ./developer.crt
  4. 复查：
       fnpack cert status
  5. 重新执行本脚本

  仅本机自测可以先用：NOSIGN=1 ./release.sh
EOF
    exit 2
  fi
  echo "==> 证书已配置（$(echo "$STATUS" | head -1)）"
fi

# 版本与 CHANGELOG 对齐检查：manifest 版本必须出现在 CHANGELOG 里
if ! grep -q "^## \[v$VERSION\]" ../../CHANGELOG.md; then
  echo "✗ CHANGELOG.md 里没有 [v$VERSION] 段落，先补更新日志再打包" >&2
  exit 3
fi

NOSIGN_FLAG=0
[ "${NOSIGN:-0}" = "1" ] && NOSIGN_FLAG=1

echo "==> 编译并打包"
NOSIGN=$NOSIGN_FLAG COMMIT=$COMMIT VERSION=$VERSION ./build.sh

FPK=./r1-frontscreen.fpk
[ -f "$FPK" ] || { echo "✗ 未生成 $FPK" >&2; exit 4; }

# ---- 解包校验：manifest / 权限 / 二进制版本 ----
CHECK=$(mktemp -d)
trap 'rm -rf "$CHECK"' EXIT
tar xzf "$FPK" -C "$CHECK"
(
  cd "$CHECK"
  grep -q "version *= *$VERSION" manifest || { echo "✗ 包内 manifest 版本不符" >&2; exit 5; }
  grep -q '"input"' config/privilege || { echo "✗ 包内 privilege 缺 input 组" >&2; exit 6; }
  grep -q 'chown r1-frontscreen' cmd/install_callback || { echo "✗ 包内 install_callback 缺 chown" >&2; exit 7; }
  mkdir appx && tar xzf app.tgz -C appx
  ./appx/bin/r1-toolbox --version | grep -q "$VERSION" || { echo "✗ 包内二进制版本不符" >&2; exit 8; }
)
echo "==> 包内校验通过（manifest / privilege / install_callback / 二进制）"

SHA=$(sha256sum "$FPK" | awk '{print $1}')
echo "$SHA  r1-frontscreen.fpk" > r1-frontscreen.fpk.sha256

echo
echo "===== 打包完成 ====="
echo "版本   : $VERSION"
echo "文件   : $(pwd)/r1-frontscreen.fpk ($(du -h "$FPK" | cut -f1))"
echo "sha256 : $SHA"
echo "签名   : $([ "$NOSIGN_FLAG" = "1" ] && echo '未签名（仅自测）' || echo '已签名（可上架）')"
echo
echo "上架材料：../../release-v$VERSION/（提交说明、图标、截图）"
