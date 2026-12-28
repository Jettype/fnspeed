# 云端清单

程序从远端拉这份 JSON，用它取代编译进二进制的出厂清单。

> 本文只讲**怎么维护这份清单**：托管在哪、实测数据、改完怎么发。
> 接口形状、数据格式、签名原文、降级链、排障一律见 [docs/CLOUD.md](../docs/CLOUD.md)。

**当前托管**：主仓库的 `cloud/sources.json`，线上地址

```
https://raw.githubusercontent.com/Jettype/fnspeed/main/cloud/sources.json
```

填进侧栏「云端源」即可（命令行是 `POST /api/settings` 的 `cloudEndpoint`）。
现在 50 个配置集 / 206 条端点（`rev` = 2026-12-28.1）。**标了速度的都是用 fnspeed 自己真跑出来的**
（并发 2–8、8–10 秒，测试环境出口带宽明显高于表里所有峰值），不是探活就算过。
**速度只写在本文件里，不进配置集的 `desc`** —— `desc` 会直接显示在应用里，写死一个数字会被当成承诺，
换个时段、换个出口就是另一回事，反而误导人。`desc` 只写：文件是什么、多大、哪个 CDN、失效风险、怎么重取。

**编译期兜底清单 `src/presets.go` 同样适用这条**：它在云端拉不到时会直接显示给用户，
改完要随版本发布才生效（云端清单是推 main 即生效，两者节奏不同）。
清洗后允许保留的非速率措辞只有：签名/有效期的「秒」、用途说明里的「高延迟」、许可声明里的「带宽」、
以及「实测各 200」这类指 HTTP 状态码的表述。

| 分组 | 内容 |
|---|---|
| 国内 | 腾讯 4 / 阿里 6 / 迅雷 2 / 苹果 1 / 鹰角 1 / 十四源聚合 14 / **百度 3** / 其他厂商 2 / **移动 7 / 联通 6 / 电信 6** / **办公影音 6 / 开源镜像 11 / 游戏大分卷 2** / 微软 2 · B站 5 · 字节 1 / **米哈游 6 · 库洛 2 · 完美 1** / 大文件补充 2 |
| 国外 | Cloudflare / OVH / Vultr 单点 4 / Fastly · CloudFront · **Google 3** / **Akamai 1 · Cloudflare 边缘 1 · 微软 2** / **海外八源聚合 8** / Vultr 亚太 5·欧洲 7·北美 6 / **DataPacket 东京 1·欧洲 9·北美 7 / 10GB 档 5 / LibreSpeed 11 / 海外镜像 12 / 海外软件分发 9 / 海外公开数据 4** |
| 上传 | **LibreSpeed 11** / Cloudflare `__up` / 本机 sink |
| 冷门线路 | **拉美 2（圣保罗、墨西哥城）/ 中东非 2（特拉维夫、约翰内斯堡）** —— 需手动选择才启用 |

### 2026-12-07 全量健康扫描 + 新源扩充

**方法**：对清单全部 189 条端点做单线程、Range GET、两轮探测（`tools/probe_sources.py --repeat 2`），
再对候选新源做同样两轮探测，≥1GB 的大文件另抽 25% / 60% / 90% 三个偏移验 Range。
扫描脚本与结果留在工作区 `tools/`（`probe_full_20261207.*`、`probe_new_20261207.*`、`probe_vultr100_20261207.*`）。

**发现的失效与退化（4 类）**

| 问题 | 证据 | 处理 |
|---|---|---|
| Vultr 22 条 1GB 档全部不可用 | 首请求 206，**随后一律 503**（nginx 限流页），间隔 10 分钟后重试仍 503；100MB 档 4 流并发与连续请求均 206 | 5 个 Vultr 组（亚太 5 / 欧洲 7 / 北美 6 / 拉美 2 / 中东非 2）全部改 100MB 档，26 个节点逐一复验通过 |
| `download.docker.com` 不可达 | 4 次连接被重置、6 次直接无解析结果；同期 `awscli.amazonaws.com` 正常且响应头带 `X-Amz-Cf-Id` | `intl-cloudfront` 与 `intl-multi` 换成 AWS CLI 官方包（73MB，CloudFront） |
| 网易逆水寒 403 | `nsh.gdl.netease.com` 两轮均 403 | 删除 `cn-netease` 组；网易覆盖保留在 `cn-game-big`（`d90.gdl.netease.com`） |
| 华为云 pypi 路径忽略 Range | 回 200 全量（`Content-Length: 899735500`），没有 `Content-Range` | `cn-mirror` 换成阿里云 pypi 的同一文件（206，25%/60%/90% 偏移均正常） |

