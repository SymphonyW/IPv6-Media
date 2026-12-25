package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

const dashboardTitle = "Hexis"

//go:embed ui/index.html
var dashboardPage string

//go:embed ui/optical-loop.webp
var dashboardArtwork []byte

//go:embed assets/brand/app-icon.svg
var dashboardBrandMark []byte

func dashboardHTML() string {
	return strings.NewReplacer(
		"__BRAND_MARK__", base64.StdEncoding.EncodeToString(dashboardBrandMark),
		"__OPTICAL_ART__", base64.StdEncoding.EncodeToString(dashboardArtwork),
		"__DOUYIN_ICON__", launcherIcon(apps[0].path),
		"__MUSIC_ICON__", launcherIcon(apps[1].path),
		"__WECHAT_ICON__", launcherIcon(wechatApp.path),
	).Replace(dashboardPage)
}

func launcherIcon(path string) string {
	const size = 64
	icon, err := walk.NewIconExtractedFromFileWithSize(path, 0, size)
	if err != nil {
		return ""
	}
	defer icon.Dispose()
	bitmap, err := walk.NewBitmapFromIconForDPI(icon, walk.Size{Width: size, Height: size}, 96)
	if err != nil {
		return ""
	}
	defer bitmap.Dispose()
	img, err := bitmap.ToImage()
	if err != nil {
		return ""
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data.Bytes())
}

type dashboardPhase string

const (
	modeOff       dashboardPhase = "off"
	modeEnabling  dashboardPhase = "starting"
	modeOn        dashboardPhase = "on"
	modeDisabling dashboardPhase = "stopping"
	modeRestored  dashboardPhase = "restored"
)

type dashboardEvent struct {
	Time   string `json:"time"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Target string `json:"target,omitempty"`
}

type dashboardProtection struct {
	phase  dashboardPhase
	proxy  *mediaProxy
	worker *net.TCPConn
}

func (p *dashboardProtection) busy() bool {
	return p.phase == modeEnabling || p.phase == modeDisabling
}

type dashboard struct {
	window         *walk.MainWindow
	view           *edge.Chromium
	ready          bool
	media          dashboardProtection
	wechat         dashboardProtection
	notice         string
	entries        []dashboardEvent
	launched       [2]bool
	wechatLaunched bool
	logMu          sync.Mutex
	recent         map[string]time.Time
	stopUI         chan struct{}
	traffic        *trafficMonitor
	trafficState   []trafficState
}

func openDashboard(previousPort int) {
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\Hexis-IPv6-Media-716B`))
	if mutex != 0 {
		defer windows.CloseHandle(mutex)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if existing := win.FindWindow(nil, windows.StringToUTF16Ptr(dashboardTitle)); existing != 0 {
			if isDifferentDashboardExecutable(existing) {
				walk.MsgBox(nil, dashboardTitle, "已有另一个版本正在运行。退出那个窗口后，再打开此版本。", walk.MsgBoxIconInformation)
				return
			}
			win.ShowWindow(existing, win.SW_RESTORE)
			win.SetForegroundWindow(existing)
		}
		return
	}
	if err != nil {
		walk.MsgBox(nil, dashboardTitle, err.Error(), walk.MsgBoxIconError)
		return
	}
	ui := &dashboard{
		media: dashboardProtection{phase: modeOff}, wechat: dashboardProtection{phase: modeOff},
		recent: make(map[string]time.Time), stopUI: make(chan struct{}),
		traffic: newTrafficMonitor(),
	}
	if err := ui.create(dashboardTitle); err != nil {
		walk.MsgBox(nil, dashboardTitle, "窗口启动失败。\r\n"+err.Error(), walk.MsgBoxIconError)
		return
	}
	proxy, err := newMediaProxy(previousPort, false, ui.proxyEvent)
	if err != nil {
		walk.MsgBox(ui.window, dashboardTitle, "无法启动本地连接。\r\n"+err.Error(), walk.MsgBoxIconError)
		ui.window.Dispose()
		return
	}
	defer proxy.close()
	ui.media.proxy = proxy
	wechatProxy, err := newMediaProxy(0, false, ui.proxyEvent)
	if err != nil {
		walk.MsgBox(ui.window, dashboardTitle, "无法启动微信本地代理。\r\n"+err.Error(), walk.MsgBoxIconError)
		ui.window.Dispose()
		return
	}
	defer wechatProxy.close()
	ui.wechat.proxy = wechatProxy
	ui.media.proxy.setTrafficMonitor(ui.traffic, appDouyin)
	ui.wechat.proxy.setTrafficMonitor(ui.traffic, appWeChat)
	if previousPort != 0 {
		for i, app := range apps {
			ui.launched[i] = appRunning(filepath.Base(app.path))
		}
	}
	ui.addEntry("info", "当前使用 Windows 的联网设置", "", "")
	ui.sampleTraffic(time.Now())
	go ui.trafficLoop()
	ui.view.NavigateToString(dashboardHTML())
	ui.window.Run()
	close(ui.stopUI)
	for _, protection := range []*dashboardProtection{&ui.media, &ui.wechat} {
		if protection.worker != nil {
			protection.worker.Close()
		}
	}
}

