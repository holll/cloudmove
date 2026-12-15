# CloudMove · 个人网盘迁移台

[下载最新版](https://github.com/holll/cloudmove/releases/latest) · [安装](#安装) · [快速使用](#快速使用) · [添加网盘](#使用-web-管理台) · [设置代理](#代理设置) · [升级与排障](#升级与排障)

CloudMove 是一款个人网盘迁移工具。在网页上选择来源和目标，就能把 PikPak、百度网盘、115 或本地目录中的文件和文件夹复制到另一个账号或位置。适合把 PikPak 文件整理到 115，也可以反向迁移。

```text
源网盘 ──下载一个文件──▶ 本机缓存 ──校验后上传──▶ 目标网盘
                            └── 目标校验通过后才清理缓存
```

**默认只复制，不删除源文件。** 数据经过运行服务的机器，不是跨盘秒传。单个可执行文件内嵌中文管理台和 SQLite，直接调用三个 Go SDK。无需额外安装网盘 CLI 或数据库服务。

## 安装

从 [GitHub Releases](https://github.com/holll/cloudmove/releases/latest) 下载对应平台的程序包和同一版本的 `SHA256SUMS`，不要下载自动生成的 Source code。可使用普通用户运行。

| 系统 | x86-64 / AMD64 | ARM64 / AArch64 |
| --- | --- | --- |
| Linux | `linux_amd64.tar.gz` | `linux_arm64.tar.gz` |
| macOS | `darwin_amd64.tar.gz` | `darwin_arm64.tar.gz`（Apple 芯片） |
| Windows | `windows_amd64.zip` | `windows_arm64.zip` |

Linux 用 `uname -m` 确认架构。在下载目录内，以 v0.2.0 Linux ARM64 为例：

```sh
pkg=cloudmove_v0.2.0_linux_arm64.tar.gz
grep -F "  $pkg" SHA256SUMS | sha256sum -c - && tar -xzf "$pkg" cloudmove
./cloudmove version
```

macOS 使用 `shasum -a 256 压缩包文件名`，Windows PowerShell 使用 `Get-FileHash 压缩包文件名 -Algorithm SHA256`。核对摘要后再解压。Windows 请将后续命令的 `./cloudmove` 替换为 `.\cloudmove.exe`，使用仅当前用户有访问权限的数据目录。

使用 systemd 的 Linux 主机可用[安装与升级脚本](docs/deployment.md)部署独立低权限服务，保留配置和数据。

## 快速使用

```sh
# 先取管理口令，再启动。口令只在本机查看，不要发给他人。
./cloudmove key
./cloudmove serve
```

浏览器打开 <http://127.0.0.1:8787>，输入管理口令。第一次运行自动创建 `~/.cloudmove`。`serve` 可省略。服务在前台运行，Ctrl+C 正常停止。关闭网页不会中断服务器上的任务。

机器在远端时，在自己的电脑上通过 SSH 转发，仍访问上述本机地址：

```sh
ssh -N -L 8787:127.0.0.1:8787 user@server
```

服务只监听 IPv4 回环地址，拒绝非本机 Host 和跨站请求，不支持直接公网托管。管理口令为随机 256 位密钥，每次登录轮换单个管理会话，最长 12 小时。**管理台登录和网盘授权是两个步骤**。

### 选择缓存盘或启用本地网盘

```sh
# -data 需使用独立私有目录；-local 是另一个已经存在的目录
mkdir -p "$HOME/CloudMoveFiles"
./cloudmove key -data /mnt/storage/cloudmove-data
./cloudmove serve -data /mnt/storage/cloudmove-data -port 8787 -local "$HOME/CloudMoveFiles"
```

- `-data` 同时承载密钥、账号库、SQLite 和缓存，Unix 权限要求 0700。所有命令使用同一个 `-data`。一个目录只允许运行一个服务实例。
- `-local` 默认关闭。启用后只能浏览指定根目录下的文件，不能与 `-data` 嵌套。为了避免恢复时写错路径，首次启用后绑定该目录；更换路径应新建数据目录。只挂载自己打算迁移的文件夹，不要挂载用户主目录、系统根目录、凭据或不受信任的共享目录。只支持普通文件和目录，不迁移链接。输出使用硬链接排他发布，目标文件系统须支持该操作。
- 缓存盘须能容纳最大单文件。默认预留 256 MiB，空间恢复后需能容纳当前文件并额外留下 512 MiB。完整缓存保留到校验成功或删除任务记录。以本地为目标时也检查本地目标盘，同盘时需容纳缓存和最终副本。

## 使用 Web 管理台

1. 点击「添加网盘」，选择类型并设置唯一别名。支持多账号，不导入已有 CLI 的配置。
2. 在「新建迁移」选择不同的来源、目标账号。来源可以选单个文件或文件夹；保存目录可浏览或输入新路径。以 `/` 表示根目录。例如来源 `/电影`、目标 `/备份`，会把 `/电影/示例.mkv` 复制为 `/备份/示例.mkv`，不再额外嵌套一层 `电影`。递归保留空目录。
3. 点击「加入队列」。可以连续提交多个任务；按入队顺序一次运行一个任务、处理一个文件。建议先用测试目录和小文件核对权限及校验结果。迁移时请不要修改源文件或写入同名目标。
4. 在任务列表暂停、继续或取消。暂停或取消只停止接下来的工作，已经写入的目标不会回滚。取消后不可继续。删除任务记录会一并清理该任务的缓存，不会删除任何已上传的文件。
5. 正常重启后自动接续排队和运行任务。故障恢复以 SQLite 清单为准，不重复复制已完成项；旧版遗留的中断任务仍需手动继续。未完成的单文件需要重新下载或复用完整缓存，不支持字节级续传。

### 自动重试与保护

- 已识别的暂时网络或服务故障最多自动重试三次，间隔约 5、10、20 秒。认证失效、需人工验证或缺少账号时会暂停**整个队列**，不会循环登录；处理好凭据后点「恢复队列」。遇到冲突或摘要不匹配则停止当前任务，不盲目重试。
- 空间不足时暂停当前任务，约每 5 秒重新检查；队首等待期间，后续任务不会跳过它。需要先处理其他任务时，可手动暂停等待中的任务。`CLOUDMOVE_MIN_FREE_MIB` 与 `CLOUDMOVE_RESUME_FREE_MIB` 调整阈值。写入期间发现空间逼近预留线，会停止本次写入，保留已完整校验的缓存。
- 失败可在修复原因后点「继续」。可配置 [MeoW 和本地脚本通知](docs/deployment.md#可选通知)；通知默认关闭，任务结果不依赖通知送达。

### 可选：校验后清理源文件

- 勾选后须再次输入源路径确认，不能用于整个网盘根目录。PikPak、115 源文件移入各自回收站；本地源文件从磁盘删除，不进入系统回收站。**百度网盘暂不支持作为清理来源**，仍可正常复制和作为目标。不会清理源文件夹。
- 清理逐文件发生，不等整个任务结束；取消不会还原已经清理的文件。只有两端身份、大小和摘要都符合预期时才执行；不同摘要算法用完整缓存桥接。服务商不提供跨网盘事务，请勿在任务运行时并发修改两端。
- 清理请求结果不明时保留缓存，**不会重发同一清理请求**。请核对源、目标；如果源已不存在且目标仍与校验记录一致，「继续」可完成记账。若源路径仍有文件，不会再次删除。

| 网盘 | 在页面如何登录 | 注意事项 |
| --- | --- | --- |
| PikPak | 邮箱与密码，或仅输入 Refresh Token | 不保存账号密码。使用 Piko 的第一方 Android 客户端身份和私有 `/drive/v1` API；项目方称该路线不计入 Connected Apps 的月度传输子限额，尚未用你的账号验证。旧版 Web 身份会话的刷新令牌可能失效，升级后请重新登录一次。 |
| 115 | 点击获取二维码，使用 115 手机应用扫码确认；或输入 Cookie | 使用 Web 端会话；同一客户端登录可能影响原有登录。Cookie 至少含 UID、CID、SEID，可含 KID。 |
| 百度网盘 | 粘贴本人在 pan.baidu.com 的 Cookie，包含 `BDUSS` 和 `STOKEN` | 无需开放平台应用。Cookie 等同会话凭据，请勿分享，过期需重新绑定。旧版百度令牌在首次启动新版时从账号库移除，保留历史别名和身份摘要；请用同一百度账号和原别名重新添加。 |

「退出登录」仅注销管理会话。「断开」移除该别名的本地网盘凭据，不撤销服务商授权，不删除文件。断开后保留别名和身份摘要，以防将任务恢复到别人的账号。重新添加时使用原别名、原网盘和原账号。需要撤销授权时请在网盘官方页面处理。

### 代理设置

最简单的方式是在网页「添加网盘 → 网络连接」中选择「为此账号指定代理」，填写如 `http://127.0.0.1:7890` 或 `socks5h://127.0.0.1:1080`。这里的 `127.0.0.1` 指 **运行 CloudMove 的主机**，不是访问网页的电脑。自定义地址和认证信息随该账号加密保存；界面只展示模式。若要变更账号级设置，请等任务结束后断开并以原别名重新添加。

也可以在启动时设置服务默认值。例如只让 PikPak 走代理，115、百度直连：

```sh
CLOUDMOVE_PIKPAK_PROXY=http://127.0.0.1:7890 \
CLOUDMOVE_115_PROXY=direct CLOUDMOVE_BAIDU_PROXY=direct ./cloudmove serve
```

- 顺序：网页账号的指定代理或始终直连 > 对应 `CLOUDMOVE_*_PROXY` 环境变量 > Go 默认环境代理规则（`HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`）。「系统环境」不代表一定使用代理。更改服务环境变量后重启，已有跟随服务设置的账号不用重新登录。
- `direct` 强制直连；显式地址支持 `http://`、`https://`、`socks5://`、`socks5h://`，如有用户名和密码，应分别做 URL 编码。不信任的代理不可用。代理不可用会报错，不自动回退直连。不会改动管理台监听方式。
- 配置覆盖登录（含 115 二维码）、目录、原文件下载及上传分片。CLI 自行配置，和管理台不共享会话或账号代理：分别使用 `PIKPAKDRIVER_PROXY`、`DRIVER115_PROXY`、`BAIDUDRIVER_PROXY`。

### 下载、上传与进度

SDK 只向服务端提供下载 URL 和请求所需的附加信息：PikPak 和百度用 `DownloadRequest`，115 用 `DownloadWithUA`。CloudMove 用相应账号的代理和重定向策略执行 GET，写入私有临时文件，检查长度和源摘要后才通过目标 SDK 上传。临时链接、Cookie 和签名不进入任务列表和 SQLite。重试下载时重新获取请求，不复用过期链接。

任务进行中，网页约每秒刷新一次。上方为已完成文件数和已校验的累计字节，下方显示当前文件的阶段、进度条、字节和百分比。下载按落盘写入量，上传按文件正文交给网络层的字节量（不含预读摘要和协议开销），不是服务端已持久化字节。秒传、已存在的块或复用缓存可跳过部分或全部传输；百分比不会伪造补齐。校验阶段不显示虚构的百分比。只有目标校验通过才计入完成。当前文件进度只在内存中保存，重启后仍以原先的逐文件清单恢复。

### 数据与边界

- 账号信息保存在 `accounts.enc`，AES-256-GCM 加密，密钥 `vault.key` 与其同目录。`admin.key` 是独立管理口令。此设计不能防御取得整个目录读取权限的人。不要分享或提交数据目录。
- `transfer.db` 包含任务、文件路径和校验元数据；`cache/` 可能有完整明文文件。不要将它们暴露到 Web 或作为网盘根目录。需要更强保护时使用加密磁盘。
- 本地同时计算 GCID、SHA-1 和 MD5，按来源与目标实际提供的摘要分别比对。摘要是传输一致性检查，不是恶意内容认证。缺少可识别摘要、重名歧义、源变更或同名冲突都会停止，不会主动覆盖。目标已存在时可能仍需下载源文件以便跨算法核对。服务商在最终检查与写入之间发生变更时无法提供跨服务原子性。
- 三个网盘的部分接口为非官方接口，可能随服务变化。仅用于有权访问和迁移的文件。

## 升级与排障

升级前等当前文件完成并停止服务，备份**整个**私有数据目录（包括密钥和缓存），再校验并替换可执行文件。用 `cloudmove version` 确认版本，按原用户和原 `-data`、`-local` 参数启动。只替换程序，不要覆盖数据。备份应与原目录同等保密。

| 现象 | 先检查 |
| --- | --- |
| 远程管理页打不开 | 服务只监听本机；检查 SSH 隧道和端口，浏览器使用 `127.0.0.1` |
| 管理口令无效 | 确认 `key` 与 `serve` 使用同一用户和数据目录；在可信终端重新查看口令 |
| PikPak 连接超时 | 在服务所在机器检查代理是否可达，再检查账号的网络连接设置。遇验证失败先停，不要连续重登 |
| 空间不足或校验失败 | 查看缓存盘可用空间和目标同名文件；空间不足时释放空间；校验失败时排除原因后点「继续」。不要手动修改任务数据库 |

## 开发和验证

需要 Go 1.25 或以上。只需 CloudMove 源码，首次构建时 Go Modules 会自动拉取两个独立发布的 SDK，不需要相邻源码目录或网盘 CLI。PikPak 驱动已内置在 `internal/pikpak`。

| 网盘 | Go 包 | 固定版本 |
| --- | --- | --- |
| 115 | `github.com/holll/115driver/pkg/driver` | [v1.4.0](https://github.com/holll/115driver/tree/v1.4.0) |
| PikPak | 内置 `internal/pikpak`（基于 `github.com/holll/pikpakdriver/pkg/pikpak` 修改） | [pikpakdriver v0.2.0](https://github.com/holll/pikpakdriver/tree/v0.2.0) · Android 身份对齐 [pikpak-kotlin `41610af`](https://github.com/NihilDigit/pikpak-kotlin/tree/41610afa5f391b500c3e85954717222cb24e8779) |
| 百度 | `github.com/holll/baidudriver/pkg/baidu` | [v0.1.0](https://github.com/holll/baidudriver/tree/v0.1.0) |

```sh
# 在 cloudmove 项目目录执行
go mod download
go mod verify
go test -race ./...
go vet ./...
go build -trimpath -o cloudmove ./cmd/cloudmove
# 可选 UI 冒烟测试，需要 Python Playwright 及 Chromium
python3 scripts/browser_test.py --source-ui
# Linux 隔离安装与升级测试，不修改本机服务
bash scripts/install_test.sh
```

单元与集成测试使用模拟 HTTP 和临时目录，覆盖账号校验、二维码交换、Cookie 迁移、代理隔离、传输进度、文件列表、校验、迁移恢复和拒绝覆盖等；不代表真实网盘联调通过。构建后静态资源已嵌入，修改页面后需要重新构建并重启服务。

参考：[OpenList 百度网盘驱动](https://github.com/OpenListTeam/OpenList/tree/b3061d87af4a3d1c0cf35f93f1634cd5e5c55f12/drivers/baidu_netdisk) · [BaiduPCS-Go](https://github.com/qjfoidnh/BaiduPCS-Go/tree/1b9131817aaf8ca7dee24bc00e33ebc4c7a5cc73/baidupcs) · [115driver](https://github.com/holll/115driver) · [pikpakdriver](https://github.com/holll/pikpakdriver) · [Piko 的 pikpak-kotlin](https://github.com/NihilDigit/pikpak-kotlin)。

许可：AGPL-3.0，见 LICENSE。

### 发布维护

提交到 `main` 或发起 PR 时，GitHub Actions 会运行测试和六平台构建。发布前添加 `docs/releases/vX.Y.Z.md`，在通过测试的提交上推送同名稳定标签 `vX.Y.Z`。全部平台构建通过后自动生成 Release 和 SHA-256 校验清单。Linux 本地打包示例：`bash scripts/package.sh dev linux amd64`，需要 Go、Bash、GNU 工具及 Python 3，产物在 `dist/`。
