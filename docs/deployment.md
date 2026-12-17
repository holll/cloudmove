# Linux 后台服务与升级

适用于使用 systemd 的 Linux amd64、arm64 主机。网页默认只监听 `127.0.0.1`。不需要 Go 编译环境。安装和升级使用同一份 [安装脚本](../scripts/install.sh)，脚本以管理员身份写入系统文件，服务以专用的 `cloudmove` 用户运行。

## 1. 安装

准备 Bash、curl、CA 证书、GNU tar、gzip、coreutils、awk、getent、useradd 和 systemd。以下命令以 Debian / Ubuntu 为例。先下载并检查脚本，不要直接把网络响应管道到 root shell。

```sh
sudo apt-get update
sudo apt-get install -y curl ca-certificates tar gzip coreutils passwd
curl -fsSL https://raw.githubusercontent.com/holll/cloudmove/main/scripts/install.sh -o install.sh
less install.sh
sudo bash install.sh
```

默认解析 GitHub 最新正式版；也可在命令后指定已发布的稳定标签 `vX.Y.Z`。脚本按架构下载同一版本的压缩包和 `SHA256SUMS`，精确匹配文件名、核对摘要后才安装。校验不通过不会更新程序。两份文件来自同一发布源，校验不能代替信任该发布源。如果服务器无法访问 GitHub，可自行下载对应标签的 `cloudmove_vX.Y.Z_linux_amd64.tar.gz`（ARM 主机为 `arm64`）和 `SHA256SUMS`，放在同一个可信目录，再用 `sudo bash install.sh vX.Y.Z --from /path/to/release` 离线安装。请用真实标签替换示例，确认该版本具备需要的功能。

| 项目 | 默认位置 |
| --- | --- |
| 程序 | `/usr/local/bin/cloudmove` |
| 服务 | `/etc/systemd/system/cloudmove.service` |
| 环境配置 | `/etc/cloudmove/cloudmove.env`，root 所有、权限 0600 |
| 账号库、密钥、任务和缓存 | `/var/lib/cloudmove`，服务用户所有、权限 0700 |

与手动运行的默认数据目录不同。不要同时启动两个进程操作同一份数据。首次安装遇到已有同名用户或数据目录冲突时，先核实归属，不要递归改动其他业务的权限。

## 2. 验证与访问

```sh
systemctl status cloudmove.service --no-pager
sudo journalctl -u cloudmove.service -n 40 --no-pager
/usr/local/bin/cloudmove version
sudo -u cloudmove /usr/local/bin/cloudmove key -data /var/lib/cloudmove
```

最后一条命令显示管理口令，只在自己的终端查看。**不要用 root 执行取口令命令**，以免首次创建的密钥归属错误。在自己的电脑通过 SSH 转发，访问 <http://127.0.0.1:8787>：

```sh
ssh -N -L 8787:127.0.0.1:8787 user@server
```

### 反向代理与实时进度

网页通过同源的 `GET /api/events` 接收状态；暂停、继续等操作仍是普通 HTTP POST，不需要 WebSocket 的 `Upgrade` 头。使用 SSH 隧道或直连不需额外配置。如果已通过反向代理正常登录和操作 CloudMove，请为此路径关闭缓存、缓冲和压缩，并将上游读取超时设为至少 60 秒，避免正常空闲时断流。下面的 Nginx 片段只配置 SSE，不改变现有站点的访问限制和同源设置：

```nginx
location = /api/events {
    proxy_pass http://127.0.0.1:8787;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_cache off;
    gzip off;
    proxy_read_timeout 60s;
}
```

登录后在浏览器开发者工具的「网络」中查看 `/api/events`：应返回 `200` 和 `text/event-stream`，连接保持打开并持续收到事件，正常情况下不应反复出现 `/api/state`。如果经代理只能轮询，优先检查此路径上的 CDN 或代理缓冲、缓存和超时；浏览器会自动尝试恢复推送，不影响后台迁移。

## 3. 配置网盘、磁盘和通知

使用 `sudoedit /etc/cloudmove/cloudmove.env`，每行一个变量，不要写 `export` 或命令替换。保存后执行 `sudo systemctl restart cloudmove` 并查看日志。重启会打断当前传输，请先确认任务状态。

```ini
CLOUDMOVE_HOST=127.0.0.1
CLOUDMOVE_PORT=8787
CLOUDMOVE_MIN_FREE_MIB=256
CLOUDMOVE_RESUME_FREE_MIB=512
CLOUDMOVE_PIKPAK_PROXY=http://127.0.0.1:7890
CLOUDMOVE_115_PROXY=direct
CLOUDMOVE_BAIDU_PROXY=direct
```

