package main

//go:generate go run github.com/akavel/rsrc@v0.10.2 -manifest hexis.manifest -ico hexis.ico -o rsrc_windows_amd64.syso

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type application struct {
	name    string
	path    string
	website string
}

var apps = []application{
	{"抖音", `D:\douyin\douyin.exe`, "https://www.douyin.com/"},
	{"网易云音乐", `D:\CloudMusic\cloudmusic.exe`, "https://music.163.com/"},
}

var wechatApp = application{name: "微信", path: `D:\Weixin\Weixin.exe`, website: "https://filehelper.weixin.qq.com/"}

//go:embed licenses.txt
var licenses string

func main() {
	mode := ""
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	switch mode {
	case "--firewall-worker":
		if len(os.Args) == 6 {
			firewallWorker(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
		}
	case "--check-proxy":
		listener, server, err := startProxy()
		if err != nil {
			panic(err)
		}
		defer server.Close()
		if !checkProxy(listener.Addr().String()) {
			os.Exit(1)
		}
	case "--licenses":
		fmt.Print(licenses)
	case "":
		openDashboard(0)
	case "--resume-local-port":
		if len(os.Args) == 3 {
			if port, err := strconv.ParseUint(os.Args[2], 10, 16); err == nil && port > 0 {
				openDashboard(int(port))
				return
			}
		}
		os.Exit(2)
	case "--check-firewall", "--start", "--console":
		if err := run(mode == "--check-firewall", mode == "--start"); err != nil {
			fmt.Println("流量保护未启动。", err)
			if mode != "--check-firewall" {
				fmt.Print("按 Enter 退出。")
				bufio.NewReader(os.Stdin).ReadString('\n')
			}
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "未知启动参数")
		os.Exit(2)
	}
}

func run(checkOnly, launchAll bool) error {
	for _, app := range apps {
		if _, err := os.Stat(app.path); err != nil {
			return fmt.Errorf("找不到%s（%s）", app.name, app.path)
		}
	}
	listener, server, err := startProxy()
	if err != nil {
		return err
	}
	defer server.Close()
	fmt.Println("抖音、网易云音乐与微信 · 流量保护")
	fmt.Println("请在 Windows 权限窗口选择“是”，用于开启临时出站过滤。")
	policies := policiesForProfile(allFirewall)
	if _, err := os.Stat(wechatApp.path); err != nil {
		policies[appWeChat] = policyOff
	}
	control, reader, err := startFirewall(policies)
	if err != nil {
		return err
	}
	defer control.Close()
	fmt.Println("流量保护已开启。请保持此窗口打开。")
	if checkOnly {
		if !checkProxy(listener.Addr().String()) {
			return errors.New("连接测试失败")
		}
		return nil
	}
	fmt.Println("退出 Hexis 会撤销临时规则。请先退出通过 Hexis 启动的客户端。")
	targets := apps
	if _, err := os.Stat(wechatApp.path); err == nil {
		targets = append([]application{wechatApp}, apps...)
	}
	if launchAll {
		for _, app := range targets {
			launch(app, listener.Addr().String())
		}
	}
	go func() {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			if reason, ok := strings.CutPrefix(scanner.Text(), "RESTORED "); ok {
				fmt.Printf("\n%s，已撤销直连过滤，本地代理继续使用 IPv6 优先策略。\n", reason)
				return
			}
		}
	}()

	readerInput := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("\n1 打开抖音　2 打开网易云音乐　3 全部打开　4 检查代理　5 打开微信　0 结束\n> ")
		if !readerInput.Scan() {
			return readerInput.Err()
		}
		switch strings.TrimSpace(readerInput.Text()) {
		case "1":
			launch(apps[0], listener.Addr().String())
		case "2":
			launch(apps[1], listener.Addr().String())
		case "3":
			for _, app := range targets {
				launch(app, listener.Addr().String())
			}
		case "4":
			checkProxy(listener.Addr().String())
		case "5":
			launch(wechatApp, listener.Addr().String())
		case "0":
			running := false
			for _, app := range targets {
				running = running || appRunning(filepath.Base(app.path))
			}
			if running {
				fmt.Println("请先从托盘完全退出客户端，再结束流量保护。")
				continue
			}
			return nil
		}
	}
}

