#!/usr/bin/env python3
"""前端语法自检：抽出 src/web/index.html 的内联 <script> 块，逐个跑 node --check。

前端没有构建步骤、没有 bundler，语法错误不会在打包时暴露 —— 装到 NAS 上就是白屏。
CI 里这一条是唯一的自动闸。本地也可直接跑：

    python3 tools/check_frontend.py                 # 默认检查 src/web/index.html
    python3 tools/check_frontend.py 某个/index.html  # 指定文件（便于回归历史版本）

只用标准库，不引第三方依赖。
"""
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_HTML = ROOT / "src" / "web" / "index.html"

# 只取 <script> 内容；index.html 里不存在字符串形式的 "</script>"，非贪婪匹配安全
BLOCK = re.compile(r"<script\b[^>]*>(.*?)</script>", re.S | re.I)


def main() -> int:
    if shutil.which("node") is None:
        print("找不到 node，无法做前端语法检查", file=sys.stderr)
        return 1

    html = Path(sys.argv[1]).resolve() if len(sys.argv) > 1 else DEFAULT_HTML
    try:
        text = html.read_text(encoding="utf-8")
    except OSError as e:
        print(f"读不到 {html}：{e}", file=sys.stderr)
        return 1

    blocks = BLOCK.findall(text)
    if not blocks:
        print(f"{html} 里没有找到内联 <script> 块", file=sys.stderr)
        return 1

    checked = failed = 0
    for i, code in enumerate(blocks, 1):
        if not code.strip():
            continue
        checked += 1
        fd, tmp = tempfile.mkstemp(suffix=".js")
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as f:
                f.write(code)
            r = subprocess.run(["node", "--check", tmp], capture_output=True, text=True)
        finally:
            try:
                os.unlink(tmp)
            except OSError:
                pass
        if r.returncode != 0:
            failed += 1
            print(f"第 {i} 个 <script> 块语法错误：", file=sys.stderr)
            print(r.stderr.strip(), file=sys.stderr)
        else:
            print(f"第 {i} 个 <script> 块通过（{len(code)} 字符）")

    if failed:
        print(f"共 {failed}/{checked} 个脚本块未通过", file=sys.stderr)
        return 1
    print(f"OK：{checked} 个内联脚本块语法全部通过")
    return 0


if __name__ == "__main__":
    sys.exit(main())