Vultr 那条是这轮最重要的发现：**它不是「源挂了」，而是限流**。1GB 档对同一出口 IP 有冷却，
首请求成功、后续全部 503，而引擎会对同一 URL 开多流并断流重连 —— 也就是说这 22 条在真实测速里
几乎必然大面积失败，且现象会被误读成「海外源不稳定」。只看单次探活会把它判成健康的。

**新增 24 条（全部两轮 206）**

| 组 | 新增 | 说明 |
|---|---|---|
| `cn-mirror` 6 → 11 | 腾讯云 docker-ce 27.3.1、阿里云 docker-ce 27.3.1、华为云 nodejs 22.22.2、阿里云 nodejs v22.11.0、网易 Ubuntu 24.04.5（3.9GB） | 补齐国内镜像站的 docker / nodejs 目录；网易 ISO 已验大偏移 |
| `intl-google` 1 → 3 | Chrome 独立安装包 164MB、Android 命令行工具 140MB | 同为 `dl.google.com`，境内可达且支持 Range |
| `intl-mirror` 7 → 13 | Alpine 3.21 extended、Debian 13.8 DVD、FreeBSD 15.1 disc1、Ubuntu 云镜像、RWTH Aachen 与 OSUOSL 的 Ubuntu 24.04.5 | ≥3.7GB 的四个镜像均验过 25%/60%/90% 偏移 |
| `intl-dist` 6 → 9 | R 4.4.2、Node Linux 包、Zoom 安装包 | 分属 CRAN / Cloudflare / Zoom 自有 CDN |
| 新组 `intl-akamai` | VirtualBox 7.1.4（110MB） | 清单里唯一的 Akamai 源（`Server: AkamaiNetStorage`） |
| 新组 `intl-cloudflare-edge` | Blender 4.2（331MB） | Cloudflare 边缘（带 `CF-RAY`），与忽略 Range 的 `speed.cloudflare.com` 区分开 |
| 新组 `intl-microsoft` | VS Code `latest` 别名（滚动地址）、.NET SDK 9.0.100 | VS Code 用 `latest` 而非固定版本号，**不会随发版失效**；302 落到微软自有 CDN |

**探测过但未收录**

| 候选 | 结果 |
|---|---|
| 清华 / 中科大 / 北外 / 南大 / 浙大镜像 | 403（教育网镜像对本出口直接拒绝） |
| LibreOffice 26.8.3 | 302 跳镜像后 403 |
| openSUSE Leap 15.6 DVD、搜狐 docker-ce | 404（路径不存在） |
| Discord、GitHub Release 资产 | 超时 / 响应头未收全即关闭，不稳定 |
| 搜狐 debian-cd DVD | 健康但只有 0.02 MB/s，等于不可用 |
| umu.se Ubuntu | 302 最终落到 `saimei.ftp.acc.umu.se`，与 Debian DVD 是同一台机器，避免重复计量故不收 |

**兜底清单同步**：`src/presets.go` 里同样那条失效的 docker 源已换成 AWS CLI
（`intl-cloudfront` 与 `intl-multi`）。新增组**没有**同步进兜底清单 —— 兜底只保留 19 个最稳的组，
云端拉不到时宁可少几个组，也不要在断网场景里塞进未验证的源。兜底改动要随版本发布才生效。

### 2026-12-28 例行体检

207 条端点逐条 Range GET（并发 4；超时项单线程 15 秒复测 3 次）：

| 端点 | 结果 | 处理 |
|---|---|---|
| `mirror-hk.koddos.net`（Ubuntu 24.04.5 香港镜像） | 并发超时；单线程 3 次 + curl 2 次均超时（≥21s 无响应），DNS 解析正常 | 从 `intl-mirror` 移除。同文件仍有官方 / 德国 RWTH / 美国 OSUOSL 三条，不再补第四个境外镜像 |
| `hil.proof.ovh.us` / `vin.proof.ovh.us` | 并发下 10–12s 超时；单线程 3 次均 206（首字节 2.5–5.0s） | 保留，属并发抢占不是失效 |
| `up-sink`（127.0.0.1 占位符） | 连接拒绝 | 预期，占位符需自行填 NAS 地址 |

另按官网接口刷新百度（`cmsdata` 当前列表已不含网盘 PC 明文条目，但实测仍 206，保留）：

