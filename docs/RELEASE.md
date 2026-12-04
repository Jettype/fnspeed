# 发版与签名

面向「已经能跑 `./build.sh`」之后的那一段。打包结构、安装细节见
[INSTALL.md](INSTALL.md)，上架自查见 [SUBMIT.md](SUBMIT.md)。

## 为什么不自动化

fnOS v1.2.1202 起，手动安装会校验 fpk 签名，且只有签名包才能继续收到商店的在线更新推送。
签名必须用开发者私钥，而私钥不进仓库、也不进 GitHub Secrets —— 放上去等于把「以你的名义
签发应用」的能力交给了第三方平台。所以 CI 只做打包完整性自检，**Release 资产由本机产出后
手动上传**。

## 一次性准备

```bash
# 1. 装 fnpack（Windows 版是裸 PE，没有扩展名，下载后改名即可）
curl -L -o fnpack.exe https://static2.fnnas.com/fnpack/fnpack-1.3.4-windows-amd64
#   放到 PATH 里的任意目录，例如 %LOCALAPPDATA%\Programs\fnpack\

# 2. 导入开发者证书（只需做一次；续期/换证后重做）
fnpack cert import -key ./developer.key -crt ./developer.crt
fnpack cert status        # 显示 subject / 有效期 / 指纹，确认用的是哪张证书
```

签名材料放在仓库**之外**的独立目录（本机是 `E:\Film\FNspeed\fnspeed-cert\`），三件套：

| 文件 | 说明 |
|---|---|
| `developer.key` | 私钥，永不外传、不进包、不备份到网盘 |
| `developer.csr` | 当初上传换证书用的申请文件，可留档 |
| `developer.crt` | 平台签发的证书，有效期一年 |

`fnpack cert import` 会把 key 与 crt **复制**到 `%APPDATA%\fnpack\certificates\`，之后
`fnpack build` 默认读那里。换证书时两处都要更新，否则签出来的还是旧证书的包。

## 发版步骤

顺序不能变，尤其第 4 步别提前。

```bash
# 1. 改版本号三处同步：build.sh 的 VER、manifest 的 version、CHANGELOG 顶部标题
# 2. 本机构建（默认签名）
./build.sh

# 3. 确认签名真的在
tar tzf dist/fnspeed_x86_<VER>.fpk | grep META-INF
#    应看到 META-INF/signature.json、META-INF/checksums.json、META-INF/developer.crt
#    没有这三个文件 = 没签名 = 装不上，别往下走
tar xzOf dist/fnspeed_x86_<VER>.fpk META-INF/developer.crt | openssl x509 -noout -subject -dates

# 4. 推 main → 等 CI 绿 → 再单独推 tag
#    （改过 workflow 的那次提交不要同批打 tag，tag 事件可能漏触发）
git push origin main
git tag -a v<VER> -m "fnspeed <VER>"
git push origin v<VER>

# 5. 等 Release workflow 绿（它只做打包自检，不产出资产）
# 6. 手动把本机两个包挂到 Release 上
```

第 6 步两种做法，任选：

- 网页：打开对应 Release → Edit → 把 `dist/` 下两个 `.fpk` 拖进附件区 → Update release
- 命令行（装了 `gh` 且已登录）：`gh release upload v<VER> dist/*.fpk`

上传后核对：Release 资产数量为 2，大小与本机一致，`sha256` 相同。

## 提交商店

包必须是 **Release 资产**，不能是工作树里 `build.sh` 现打的产物——两者同名不同内容，
2026-11-15 已经踩过一次（同版本号、不同字节，审核拿到的是旧包）。

下载走镜像（本机直连 GitHub 大文件约 25 KB/s）：

```
https://gh-proxy.com/https://github.com/Jettype/fnspeed/releases/download/v<VER>/fnspeed_x86_<VER>.fpk
```

用 `sha256` 与 GitHub API 返回的 asset digest 比对，一致再提交。字段口径与七条硬规则见
[SUBMIT.md](SUBMIT.md)。

## 版本号规则

必须递增，同版本号提交会被跳过。打包方式变更是结构性改动，按语义化版本升 minor
（1.6.x → 1.7.0）；只改逻辑不改结构的补丁升 patch。

## 踩过的坑

- **`.sc` 进不了包**：fnpack 只打包白名单路径（`app/`、`cmd/`、`config/`、`wizard/`、
  manifest、两个 ICON），根目录的 `fnspeed.sc` 会被静默丢弃，`config/resource` 里声明
  `port-config.protocol-file` 也不复制也不报错。1.7.0 起不再使用 `.sc`。
- **签名后不能再改包**：`META-INF/checksums.json` 覆盖包内每个文件的 sha256，任何增删改
  都会让校验失败；`fnpack` 的签名原文格式未公开，手工重算签名不可行。
- **fnpack 的产物名固定**：输出 `<appname>.fpk` 且落在当前工作目录，`-d` 只指定工程目录。
  `build.sh` 是在工程目录里直接跑再 `mv` 走，别改回 `-d` 加外部输出目录的写法。
- **Windows 上打出来的包权限位全是 0666**：Go 在 Windows 上读不到 POSIX 可执行位，
  fnpack 只能照抄。所以 `cmd/install_callback` 与 `upgrade_callback` 里各有一行
  `chmod 755 "$BIN"` —— 那是必须的，删掉程序就起不来。
