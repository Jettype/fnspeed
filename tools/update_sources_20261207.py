#!/usr/bin/env python3
"""2026-12-07 清单更新：全量健康扫描后的修复 + 新源扩充。

改动全部基于 tools/probe_full_20261207.json（189 条 ×2 轮）、
tools/probe_new_20261207.json（29 条候选 ×2 轮）与大偏移抽检结果。
"""
import io
import json
import sys
import time

P = "cloud/sources.json"
doc = json.load(io.open(P, encoding="utf-8"))
profs = {p["id"]: p for p in doc["profiles"]}
order = [p["id"] for p in doc["profiles"]]

AWSCLI = "https://awscli.amazonaws.com/awscli-exe-linux-x86_64.zip"
DOCKER = "https://download.docker.com/linux/static/stable/x86_64/docker-24.0.7.tgz"
ALIYUN_PYPI = ("https://mirrors.aliyun.com/pypi/packages/a9/8c/3da60787bcf70add986c4ad485993026ac0ca74f2"
               "fc21410bc4eb1bb7695/torch-2.9.1-cp314-cp314t-manylinux_2_28_x86_64.whl")
HUAWEI_PYPI = ("https://mirrors.huaweicloud.com/repository/pypi/packages/a9/8c/3da60787bcf70add986c4ad485993026ac"
               "0ca74f2fc21410bc4eb1bb7695/torch-2.9.1-cp314-cp314t-manylinux_2_28_x86_64.whl")


def setdesc(pid, desc):
    b = len(desc.encode("utf-8"))
    assert b <= 300, "%s desc %d 字节超限" % (pid, b)
    profs[pid]["desc"] = desc


# ---------- 1) Vultr 1GB 档 → 100MB 档 ----------
# 证据：22 个节点的 1000MB 首请求 206、随后一律 503（间隔 10 分钟仍 503）；
# 100MB 档 4 流并发与连续请求均 206。
VULTR_DESC = {
    "intl-vultr-apac": "大阪/首尔/悉尼/墨尔本/孟买，各 100MB。测出海到东亚、东南亚、南亚与澳洲的回程。"
                       "1GB 档对同一出口有冷却（首请求 206、随后 503），多流必然失败，故改 100MB 档。",
    "intl-vultr-eu": "伦敦/阿姆斯特丹/巴黎/马德里/华沙/斯德哥尔摩/曼彻斯特，各 100MB。欧洲回程多点对比。"
                     "1GB 档对同一出口有冷却（首请求 206、随后 503），多流必然失败，故改 100MB 档。",
    "intl-vultr-am": "洛杉矶/硅谷/西雅图/芝加哥/达拉斯/多伦多，各 100MB。跨太平洋与美洲内陆对比；"
                     "南美与拉美成本方向不同，已拆到「冷门线路」。1GB 档有冷却，故改 100MB 档。",
    "intl-latam": "圣保罗（巴西）、墨西哥城，各 100MB。境内到南美、拉美无直达海缆，经美国或欧洲长距离中转，"
                  "落地成本最高一档。只在本组内启用，不进默认聚合。1GB 档有冷却，故改 100MB 档。",
    "intl-vultr-mea": "特拉维夫（以色列）、约翰内斯堡（南非），各 100MB。境内到中东、非洲无直达海缆，"
                      "经欧洲或印度洋绕行，落地成本最高一档。只在本组内启用。1GB 档有冷却，故改 100MB 档。",
}
for pid, desc in VULTR_DESC.items():
    p = profs[pid]
    assert all("1000MB.bin" in u for u in p["downloadUrls"]), pid
    p["downloadUrls"] = [u.replace("1000MB.bin", "100MB.bin") for u in p["downloadUrls"]]
    setdesc(pid, desc)

# ---------- 2) CloudFront：docker.com 不可达 → AWS CLI ----------
p = profs["intl-cloudfront"]
assert p["downloadUrls"] == [DOCKER]
p["name"] = "AWS CloudFront · awscli"
p["downloadUrls"] = [AWSCLI]
setdesc("intl-cloudfront",
        "AWS CLI 官方包 73MB，CloudFront 边缘分发（响应头带 X-Amz-Cf-Id），支持 Range。"
        "原 docker 静态包（download.docker.com）2026-12-07 从境内已完全不可达，故替换。")

# ---------- 3) 海外聚合：同步换掉 docker ----------
p = profs["intl-multi"]
assert DOCKER in p["downloadUrls"]
p["downloadUrls"] = [AWSCLI if u == DOCKER else u for u in p["downloadUrls"]]
setdesc("intl-multi",
        "Cloudflare + OVH + Vultr 日/新 + Fastly + CloudFront + Google + Ubuntu 官方，共 8 条源。"
        "刻意跨厂商，单家波动不拖垮全局。Hetzner 因链路不可达移出，docker 因域名不可达换成 AWS CLI。")

