<img src="assets/brand/app-icon-preview.png" width="88" alt="Hexis 图标">

# Hexis

**先走 IPv6，是一种习惯。**

Hexis 是一款 Windows 桌面网络工具，为抖音、网易云音乐和微信分别提供 IPv4 / IPv6 开关。只开一项时仅允许该地址族；两项全开为混用（转发的连接优先 IPv6，没有 IPv6 地址时使用 IPv4）；两项都关闭时该应用恢复使用 Windows 的联网设置。

名称含义、图标设计和品牌色见 [BRAND.md](BRAND.md)。

## 构建

在 Windows x64 上使用 Go 1.25.6 或更新版本。运行桌面界面需要 Microsoft Edge WebView2 Runtime。进入项目目录后运行：

```powershell
go test ./...
go build -trimpath -ldflags="-H=windowsgui -s -w" -o .\dist\Hexis.exe .
```

图标源文件为 `assets/brand/app-icon.svg`，`hexis.ico` 包含 16 至 256 px 的多尺寸图标。修改 `hexis.manifest` 或 `hexis.ico` 后，运行 `go generate .` 更新 `rsrc_windows_amd64.syso`。启动 Hexis 时按 Windows 提示授予流量统计与临时出站过滤所需的权限。

客户端安装路径在 `main.go` 的 `apps` 和 `wechatApp` 中配置。默认路径为 `D:\douyin\douyin.exe`、`D:\CloudMusic\cloudmusic.exe`、`D:\Weixin\Weixin.exe`。已打开的客户端可从托盘退出后，再通过 Hexis 启动以加载代理设置。

## IPv6 节点选择

第一个 IPv6 地址迟迟连不上时，Hexis 约 250 毫秒后尝试下一个，先连上的地址用于这次请求。最近连成功的地址仍出现在 DNS 结果里时，下次优先试它。

混用策略下，IPv6 查询确认没有地址后，Hexis 才解析并使用 IPv4 地址。只开 IPv4 时直接解析并连接 IPv4，不回退到 IPv6；只开 IPv6 时不会回退到 IPv4。IPv6 查询异常或已找到的 IPv6 地址全部连接失败时，当前请求会报错。

被关闭的地址族同时约束本地代理和应用直连：临时规则阻止该应用使用被关闭的地址族，本地代理也只按已开启的地址族解析和连接。只开 IPv6 时会同时阻止 IPv4 回环和入站 IPv4，避免子进程通过本机 IPv4 系统代理（例如 `127.0.0.1:7890`）绕过开关，或继续收到局域网 mDNS 等 IPv4 UDP 组播；本机 Hexis 代理通过 IPv6 回环访问，不受影响。关闭 IPv4 时还会断开该应用已有的 IPv4 TCP 连接，让切换立即生效。网易云音乐不读取本地代理参数，完全依靠临时规则限制地址族。

## 应用流量与 IPv6 检测

流量统计独立于开关运行：Hexis 启动后，界面每秒检测抖音、网易云音乐和微信最近使用的地址族，并分别累计各自的 IPv4、IPv6 上传与下载字节。切换开关不会清零或暂停统计，累计值从本次启动开始；可随时点击「清零流量」手动清空。关闭的地址族会变淡并标注「已关闭」，其数值是关闭前累计的历史流量，不代表当前仍在传输；当前状态以「IPv6 为主 / 混用 / 等待流量」等标签为准。

- 经本地代理的连接按实际出口地址族计数，归属到使用该代理的客户端。
- 管理员工作进程创建 ETW 会话（`Microsoft-Windows-Kernel-Network`），界面进程直接消费同一份内核事件并按进程归属；所有应用共用同一套统计和路径匹配逻辑，与各自开关状态、策略更新互不影响。
- 应用访问本机 Hexis 代理的环回流量不重复计入；代理本身的出口连接只计一次。
- 卡片根据最近 5 秒的流量判断：「IPv6 为主」表示 IPv6 占 90% 以上，「IPv4 为主」表示 IPv4 占 90% 以上，其余混合情况显示「IPv4 / IPv6 混用」。少量 IPv4 DNS 请求不会把以 IPv6 为主的应用误判为混用；累计字节仍按实际地址族分别显示。「等待流量」「保护未开启」「未运行」「统计不可用」分别表示暂无新流量、未开启对应保护、进程未运行和 ETW 无法启动。

ETW 会话随 Hexis 启动建立，并在 Hexis 退出时停止；某个应用或全部开关关闭不代表停止流量统计。