| 改动 | 原地址 | 新地址 |
|---|---|---|
| 库库 AI 客户端 | `pkg-ant.baidu.com/.../KukuAI_1.15.0.101.exe` 172MB | `issuepcdn.baidupcs.com/.../KukuAI_1.22.0.101.exe` 173MB |
| 网盘 Android | `issuecdn.baidupcs.com/.../BaiduNetdiskSetup_wap_share.apk` 189MB | `downpack.baidu.com/Baidunetdisk_AndroidPhone_1026962m.apk` 413MB（302 → 预签名 `downapp.baidu.com`） |

百度组仍是 3 源，域名收敛为 issuepcdn ×2 + downpack ×1（原 issuecdn / pkg-ant 两条换到了官网当前版本）。
米哈游经 `hyp-api` 复核：原神 5.5.0 / 星铁 4.4.0 / 绝区零 3.2.0，与清单一致，未动。

### 2026-12-13 例行体检

不是加源的一轮，是把清单当配置对待做了一遍检查：

| 检查项 | 方法 | 结果 |
|---|---|---|
| 结构 | 逐组校验 id 唯一且 ≤64、name ≤120、desc ≤300、单组端点 ≤64、组数 ≤64、体积 ≤1MB | 全部通过 |
| 字段 | `mode` ∈ {down,up,both}、`urlRotate`/`switchPolicy` 取值、上传组必须有上传端点、下载组必须有下载端点 | 全部通过，无缺字段 |
| 地址 | 每条走 `checkEndpointURL` 的口径：http/https、有 hostname、≤4096 | 全部通过 |
| 口径 | 名称里的「N源/N节点」与实际条数一致 | 全部一致 |
| 编码 | UTF-8 无 BOM、LF 换行、结尾单换行 | 通过 |
| 聚合一致性 | `cn-multi` / `intl-multi` 的每个成员都能在单项组里找到对应 | 通过，无孤立地址 |
| 健康 | 208 条端点逐条 Range GET | 仅 `up-sink`（需填 NAS 地址的占位符）按预期不可达 |

两处修正：

- **`cn-extra` 与 `cn-tencent` 重复**：王者荣耀那 1968MB 在两个组里各放了一份，去重后
  `cn-extra` 收窄为 2 源（学习强国、Apple IPSW），组名与 desc 同步。聚合组里的那份保留。
- **`up-librespeed` 的 desc 305 字节**：校验按**字节**判 300、截断却按**字符**算，
  两侧口径不一致。虽然 305 字节只有 130 多个字符、实际不会被截，仍按更严的一侧压到 263 字节，
  免得以后改成按字节截断时突然丢尾巴。

顺带核对但未改动：米哈游原神 5.5.0 / 星铁 4.4.0 与官网一致；百度 Windows 条目已从官网
`cmsdata` 列表消失，但地址实测仍 206，保留不动。

### 2026-12-03 按出海落地成本整理冷门线路

**先说清楚格式能表达什么。** `FNS_CLOUD_SOURCES` v1 里没有「成本」「优先级」「启用开关」这类字段：
`Profile` 只有 `name / desc / group`（标识）与 `mode / urlRotate / switchPolicy`（策略）。
`concurrency / durationSec / bytesLimit` 虽在结构体里，但启动任务时会被全局设置**整体覆盖**
（`api.go:463`「并发/时长按全局设置来，配置集里带的值一律忽略」），写进清单不会生效。
所以没有往清单里塞客户端不认的字段，而是用真正生效的两样东西表达成本：

- **线路标识**：`group` + `name`。前端按 `group` 动态建 `<optgroup>`（`index.html:1911`），
  未知分组名排在「自建」之后，v1.6.0 / v1.6.1 / 1.6.2 都是这套逻辑，Go 侧没有任何地方按 `Group` 分支。
- **启用策略**：**只出现在独立分组里，不进默认聚合 `intl-multi`**。用户不从「冷门线路」里主动选，
  这四条就不会被用到；`mode` 固定 `down`、`urlRotate=sticky`、`switchPolicy=failover`，与其余各组一致。

**判断依据**：运营商出海落地成本。定性看三件事 —— 境内到落地点有没有直达海缆、绕行距离、
落地是否要经第三方 transit。按这个口径，成本在各方向里属于最高一档的是南美、拉美、中东、非洲。

| 改动 | 内容 |
|---|---|
| 新增 `intl-latam`「拉美 · 高成本绕行 · 2节点」 | 圣保罗、墨西哥城，从 `intl-vultr-am` 拆出 |
| `intl-vultr-mea` 改组 | `国外` → `冷门线路`，改名「中东非 · 高成本绕行 · 2节点」，**id 不变** |
| `intl-vultr-am` 收窄 | 8 → 6 节点，改名「Vultr 北美 · 6节点」，desc 同步 |