func isDifferentDashboardExecutable(hwnd win.HWND) bool {
	var pid uint32
	win.GetWindowThreadProcessId(hwnd, &pid)
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var executable [1024]uint16
	size := uint32(len(executable))
	if err := windows.QueryFullProcessImageName(process, 0, &executable[0], &size); err != nil {
		return false
	}
	current, err := os.Executable()
	return err == nil && !strings.EqualFold(current, windows.UTF16ToString(executable[:size]))
}

func (ui *dashboard) create(title string) error {
	var viewport *walk.Composite
	bg := d.SolidColorBrush{Color: walk.RGB(255, 255, 255)}
	config := d.MainWindow{
		AssignTo: &ui.window, Title: title,
		Size: d.Size{Width: 1100, Height: 760}, MinSize: d.Size{Width: 720, Height: 600},
		Layout: d.VBox{MarginsZero: true, SpacingZero: true}, Background: bg,
		Children: []d.Widget{d.Composite{AssignTo: &viewport, Background: bg, Layout: d.VBox{MarginsZero: true}, Children: []d.Widget{d.HSpacer{}, d.VSpacer{}}}},
	}
	if err := config.Create(); err != nil {
		return err
	}
	if icon, err := walk.NewIconFromResourceId(2); err == nil {
		ui.window.SetIcon(icon)
	}
	styleCaption(ui.window.Handle())

	cache, err := os.UserCacheDir()
	if err != nil {
		ui.window.Dispose()
		return err
	}
	view := edge.NewChromium()
	view.DataPath = filepath.Join(cache, "Hexis", "WebView2")
	view.SetGlobalPermission(edge.CoreWebView2PermissionStateDeny)
	view.MessageCallback = ui.handleMessage
	if !view.Embed(uintptr(viewport.Handle())) {
		ui.window.Dispose()
		return errors.New("请安装 Microsoft Edge WebView2 Runtime 后重试")
	}
	if settings, err := view.GetSettings(); err == nil {
		_ = settings.PutAreDefaultContextMenusEnabled(false)
		_ = settings.PutAreDevToolsEnabled(false)
		_ = settings.PutIsStatusBarEnabled(false)
	}
	if controller := view.GetController().GetICoreWebView2Controller2(); controller != nil {
		_ = controller.PutDefaultBackgroundColor(edge.COREWEBVIEW2_COLOR{A: 255, R: 255, G: 255, B: 255})
	}
	ui.view = view
	viewport.SizeChanged().Attach(view.Resize)
	ui.window.BoundsChanged().Attach(func() { _ = view.NotifyParentWindowPositionChanged() })
	view.Resize()
	ui.window.Closing().Attach(func(cancel *bool, reason walk.CloseReason) {
		if reason != walk.CloseReasonUser {
			return
		}
		if ui.media.busy() || ui.wechat.busy() {
			*cancel = true
			return
		}
		if ui.hasLaunchedClients() {
			result := walk.MsgBox(ui.window, "退出 Hexis", "退出会断开通过 Hexis 启动的客户端。要退出吗？", walk.MsgBoxYesNo|walk.MsgBoxDefButton2|walk.MsgBoxIconQuestion)
			*cancel = result != win.IDYES
		}
	})
	return nil
}

func styleCaption(hwnd win.HWND) {
	const useImmersiveDarkMode = 20
	const captionColor = 35
	light := int32(0)
	color := win.COLORREF(walk.RGB(255, 255, 255))
	proc := windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
	if proc.Find() == nil {
		_, _, _ = proc.Call(uintptr(hwnd), useImmersiveDarkMode, uintptr(unsafe.Pointer(&light)), unsafe.Sizeof(light))
		_, _, _ = proc.Call(uintptr(hwnd), captionColor, uintptr(unsafe.Pointer(&color)), unsafe.Sizeof(color))
	}
}

