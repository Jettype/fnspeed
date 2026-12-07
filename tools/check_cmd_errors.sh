#!/usr/bin/env bash
# 校验生命周期脚本的「用户可见错误」是否真的写进了 TRIM_TEMP_LOGFILE。
#
# 为什么需要这条：fnOS 把该文件的内容展示在安装/启动弹窗里。脚本只写自己的
# app.log 时，用户看到的是一个没有任何文字的弹窗 —— 1.7.0 系安装失败时正是
# 这个表现，无法判断是签名、版本还是包结构问题。
#
# 用法：bash tools/check_cmd_errors.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
# 不用 rm -rf：部分环境对递归删除有安全策略，逐文件删 + rmdir 足够且更可控
cleanup() {
    rm -f "$TMP"/cmd/* "$TMP"/visible.log "$TMP"/var/* "$TMP"/etc/* "$TMP"/target/* 2>/dev/null || true
    rmdir "$TMP"/cmd "$TMP"/var "$TMP"/etc "$TMP"/target "$TMP" 2>/dev/null || true
}
trap cleanup EXIT

mkdir -p "$TMP/target" "$TMP/cmd" "$TMP/var" "$TMP/etc"
cp "$ROOT/cmd/common" "$ROOT/cmd/install_callback" "$TMP/cmd/"

fail() { echo "FAIL: $*" >&2; exit 1; }

# 1) 缺二进制：必须失败，且原因是人能看懂的
if TRIM_TEMP_LOGFILE="$TMP/visible.log" TRIM_APPDEST="$TMP/target" \
   TRIM_PKGVAR="$TMP/var" TRIM_PKGETC="$TMP/etc" \
   bash "$TMP/cmd/install_callback" 2>/dev/null; then
    fail "缺少可执行文件时 install_callback 应当返回非 0"
fi
[ -s "$TMP/visible.log" ] || fail "TRIM_TEMP_LOGFILE 为空，用户会看到空白弹窗"
grep -q "缺少可执行文件" "$TMP/visible.log" || fail "可见日志里没有说明缺什么：$(cat "$TMP/visible.log")"
grep -q "缺少可执行文件" "$TMP/var/app.log" 2>/dev/null || fail "应用日志里没有对应记录"

# 2) 正常安装：不应写失败信息，且返回 0
: >"$TMP/visible.log"
: >"$TMP/target/fnspeed"
if ! TRIM_TEMP_LOGFILE="$TMP/visible.log" TRIM_APPDEST="$TMP/target" \
     TRIM_PKGVAR="$TMP/var" TRIM_PKGETC="$TMP/etc" \
     bash "$TMP/cmd/install_callback" >/dev/null 2>&1; then
    fail "二进制存在时 install_callback 不应失败"
fi
if grep -q "fnspeed:" "$TMP/visible.log"; then
    fail "正常路径不应写失败信息：$(cat "$TMP/visible.log")"
fi

echo "OK：失败原因会出现在用户可见日志里，正常路径不误报"