拆的原因很具体：原来选「Vultr 美洲 · 8节点」，引擎会把流摊到 8 个节点上，圣保罗和墨西哥城
就跟着主流节点一起被启用了，用户并不知道自己正在跑贵线路。现在成本档位不同的线路不在同一个组里，
标识、成本、启用策略三者对得上。

**核对过、判定不属于重点、未改动**（非重点线路保持原配置）：

| 线路 | 现状 | 不动的理由 |
|---|---|---|
| 孟买（`bom-in`，在 `intl-vultr-apac`） | 冷门 | 首字节 0.83s，是这批里最低的，说明有直达海缆、链路不绕 —— 冷门但不贵 |
| 悉尼 / 墨尔本（`intl-vultr-apac`） | 较冷门 | 经新加坡或日本中转，成本中高但未到「最高一档」 |
| 华沙 / 斯德哥尔摩（`intl-vultr-eu`）、布拉格 / 维也纳（`intl-dp-eu`） | 较冷门 | 经法兰克福 / 阿姆斯特丹回传，欧洲境内陆缆便宜，增量很小 |

上表里的首字节是 2026-12-03 健康检查的单次采样，只用来判断路径长短，不进 `desc`。

### 2026-11-30 海外轮次：健康扫描 + 三组新增

对全部 176 条非国内端点做了一轮链路健康扫描（单线程、Range GET、2 秒取样），5 条失败：

| 端点 | 结果 | 处理 |
|---|---|---|
| `sin-speed.hetzner.com` / `ash-speed.hetzner.com` | 连测 3 次均「响应头未收全即关闭」 | Hetzner 整组删除，聚合组里也移出 |
| `scl-cl-ping.vultr.com`（圣地亚哥） | Range 返回 416，随后 503 | 从 Vultr 美洲组移除，9 → 8 节点 |
| `atmdlf.leiting.com/.../M143678_*.apk`（雷霆） | 404，按日期命名的包被官方清理 | `cn-game-big` 3 → 2 源 |

新增 15 条，按内容性质拆成三组：

| 组 | 条数 | 内容 |
|---|---|---|
| `intl-mirror` 海外镜像（扩容） | 2 → 7 | 原有 Arch(Rackspace) / 维基 dump，新增 Ubuntu 24.04.5（Canonical 官方 + 香港 KoDDoS）、Rocky 9（Fastly）、AlmaLinux 9（Leaseweb 荷兰）、Debian 13.6（GWDG 德国） |
| `intl-dist` 海外软件分发 | 6 | Apache Hadoop 929MB、GCC 147MB、Kubernetes 服务端 344MB、Rust 168MB、Node 92MB、PyTorch wheel 509MB |
| `intl-open-data` 海外公开数据 | 4 | Common Crawl 抓取段（CloudFront）、NOAA GHCN 2024（S3）、Landsat 8 GeoTIFF（GCS）、OSM 中国 PBF（法国镜像） |

**这轮的结论：CDN 厂商的「专用测速文件」在国内家宽基本走不通。** Bunny（`test.b-cdn.net`、
`bunnycdn.com`）、KeyCDN、StackPath、Edgio/Limelight、Imperva、CDNetworks、Zenlayer、CacheFly、
Linode/Akamai 官方 speedtest 节点、DigitalOcean 各区域 speedtest 域名 —— 全部 DNS 失败或连接超时。
Gcore 能连但**完全忽略 Range**（固定回 4MB、无 `Content-Range`），不满足分段要求。

真正可用的是「CDN 边缘承载的厂商大对象」：用 Common Crawl 覆盖 CloudFront、PyPI/Rust 覆盖 Fastly、
Node 覆盖 Cloudflare、Ubuntu 覆盖 Canonical 源站、Alma 覆盖 Leaseweb、Debian 覆盖 GWDG。
这也是把新源按「分发 / 数据 / 镜像」拆分而不是按厂商拆分的原因。

两个补充判断：

- **同一文件的多镜像只留 2 条**。这轮找到 6 个 Ubuntu 24.04.5 镜像（香港、日本 RIKEN、澳洲 AARNet、
  伯克利、北马其顿 T-Home、Canonical），内容完全一致，最后按「官方源 + 香港近节点」保留两条，
  避免 6 条重复计量同一份文件。
