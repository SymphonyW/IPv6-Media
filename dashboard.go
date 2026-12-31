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
	"strconv"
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
)

type dashboardEvent struct {
	Time   string `json:"time"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Target string `json:"target,omitempty"`
}

type dashboard struct {
	window        *walk.MainWindow
	view          *edge.Chromium
	ready         bool
	phase         dashboardPhase
	worker        *net.TCPConn
	policies      [appCount]appPolicy
	proxies       [appCount]*mediaProxy
	notice        string
	entries       []dashboardEvent
	launched      [appCount]bool
	logMu         sync.Mutex
	recent        map[string]time.Time
	stopUI        chan struct{}
	traffic       *trafficMonitor
	trafficState  []trafficState
	directTraffic *liveTrafficCollector
}

func (ui *dashboard) busy() bool {
	return ui.phase == modeEnabling || ui.phase == modeDisabling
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
		phase: modeOff, recent: make(map[string]time.Time), stopUI: make(chan struct{}),
		traffic: newTrafficMonitor(),
	}
	if err := ui.create(dashboardTitle); err != nil {
		walk.MsgBox(nil, dashboardTitle, "窗口启动失败。\r\n"+err.Error(), walk.MsgBoxIconError)
		return
	}
	for index := 0; index < appCount; index++ {
		port := 0
		if index == appDouyin {
			port = previousPort
		}
		proxy, err := newMediaProxy(port, false, ui.proxyEvent)
		if err != nil {
			message := "无法启动本地连接。\r\n" + err.Error()
			if index == appWeChat {
				message = "无法启动微信本地代理。\r\n" + err.Error()
			}
			walk.MsgBox(ui.window, dashboardTitle, message, walk.MsgBoxIconError)
			ui.window.Dispose()
			return
		}
		defer proxy.close()
		ui.proxies[index] = proxy
		proxy.setTrafficMonitor(ui.traffic, index)
	}
	if previousPort != 0 {
		for index := 0; index < appCount; index++ {
			ui.launched[index] = appRunning(filepath.Base(monitoredApplication(index).path))
		}
	}
	ui.addEntry("info", "当前使用 Windows 的联网设置", "", "")
	ui.sampleTraffic(time.Now())
	go ui.trafficLoop()
	ui.view.NavigateToString(dashboardHTML())
	ui.phase = modeEnabling
	go ui.startWorker([appCount]appPolicy{})
	ui.window.Run()
	close(ui.stopUI)
	ui.stopDirectTraffic()
	if ui.worker != nil {
		ui.worker.Close()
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
		if ui.busy() {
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
	case "wechat.open":
		ui.openClient(appWeChat)
	case "traffic.reset":
		ui.traffic.reset()
		ui.sampleTraffic(time.Now())
		ui.render()
	case "client.0", "client.1", "client.2":
		ui.openClient(int(message[len(message)-1] - '0'))
	default:
		// policy.<app index>.<ipv4|ipv6> toggles one address family for one
		// application.
		parts := strings.Split(message, ".")
		if len(parts) != 3 || parts[0] != "policy" {
			return
		}
		index, err := strconv.Atoi(parts[1])
		family, ok := policyFromName(parts[2])
		if err != nil || !ok || index < 0 || index >= appCount {
			return
		}
		ui.togglePolicy(index, family)
	}
}

func (ui *dashboard) render() {
	if !ui.ready {
		return
	}
	state := struct {
		Mode     dashboardPhase      `json:"mode"`
		Policies [appCount]appPolicy `json:"policies"`
		Notice   string              `json:"notice"`
		Events   []dashboardEvent    `json:"events"`
		Traffic  []trafficState      `json:"traffic"`
	}{ui.phase, ui.policies, ui.notice, ui.entries, ui.trafficState}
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

// startDirectTraffic attaches the dashboard directly to the Kernel-Network
// ETW session owned by the elevated worker. This keeps traffic accounting
// running for every application regardless of its protection switches, and
// independent from policy-update traffic on the worker control channel.
func (ui *dashboard) startDirectTraffic() {
	ui.stopDirectTraffic()
	collector := newLiveTrafficCollector(ui.traffic, trafficRoots([appCount]appPolicy{}, wechatPluginsDir()))
	if err := collector.Start(); err != nil {
		ui.addEntry("blocked", "流量统计未启用："+cleanControlError(err), "", "")
		return
	}
	ui.directTraffic = collector
	ui.traffic.setDirect(true)
	go ui.watchDirectTraffic(collector)
}

func (ui *dashboard) stopDirectTraffic() {
	if ui.directTraffic != nil {
		ui.directTraffic.Stop()
		ui.directTraffic = nil
	}
	ui.traffic.setDirect(false)
}

func (ui *dashboard) watchDirectTraffic(collector *liveTrafficCollector) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ui.stopUI:
			return
		case <-collector.done:
			return
		case <-ticker.C:
			if err := collector.Err(); err != nil {
				ui.onUI(func() {
					if ui.directTraffic != collector {
						return
					}
					ui.directTraffic = nil
					ui.traffic.setDirect(false)
					collector.Stop()
					ui.sampleTraffic(time.Now())
					ui.addEntry("blocked", "流量统计已停止："+err.Error(), "", "")
					go func() {
						select {
						case <-ui.stopUI:
							return
						case <-time.After(time.Second):
						}
						ui.onUI(func() {
							if ui.phase != modeOn || ui.directTraffic != nil || ui.worker == nil {
								return
							}
							ui.startDirectTraffic()
							if ui.directTraffic != nil {
								ui.addEntry("info", "流量统计已重新连接", "", "")
							}
						})
					}()
				})
				return
			}
		}
	}
}

// sampleTraffic evaluates the last few seconds of IPv4 and IPv6 bytes for each
// application. It runs once per second so the dashboard keeps detecting the
// address family even when no connection records are being produced.
func (ui *dashboard) sampleTraffic(now time.Time) {
	running := [appCount]bool{
		appRunning(filepath.Base(apps[0].path)),
		appRunning(filepath.Base(apps[1].path)),
		appRunning(filepath.Base(wechatApp.path)),
	}
	var enabled, observed [appCount]bool
	for index := 0; index < appCount; index++ {
		// Traffic accounting is independent of the protection switches.
		enabled[index] = ui.phase == modeOn
		observed[index] = ui.phase == modeOn && ui.traffic.direct.Load()
	}
	ui.trafficState = ui.traffic.snapshot(now, running, enabled, observed)
	for index := range ui.trafficState {
		ui.trafficState[index].Policy = ui.policies[index]
	}
}

func (ui *dashboard) togglePolicy(index int, family appPolicy) {
	if ui.busy() || index < 0 || index >= appCount {
		return
	}
	next := ui.policies[index].toggle(family)
	if next != policyOff {
		if _, err := os.Stat(monitoredApplication(index).path); err != nil {
			message := fmt.Sprintf("找不到%s", monitoredApplication(index).name)
			ui.addEntry("blocked", message, "", message)
			return
		}
	}
	ui.policies[index] = next
	if ui.proxies[index] != nil {
		ui.proxies[index].setPolicy(next)
	}

	switch ui.phase {
	case modeOff:
		if anyActivePolicy(ui.policies) {
			ui.phase = modeEnabling
			ui.notice = ""
			initial := ui.policies
			ui.addEntry("info", "正在启用流量保护", "", "")
			go ui.startWorker(initial)
			return
		}
	case modeOn:
		// Even with every switch off the worker stays alive: it keeps ETW
		// traffic accounting running and applies the new (empty) policy.
		if err := ui.sendPolicy(); err != nil {
			ui.addEntry("blocked", "更新流量保护失败："+err.Error(), "", "")
			return
		}
	}
	ui.sampleTraffic(time.Now())
	ui.render()
}

func (ui *dashboard) sendPolicy() error {
	if ui.worker == nil {
		return errors.New("流量保护尚未就绪")
	}
	if err := ui.worker.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	_, err := fmt.Fprintln(ui.worker, "POLICY "+encodePolicySpec(ui.policies))
	_ = ui.worker.SetWriteDeadline(time.Time{})
	return err
}

func (ui *dashboard) startWorker(initial [appCount]appPolicy) {
	conn, reader, err := startFirewall(initial)
	if err != nil {
		ui.onUI(func() {
			if ui.phase != modeEnabling {
				return
			}
			ui.phase = modeOff
			ui.policies = [appCount]appPolicy{}
			for index := range ui.proxies {
				if ui.proxies[index] != nil {
					ui.proxies[index].setPolicy(policyOff)
				}
			}
			message := err.Error()
			ui.sampleTraffic(time.Now())
			ui.addEntry("info", message, "", message)
		})
		return
	}
	ui.onUI(func() {
		if ui.phase != modeEnabling {
			conn.Close()
			return
		}
		ui.worker = conn.(*net.TCPConn)
		ui.phase = modeOn
		ui.startDirectTraffic()
		ui.sampleTraffic(time.Now())
		if anyActivePolicy(initial) {
			ui.addEntry("info", "流量保护已启用", "", "")
		} else {
			ui.addEntry("info", "流量统计已启用", "", "")
		}
		for index := 0; index < appCount; index++ {
			if ui.policies[index] == policyOff || ui.launched[index] {
				continue
			}
			app := monitoredApplication(index)
			if appRunning(filepath.Base(app.path)) {
				ui.addEntry("info", app.name+"已在运行。从托盘退出后，可在快捷启动中重新打开以使用本地代理。", "", "")
			}
		}
	})
	ui.readWorker(reader)
	ui.onUI(func() {
		if ui.worker != conn {
			return
		}
		ui.worker = nil
		ui.stopDirectTraffic()
		if ui.phase == modeDisabling {
			ui.phase = modeOff
			ui.sampleTraffic(time.Now())
			ui.addEntry("info", "流量保护已关闭，已恢复 Windows 的联网设置", "", "")
			return
		}
		// Keep the user's switches intact if the worker exits unexpectedly.
		// The temporary WFP filters disappear with the worker; toggling any
		// switch starts a new worker with the current selections.
		ui.phase = modeOff
		ui.sampleTraffic(time.Now())
		ui.addEntry("blocked", "流量守护进程已退出，点击任意开关可重新启动", "", "")
	})
}

func (ui *dashboard) readWorker(reader *bufio.Reader) {
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		message := scanner.Text()
		if reason, ok := strings.CutPrefix(message, "TRAFFIC_UNAVAILABLE "); ok {
			ui.traffic.setDirect(false)
			ui.onUI(func() { ui.addEntry("blocked", "流量统计未启用："+reason, "", "") })
			continue
		}
		if _, ok := strings.CutPrefix(message, "POLICY_APPLIED "); ok {
			continue
		}
		if reason, ok := strings.CutPrefix(message, "POLICY_ERROR "); ok {
			ui.onUI(func() { ui.addEntry("blocked", "更新流量保护失败："+reason, "", "") })
			continue
		}
		if message == "READY" || message == "STOPPED" {
			continue
		}
		ui.onUI(func() { ui.addEntry("blocked", message, "", "") })
	}
}

func (ui *dashboard) openClient(index int) {
	if ui.busy() || index < 0 || index >= appCount {
		return
	}
	proxy := ui.proxies[index]
	if proxy == nil {
		return
	}
	app := monitoredApplication(index)
	if err := launchClient(app, proxy.listener.Addr().String()); err != nil {
		ui.addEntry("info", err.Error(), "", "")
		return
	}
	ui.launched[index] = true
	ui.addEntry("info", "正在打开"+app.name, "", "")
}

func (ui *dashboard) hasLaunchedClients() bool {
	for index := 0; index < appCount; index++ {
		app := monitoredApplication(index)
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
		case strings.HasPrefix(detail, "IPv4 已连接") && strings.Contains(detail, "仅 IPv4"):
			kind = "info"
		case strings.HasPrefix(detail, "IPv4 已连接"):
			kind = "fallback"
		case strings.Contains(detail, "阻止"), strings.Contains(detail, "异常"), strings.Contains(detail, "失败"):
			kind = "blocked"
			if ui.phase == modeOn {
				notice = detail
			}
		}
		ui.addEntry(kind, detail, host, notice)
	})
}
