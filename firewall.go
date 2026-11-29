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

func firewallWorker(controlAddr, token, proxyPortText string) {
	addr, addrErr := netip.ParseAddrPort(controlAddr)
	port, portErr := strconv.ParseUint(proxyPortText, 10, 16)
	if addrErr != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || portErr != nil || port == 0 {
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
	session, appNames, err := installFilters(uint16(port))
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
				message := "尝试绕过助手直接走 IPv4，已拦截"
				if ip.IsLoopback() {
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

func installFilters(proxyPort uint16) (*wf.Session, map[string]string, error) {
	session, err := wf.New(&wf.Options{Name: "Media IPv6 only", Dynamic: true})
	if err != nil {
		return nil, nil, err
	}
	appNames, err := addFilters(session, proxyPort)
	if err != nil {
		session.Close()
		return nil, nil, err
	}
	return session, appNames, nil
}

func addFilters(session *wf.Session, proxyPort uint16) (map[string]string, error) {
	id, err := windows.GUIDFromString("{56f0289d-ca10-4a39-ad86-aa9b7cea8d63}")
	if err != nil {
		return nil, err
	}
	sublayer := wf.SublayerID(id)
	if err := session.AddSublayer(&wf.Sublayer{ID: sublayer, Name: "Media IPv6 only", Weight: 0xffff}); err != nil {
		return nil, fmt.Errorf("创建临时过滤器失败，请检查是否已打开另一份工具：%w", err)
	}
	loopback := netip.IPv6Loopback()
	mapped := netip.MustParsePrefix("::ffff:0:0/96")
	appNames := make(map[string]string)
	for _, app := range apps {
		if _, err := os.Stat(app.path); err != nil {
			return nil, err
		}
		err := filepath.WalkDir(filepath.Dir(app.path), func(path string, d fs.DirEntry, err error) error {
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
			appNames[strings.ToLower(appID)] = app.name
			appMatch := &wf.Match{Field: wf.FieldALEAppID, Op: wf.MatchTypeEqual, Value: appID}
			localMatch := &wf.Match{Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: loopback}
			for _, rule := range []struct {
				layer wf.LayerID
				match []*wf.Match
			}{
				{wf.LayerALEAuthConnectV4, []*wf.Match{appMatch}},
				{wf.LayerALEAuthConnectV6, []*wf.Match{appMatch, {Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: mapped}}},
				{wf.LayerALEAuthConnectV6, []*wf.Match{appMatch, localMatch, {Field: wf.FieldIPRemotePort, Op: wf.MatchTypeNotEqual, Value: proxyPort}}},
				{wf.LayerALEAuthConnectV6, []*wf.Match{appMatch, localMatch, {Field: wf.FieldIPProtocol, Op: wf.MatchTypeNotEqual, Value: uint8(6)}}},
			} {
				key, err := windows.GenerateGUID()
				if err != nil {
					return err
				}
				if err := session.AddRule(&wf.Rule{
					ID: wf.RuleID(key), Name: "Media IPv6 only - " + filepath.Base(path), Layer: rule.layer,
					Sublayer: sublayer, Weight: 1, Conditions: rule.match, Action: wf.ActionBlock, HardAction: true,
				}); err != nil {
					return fmt.Errorf("%s：%w", filepath.Base(path), err)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return appNames, nil
}