- **大文件要验大偏移**。`yum.oracle.com` 的 Oracle Linux 13GB 在 1GB / 5GB 偏移正常，9GB 偏移
  直接超时（TTFB 13.5 秒），考虑到引擎是随机起点读取，这种「部分偏移不可用」的源没有收录。
  同理 KoDDoS 等镜像在 ≥2GB 偏移会退化为 200 全量，仍收录但只建议低偏移使用。

### 2026-11-26 按运营商分组（移动 / 联通 / 电信）

原来是混在 `cn-vendor-mix`「国内厂商大文件」里的：和彩云（移动）、天翼云（电信）和支付宝、爱奇艺排在一起，
想单独看某家运营商的链路做不到。现在拆成三组，各自只放该运营商自有 CDN 的文件。

| 组 | 条数 | 内容 | 来源 |
|---|---|---|---|
| `cn-cmcc` 中国移动 | 7 | 移动云盘 PC 8.9.2 / 8.4.3 / 港版 dmg 258MB、Android 10.5.3 / 11.2.2，咪咕视频 4.25 / 4.16 | `yun.mcloud.139.com`、`pcdown.miguvideo.com` |
| `cn-unicom` 中国联通 | 6 | 联通云电脑 Windows 经典/无影、macOS pkg/dmg、Android 公共组件与经典版 | `obs-helf.cucloud.cn`（联通云对象存储，源站直出，无 CDN CNAME） |
| `cn-telecom` 中国电信 | 6 | 天翼云电脑 Android 174MB / mac 118MB、天翼云桌面 Windows 102MB / Android 62MB，加两条早期入口 | `desk.ctyun.cn` |

**收录判据改了：只看链路是否健康**，不再卡速度门槛。理由是本机是联通家宽，到移动/电信天然要过
互联互通这一跳，单线程测出来普遍只有个位数 MB/s；这不代表源坏了，恰恰是用户想看的那个瓶颈。
所以只要「HTTP 206 + Range 正常 + 免鉴权 + 稳定可达」就收，速度交给测速本身去测。

两个必须知道的陷阱：

- **`desk.ctyun.cn` 的 HEAD 一定 403**。入口每次 307 现签 600 秒的 S3 预签名，而预签名只授权 GET，
  用 HEAD 探测会把整组误判为失效。必须 `GET + Range: bytes=0-1023`，从 `Content-Range` 末尾读总长度。
- **`obs-helf.cucloud.cn` 是源站直出**，不是 CDN 边缘。链路干净、没有缓存干扰，但跨省远距离的时延会比
  CDN 高；它也是这批里唯一「DNS 没有 CNAME 到第三方」的地址，测出来的就是联通自有链路。

同时 `cn-vendor-mix` 收窄为「国内其他厂商 · 2源」（支付宝、爱奇艺），`cn-app` 从 7 源减到 6 源（咪咕移出）。

### 2026-11-25 二轮扩充：四路并行检索

按「国内厂商 / 海外测速与云存储 / 国内镜像与开源分发 / 游戏 CDN」四路并行检索，
汇总 48 条候选（已剔除与现有 92 个域名重复的），先做 HEAD + 1KB Range 双检，
再用本项目口径**单线程 6 秒**复测，对入选项做**第二轮**同口径复测。

| 新增组 | 条数 | 内容 | 两轮实测 |
|---|---|---|---|
| `cn-app` 国内办公影音 | 7 | 钉钉 438MB、飞书 349MB、搜狗输入法 206MB、搜狐影音 142MB、咪咕 108MB、360 浏览器 100MB、115 浏览器 57MB | 3.0–38MB/s |
| `cn-mirror` 国内开源镜像 | 6 | 华为云 spark 382MB / netbeans 486MB / eclipse 331MB / torch 850MB，腾讯云 hadoop 929MB / gradle 130MB | 7–41MB/s |
| `cn-game-big` 游戏大分卷 | 3 | 永劫无间补丁 3.3GB / 2.0GB（网易 `d90.gdl.netease.com`）、雷霆手游整包 1.9GB | 18–45MB/s |
| `intl-mirror` 海外镜像 | 2 | Arch 官方镜像（Rackspace）1.25GB、维基英文 dump 285MB | 3.7–7.5MB/s |

**筛选规则**：两轮都要 ≥3MB/s；同一文件的多镜像只留最快的（6 条 Ubuntu 24.04 镜像跨境
全部低于 2.2MB/s，一条未收）；带过期签名的（JetBrains `Expires=`/`Signature=`）、需 Cookie 的
（Epic API 的 `__cf_bm`）、需 Referer 的一律不收。

