package main

import (
	"bufio"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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

const dashboardTitle = "IPv6 媒体助手"

//go:embed ui/index.html
var dashboardPage string

//go:embed ui/optical-loop.webp
var dashboardArtwork []byte

func dashboardHTML() string {
	return strings.Replace(dashboardPage, "__OPTICAL_ART__", base64.StdEncoding.EncodeToString(dashboardArtwork), 1)
}

type dashboardPhase string

const (
	modeOff       dashboardPhase = "off"
	modeEnabling  dashboardPhase = "starting"
	modeOn        dashboardPhase = "on"
	modeDisabling dashboardPhase = "stopping"
)

type dashboardEvent struct {
	Time   string `json:"time"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Target string `json:"target,omitempty"`
}

type dashboardProtection struct {
	phase  dashboardPhase
	worker *net.TCPConn
}

func (p *dashboardProtection) busy() bool {
	return p.phase == modeEnabling || p.phase == modeDisabling
}

type dashboard struct {
	window   *walk.MainWindow
	view     *edge.Chromium
	ready    bool
	proxy    *mediaProxy
	media    dashboardProtection
	wechat   dashboardProtection
	notice   string
	entries  []dashboardEvent
	launched [2]bool
	logMu    sync.Mutex
	recent   map[string]time.Time
	stopUI   chan struct{}
}

func openDashboard(previousPort int) {
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\IPv6-Media-Assistant-716B`))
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
	ui.proxy = proxy
	if previousPort != 0 {
		for i, app := range apps {
			ui.launched[i] = appRunning(filepath.Base(app.path))
		}
	}
	ui.addEntry("info", "当前使用 Windows 的联网设置", "", "")
	ui.view.NavigateToString(dashboardHTML())
	ui.window.Run()
	close(ui.stopUI)
	for _, protection := range []*dashboardProtection{&ui.media, &ui.wechat} {
		if protection.worker != nil {
			protection.worker.Close()
		}
	}
	proxy.close()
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
	bg := d.SolidColorBrush{Color: walk.RGB(245, 245, 247)}
	config := d.MainWindow{
		AssignTo: &ui.window, Title: title,
		Size: d.Size{Width: 1020, Height: 670}, MinSize: d.Size{Width: 690, Height: 515},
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
	view.DataPath = filepath.Join(cache, "IPv6-Media", "WebView2")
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
		_ = controller.PutDefaultBackgroundColor(edge.COREWEBVIEW2_COLOR{A: 255, R: 245, G: 245, B: 247})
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
		if ui.wechat.phase == modeOn && wechatRunning() {
			result := walk.MsgBox(ui.window, "退出 IPv6 媒体助手", "退出会关闭保护，微信可能恢复使用 IPv4。要退出吗？", walk.MsgBoxYesNo|walk.MsgBoxDefButton2|walk.MsgBoxIconQuestion)
			*cancel = result != win.IDYES
			if *cancel {
				return
			}
		}
		if ui.hasLaunchedClients() {
			result := walk.MsgBox(ui.window, "退出 IPv6 媒体助手", "退出会断开通过助手启动的客户端。要退出吗？", walk.MsgBoxYesNo|walk.MsgBoxDefButton2|walk.MsgBoxIconQuestion)
			*cancel = result != win.IDYES
		}
	})
	return nil
}

func styleCaption(hwnd win.HWND) {
	const useImmersiveDarkMode = 20
	const captionColor = 35
	light := int32(0)
	color := win.COLORREF(walk.RGB(251, 251, 253))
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
		if ui.proxy != nil {
			ui.toggle(&ui.media, mediaFirewall)
		}
	case "wechat.toggle":
		ui.toggle(&ui.wechat, wechatFirewall)
	case "wechat.open":
		ui.openWeChat()
	case "client.0", "client.1":
		if ui.proxy != nil {
			ui.openClient(int(message[len(message)-1] - '0'))
		}
	}
}

