package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/wf"
	"golang.org/x/sys/windows"
)

type firewallProfile string

const (
	mediaFirewall  firewallProfile = "media"
	wechatFirewall firewallProfile = "wechat"
)

func firewallWorker(controlAddr, token, proxyPortText string, profile firewallProfile, wechatPlugins string) {
	addr, addrErr := netip.ParseAddrPort(controlAddr)
	port, portErr := strconv.ParseUint(proxyPortText, 10, 16)
	if addrErr != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || portErr != nil {
		return
	}
	if profile == mediaFirewall && port == 0 || profile == wechatFirewall && port != 0 ||
		profile != mediaFirewall && profile != wechatFirewall {
		return
	}
	conn, err := net.DialTimeout("tcp4", addr.String(), 3*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if _, err := fmt.Fprintln(conn, token); err != nil {
		return
	}
	session, appNames, err := installFilters(profile, uint16(port), wechatPlugins)
	if err != nil {
		fmt.Fprintln(conn, "ERROR", err)
		return
	}
	defer func() {
		err := session.Close()
		conn.SetWriteDeadline(time.Now().Add(time.Second))
		if err == nil {
			fmt.Fprintln(conn, "STOPPED")
		}
	}()
	if _, err := fmt.Fprintln(conn, "READY"); err != nil {
		return
	}
	conn.SetWriteDeadline(time.Time{})

	disconnected := make(chan struct{})
	go func() {
		io.Copy(io.Discard, conn)
		close(disconnected)
	}()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	latest := time.Now()
	lastMessage := make(map[string]time.Time)
	for {
		select {
		case <-disconnected:
			return
		case now := <-ticker.C:
			events, err := session.DropEvents()
			if err != nil {
				continue
			}
			for _, event := range events {
				name := appNames[strings.ToLower(event.AppID)]
				ip := event.RemoteAddr.Addr().Unmap()
				if name == "" || !event.Timestamp.After(latest) || (!ip.Is4() && !ip.IsLoopback()) || now.Sub(lastMessage[name]) < 15*time.Second {
					continue
				}
				lastMessage[name] = now
				conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				message := "尝试使用 IPv4，已拦截"
				if ip.Is6() && ip.IsLoopback() {
					message = "尝试连接其他本机端口，已拦截"
				}
				if _, err := fmt.Fprintf(conn, "[%s] %s%s（%s）\n", now.Format("15:04:05"), name, message, event.RemoteAddr); err != nil {
					return
				}
			}
			latest = now
		}
	}
}

func installFilters(profile firewallProfile, proxyPort uint16, wechatPlugins string) (*wf.Session, map[string]string, error) {
	name := "Media IPv6 only"
	sublayerID := "{56f0289d-ca10-4a39-ad86-aa9b7cea8d63}"
	if profile == wechatFirewall {
		name = "WeChat IPv6 only"
		sublayerID = "{ec58d9a4-4b19-4ae8-b0fd-e13a985882aa}"
	}
	id, err := windows.GUIDFromString(sublayerID)
	if err != nil {
		return nil, nil, err
	}
	session, err := wf.New(&wf.Options{Name: name, Dynamic: true})
	if err != nil {
		return nil, nil, err
	}
	sublayer := wf.SublayerID(id)
	if err := session.AddSublayer(&wf.Sublayer{ID: sublayer, Name: name, Weight: 0xffff}); err != nil {
		session.Close()
		return nil, nil, fmt.Errorf("创建临时过滤器失败，请检查是否已打开另一份工具：%w", err)
	}
	appNames, err := addFilters(session, sublayer, name, profile, proxyPort, wechatPlugins)
	if err != nil {
		session.Close()
		return nil, nil, err
	}
	return session, appNames, nil
}

func addFilters(session *wf.Session, sublayer wf.SublayerID, name string, profile firewallProfile, proxyPort uint16, wechatPlugins string) (map[string]string, error) {
	targets := apps
	if profile == wechatFirewall {
		targets = []application{wechatApp}
	}
	blocks := firewallRules(proxyPort)
	appNames := make(map[string]string)
	for _, app := range targets {
		if _, err := os.Stat(app.path); err != nil {
			return nil, err
		}
		dirs := []string{filepath.Dir(app.path)}
		if profile == wechatFirewall && wechatPlugins != "" {
			if _, err := os.Stat(wechatPlugins); err == nil {
				dirs = append(dirs, wechatPlugins)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
		addExecutable := func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".exe") {
				return err
			}
			appID, err := wf.AppID(path)
			if err != nil {
				return err
			}
			if appID == "" {
				return errors.New("无法确定程序路径：" + path)
			}
			normalizedID := strings.ToLower(appID)
			if _, exists := appNames[normalizedID]; exists {
				return nil
			}
			appMatch := &wf.Match{Field: wf.FieldALEAppID, Op: wf.MatchTypeEqual, Value: appID}
			for _, block := range blocks {
				key, err := windows.GenerateGUID()
				if err != nil {
					return err
				}
				if err := session.AddRule(&wf.Rule{
					ID: wf.RuleID(key), Name: name + " - " + filepath.Base(path), Layer: block.Layer,
					Sublayer: sublayer, Weight: 1, Conditions: append([]*wf.Match{appMatch}, block.Conditions...),
					Action: wf.ActionBlock, HardAction: true,
				}); err != nil {
					return fmt.Errorf("%s：%w", filepath.Base(path), err)
				}
			}
			appNames[normalizedID] = app.name
			return nil
		}
		for _, dir := range dirs {
			if err := filepath.WalkDir(dir, addExecutable); err != nil {
				return nil, err
			}
		}
	}
	return appNames, nil
}

func firewallRules(proxyPort uint16) []wf.Rule {
	mapped := &wf.Match{Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: netip.MustParsePrefix("::ffff:0:0/96")}
	loopback := &wf.Match{Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: netip.IPv6Loopback()}
	blocks := []wf.Rule{
		{Layer: wf.LayerALEAuthConnectV4},
		{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{mapped}},
	}
	if proxyPort == 0 {
		return append(blocks,
			wf.Rule{Layer: wf.LayerALEAuthRecvAcceptV4},
			wf.Rule{Layer: wf.LayerALEAuthRecvAcceptV6, Conditions: []*wf.Match{mapped}},
			wf.Rule{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{loopback}},
			wf.Rule{Layer: wf.LayerALEAuthRecvAcceptV6, Conditions: []*wf.Match{loopback}},
		)
	}
	return append(blocks,
		wf.Rule{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{loopback, {Field: wf.FieldIPRemotePort, Op: wf.MatchTypeNotEqual, Value: proxyPort}}},
		wf.Rule{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{loopback, {Field: wf.FieldIPProtocol, Op: wf.MatchTypeNotEqual, Value: uint8(6)}}},
	)
}