**这次的坑**：华为云 ISO 路径会「HEAD 200 + `Accept-Ranges: bytes` + 正确 Content-Length，
但真实 GET 一律 418」——WAF 伪装，只看 HEAD 会把它当好源收进来。所以探测必须用
Range GET 而不是 HEAD。同类排除：清华 TUNA / 北外 BFSU 403、中科大 USTC 返回 JS 挑战页、
上交 Cerberus 挑战、南大 302 死循环、阿里云镜像到家宽仅 0.24–0.29MB/s、暴雪 `level3`
握手 EOF、Epic Akamai 节点超时。

**跨境仍然不能按绝对速度判断**：15 条海外候选里 13 条低于 1MB/s；Firefox（Fastly）与
Epic 首轮 15.3 / 17.3MB/s，第二轮掉到 0.02 / 0.16MB/s —— 单次采样会误判，所以入选项一律
跑两轮。这也是「海外八源聚合」只选八家不同厂商的原因。

### 2026-11-25 百度源更新

百度那两个文件本来就没坏，单线程 43.5 / 34.3MB/s，问题在**版本落后**：清单里还是 7.30.5.2（307MB），
官网已到 8.10.5.101（504MB，42.9MB/s）。百度网盘下载页是 JS 渲染、HTML 里没有直链，要从接口取：

```bash
curl 'https://pan.baidu.com/disk/cmsdata?clienttype=0&web=1&channel=chunlei' \
  -H 'Referer: https://pan.baidu.com/download'
# list[].url 即当前各客户端的 CDN 直链（百度网盘 PC/Mac、库库 AI 等），list[].size 是体积
```

改动：PC 端换 8.10.5.101；补 `pkg-ant.baidu.com` 的库库 AI 客户端 172MB（42.5MB/s）。
百度现在占 3 条，分别落在 **issuepcdn / issuecdn / pkg-ant 三个不同域名**上，
单节点抖动不会让整组归零。配置集 7 → 8 源，端点 144 → 145。

同日晚些时候把这三条**从 `cn-vendor-mix` 里拆出来单列**成 `cn-baidu`「百度 · 3源」：
混在「国内厂商大文件」里时，百度是被当成填充项、而不是被当作品牌源来选；
独立成组后可以直接比较「百度这条链路今天跑多少」，也不会因为删掉和彩云或爱奇艺而误伤百度。
`cn-vendor-mix` 相应收窄为 5 源（和彩云 / 支付宝 / 天翼云 ×2 / 爱奇艺），端点总数不变（163）。

### 2026-11-17 全量复测与清理

140 条端点逐条测（先 8 路并发筛可用性，可疑项再单线程 6 秒复测），端点 140 → 137。

**删除（失效）**

- 网易新闻 APK `static.ws.126.net/.../newsreader_netease_gw.apk` — 403
- 原神 `.003` 分卷 — 404（`.001` 同样 404，CDN 缓存不一致；换 `.004`）
- Cachefly `100mb.test` — 拒连
- DataPacket 香港 — 8.6s 无响应；新加坡 — 0.01MB/s
- WPS 安装包 — 0.10MB/s（金山 KS3 对本机出口限速）

**删除（国内低速，单线程 < 2MB/s）**

- 库洛腾讯云 0.11MB/s、火山引擎 0.22MB/s、Akamai 0.76MB/s（只留 AWS 10.1MB/s）
- 网易视频 MP4 1.28MB/s

**新增（单线程实测）**

- 企业微信 `WeCom_4.1.36.6004.exe` 523MB — 12.1MB/s（腾讯 dldir1）
- npmmirror electron 33 108MB — 7.7MB/s
- Chrome for Testing 131 157MB — 7.8MB/s

**复测要点**

- 单线程下多数"慢"源其实不慢：npmmirror 5.7–10.1、天翼云 5.1/5.2、B站 6.3–12.6、
  微软 6.9/9.4MB/s。首轮 8 路并发会把单条压到 0.1MB/s，**不能用并发数据判源**。
- 镜像站依旧全线不可用：清华/中科大 403、阿里 302 后拒连、华为/腾讯云镜像 404。
- 跨境单条 0.06–15MB/s 属出口瓶颈，不按绝对速度删；OVH 法国 15.2MB/s 是本次最快的一条。

### 实测速度（2026-11-15，并发 2，单源；下表为当时记录，失效项已于 11-17 清理）

