# IPv6 媒体助手

Windows 桌面工具。打开「仅 IPv6」后，抖音和网易云音乐的出站连接会受到临时规则限制。关闭开关后恢复 Windows 的联网设置。

## 构建

在 Windows x64 上使用 Go 1.25.6 或更新版本。进入项目目录后运行：

```powershell
go test ./...
go build -trimpath -ldflags="-H=windowsgui -s -w" -o .\dist\IPv6-Media.exe .
```

修改了 `media.manifest` 或 `media.ico` 时，运行 `go generate .` 更新 Windows 资源文件。首次开启仅 IPv6 时，按 Windows 提示授予临时出站过滤所需的权限。

客户端安装路径在 `main.go` 的 `apps` 中配置。默认路径为 `D:\douyin\douyin.exe` 和 `D:\CloudMusic\cloudmusic.exe`。通过窗口里的按钮打开客户端，便于助手接管支持本地代理的请求。

## IPv6 节点选择

助手只尝试当前 DNS 返回的公网 IPv6 地址。第一个地址迟迟连不上时，约 250 毫秒后尝试下一个，先连上的地址用于这次请求。最近连成功的地址仍出现在 DNS 结果里时，下次优先试它。

这项优化缩短的是建立连接的等待时间。播放或下载速度还受服务器和网络路径影响。客户端自行直连的请求由客户端选节点。只有 IPv4 地址的服务器在仅 IPv6 模式下仍然无法访问。