func launch(app application, proxyAddr string) {
	if err := launchClient(app, proxyAddr); err != nil {
		fmt.Println(err)
	}
}

func launchClient(app application, proxyAddr string) error {
	if appRunning(filepath.Base(app.path)) {
		return fmt.Errorf("%s正在运行。需要重新打开时，请先从托盘退出。", app.name)
	}
	cmd := exec.Command(app.path)
	cmd.Dir = filepath.Dir(app.path)
	if proxyAddr != "" {
		proxyURL := "http://" + proxyAddr
		cmd.Args = append(cmd.Args, "--proxy-server="+proxyURL)
		cmd.Env = append(os.Environ(), "HTTP_PROXY="+proxyURL, "HTTPS_PROXY="+proxyURL, "ALL_PROXY="+proxyURL, "NO_PROXY=")
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("打开%s失败：%w", app.name, err)
	}
	go cmd.Wait()
	return nil
}

func appRunning(name string) bool {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), name) {
			return true
		}
	}
	return false
}

func startFirewall(policies [appCount]appPolicy) (net.Conn, *bufio.Reader, error) {
	wechatPlugins := wechatPluginsDir()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, nil, err
	}
	defer listener.Close()
	var secret [24]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, nil, err
	}
	token := hex.EncodeToString(secret[:])
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	args := windows.ComposeCommandLine([]string{
		"--firewall-worker", listener.Addr().String(), token, encodePolicySpec(policies), wechatPlugins,
	})
	if err := windows.ShellExecute(0, windows.StringToUTF16Ptr("runas"), windows.StringToUTF16Ptr(exe), windows.StringToUTF16Ptr(args), nil, windows.SW_HIDE); err != nil {
		return nil, nil, fmt.Errorf("Windows 未授予管理员权限（%w）", err)
	}
	listener.SetDeadline(time.Now().Add(30 * time.Second))
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			return nil, nil, fmt.Errorf("未收到临时出站过滤的启动结果（%w）", err)
		}
		conn.SetReadDeadline(time.Now().Add(25 * time.Second))
		reader := bufio.NewReader(conn)
		line, err := reader.ReadSlice('\n')
		if err != nil || subtle.ConstantTimeCompare(line, []byte(token+"\n")) != 1 {
			conn.Close()
			continue
		}
		status, err := reader.ReadString('\n')
		if err != nil || status != "READY\n" {
			conn.Close()
			return nil, nil, fmt.Errorf("临时出站过滤启动失败。%s %v", strings.TrimSpace(status), err)
		}
		conn.SetReadDeadline(time.Time{})
		return conn, reader, nil
	}
}

func wechatPluginsDir() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(configDir, "Tencent", "xwechat", "xplugin", "Plugins")
}

// applicationDirs is the single source of truth for the executable directories
// belonging to a monitored application. Firewall rules and traffic accounting
// both walk the same list.
func applicationDirs(index int, wechatPlugins string) []string {
	dirs := []string{filepath.Dir(monitoredApplication(index).path)}
	if index == appWeChat && wechatPlugins != "" {
		dirs = append(dirs, wechatPlugins)
	}
	return dirs
}

func checkProxy(addr string) bool {
	proxy, _ := url.Parse("http://" + addr)
	transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ok := true
	for _, app := range append([]application{wechatApp}, apps...) {
		resp, err := client.Get(app.website)
		if err != nil {
			fmt.Printf("%s首页代理测试失败。%v\n", app.name, err)
			ok = false
			continue
		}
		resp.Body.Close()
		fmt.Printf("%s首页经代理返回 HTTP %d。\n", app.name, resp.StatusCode)
		ok = ok && resp.StatusCode < 500
	}
	target, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		fmt.Println("无法启动本机 IPv4 测试端点。", err)
		return false
	}
	defer target.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp6", addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target.Addr(), target.Addr())
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		fmt.Println("本机 IPv4 代理测试失败。", err)
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		fmt.Printf("本机 IPv4 代理测试返回 HTTP %d。\n", response.StatusCode)
		return false
	}
	fmt.Println("本机 IPv4 测试端点已通过代理连接。")
	return ok
}