| 源 | 速度 | 备注 |
|---|---|---|
| 绝区零分卷 7.4GB | **402 Mbps** | 字节 CDN，最快的一条 |
| 王者荣耀 1968MB | 380 Mbps | 只有「自适应」线路可用 |
| 网易逆水寒 204MB | 384 Mbps | `nsh.gdl.netease.com`，openresty |
| 完美世界 9.0GB | 360 Mbps | `world2dl.wmupd.com` |
| 库洛鸣潮 pak 6.6GB | 356 Mbps | AWS 节点；同文件腾讯云 75、火山 51 |
| 微软 .NET SDK 8.0 | 351 Mbps | azureedge |
| 米哈游原神分卷 10GB | 327 Mbps | 腾讯 COS |
| 星铁分卷 7.0GB | 269 Mbps | |
| 学习强国 266MB | 142 Mbps | `latest/` 路径，不随版本变 |
| WPS 296MB | 119 Mbps | 金山 KS3（11-17 复测跌到 0.10MB/s，已删） |
| LibreSpeed `garbage.php` | 119 Mbps | 国际源里最快，且能指定大小 |
| Apple IPSW 2975MB | 54 Mbps | http 明文 |
| DataPacket 法兰克福 / 香港 | 36 / 26 Mbps | 19 节点全通但普遍慢（香港 11-17 已删） |
| Hivelocity 10GiB | 32 Mbps | |
| truefilesize 1GB | 7 Mbps | 但 CC0 许可最干净 |

2026-11 第三轮：按游戏大厂补的四组（实测速度都很好）

- **库洛 · 鸣潮**（11-17 复测后只留 2 条）：PC 客户端 pak 分卷，AWS / 腾讯云 / 火山引擎三条 CDN
  挂同一份文件。**同一文件三个 CDN 差距很大**（11-15：AWS 356、腾讯云 75、火山 51 Mbps；
  11-17 单线程：AWS 10.1、腾讯云 0.11、火山 0.22MB/s），后两条低于阈值已删，只留 AWS。
  URL 带 `3.7.1` 版本目录和随机哈希，游戏更新即失效，重取方法写在 desc 里：
  先取 `launcher/launcher/50004_…/G153/index.json` 拿 `resourcesBasePath`，
  再取 `…/resource/50004/<version>/indexFile.json` 拿 `dest`，拼 `{cdn}/{basePath}/{dest}`
- **完美世界**（1 条）：`world2dl.wmupd.com` 完整客户端 9.0GB，360Mbps
- **网易**（1 条）：`nsh.gdl.netease.com` 逆水寒 NGP 204MB，384Mbps。
  同域的《永劫无间》完整包有 83GB，但**带防盗链，直连 403**，没收录
- **鹰角**（原有）：`ak.hypergryph.com/downloads/android_lastest` 也是 365Mbps，属于 `latest` 语义

**微软那组做了减法**：VS Code 两条实测只有 22–23Mbps（302 到 Azure Front Door，
国内绕得厉害），已删除，只留 .NET SDK 8.0（351Mbps）和 9.0（102Mbps）。

2026-11 第二轮扩充的四个组：

- **米哈游**：原神/星铁/绝区零的 PC 完整包分卷，单卷 7–10GB，够千兆跑满 60 秒不重连。
  URL 带版本时间戳目录，**游戏更新就失效** —— 用官方 API 拿最新：
  `hyp-api.mihoyo.com/hyp/hyp-connect/api/getGamePackages?launcher_id=jGHBHlcOq1&game_ids[]=<id>`
  （原神 `1Z8W5NHUQb`、星铁 `64kMb5iAWu`、绝区零 `x6znKlJ0xK`）。
  注意原神 `.001` 会偶发 404（CDN 节点缓存不一致）；11-17 复测 `.003` 也 404，现用 `.002/.004`
- **DataPacket/CDN77**：官方测速文件，`{三字码}.download.datapacket.com/10000mb.bin`，
  单文件 9.5GB，19 个节点全覆盖。**全是 http 明文**，且实测只有 26–36Mbps，靠节点叠加才有意义
- **LibreSpeed 公共节点**：`garbage.php?ckSize=512` 实时生成 512MB 不可压缩随机流，
  `no-store` 不缓存——不会出现「同一个文件被 CDN 优化过所以测不准」。不支持 Range，
  引擎从头读、读完重连，正好是要的持续流。上传侧同一节点换 `empty.php`，
  PUT/POST 都吃（实测各 200），是除自建 sink 外唯一成规模的上传目标