# ---------- 4) Google 扩容 ----------
p = profs["intl-google"]
p["name"] = "Google CDN · 3源"
p["downloadUrls"] = [
    "https://dl.google.com/go/go1.22.0.linux-amd64.tar.gz",
    "https://dl.google.com/chrome/install/ChromeStandaloneSetup64.exe",
    "https://dl.google.com/android/repository/commandlinetools-linux-11076708_latest.zip",
]
setdesc("intl-google",
        "Go 发行包 66MB、Chrome 独立安装包 164MB、Android 命令行工具 140MB，均走 dl.google.com"
        "（Google 自有 CDN，境内可达），支持 Range。路径带版本号，官方长期保留。")

# ---------- 5) 网易逆水寒 403 → 删组（网易覆盖保留在 cn-game-big） ----------
assert profs["cn-netease"]["downloadUrls"] == [
    "https://nsh.gdl.netease.com/NGP/update/NGP_NSH_Official_zhCN_3.0.1563.exe"]
del profs["cn-netease"]
order.remove("cn-netease")

# ---------- 6) 国内镜像：华为 pypi 忽略 Range → 阿里云同一文件；扩容 5 条 ----------
p = profs["cn-mirror"]
assert HUAWEI_PYPI in p["downloadUrls"]
p["downloadUrls"] = [ALIYUN_PYPI if u == HUAWEI_PYPI else u for u in p["downloadUrls"]]
p["downloadUrls"] += [
    "https://mirrors.cloud.tencent.com/docker-ce/linux/static/stable/x86_64/docker-27.3.1.tgz",
    "https://mirrors.aliyun.com/docker-ce/linux/static/stable/x86_64/docker-27.3.1.tgz",
    "https://mirrors.huaweicloud.com/nodejs/latest-v22.x/node-v22.22.2-linux-x64.tar.xz",
    "https://mirrors.aliyun.com/nodejs-release/v22.11.0/node-v22.11.0-linux-x64.tar.xz",
    "https://mirrors.163.com/ubuntu-releases/24.04/ubuntu-24.04.5-live-server-amd64.iso",
]
p["name"] = "国内开源镜像 · %d源" % len(p["downloadUrls"])
setdesc("cn-mirror",
        "华为云 spark/netbeans/eclipse/nodejs、腾讯云 hadoop/gradle/docker-ce、阿里云 pypi/docker-ce/nodejs、"
        "网易 Ubuntu 24.04.5（3.9GB，大偏移已验）。华为云 pypi 路径忽略 Range（回 200 全量）已换阿里云同一文件；"
        "华为云有 429 限流。")

# ---------- 7) 海外镜像扩容 ----------
p = profs["intl-mirror"]
p["downloadUrls"] += [
    "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/x86_64/alpine-extended-3.21.10-x86_64.iso",
    "https://cdimage.debian.org/debian-cd/current/amd64/iso-dvd/debian-13.8.0-amd64-DVD-1.iso",
    "https://download.freebsd.org/releases/amd64/amd64/ISO-IMAGES/15.1/FreeBSD-15.1-RELEASE-amd64-disc1.iso",
    "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img",
    "https://ftp.halifax.rwth-aachen.de/ubuntu-releases/24.04/ubuntu-24.04.5-live-server-amd64.iso",
    "https://ftp.osuosl.org/pub/ubuntu-releases/24.04/ubuntu-24.04.5-live-server-amd64.iso",
]
p["name"] = "海外镜像 · %d源" % len(p["downloadUrls"])
setdesc("intl-mirror",
        "Arch、维基 dump、Ubuntu 24.04.5（官方 / 香港 / 德国 / 美国四处）、Rocky 9、AlmaLinux 9、"
        "Debian 13.8 DVD、Alpine 3.21、FreeBSD 15.1、Ubuntu 云镜像。均支持 Range，≥3.7GB 的镜像已验 25%/60%/90% 偏移。")

# ---------- 8) 海外分发扩容 ----------
p = profs["intl-dist"]
p["downloadUrls"] += [
    "https://cran.r-project.org/src/base/R-4/R-4.4.2.tar.gz",
    "https://nodejs.org/dist/v22.11.0/node-v22.11.0-linux-x64.tar.xz",
    "https://zoom.us/client/latest/ZoomInstaller.exe",
]
p["name"] = "海外软件分发 · %d源" % len(p["downloadUrls"])
setdesc("intl-dist",
        "Apache Hadoop、GCC、Kubernetes 服务端、Rust 工具链、Node、PyTorch wheel、R、Node Linux 包、Zoom 安装包。"
        "分别落在 Apache 归档、GNU、CNCF、Rust 官方、Cloudflare、PyPI/Fastly、CRAN 与 Zoom 自有 CDN，版本目录长期保留。")

