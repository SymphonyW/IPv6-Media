package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

const dashboardTitle = "IPv6 媒体助手"

var (
	ink      = walk.RGB(24, 30, 48)
	muted    = walk.RGB(79, 87, 108)
	paper    = walk.RGB(244, 246, 251)
	line     = walk.RGB(224, 229, 239)
	accent   = walk.RGB(66, 67, 177)
	trackOff = walk.RGB(109, 117, 141)
	warning  = walk.RGB(144, 75, 25)
	white    = walk.RGB(255, 255, 255)
)

type dashboardPhase int

const (
	modeOff dashboardPhase = iota
	modeEnabling
	modeOn
	modeDisabling
)

type dashboard struct {
	window    *walk.MainWindow
	slider    *walk.CustomWidget
	modeLabel *walk.Label
	hint      *walk.Label
	notice    *walk.Label
	activity  *walk.TextEdit
	proxy     *mediaProxy
	worker    net.Conn
	phase     dashboardPhase
	entries   []string
	launched  [2]bool
	logMu     sync.Mutex
	recent    map[string]time.Time
	stopUI    chan struct{}
}

func openDashboard(previousPort int) {
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\IPv6-Media-Assistant-716B`))
	if mutex != 0 {
		defer windows.CloseHandle(mutex)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if existing := win.FindWindow(nil, windows.StringToUTF16Ptr(dashboardTitle)); existing != 0 {
			win.ShowWindow(existing, win.SW_RESTORE)
			win.SetForegroundWindow(existing)
		}
		return
	}
	if err != nil {
		walk.MsgBox(nil, dashboardTitle, err.Error(), walk.MsgBoxIconError)
		return
	}
	ui := &dashboard{recent: make(map[string]time.Time), stopUI: make(chan struct{})}
	if err := ui.create(); err != nil {
		walk.MsgBox(nil, dashboardTitle, "窗口启动失败。\r\n"+err.Error(), walk.MsgBoxIconError)
		return
	}
	proxy, err := newMediaProxy(previousPort, false, ui.proxyEvent)
	if err != nil {
		walk.MsgBox(ui.window, dashboardTitle, "无法启动 IPv6 本地连接。\r\n"+err.Error(), walk.MsgBoxIconError)
		ui.window.Dispose()
		return
	}
	ui.proxy = proxy
	if previousPort != 0 {
		for i, app := range apps {
			ui.launched[i] = appRunning(filepath.Base(app.path))
		}
	}
	ui.updateMode(modeOff)
	ui.addEntry("当前使用 Windows 的联网设置。")
	ui.window.Run()
	close(ui.stopUI)
	if ui.worker != nil {
		ui.worker.Close()
	}
	proxy.close()
}

func uiFont(points int, bold bool) d.Font {
	return d.Font{Family: "Microsoft YaHei UI", PointSize: points, Bold: bold}
}

func (ui *dashboard) create() error {
	policy := func(title, detail string) d.Widget {
		return d.Composite{
			Background: d.SolidColorBrush{Color: white}, StretchFactor: 1,
			Layout: d.VBox{MarginsZero: true, Spacing: 5},
			Children: []d.Widget{
				d.Label{Text: title, TextColor: ink, Font: uiFont(11, true)},
				d.Label{Text: detail, TextColor: muted},
				d.HSpacer{},
			},
		}
	}
	divider := d.Composite{MinSize: d.Size{Height: 1}, MaxSize: d.Size{Height: 1}, Background: d.SolidColorBrush{Color: line},
		Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{d.HSpacer{}}}
	config := d.MainWindow{
		AssignTo: &ui.window, Title: dashboardTitle, Size: d.Size{Width: 744, Height: 595},
		MinSize: d.Size{Width: 650, Height: 545}, Font: uiFont(10, false),
		Layout: d.VBox{Margins: d.Margins{Left: 32, Top: 26, Right: 32, Bottom: 24}, Spacing: 17}, Background: d.SolidColorBrush{Color: paper},
		Children: []d.Widget{
			d.Composite{
				Background: d.SolidColorBrush{Color: paper},
				Layout:     d.VBox{MarginsZero: true, Spacing: 4},
				Children: []d.Widget{
					d.Label{Text: dashboardTitle, TextColor: ink, Font: uiFont(25, true)},
					d.Label{Text: "抖音与网易云音乐的联网策略", TextColor: muted},
					d.HSpacer{},
				},
			},
			d.Composite{
				Background: d.SolidColorBrush{Color: white},
				Layout:     d.VBox{Margins: d.Margins{Left: 21, Top: 16, Right: 21, Bottom: 15}, Spacing: 10},
				Children: []d.Widget{
					d.Composite{
						Background: d.SolidColorBrush{Color: white},
						Layout:     d.HBox{MarginsZero: true, Spacing: 12},
						Children: []d.Widget{
							d.Composite{Background: d.SolidColorBrush{Color: white}, Layout: d.VBox{MarginsZero: true, Spacing: 4}, Children: []d.Widget{
								d.Label{Text: "流量保护", TextColor: ink, Font: uiFont(17, true)},
								d.Label{AssignTo: &ui.hint, Text: "关闭时使用 Windows 的联网设置。", TextColor: muted},
							}},
							d.HSpacer{},
							d.Label{AssignTo: &ui.modeLabel, Text: "已关闭", TextColor: muted, Alignment: d.AlignHFarVCenter},
							d.CustomWidget{
								AssignTo: &ui.slider, Name: "ipv6Switch", MinSize: d.Size{Width: 66, Height: 42}, MaxSize: d.Size{Width: 66, Height: 42},
								Alignment: d.AlignHCenterVCenter, Style: win.WS_TABSTOP, PaintMode: d.PaintNoErase,
								Accessibility: d.Accessibility{Name: "流量保护", Role: d.AccRoleCheckbutton},
								Paint:         ui.paintSwitch, ToolTipText: "切换流量保护（空格键）",
								OnMouseDown: func(x, y int, button walk.MouseButton) { ui.slider.SetFocus() },
								OnMouseUp: func(x, y int, button walk.MouseButton) {
									if button == walk.LeftButton {
										ui.toggle()
									}
								},
								OnKeyUp: func(key walk.Key) {
									if key == walk.KeySpace || key == walk.KeyReturn {
										ui.toggle()
									}
								},
							},
						},
					},
					divider,
					d.Composite{Background: d.SolidColorBrush{Color: white}, Layout: d.HBox{MarginsZero: true, Spacing: 16}, Children: []d.Widget{
						policy("视频、音乐与下载", "只使用 IPv6，失败时提示"),
						policy("头像与封面", "缺少 IPv6 时限量使用 IPv4"),
					}},
				},
			},
			d.Composite{Background: d.SolidColorBrush{Color: paper}, Layout: d.HBox{MarginsZero: true, Spacing: 10}, Children: []d.Widget{
				d.Label{Text: "客户端", TextColor: ink, Font: uiFont(11, true), Alignment: d.AlignHNearVCenter},
				d.HSpacer{},
				d.PushButton{Text: "打开抖音", MinSize: d.Size{Width: 112, Height: 32}, OnClicked: func() { ui.openClient(0) }},
				d.PushButton{Text: "打开网易云音乐", MinSize: d.Size{Width: 126, Height: 32}, OnClicked: func() { ui.openClient(1) }},
			}},
			d.Composite{StretchFactor: 1, Background: d.SolidColorBrush{Color: paper}, Layout: d.VBox{MarginsZero: true, Spacing: 7}, Children: []d.Widget{
				d.Composite{Background: d.SolidColorBrush{Color: paper}, Layout: d.HBox{MarginsZero: true, Spacing: 12}, Children: []d.Widget{
					d.Label{Text: "最近连接", TextColor: ink, Font: uiFont(11, true)},
					d.HSpacer{},
					d.Label{AssignTo: &ui.notice, Text: "暂无限制提示", TextColor: muted},
				}},
				d.TextEdit{AssignTo: &ui.activity, ReadOnly: true, VScroll: true, StretchFactor: 1,
					MinSize: d.Size{Height: 104}, Font: uiFont(9, false), TextColor: ink, Background: d.SolidColorBrush{Color: white}},
			}},
		},
	}
	if err := config.Create(); err != nil {
		return err
	}
	ui.slider.SetCursor(walk.CursorHand())
	ui.slider.FocusedChanged().Attach(func() { ui.slider.Invalidate() })
	if icon, err := walk.NewIconFromResourceId(2); err == nil {
		ui.window.SetIcon(icon)
	}
	ui.window.Closing().Attach(func(cancel *bool, reason walk.CloseReason) {
		if reason != walk.CloseReasonUser {
			return
		}
		if ui.phase == modeEnabling || ui.phase == modeDisabling {
			*cancel = true
			return
		}
		if ui.hasLaunchedClients() {
			result := walk.MsgBox(ui.window, "退出 IPv6 媒体助手", "退出会断开通过助手打开的客户端。继续使用客户端时，请重新打开它们。\r\n\r\n现在退出助手吗？", walk.MsgBoxYesNo|walk.MsgBoxDefButton2|walk.MsgBoxIconQuestion)
			*cancel = result != win.IDYES
		}
	})
	return nil
}

func (ui *dashboard) paintSwitch(canvas *walk.Canvas, _ walk.Rectangle) error {
	bounds := walk.Rectangle{Width: 66, Height: 42}
	if ui.slider != nil {
		bounds = ui.slider.ClientBounds()
	}
	x, y := (bounds.Width-66)/2, (bounds.Height-42)/2
	background, err := walk.NewSolidColorBrush(white)
	if err != nil {
		return err
	}
	defer background.Dispose()
	canvas.FillRectangle(background, bounds)
	color := trackOff
	position := 8
	if ui.phase == modeOn || ui.phase == modeDisabling {
		color, position = accent, 34
	}
	if ui.slider != nil && ui.slider.Focused() {
		if pen, err := walk.NewCosmeticPen(walk.PenSolid, ink); err == nil {
			canvas.DrawRoundedRectangle(pen, walk.Rectangle{X: x + 1, Y: y + 2, Width: 64, Height: 38}, walk.Size{Width: 28, Height: 28})
			pen.Dispose()
		}
	}
	track, err := walk.NewSolidColorBrush(color)
	if err != nil {
		return err
	}
	defer track.Dispose()
	canvas.FillRoundedRectangle(track, walk.Rectangle{X: x + 4, Y: y + 5, Width: 58, Height: 32}, walk.Size{Width: 30, Height: 30})
	thumb, err := walk.NewSolidColorBrush(white)
	if err != nil {
		return err
	}
	defer thumb.Dispose()
	return canvas.FillEllipse(thumb, walk.Rectangle{X: x + position, Y: y + 9, Width: 24, Height: 24})
}

func (ui *dashboard) toggle() {
	switch ui.phase {
	case modeOff:
		for _, app := range apps {
			if _, err := os.Stat(app.path); err != nil {
				ui.showError(fmt.Sprintf("找不到%s。", app.name))
				return
			}
		}
		ui.updateMode(modeEnabling)
		ui.proxy.setProtected(true)
		go ui.enable()
	case modeOn:
		ui.updateMode(modeDisabling)
		conn := ui.worker.(*net.TCPConn)
		if err := conn.CloseWrite(); err != nil {
			conn.Close()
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
			ui.showError("流量保护未开启。" + err.Error())
		})
		return
	}
	ui.onUI(func() {
		ui.worker = conn
		ui.updateMode(modeOn)
		ui.addEntry("流量保护已开启。通过此窗口打开客户端可使用图片回退。")
		for i, app := range apps {
			if !ui.launched[i] && appRunning(filepath.Base(app.path)) {
				ui.addEntry(app.name + "已在运行。若加载失败，请从托盘退出后在这里打开。")
			}
		}
	})
	scanner := bufio.NewScanner(reader)
	stopped := false
	for scanner.Scan() {
		text := scanner.Text()
		if text == "STOPPED" {
			stopped = true
			break
		}
		ui.onUI(func() { ui.addEntry(text) })
	}
	conn.Close()
	ui.proxy.setProtected(false)
	ui.onUI(func() {
		wasDisabling := ui.phase == modeDisabling
		ui.worker = nil
		ui.updateMode(modeOff)
		if wasDisabling && stopped {
			ui.addEntry("流量保护已关闭。已恢复 Windows 的联网设置。")
		} else {
			ui.showError("流量保护已断开。可点击开关重新开启。")
		}
	})
}

func (ui *dashboard) updateMode(phase dashboardPhase) {
	ui.phase = phase
	status, detail, color := "已关闭", "关闭时使用 Windows 的联网设置。", muted
	switch phase {
	case modeEnabling:
		status, detail = "正在开启", "如果 Windows 请求权限，请选择「是」。"
	case modeOn:
		status, detail, color = "已开启", "有 IPv6 时优先使用 IPv6。", accent
	case modeDisabling:
		status, detail = "正在关闭", "正在撤销临时联网规则。"
	}
	ui.modeLabel.SetText(status)
	ui.modeLabel.SetTextColor(color)
	ui.hint.SetTextColor(muted)
	ui.hint.SetText(detail)
	if phase == modeOff || phase == modeOn {
		ui.notice.SetTextColor(muted)
		ui.notice.SetText("暂无限制提示")
	}
	ui.slider.Invalidate()
}

func (ui *dashboard) openClient(index int) {
	if ui.phase == modeEnabling || ui.phase == modeDisabling {
		return
	}
	if err := launchClient(apps[index], ui.proxy.listener.Addr().String()); err != nil {
		ui.addEntry(err.Error())
		return
	}
	ui.launched[index] = true
	ui.addEntry("正在打开" + apps[index].name + "。")
}

func (ui *dashboard) hasLaunchedClients() bool {
	for index, app := range apps {
		if ui.launched[index] && appRunning(filepath.Base(app.path)) {
			return true
		}
	}
	return false
}

func (ui *dashboard) showError(message string) {
	ui.hint.SetTextColor(warning)
	ui.hint.SetText(strings.SplitN(message, "。", 2)[0] + "。详情见最近连接。")
	ui.addEntry(message)
}

func (ui *dashboard) addEntry(message string) {
	if !strings.HasPrefix(message, "[") {
		message = "[" + time.Now().Format("15:04:05") + "] " + message
	}
	ui.entries = append(ui.entries, message)
	if len(ui.entries) > 80 {
		ui.entries = ui.entries[1:]
		ui.activity.SetText(strings.Join(ui.entries, "\r\n") + "\r\n")
		return
	}
	ui.activity.AppendText(message + "\r\n")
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
		ui.addEntry(message)
		if ui.phase == modeOn && (strings.Contains(detail, "已阻止 IPv4") || strings.Contains(detail, "额度") || strings.Contains(detail, "上限")) {
			ui.notice.SetTextColor(warning)
			ui.notice.SetText(detail)
		}
	})
}