- **国内大文件补充**：王者荣耀 1.9GB、学习强国 266MB、Apple IPSW 3GB（WPS 296MB 因 11-17
  复测只有 0.10MB/s 已删）。
  王者荣耀另三条三网定向域名实测不可用：联通 `ml-dlied4` 解析失败、移动 `cdntips` 哈希子域失败、
  电信 `csy.tcdnos` 回 **418 风控**（引擎已把 418 识别为「目标端风控拦截」）


### 第一轮扩充的三个组（微软 / B站 / 字节）

- **微软**：.NET SDK 8.0 / 9.0 各 212MB，`dotnetcli.azureedge.net` 固定版本号，升级时要手动换。
  实测 351 / 102 Mbps。原先还有 VS Code 两条（`update.code.visualstudio.com/latest/...`，
  URL 永久有效、302 到当前版本），2026-11 复测**只有 22–23 Mbps** 已剔除 ——
  那个 302 的落点会漂到 Azure Front Door，落到金山云广州还是绕出国全看运气
- **B站**：`dl.hdslb.com/mobile/latest/...` 同样是「最新版」语义，安卓 64 位 231MB、
  通用 183MB、macOS 182MB、安卓 HD 122MB、必剪 42MB。注意 Windows 客户端
  `bili_win-install.exe` 返回 403，只有移动端和 mac 能直取
- **字节**：只探到抖音 PC 客户端 95MB。飞书 / 剪映 / 豆包的下载页是 JS 渲染，
  真实直链带签名参数、几分钟就失效，不适合放进清单

有两点值得记住：

- **Vultr 会按并发掐**。同一节点打到 8 条以上并发就回 503，串行访问立刻恢复。
  所以拆成 4 个地区组，让 failover 把压力摊开，别指望单节点跑满
- **带版本号的地址会随厂商发版失效**（百度 8.10.5.101、爱奇艺 10.9.1、.NET SDK 9.0.100）。
  这也是把源放云端的理由：换一条推上去就行，不用重新打包。
  用 `latest` 语义的（VS Code、B站）不受影响，只有固定版本号的要盯

## 改完怎么发

1. 改 `profiles`（加、删、换地址）
2. **改 `rev`** —— 不变的话客户端认为没有更新，不会提示也不会重绘
3. 提交推送：

   ```bash
   git add cloud/sources.json
   git commit -m "cloud: 换掉失效的 XX 源"
   git push
   ```

4. GitHub 那边的 CDN 有 5 分钟缓存，客户端最迟一个 `ttlSec`（默认 6 小时）后生效。
   想立刻看到就点侧栏「立即刷新」；缓存还没过的话会拿回旧内容，等几分钟再点

不需要重新打包，不需要重启进程。

## 为什么用 raw 而不是别的

- raw 支持 `ETag` 与 `304`：客户端手上那份没变就不重读，一次刷新只有一个空响应
- `Cache-Control: max-age=300` —— 5 分钟延迟，对配置文件正合适
- jsDelivr 国内确实更快，但 `max-age=604800`（**7 天**），改完要等一周才生效，不能放配置
- 私有仓库不行：raw 对私有库要带 token，而客户端不发送任何自定义认证头
- 国内直连 raw 是时通时不通的。NAS 上先验一条：

  ```bash
  curl -sS -o /dev/null -w "%{http_code} %{time_total}s\n" --max-time 20 \
    https://raw.githubusercontent.com/Jettype/fnspeed/main/cloud/sources.json
  ```

  200 就放心用；超时或 000 就得换 Gitee 或对象存储

## 要不要签名

服务端配了密钥就必须签，否则整份被拒；没配密钥就不校验。

```bash
./tools/sign_cloud.py cloud/sources.json           # 用 etc/cloud-secret 里的密钥，原地写回
./tools/sign_cloud.py cloud/sources.json --verify  # 只校验现有签名
```

签名原文是纯文本行协议，改算法要同时改 `tools/sign_cloud.py` 和 `src/cloud.go` 两处。

## 改之前先看一眼

- 字段说明与降级逻辑：[docs/CLOUD.md](../docs/CLOUD.md)
- 每条地址必须过 `checkEndpointURL`（http/https + 有主机名 + ≤4096 字符），
  任一条不合法**整份**被拒，不是丢掉那一条
- `up-sink` 那条是 `127.0.0.1:8977`，只在 NAS 本机能用，要测得改成局域网 IP
- 并发与时长不写在清单里：它们由界面上的「全局参数」控制，写在这里也不生效