func (ui *dashboard) handleMessage(message string) {
	switch message {
	case "ready":
		ui.ready = true
		ui.render()
	case "toggle":
		if ui.media.proxy != nil {
			ui.toggle(&ui.media, mediaFirewall)
		}
	case "wechat.toggle":
		if ui.wechat.proxy != nil {
			ui.toggle(&ui.wechat, wechatFirewall)
		}
	case "wechat.open":
		ui.openWeChat()
	case "traffic.reset":
		ui.traffic.reset()
		ui.sampleTraffic(time.Now())
		ui.render()
	case "client.0", "client.1":
		if ui.media.proxy != nil {
			ui.openClient(int(message[len(message)-1] - '0'))
		}
	}
}

func (ui *dashboard) render() {
	if !ui.ready {
		return
	}
	state := struct {
		Mode    dashboardPhase   `json:"mode"`
		WeChat  dashboardPhase   `json:"wechat"`
		Notice  string           `json:"notice"`
		Events  []dashboardEvent `json:"events"`
		Traffic []trafficState   `json:"traffic"`
	}{ui.media.phase, ui.wechat.phase, ui.notice, ui.entries, ui.trafficState}
	data, _ := json.Marshal(state)
	ui.view.Eval("window.renderDashboard?.(" + string(data) + ")")
}

func (ui *dashboard) trafficLoop() {
	ticker := time.NewTicker(trafficSamplePeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ui.stopUI:
			return
		case now := <-ticker.C:
			ui.onUI(func() {
				ui.sampleTraffic(now)
				ui.render()
			})
		}
	}
}

// sampleTraffic evaluates the last few seconds of IPv4 and IPv6 bytes for each
// application. It runs once per second so the dashboard keeps detecting the
// address family even when no connection records are being produced.
func (ui *dashboard) sampleTraffic(now time.Time) {
	mediaActive := ui.media.phase == modeOn || ui.media.phase == modeRestored
	wechatActive := ui.wechat.phase == modeOn || ui.wechat.phase == modeRestored
	running := [appCount]bool{
		appRunning(filepath.Base(apps[0].path)),
		appRunning(filepath.Base(apps[1].path)),
		appRunning(filepath.Base(wechatApp.path)),
	}
	enabled := [appCount]bool{
		mediaActive,
		ui.media.phase == modeOn,
		wechatActive,
	}
	observed := [appCount]bool{
		mediaActive,
		ui.traffic.directMedia.Load(),
		wechatActive,
	}
	ui.trafficState = ui.traffic.snapshot(now, running, enabled, observed)
}

func (ui *dashboard) toggle(protection *dashboardProtection, profile firewallProfile) {
	if ui.media.busy() || ui.wechat.busy() {
		return
	}
	switch protection.phase {
	case modeOff:
		targets := apps
		if profile == wechatFirewall {
			targets = []application{wechatApp}
		}
		for _, app := range targets {
			if _, err := os.Stat(app.path); err != nil {
				message := fmt.Sprintf("找不到%s", app.name)
				ui.addEntry("blocked", message, "", message)
				return
			}
		}
		ui.updateMode(protection, modeEnabling)
		protection.proxy.setProtected(true)
		go ui.enable(protection, profile)
	case modeRestored:
		protection.proxy.setProtected(false)
		ui.updateMode(protection, modeOff)
	case modeOn:
		ui.updateMode(protection, modeDisabling)
		if err := protection.worker.CloseWrite(); err != nil {
			protection.worker.Close()
		}
	}
}