# ---------- 9) 三个新组 ----------
NEW = [
    {
        "id": "intl-akamai",
        "name": "Akamai · VirtualBox",
        "downloadUrls": ["https://download.virtualbox.org/virtualbox/7.1.4/VirtualBox-7.1.4-165100-Linux_amd64.run"],
        "uploadUrls": [], "downloadEndpoints": [], "uploadEndpoints": [],
        "group": "国外",
        "desc": "VirtualBox 7.1.4 安装包 110MB，Akamai NetStorage 分发（响应头 Server: AkamaiNetStorage），"
                "支持 Range。清单里唯一的 Akamai 源，版本号固定、官方长期保留。",
        "mode": "down", "urlRotate": "sticky", "switchPolicy": "failover",
    },
    {
        "id": "intl-cloudflare-edge",
        "name": "Cloudflare 边缘 · Blender",
        "downloadUrls": ["https://download.blender.org/release/Blender4.2/blender-4.2.0-linux-x64.tar.xz"],
        "uploadUrls": [], "downloadEndpoints": [], "uploadEndpoints": [],
        "group": "国外",
        "desc": "Blender 4.2 Linux 包 331MB，download.blender.org 走 Cloudflare（响应头带 CF-RAY），支持 Range。"
                "与 speed.cloudflare.com 不同：后者忽略 Range、固定回 200 全量。",
        "mode": "down", "urlRotate": "sticky", "switchPolicy": "failover",
    },
    {
        "id": "intl-microsoft",
        "name": "微软 · VS Code / .NET 2源",
        "downloadUrls": [
            "https://update.code.visualstudio.com/latest/linux-deb-x64/stable",
            "https://builds.dotnet.microsoft.com/dotnet/Sdk/9.0.100/dotnet-sdk-9.0.100-win-x64.exe",
        ],
        "uploadUrls": [], "downloadEndpoints": [], "uploadEndpoints": [],
        "group": "国外",
        "desc": "VS Code 走 latest 别名（滚动地址，始终指向当前版本，302 落到微软自有 CDN）、"
                ".NET SDK 9.0.100 走 builds.dotnet.microsoft.com，均支持 Range。",
        "mode": "down", "urlRotate": "sticky", "switchPolicy": "failover",
    },
]
for np in NEW:
    assert np["id"] not in profs, np["id"]
    assert len(np["desc"].encode("utf-8")) <= 300, np["id"]
    profs[np["id"]] = np
    order.append(np["id"])

# ---------- 10) 顶层 ----------
doc["rev"] = "2026-12-07.1"
doc["issuedAt"] = int(time.time())
doc["notice"] = ("公共测速源，2026-12-07 全量健康扫描 + 新源扩充：Vultr 22 条 1GB 档因出口 IP 冷却"
                 "（首请求 206、随后 503）改 100MB 档；docker.com 境内不可达换成 AWS CLI；网易逆水寒 403 已删；"
                 "新增 24 条经两轮 Range 探测与大偏移验证的源")

doc["profiles"] = [profs[i] for i in order]

# ---------- 校验 ----------
ids = [p["id"] for p in doc["profiles"]]
assert len(ids) == len(set(ids)) and len(ids) <= 64, len(ids)
total = 0
for p in doc["profiles"]:
    n = len(p["downloadUrls"]) + len(p["uploadUrls"])
    assert 0 < n <= 64, (p["id"], n)
    assert len(p["name"].encode("utf-8")) <= 120, p["id"]
    total += n
    for u in p["downloadUrls"] + p["uploadUrls"]:
        assert u.startswith(("http://", "https://")), u

io.open(P, "w", encoding="utf-8", newline="\n").write(
    json.dumps(doc, ensure_ascii=False, indent=2) + "\n")

print("组数 %d，端点 %d（去重 %d）" % (
    len(doc["profiles"]), total,
    len({u for p in doc["profiles"] for u in p["downloadUrls"] + p["uploadUrls"]})))
print("rev =", doc["rev"])
for pid in ("intl-vultr-apac", "intl-cloudfront", "intl-google", "cn-mirror",
            "intl-mirror", "intl-dist", "intl-akamai", "intl-cloudflare-edge", "intl-microsoft"):
    p = profs[pid]
    print("  %-22s %-24s %d 条" % (pid, p["name"], len(p["downloadUrls"])))
