# AGENTS.md

适用于整个 CloudMove 仓库。CloudMove 是用 Go 编写的个人网盘迁移工具，内置中文 Web 管理台。用户操作和部署说明见 [README](README.md) 与 [部署文档](docs/deployment.md)。

## 改动流程

- 动手前先看 `git status`、相关代码和现有测试；保留用户已有改动。只改任务需要的范围，避免顺手重构、升级依赖或重新格式化无关文件。
- 用户指定代理分工或模型路由时，按指定委托；路由不可用则说明原因，不擅自替换。验收时亲自核对实际 diff，并重跑关键测试，不只依赖实现者的报告。
- 完成时说明改了什么、实际跑了什么、哪些场景未验证。除非用户明确要求，不提交、不推送、不打标签、不发布或部署。仓库及公开材料以 CloudMove 自身功能为准，不宣称它替代或继承其他项目。

## 代码位置

- `cmd/cloudmove/`：CLI、服务启动与监听参数。
- `internal/transfer/`：SQLite 任务清单、调度、空间保护、下载缓存、校验和进度；`internal/drive/`：驱动契约及共用传输逻辑。
- `internal/accounts/`：账号、凭据和代理设置；`internal/{pik,pikpak,pan115,baidu,local}/`：网盘接入和本地驱动。
- `internal/web/`：管理 API、会话和 SSE；`internal/web/static/`：原生 HTML/CSS/JS，随 Go 二进制嵌入，不需要独立的前端构建。
- `scripts/`：浏览器回归、安装与打包工具；`.github/workflows/release.yml`：CI 和标签发布流程。

## 不变量

- **迁移与删除**：默认保留源文件，不主动覆盖目标。启用源文件清理时，只有目标校验通过、源和目标身份复核通过且已持久化清理意图，才可删除；结果不明时不得自动重放删除。管理台单文件删除必须把列表中的 `file.id` 作为 `expectedID` 发送，绑定用户确认的对象，保留驱动复核。不得为减少网盘请求而跳过这些检查。
- **缓存与进度**：只有已校验完成的文件才计入任务完成字节和文件数。断点已有前缀计入当前文件进度，但不计入新下载的速率。下载前，缓存可用空间不低于安全预留、但扣除预留后仍装不下当前文件剩余内容时，只跳过该文件并记录原因；低于安全预留、实际写满或本地目标盘空间不足时，保留暂停和恢复逻辑。
- **网盘请求**：网盘提供分页 token 时，完整列表遍历应沿 token 前进，不反复读取前置页；保留分页、重名和取消检查。区分只读请求、可重试的暂时故障和结果不明的写入；不要因认证失效循环登录，也不要擅自增加下载并发或轮询频率。
- **账号与数据**：保留管理台会话与同源检查、账号代理隔离及默认回环监听。不得把真实口令、Cookie、令牌、签名 URL、账号库、任务库或缓存纳入提交、公开日志或测试样本。测试用模拟 HTTP 和临时数据目录，不操作真实网盘或运行中的服务。
- **WebUI**：每个进度条都要显示预计剩余时间，或明确说明暂无法估算。速度按 `1000` 换算为 `KB/s`、`MB/s`，文件大小和磁盘容量按 `1024` 换算为 `KiB`、`MiB`、`GiB`。总览只计上传和下载，不把本地校验速度混进去。写操作应区分「正在处理」「写入失败」和「写入成功但刷新失败」。

## 验证

使用 [go.mod](go.mod) 声明的 Go 版本或更新版本，Go 源码用 `gofmt`。按改动范围选择验证：

```sh
# Go 逻辑、队列或驱动
go test -count=1 ./...
go test -race -count=1 ./...
go vet ./...

# WebUI：需要 Node.js、Python Playwright 和 Chromium
node --check internal/web/static/app.js
node --check internal/web/static/login.js
root="$PWD"
tmp=$(mktemp -d)
go build -trimpath -o "$tmp/cloudmove" ./cmd/cloudmove &&
  (cd "$tmp" && python3 "$root/scripts/browser_test.py")

# Linux 安装或升级脚本：只操作临时目录
bash scripts/install_test.sh
```

- 命令从仓库根目录执行。WebUI 测试用新构建的二进制启动临时回环服务，不覆盖已有二进制，也不替换运行中的服务。
- 并发、重试或数据保护逻辑变化时，给对应边界补可重复的回归测试；优先用请求计数、模拟响应或可控时钟，不依赖真实服务和随机等待。
- 提交前检查 `git diff --check` 和暂存范围。发布标签会触发 GitHub Release，不能把推送源码视为发布授权。
