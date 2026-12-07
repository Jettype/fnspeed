#!/usr/bin/env bash
# fnspeed 构建脚本：交叉编译双架构，交给官方 fnpack 打包并签名。
#
# 依赖：go 1.21+、fnpack 1.3.4+、python3 + Pillow（仅用于生成图标）
#
# 为什么不再手搓 tar：
#   fnOS v1.2.1202 起手动安装会校验 fpk 签名，且只有签名包才能继续收到商店
#   在线更新推送。签名只能由 fnpack 产出（它同时负责 app.tgz、manifest 里的
#   checksum，以及 META-INF/{signature.json,checksums.json,developer.crt}），
#   自己 tar 出来的包装不上。
#
# 工程结构（fnpack 只认这几个路径，其余一律不进包）：
#   <proj>/manifest
#   <proj>/ICON.PNG  <proj>/ICON_256.PNG
#   <proj>/app/          → 解压到安装后的 target/，二进制与 ui/ 都在这里
#   <proj>/cmd/          → 生命周期脚本
#   <proj>/config/       → privilege / resource
#
#   注意：根目录的 fnspeed.sc 不在白名单里，会被 fnpack 静默丢弃。1.7.0 起
#   fnOS 侧不再声明 port-config（服务只绑 127.0.0.1、走统一网关，本来不需要
#   防火墙规则），config/resource 里对应的 port-config 段已一并删除。
#
# 用法：
#   ./build.sh            签名打包（读 fnpack 里已导入的开发者证书）
#   ./build.sh --nosign   不签名，仅 CI / 本地调试用，产物不可分发

set -euo pipefail

APP="fnspeed"
VER="1.7.0"
ROOT="$(cd "$(dirname "$0")" && pwd)"
SRC="$ROOT/src"
SINK="$ROOT/sink"
BUILD="$ROOT/.build"
DIST="$ROOT/dist"

SIGN_ARGS=""
for arg in "$@"; do
  case "$arg" in
    --nosign) SIGN_ARGS="--nosign" ;;
    -h|--help) sed -n '2,26p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "未知参数：$arg（可用：--nosign）" >&2; exit 2 ;;
  esac
done

FNPACK="${FNPACK:-fnpack}"
if ! command -v "$FNPACK" >/dev/null 2>&1; then
  echo "找不到 fnpack。安装：https://static2.fnnas.com/fnpack/fnpack-1.3.4-windows-amd64" >&2
  exit 1
fi

rm -rf "$BUILD"
mkdir -p "$BUILD" "$DIST"
# 只清旧的包，dist 里的配置清单/截图是交付物，留着
rm -f "$DIST"/fnspeed_*.fpk

echo "==> 生成图标"
if command -v python3 >/dev/null 2>&1; then
  python3 "$ROOT/tools/make_icons.py" || echo "    图标生成失败，沿用已有 ICON"
else
  echo "    未找到 python3，跳过"
fi

echo "==> 编译 sink（本机上传测试用）"
mkdir -p "$BUILD/sink"
for arch in amd64 arm64; do
  ( cd "$SINK" && GOOS=linux GOARCH=$arch CGO_ENABLED=0 \
      go build -trimpath -ldflags="-s -w" -o "$BUILD/sink/fnspeed-sink-$arch" . )
done
cp "$BUILD/sink/fnspeed-sink-amd64" "$ROOT/sink/fnspeed-sink" 2>/dev/null || echo "    (sink 正在运行，跳过覆盖)"

