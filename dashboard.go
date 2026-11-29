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
	ink        = walk.RGB(24, 44, 44)
	muted      = walk.RGB(77, 99, 96)
	paper      = walk.RGB(248, 250, 249)
	line       = walk.RGB(222, 231, 227)
	header     = walk.RGB(19, 47, 44)
	headerText = walk.RGB(181, 213, 203)
	accent     = walk.RGB(0, 119, 94)
	trackOff   = walk.RGB(105, 125, 121)
	warning    = walk.RGB(143, 66, 33)
	white      = walk.RGB(255, 255, 255)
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
	appRow := func(index int) d.Widget {
		name := apps[index].name
		return d.Composite{
			Background: d.SolidColorBrush{Color: paper},
			Layout:     d.HBox{MarginsZero: true, Spacing: 16},
			Children: []d.Widget{
				d.Label{Text: name, TextColor: ink, Font: uiFont(12, true), Alignment: d.AlignHNearVCenter},
				d.HSpacer{},
				d.PushButton{Text: "打开" + name, MinSize: d.Size{Width: 105, Height: 32}, OnClicked: func() { ui.openClient(index) }},
			},
		}
	}
	divider := d.Composite{MinSize: d.Size{Height: 1}, MaxSize: d.Size{Height: 1}, Background: d.SolidColorBrush{Color: line},
		Layout: d.HBox{MarginsZero: true}, Children: []d.Widget{d.HSpacer{}}}
	config := d.MainWindow{
		AssignTo: &ui.window, Title: dashboardTitle, Size: d.Size{Width: 740, Height: 557},
		MinSize: d.Size{Width: 660, Height: 505}, Font: uiFont(10, false),
		Layout: d.VBox{MarginsZero: true, SpacingZero: true}, Background: d.SolidColorBrush{Color: paper},
		Children: []d.Widget{
			d.Composite{
				Background: d.SolidColorBrush{Color: header},
				Layout:     d.VBox{Margins: d.Margins{Left: 28, Top: 21, Right: 28, Bottom: 18}, Spacing: 5},
				Children: []d.Widget{
					d.Label{Text: dashboardTitle, TextColor: white, Font: uiFont(22, true)},
					d.Label{Text: "抖音与网易云音乐 · Windows 客户端", TextColor: headerText, Font: uiFont(10, false)},
					d.HSpacer{},
				},
			},
			d.Composite{
				StretchFactor: 1, Background: d.SolidColorBrush{Color: paper},
				Layout: d.VBox{Margins: d.Margins{Left: 28, Top: 20, Right: 28, Bottom: 22}, Spacing: 11},
				Children: []d.Widget{
					d.Composite{
						Background: d.SolidColorBrush{Color: paper},
						Layout:     d.HBox{MarginsZero: true, Spacing: 20},
						Children: []d.Widget{
							d.Composite{Background: d.SolidColorBrush{Color: paper}, Layout: d.VBox{MarginsZero: true, Spacing: 4}, Children: []d.Widget{
								d.Label{Text: "仅 IPv6", TextColor: ink, Font: uiFont(16, true)},
								d.Label{AssignTo: &ui.hint, Text: "关闭时使用 Windows 的联网设置。", TextColor: muted},
							}},
							d.HSpacer{},
							d.Label{AssignTo: &ui.modeLabel, Text: "已关闭", TextColor: muted, Alignment: d.AlignHFarVCenter},
							d.CustomWidget{
								AssignTo: &ui.slider, Name: "ipv6Switch", MinSize: d.Size{Width: 66, Height: 42}, MaxSize: d.Size{Width: 66, Height: 42},
								Alignment: d.AlignHCenterVCenter, Style: win.WS_TABSTOP, PaintMode: d.PaintNoErase,
								Accessibility: d.Accessibility{Name: "仅 IPv6", Role: d.AccRoleCheckbutton},
								Paint:         ui.paintSwitch, ToolTipText: "点击切换仅 IPv6 模式，也可用空格键。",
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
					appRow(0),
					appRow(1),
					divider,
					d.Label{Text: "连接记录", TextColor: ink, Font: uiFont(11, true)},
					d.TextEdit{AssignTo: &ui.activity, ReadOnly: true, VScroll: true, StretchFactor: 1,
						MinSize: d.Size{Height: 102}, Font: uiFont(9, false), TextColor: ink, Background: d.SolidColorBrush{Color: white}},
				},
			},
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
	background, err := walk.NewSolidColorBrush(paper)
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
		ui.proxy.setStrict(true)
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
		ui.proxy.setStrict(false)
		ui.onUI(func() {
			ui.updateMode(modeOff)
			ui.showError("仅 IPv6 未开启。" + err.Error())
		})
		return
	}
	ui.onUI(func() {
		ui.worker = conn
		ui.updateMode(modeOn)
		ui.addEntry("仅 IPv6 已开启。仅影响抖音和网易云音乐。")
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
	ui.proxy.setStrict(false)
	ui.onUI(func() {
		wasDisabling := ui.phase == modeDisabling
		ui.worker = nil
		ui.updateMode(modeOff)
		if wasDisabling && stopped {
			ui.addEntry("仅 IPv6 已关闭。已恢复 Windows 的联网设置。")
		} else {
			ui.showError("仅 IPv6 服务已断开。可点击开关重新开启。")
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
		status, detail, color = "已开启", "IPv6 连不上时会提示，连接不会回退到 IPv4。", accent
	case modeDisabling:
		status, detail = "正在关闭", "正在撤销临时联网规则。"
	}
	ui.modeLabel.SetText(status)
	ui.modeLabel.SetTextColor(color)
	ui.hint.SetTextColor(muted)
	ui.hint.SetText(detail)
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
	ui.hint.SetText(strings.SplitN(message, "。", 2)[0] + "。详情见连接记录。")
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
	ui.onUI(func() { ui.addEntry(message) })
}