- 按实际环境选择代理，不需要则保留模板中的注释。代理地址相对服务所在主机；网页中显式设置的账号代理或直连优先。主机地址或端口变化时同步调整 SSH 隧道或防火墙。
- 默认 `CLOUDMOVE_HOST=127.0.0.1`。确需局域网访问时改为 `0.0.0.0`，重启后用 `http://服务器IP:8787` 打开。未登录时仅放行登录页、登录脚本、样式和 `/api/login`，其余页面与 API 都在路由前要求有效管理会话。**HTTP 为明文，口令和会话 Cookie 会明文经过网络**；只应在可信局域网使用，并在防火墙中限制来源，最好用 TLS 反向代理。不要直接暴露公网。
- 两个空间参数单位为 MiB，分别是最小预留和恢复阈值。建议恢复值高于预留值，避免反复切换。实际空间还必须容纳当前文件和未清理的缓存。
- 若要启用本地网盘，设置 `CLOUDMOVE_LOCAL=/srv/cloudmove-files`。目录必须独立于数据目录，服务用户必须有对应读写权限。服务使用只读系统目录和用户主目录隔离；在 `/srv` 创建专用目录，并用 `sudo systemctl edit cloudmove` 添加以下内容，不要直接改安装脚本管理的 unit：

```ini
[Service]
ReadWritePaths=/srv/cloudmove-files
```

修改 unit 覆盖项后执行 `sudo systemctl daemon-reload` 和 `sudo systemctl restart cloudmove`。不要把主目录、系统根目录或含凭据的位置开放为网盘。

### 可选通知

默认关闭。以下设置可单独使用，也可同时启用。设置后，任务摘要会发送给相应接收方，启用前请确认接收人和脚本可信。

```ini
CLOUDMOVE_MEOW=你的MeoW昵称
CLOUDMOVE_NOTIFY_SCRIPT=/usr/local/libexec/cloudmove-notify
```

- `CLOUDMOVE_MEOW` 填写昵称而非网址。使用 [MeoW HTTPS API](https://www.chuckfang.com/MeoW/api_doc.html) 发送文本。建议使用稳定、可信的独立网络出口。仅当 HTTP 与业务状态均为 200 且 `data=true` 时视为接口已接受，并非设备已读。错误、限流或结果不明时不会自动重试。
- 脚本必须是可信的可执行普通文件、绝对路径，不能是符号链接，不允许组或其他人写。建议由 root 持有并设为 0755，父目录同样不可由服务用户修改。**不拼接 shell 命令**，不传命令行参数，消息通过标准输入以 UTF-8 文本加换行传入。脚本仅有固定 `PATH`，不继承代理、昵称等服务环境变量；标准输出、错误输出丢弃。脚本与服务共享用户和权限，必须可信、快速退出，不要自行后台常驻或将通知文本作为命令执行。
- 两个渠道分别异步处理，各有 16 个排队位置；队列满时丢弃新消息。单次处理最多 10 秒，关闭服务时最多等待 2 秒排空，未发送的消息不持久化。失败只记脱敏诊断，不改变任务结果。以迁移台任务状态为准。

## 4. 升级和排障

1. 等待传输结束，执行 `sudo systemctl stop cloudmove`。将整个 `/var/lib/cloudmove` 和 `/etc/cloudmove` 备份到私有存储，保留属主、权限和全部密钥。备份也包含明文文件缓存，请妥善保管。
2. 查看目标版本说明，重新下载并审阅安装脚本。运行 `sudo bash install.sh` 或指定版本。安装器替换程序和主 unit，保留原环境配置、数据和 systemd 覆盖项，随后启用并重启服务。新增配置请按版本说明手动添加。
3. 重复第 2 节验收。升级失败时先检查日志；若校验阶段失败且之前手动停过服务，可用 `sudo systemctl start cloudmove` 启动原版。若新版已变更数据格式，不要直接降级；停止服务后配套恢复升级前的程序和完整备份。

| 现象 | 先检查 |
| --- | --- |
| 无法下载或校验 | 标签是否已发布、架构是否匹配、文件名和校验清单是否同版本。不要跳过校验。 |
| 服务反复重启 | `sudo journalctl -u cloudmove -b -n 80`；检查端口、数据权限、磁盘阈值、代理和通知配置。 |
| 本地网盘只读 | 检查目录权限和 `ReadWritePaths` 覆盖项；不要放宽整机隔离。 |
| 通知缺失 | 检查昵称和脚本权限、退出码、服务网络与限流日志。超时可能已送达，不要盲目重发。 |

停止并禁用服务：`sudo systemctl disable --now cloudmove.service`。该操作不删除账号、密钥或迁移数据。
