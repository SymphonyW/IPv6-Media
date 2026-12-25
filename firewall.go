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
	"strings"
	"time"

	"github.com/tailscale/wf"
	"golang.org/x/sys/windows"
)

type firewallProfile string

const (
	mediaFirewall  firewallProfile = "media"
	wechatFirewall firewallProfile = "wechat"
	allFirewall    firewallProfile = "all"
)

func firewallWorker(controlAddr, token string, profile firewallProfile, wechatPlugins string) {
	addr, err := netip.ParseAddrPort(controlAddr)
	if err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") {
		return
	}
	if profile != mediaFirewall && profile != wechatFirewall && profile != allFirewall {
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
	since := time.Now()
	session, appNames, err := installFilters(profile, wechatPlugins)
	if err != nil {
		fmt.Fprintln(conn, "ERROR", err)
		return
	}
	var restoreReason string
	var collector *trafficCollector
	control := &controlWriter{conn: conn}
	defer func() {
		collector.Stop()
		err := session.Close()
		if err == nil {
			if restoreReason != "" {
				_ = control.Line("RESTORED " + restoreReason)
			} else {
				_ = control.Line("STOPPED")
			}
		}
	}()
	if err := control.Line("READY"); err != nil {
		return
	}
	collector = startTrafficCollector(profile, wechatPlugins, control)

	disconnected := make(chan struct{})
	go func() {
		io.Copy(io.Discard, conn)
		close(disconnected)
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-disconnected:
			return
		case <-ticker.C:
			events, err := session.DropEvents()
			if err != nil {
				if !profile.restoresOnBlockedIPv4() {
					continue
				}
				restoreReason = "无法读取 Windows 拦截记录"
				return
			}
			event := blockedIPv4Connection(events, appNames, since)
			if event != nil {
				if !profile.restoresOnBlockedIPv4() {
					// Keep the IPv4 filters active. 网易云音乐 ignores the local
					// proxy and opens IPv4 and IPv6 connections directly from
					// its main process; dropping the filters lets it use IPv4.
					continue
				}
				name := appNames[strings.ToLower(event.AppID)]
				restoreReason = fmt.Sprintf("%s的 IPv4 直连被拦截（%s）", name, event.RemoteAddr)
				return
			}
		}
	}
}

// restoresOnBlockedIPv4 reports whether a blocked direct IPv4 connection should
// disable the temporary firewall. Only the dedicated WeChat protection restores
// direct networking. Douyin and NetEase Cloud Music share a profile, and NetEase
// Cloud Music does not honor the local proxy; restoring the firewall for that
// profile makes it connect over IPv4 again.
func (profile firewallProfile) restoresOnBlockedIPv4() bool {
	return profile == wechatFirewall
}

func blockedIPv4Connection(events []*wf.DropEvent, appNames map[string]string, since time.Time) *wf.DropEvent {
	for _, event := range events {
		ip := event.RemoteAddr.Addr().Unmap()
		if event.Timestamp.After(since) && appNames[strings.ToLower(event.AppID)] != "" &&
			ip.Is4() && !ip.IsLoopback() {
			return event
		}
	}
	return nil
}

func installFilters(profile firewallProfile, wechatPlugins string) (*wf.Session, map[string]string, error) {
	name := "Hexis IPv6 compatibility"
	sublayerID := "{56f0289d-ca10-4a39-ad86-aa9b7cea8d63}"
	if profile == wechatFirewall {
		name = "Hexis WeChat IPv6 compatibility"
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
		return nil, nil, fmt.Errorf("创建临时过滤器失败，请检查是否已打开另一份 Hexis：%w", err)
	}
	appNames, err := addFilters(session, sublayer, name, profile, wechatPlugins)
	if err != nil {
		session.Close()
		return nil, nil, err
	}
	return session, appNames, nil
}

func addFilters(session *wf.Session, sublayer wf.SublayerID, name string, profile firewallProfile, wechatPlugins string) (map[string]string, error) {
	targets := apps
	switch profile {
	case wechatFirewall:
		targets = []application{wechatApp}
	case allFirewall:
		targets = append([]application{wechatApp}, apps...)
	}
	blocks := firewallRules()
	appNames := make(map[string]string)
	for _, app := range targets {
		if _, err := os.Stat(app.path); err != nil {
			if profile == allFirewall && app == wechatApp && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		dirs := []string{filepath.Dir(app.path)}
		if app == wechatApp && wechatPlugins != "" {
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

func firewallRules() []wf.Rule {
	mapped := &wf.Match{Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: netip.MustParsePrefix("::ffff:0:0/96")}
	// FWP_CONDITION_FLAG_IS_LOOPBACK also covers same-machine connections using a local interface address.
	remote := &wf.Match{Field: wf.FieldFlags, Op: wf.MatchTypeFlagsNoneSet, Value: uint32(1)}
	return []wf.Rule{
		{Layer: wf.LayerALEAuthConnectV4, Conditions: []*wf.Match{remote}},
		{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{mapped, remote}},
	}
}
