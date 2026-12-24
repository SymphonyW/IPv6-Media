<img src="assets/brand/app-icon-preview.png" width="88" alt="Hexis 图标">

# Hexis

**先走 IPv6，是一种习惯。**

Hexis 是一款 Windows 桌面网络工具。抖音、网易云音乐和微信共用 IPv6 优先策略。打开「流量保护」并从「快捷启动」打开客户端，Hexis 转发的请求仅在目标没有 IPv6 地址时使用 IPv4。关闭保护后，本地代理恢复使用 Windows 的联网设置。

名称含义、图标设计和品牌色见 [BRAND.md](BRAND.md)。

## 构建

在 Windows x64 上使用 Go 1.25.6 或更新版本。运行桌面界面需要 Microsoft Edge WebView2 Runtime。进入项目目录后运行：

```powershell
go test ./...
go build -trimpath -ldflags="-H=windowsgui -s -w" -o .\dist\Hexis.exe .
```

图标源文件为 `assets/brand/app-icon.svg`，`hexis.ico` 包含 16 至 256 px 的多尺寸图标。修改 `hexis.manifest` 或 `hexis.ico` 后，运行 `go generate .` 更新 `rsrc_windows_amd64.syso`。开启流量保护时，按 Windows 提示授予临时出站过滤所需的权限。

客户端安装路径在 `main.go` 的 `apps` 和 `wechatApp` 中配置。默认路径为 `D:\douyin\douyin.exe`、`D:\CloudMusic\cloudmusic.exe`、`D:\Weixin\Weixin.exe`。已打开的客户端可从托盘退出后，再通过 Hexis 启动以加载代理设置。

## IPv6 节点选择

第一个 IPv6 地址迟迟连不上时，Hexis 约 250 毫秒后尝试下一个，先连上的地址用于这次请求。最近连成功的地址仍出现在 DNS 结果里时，下次优先试它。

IPv6 查询确认没有地址后，Hexis 才解析并使用 IPv4 地址。指定 IPv4 地址的连接可直接使用 IPv4。IPv4 回退适用于各类内容，无流量上限。IPv6 查询异常或已找到的 IPv6 地址全部连接失败时，当前请求会报错。

地址选择规则覆盖 Hexis 处理的 HTTP 请求和 HTTPS 隧道。临时规则允许本机代理。抖音与网易云音乐开启保护后，绕过本地代理的 IPv4 直连会被持续拦截；网易云音乐不读取本地代理参数，需要依靠临时规则阻止 IPv4 直连才能走 IPv6。微信保护在检测到 IPv4 直连被拦截时会自动撤销直连过滤，界面此时显示「代理中」，Hexis 处理的请求继续使用 IPv6 优先策略。
