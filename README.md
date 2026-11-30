# IPv6 媒体助手

Windows 桌面工具。打开「流量保护」后，抖音和网易云音乐优先用 IPv6，已识别的图片节点可在缺少 IPv6 地址时限量使用 IPv4。关闭开关后恢复 Windows 的联网设置。

## 构建

在 Windows x64 上使用 Go 1.25.6 或更新版本。运行桌面界面需要 Microsoft Edge WebView2 Runtime。进入项目目录后运行：

```powershell
go test ./...
go build -trimpath -ldflags="-H=windowsgui -s -w" -o .\dist\IPv6-Media.exe .
```

修改 `media.manifest` 或 `media.ico` 后，运行 `go generate .` 更新 Windows 资源文件。开启流量保护时，按 Windows 提示授予临时出站过滤所需的权限。

客户端安装路径在 `main.go` 的 `apps` 中配置。默认路径为 `D:\douyin\douyin.exe` 和 `D:\CloudMusic\cloudmusic.exe`。通过窗口里的按钮打开客户端，便于助手接管支持本地代理的请求。

## IPv6 节点选择

第一个 IPv6 地址迟迟连不上时，助手约 250 毫秒后尝试下一个，先连上的地址用于这次请求。最近连成功的地址仍出现在 DNS 结果里时，下次优先试它。

允许退到 IPv4 的图片域名列在 `protection.go`。助手根据域名判断加密请求的用途。图片回退每条连接最多转发 4 MiB 下载和 512 KiB 上传，两款客户端合计每轮 10 分钟最多转发 32 MiB。视频、音乐、未知用途和 DNS 查询超时均会触发保护。

图片回退适用于经助手转发的请求。Windows 临时规则会拦截绕过助手的 IPv4 直连。客户端自行发起的 IPv6 直连由客户端选节点。
