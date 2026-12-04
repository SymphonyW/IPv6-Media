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

type dashboard struct {
	window   *walk.MainWindow
	view     *edge.Chromium
	ready    bool
	proxy    *mediaProxy
	worker   *net.TCPConn
	phase    dashboardPhase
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
	ui := &dashboard{phase: modeOff, recent: make(map[string]time.Time), stopUI: make(chan struct{})}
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
	if ui.worker != nil {
		ui.worker.Close()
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
		if ui.phase == modeEnabling || ui.phase == modeDisabling {
			*cancel = true
			return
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
			ui.toggle()
		}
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
		Notice     string           `json:"notice"`
		Events     []dashboardEvent `json:"events"`
		ImageLimit int              `json:"imageLimit"`
		Period     int              `json:"period"`
	}{ui.phase, ui.notice, ui.entries, ipv4WindowBytes >> 20, int(ipv4WindowLength / time.Minute)}
	data, _ := json.Marshal(state)
	ui.view.Eval("window.renderDashboard?.(" + string(data) + ")")
}

func (ui *dashboard) toggle() {
	switch ui.phase {
	case modeOff:
		for _, app := range apps {
			if _, err := os.Stat(app.path); err != nil {
				message := fmt.Sprintf("找不到%s", app.name)
				ui.addEntry("blocked", message, "", message)
				return
			}
		}
		ui.updateMode(modeEnabling)
		ui.proxy.setProtected(true)
		go ui.enable()
	case modeOn:
		ui.updateMode(modeDisabling)
		if err := ui.worker.CloseWrite(); err != nil {
			ui.worker.Close()
		}
	}
}

func (ui *dashboard) enable() {
	port := ui.proxy.listener.Addr().(*net.TCPAddr).Port
	conn, reader, err := startFirewall(port)
	if err != nil {
		ui.proxy.setProtected(false)
		ui.onUI(func() {
			ui.updateMode(modeOff)
			ui.addEntry("blocked", err.Error(), "", "流量保护未开启，详情见连接记录")
		})
		return
	}
	ui.onUI(func() {
		ui.worker = conn.(*net.TCPConn)
		ui.updateMode(modeOn)
		ui.addEntry("info", "流量保护已开启", "", "")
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
	ui.proxy.setProtected(false)
	ui.onUI(func() {
		wasDisabling := ui.phase == modeDisabling
		ui.worker = nil
		ui.updateMode(modeOff)
		if wasDisabling && stopped {
			ui.addEntry("info", "流量保护已关闭，已恢复 Windows 的联网设置", "", "")
		} else {
			ui.addEntry("blocked", "流量保护已断开", "", "流量保护已断开，可点击开关重新开启")
		}
	})
}

func (ui *dashboard) updateMode(phase dashboardPhase) {
	ui.phase = phase
	ui.notice = ""
	ui.render()
}

func (ui *dashboard) openClient(index int) {
	if ui.phase == modeEnabling || ui.phase == modeDisabling {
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
			if ui.phase == modeOn {
				notice = detail
			}
		}
		ui.addEntry(kind, detail, host, notice)
	})
}