func (ui *dashboard) render() {
	if !ui.ready {
		return
	}
	state := struct {
		Mode       dashboardPhase   `json:"mode"`
		WeChat     dashboardPhase   `json:"wechat"`
		Notice     string           `json:"notice"`
		Events     []dashboardEvent `json:"events"`
		ImageLimit int              `json:"imageLimit"`
		Period     int              `json:"period"`
	}{ui.media.phase, ui.wechat.phase, ui.notice, ui.entries, ipv4WindowBytes >> 20, int(ipv4WindowLength / time.Minute)}
	data, _ := json.Marshal(state)
	ui.view.Eval("window.renderDashboard?.(" + string(data) + ")")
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
			if wechatRunning() {
				message := "请先从托盘完全退出微信，再开启微信 IPv6 保护。"
				ui.addEntry("info", message, "", message)
				return
			}
		}
		for _, app := range targets {
			if _, err := os.Stat(app.path); err != nil {
				message := fmt.Sprintf("找不到%s", app.name)
				ui.addEntry("blocked", message, "", message)
				return
			}
		}
		ui.updateMode(protection, modeEnabling)
		if profile == mediaFirewall {
			ui.proxy.setProtected(true)
		}
		go ui.enable(protection, profile)
	case modeOn:
		ui.updateMode(protection, modeDisabling)
		if err := protection.worker.CloseWrite(); err != nil {
			protection.worker.Close()
		}
	}
}

func (ui *dashboard) enable(protection *dashboardProtection, profile firewallProfile) {
	port := 0
	label := "微信 IPv6 保护"
	if profile == mediaFirewall {
		port = ui.proxy.listener.Addr().(*net.TCPAddr).Port
		label = "流量保护"
	}
	conn, reader, err := startFirewall(profile, port)
	if err != nil {
		if profile == mediaFirewall {
			ui.proxy.setProtected(false)
		}
		ui.onUI(func() {
			ui.updateMode(protection, modeOff)
			ui.addEntry("blocked", err.Error(), "", label+"未开启，详情见连接记录")
		})
		return
	}
	ui.onUI(func() {
		protection.worker = conn.(*net.TCPConn)
		ui.updateMode(protection, modeOn)
		ui.addEntry("info", label+"已开启", "", "")
		if profile == wechatFirewall {
			return
		}
		for i, app := range apps {
			if !ui.launched[i] && appRunning(filepath.Base(app.path)) {
				ui.addEntry("info", app.name+"已在运行。若图片加载失败，请从托盘退出后在这里打开。", "", "")
			}
		}
	})
	scanner := bufio.NewScanner(reader)
	stopped := false
	for scanner.Scan() {
		message := scanner.Text()
		if message == "STOPPED" {
			stopped = true
			break
		}
		ui.onUI(func() { ui.addEntry("blocked", message, "", "") })
	}
	conn.Close()
	if profile == mediaFirewall {
		ui.proxy.setProtected(false)
	}
	ui.onUI(func() {
		wasDisabling := protection.phase == modeDisabling
		protection.worker = nil
		ui.updateMode(protection, modeOff)
		if wasDisabling && stopped {
			ui.addEntry("info", label+"已关闭，已恢复 Windows 的联网设置", "", "")
		} else {
			ui.addEntry("blocked", label+"已断开", "", label+"已断开，可点击开关重新开启")
		}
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
	if err := launchClient(app, ui.proxy.listener.Addr().String()); err != nil {
		ui.addEntry("info", err.Error(), "", "")
		return
	}
	ui.launched[index] = true
	ui.addEntry("info", "正在打开"+app.name, "", "")
}

func (ui *dashboard) openWeChat() {
	if ui.wechat.phase != modeOn {
		return
	}
	if err := launchClient(wechatApp, ""); err != nil {
		ui.addEntry("info", err.Error(), "", "")
		return
	}
	ui.addEntry("info", "正在打开微信", "", "")
}

func (ui *dashboard) hasLaunchedClients() bool {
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
		case strings.HasPrefix(detail, "图片已使用"):
			kind = "fallback"
		case strings.Contains(detail, "阻止"), strings.Contains(detail, "额度"), strings.Contains(detail, "上限"), strings.Contains(detail, "失败"):
			kind = "blocked"
			if ui.media.phase == modeOn {
				notice = detail
			}
		}
		ui.addEntry(kind, detail, host, notice)
	})
}