build_pkg() {
  local arch=$1 platform=$2
  local proj="$BUILD/pkg-$arch"

  echo "==> 编译 $arch"
  # app/ 就是安装后的 target/：二进制直接放 app/ 根下。
  # -X 把版本号注入二进制：运行时用它做云端清单的 minAppVersion 比对，
  # 也省得界面上再维护第三份版本号。
  mkdir -p "$proj/app/ui/images" "$proj/cmd" "$proj/config"
  # 官方打包检查要求 wizard/ 存在；空目录即可（fnpack create 生成的就是空目录）
  mkdir -p "$proj/wizard"
  ( cd "$SRC" && GOOS=linux GOARCH=$arch CGO_ENABLED=0 \
      go build -trimpath \
        -ldflags="-s -w -X main.appVersion=$VER" \
        -o "$proj/app/fnspeed" . )

  # 桌面入口必须落在 app/ui/ 下（manifest 的 desktop_uidir = ui 相对于应用
  # 目录解析）。历史上只在 fpk 顶层放过 ui/，应用中心读不到 → 桌面永远没有
  # 入口，这条别再回退。
  cp "$ROOT/ui/config"     "$proj/app/ui/config"
  cp "$ROOT/ICON.PNG"      "$proj/app/ui/images/icon_64.png"
  cp "$ROOT/ICON_256.PNG"  "$proj/app/ui/images/icon_256.png"
  # 兼容 {0} 占位符被替换成 "64"/"256" 之外的连字符写法
  cp "$ROOT/ICON.PNG"      "$proj/app/ui/images/icon-64.png"
  cp "$ROOT/ICON_256.PNG"  "$proj/app/ui/images/icon-256.png"

  # cmd：main / install_* / upgrade_* / uninstall_* / config_* + common
  cp "$ROOT"/cmd/* "$proj/cmd/"
  chmod 755 "$proj/cmd/"* 2>/dev/null || true

  # config：privilege / resource
  cp "$ROOT/config/privilege" "$proj/config/privilege"
  cp "$ROOT/config/resource"  "$proj/config/resource"

  # 根图标（应用中心列表用；与 app/ui/images/ 下的不是同一份）
  cp "$ROOT/ICON.PNG"     "$proj/ICON.PNG"
  cp "$ROOT/ICON_256.PNG" "$proj/ICON_256.PNG"

  # manifest：只改 platform。checksum 由 fnpack 按 app.tgz 实算后写入，
  # 这里绝不能带一份进来（带了会被覆盖，留着只会误导后来人）。
  sed -e "s/^platform .*/platform                = $platform/" \
      "$ROOT/manifest" > "$proj/manifest"

  echo "==> 打包 $arch（$platform）"
  # 在 proj 里跑，产物 fnspeed.fpk 就落在 proj 里，不用猜 fnpack 的输出目录
  ( cd "$proj" && "$FNPACK" build $SIGN_ARGS )

  local out="$DIST/${APP}_${platform}_${VER}.fpk"
  mv "$proj/$APP.fpk" "$out"

  # 兜底自检：这三条任一不成立，包就是废的，没必要等装到 NAS 上才发现
  # 注意：不要写成 `tar tzf ... | grep -q`。set -o pipefail 下 grep -q 命中即退出，
  # 上游 tar 收到 SIGPIPE 返回非 0，管道整体被判失败 —— 曾两次误报「缺少 ui/config」。
  # 先落临时文件，再对文件 grep，既没有 SIGPIPE，也能重复检查。
  # 写到 $BUILD 下而不是 mktemp：本脚本不做逐文件删除（部分环境对 rm 有安全策略），
  # 这个文件随下次 `rm -rf "$BUILD"` 一并清掉。
  local entries="$BUILD/entries-$arch.txt"
  tar tzf "$out" >"$entries" || { echo "无法列出包内容" >&2; exit 1; }
  grep -qx 'manifest' "$entries"   || { echo "缺少 manifest" >&2; exit 1; }
  grep -qx 'app.tgz' "$entries"    || { echo "缺少 app.tgz" >&2; exit 1; }
  if [ -z "$SIGN_ARGS" ]; then
    grep -qx 'META-INF/signature.json' "$entries" \
      || { echo "未签名（fnpack 里没有已导入的开发者证书？）" >&2; exit 1; }
  fi
  # fnpack 打的 app.tgz 条目不带 ./ 前缀（自己 tar 时带），两种都接受
  tar xzOf "$out" app.tgz | tar tzf - >"$entries" \
    || { echo "无法列出 app.tgz 内容" >&2; exit 1; }
  grep -qE '^(\./)?ui/config$' "$entries" \
    || { echo "app.tgz 里没有 ui/config，装上去桌面点不开" >&2; exit 1; }

  echo "    产出 $out ($(du -h "$out" | cut -f1))"
}

build_pkg amd64 x86
build_pkg arm64 arm

echo
echo "==> 完成"
ls -lh "$DIST"
echo
if [ -z "$SIGN_ARGS" ]; then
  echo "已签名（证书来自 fnpack cert import）"
else
  echo "！！未签名包，仅供本地调试，不可分发给用户、不可提交商店"
fi
echo
echo "安装：fnOS 应用中心 → 手动安装 → 选择对应架构的 .fpk"
echo "访问：桌面「带宽压测」图标（走 fnOS 统一网关，服务只监听 127.0.0.1）"