func (ui *dashboard) enable(protection *dashboardProtection, profile firewallProfile) {
	label := "抖音与网易云音乐"
	if profile == wechatFirewall {
		label = "微信"
	}
	conn, reader, err := startFirewall(profile)
	if err != nil {
		ui.onUI(func() {
			ui.updateMode(protection, modeRestored)
			ui.addEntry("info", err.Error(), "", label+"的本地代理已开启，直连由客户端处理。")
		})
		return
	}
	ui.onUI(func() {
		protection.worker = conn.(*net.TCPConn)
		ui.updateMode(protection, modeOn)
		ui.addEntry("info", label+"已启用 IPv6 优先", "", "")
		if profile == wechatFirewall {
			if !ui.wechatLaunched && appRunning(filepath.Base(wechatApp.path)) {
				ui.addEntry("info", "微信已在运行。从托盘退出后，可在快捷启动中重新打开以使用本地代理。", "", "")
			}
			return
		}
		for i, app := range apps {
			if !ui.launched[i] && appRunning(filepath.Base(app.path)) {
				ui.addEntry("info", app.name+"已在运行。从托盘退出后，可在快捷启动中重新打开以使用本地代理。", "", "")
			}
		}
	})
	scanner := bufio.NewScanner(reader)
	var restoreReason string
	for scanner.Scan() {
		message := scanner.Text()
		if payload, ok := strings.CutPrefix(message, "TRAFFIC "); ok {
			var delta trafficDelta
			if json.Unmarshal([]byte(payload), &delta) == nil {
				ui.traffic.addDelta(delta)
			}
			continue
		}
		if message == "TRAFFIC_READY" {
			ui.traffic.setDirect(profile, true)
			continue
		}
		if reason, ok := strings.CutPrefix(message, "TRAFFIC_UNAVAILABLE "); ok {
			ui.traffic.setDirect(profile, false)
			ui.onUI(func() { ui.addEntry("blocked", "流量统计未启用："+reason, "", "") })
			continue
		}
		if reason, ok := strings.CutPrefix(message, "RESTORED "); ok {
			restoreReason = reason
			break
		}
		if message == "STOPPED" {
			break
		}
		ui.onUI(func() { ui.addEntry("blocked", message, "", "") })
	}
	conn.Close()
	ui.traffic.setDirect(profile, false)
	ui.onUI(func() {
		wasDisabling := protection.phase == modeDisabling
		protection.worker = nil
		if wasDisabling {
			protection.proxy.setProtected(false)
			ui.updateMode(protection, modeOff)
			ui.addEntry("info", label+"已恢复 Windows 的联网设置", "", "")
			return
		}
		ui.updateMode(protection, modeRestored)
		if restoreReason != "" {
			message := restoreReason + "。已恢复直连，本地代理继续使用 IPv6 优先策略。"
			ui.addEntry("info", message, "", message)
			return
		}
		ui.addEntry("info", label+"的直连过滤已停止，本地代理继续使用 IPv6 优先策略。", "", "")
	})
}

func (ui *dashboard) updateMode(protection *dashboardProtection, phase dashboardPhase) {
	protection.phase = phase
	ui.notice = ""
	ui.render()
}

func (ui *dashboard) openClient(index int) {
	if ui.media.busy() {
		return
	}
	app := apps[index]
	if err := launchClient(app, ui.media.proxy.listener.Addr().String()); err != nil {
		ui.addEntry("info", err.Error(), "", "")
		return
	}
	ui.launched[index] = true
	ui.addEntry("info", "正在打开"+app.name, "", "")
}

func (ui *dashboard) openWeChat() {
	if ui.wechat.busy() || ui.wechat.proxy == nil {
		return
	}
	if err := launchClient(wechatApp, ui.wechat.proxy.listener.Addr().String()); err != nil {
		ui.addEntry("info", err.Error(), "", "")
		return
	}
	ui.wechatLaunched = true
	ui.addEntry("info", "正在打开微信", "", "")
}

func (ui *dashboard) hasLaunchedClients() bool {
	if ui.wechatLaunched && appRunning(filepath.Base(wechatApp.path)) {
		return true
	}
	for index, app := range apps {
		if ui.launched[index] && appRunning(filepath.Base(app.path)) {
			return true
		}
	}
	return false
}

func (ui *dashboard) addEntry(kind, message, target, notice string) {
	at := time.Now().Format("15:04:05")
	if len(message) > 11 && message[0] == '[' && message[9:11] == "] " {
		at, message = message[1:9], message[11:]
	}
	ui.entries = append(ui.entries, dashboardEvent{Time: at, Kind: kind, Detail: message, Target: target})
	if len(ui.entries) > 80 {
		ui.entries = ui.entries[1:]
	}
	if notice != "" {
		ui.notice = notice
	}
	ui.render()
}

func (ui *dashboard) onUI(task func()) {
	select {
	case <-ui.stopUI:
		return
	default:
		ui.window.Synchronize(task)
	}
}

func (ui *dashboard) proxyEvent(host, detail string) {
	message := detail + "  " + host
	now := time.Now()
	ui.logMu.Lock()
	if now.Sub(ui.recent[message]) < time.Minute {
		ui.logMu.Unlock()
		return
	}
	if len(ui.recent) > 500 {
		clear(ui.recent)
	}
	ui.recent[message] = now
	ui.logMu.Unlock()
	ui.onUI(func() {
		kind, notice := "info", ""
		switch {
		case strings.HasPrefix(detail, "IPv6 已连接"):
			kind = "ipv6"
		case strings.HasPrefix(detail, "IPv4 已连接"):
			kind = "fallback"
		case strings.Contains(detail, "阻止"), strings.Contains(detail, "异常"), strings.Contains(detail, "失败"):
			kind = "blocked"
			if ui.media.phase != modeOff || ui.wechat.phase != modeOff {
				notice = detail
			}
		}
		ui.addEntry(kind, detail, host, notice)
	})
}
