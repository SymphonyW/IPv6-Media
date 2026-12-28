package main

import (
	"bufio"
	"errors"
	"fmt"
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

const (
	// FWP_CONDITION_FLAG_IS_LOOPBACK also covers same-machine connections
	// using a local interface address.
	firewallNotLoopback = 0x00000001
)

// firewallWorker owns the temporary WFP filters and the ETW traffic session.
// It starts with an initial policy and accepts POLICY lines to switch each
// application between IPv4-only, IPv6-only, mixed, and off.
func firewallWorker(controlAddr, token, policyText, wechatPlugins string) {
	addr, err := netip.ParseAddrPort(controlAddr)
	if err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") {
		return
	}
	policies, err := parsePolicySpec(policyText)
	if err != nil {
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
	session, err := installFilters(policies, wechatPlugins)
	if err != nil {
		_, _ = fmt.Fprintln(conn, "ERROR", err)
		return
	}
	closeDisallowedIPv4(policies, wechatPlugins)
	trafficSession, trafficErr := startKernelTrafficSession()
	if trafficErr == nil {
		defer trafficSession.Stop()
	}
	control := &controlWriter{conn: conn}
	defer session.Close()
	if err := control.Line("READY"); err != nil {
		return
	}
	if trafficErr != nil {
		_ = control.Line("TRAFFIC_UNAVAILABLE " + cleanControlError(trafficErr))
	}

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		spec, ok := strings.CutPrefix(scanner.Text(), "POLICY ")
		if !ok {
			continue
		}
		nextPolicies, parseErr := parsePolicySpec(spec)
		if parseErr != nil {
			_ = control.Line("POLICY_ERROR " + cleanControlError(parseErr))
			continue
		}
		// Install the new generation before removing the old one so policy
		// changes leave no gap in filtering. Each generation uses a fresh
		// sublayer GUID, allowing both generations to coexist briefly.
		nextSession, installErr := installFilters(nextPolicies, wechatPlugins)
		if installErr != nil {
			_ = control.Line("POLICY_ERROR " + cleanControlError(installErr))
			continue
		}
		previous := session
		session = nextSession
		policies = nextPolicies
		_ = previous.Close()
		closeDisallowedIPv4(policies, wechatPlugins)
		if err := control.Line("POLICY_APPLIED " + encodePolicySpec(policies)); err != nil {
			return
		}
	}
}

func installFilters(policies [appCount]appPolicy, wechatPlugins string) (*wf.Session, error) {
	name := "Hexis traffic protection"
	id, err := windows.GenerateGUID()
	if err != nil {
		return nil, err
	}
	session, err := wf.New(&wf.Options{Name: name, Dynamic: true})
	if err != nil {
		return nil, err
	}
	sublayer := wf.SublayerID(id)
	if err := session.AddSublayer(&wf.Sublayer{ID: sublayer, Name: name, Weight: 0xffff}); err != nil {
		session.Close()
		return nil, fmt.Errorf("创建临时过滤器失败，请检查是否已打开另一份 Hexis：%w", err)
	}
	if err := addFilters(session, sublayer, name, policies, wechatPlugins); err != nil {
		session.Close()
		return nil, err
	}
	return session, nil
}

func addFilters(session *wf.Session, sublayer wf.SublayerID, name string, policies [appCount]appPolicy, wechatPlugins string) error {
	for index := 0; index < appCount; index++ {
		policy := policies[index]
		if policy == policyOff || policy == policyMixed {
			// Both families allowed (or protection off) requires no blocking
			// rules for this application.
			continue
		}
		app := monitoredApplication(index)
		if _, err := os.Stat(app.path); err != nil {
			return err
		}
		dirs := applicationDirs(index, wechatPlugins)
		if len(dirs) > 1 {
			if _, err := os.Stat(wechatPlugins); err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				dirs = dirs[:1]
			}
		}
		rules := firewallRules(policy)
		for _, dir := range dirs {
			err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".exe") {
					return walkErr
				}
				appID, err := wf.AppID(path)
				if err != nil {
					return err
				}
				if appID == "" {
					return errors.New("无法确定程序路径：" + path)
				}
				appMatch := &wf.Match{Field: wf.FieldALEAppID, Op: wf.MatchTypeEqual, Value: appID}
				for _, template := range rules {
					key, err := windows.GenerateGUID()
					if err != nil {
						return err
					}
					conditions := append([]*wf.Match{appMatch}, template.Conditions...)
					if err := session.AddRule(&wf.Rule{
						ID: wf.RuleID(key), Name: name + " - " + filepath.Base(path), Layer: template.Layer,
						Sublayer: sublayer, Weight: template.Weight, Conditions: conditions,
						Action: template.Action, HardAction: template.HardAction,
					}); err != nil {
						return fmt.Errorf("%s：%w", filepath.Base(path), err)
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// firewallRules describes the rules for one application policy. The caller
// adds the application-ID condition for every executable in the app directory.
func firewallRules(policy appPolicy) []wf.Rule {
	remote := &wf.Match{Field: wf.FieldFlags, Op: wf.MatchTypeFlagsNoneSet, Value: uint32(firewallNotLoopback)}
	mapped := &wf.Match{Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: netip.MustParsePrefix("::ffff:0:0/96")}
	switch policy {
	case policyIPv4Only:
		// Block native IPv6, but let IPv4-mapped IPv6 connections through by
		// giving the mapped-address permit rule a higher weight.
		return []wf.Rule{
			{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{mapped, remote},
				Weight: 10, Action: wf.ActionPermit, HardAction: true},
			{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{remote},
				Weight: 1, Action: wf.ActionBlock, HardAction: true},
			{Layer: wf.LayerALEAuthRecvAcceptV6, Conditions: []*wf.Match{mapped},
				Weight: 10, Action: wf.ActionPermit, HardAction: true},
			{Layer: wf.LayerALEAuthRecvAcceptV6,
				Weight: 1, Action: wf.ActionBlock, HardAction: true},
		}
	case policyIPv6Only:
		// Turning IPv4 off must also block IPv4 loopback and inbound IPv4:
		// otherwise helper processes can keep using another local proxy (for
		// example a system proxy on 127.0.0.1) or receive LAN multicast such as
		// mDNS on UDP 5353. The local Hexis proxy is reachable over native IPv6
		// loopback, so it stays allowed.
		return []wf.Rule{
			{Layer: wf.LayerALEAuthConnectV4,
				Weight: 1, Action: wf.ActionBlock, HardAction: true},
			{Layer: wf.LayerALEAuthConnectV6, Conditions: []*wf.Match{mapped},
				Weight: 1, Action: wf.ActionBlock, HardAction: true},
			{Layer: wf.LayerALEAuthRecvAcceptV4,
				Weight: 1, Action: wf.ActionBlock, HardAction: true},
			{Layer: wf.LayerALEAuthRecvAcceptV6, Conditions: []*wf.Match{mapped},
				Weight: 1, Action: wf.ActionBlock, HardAction: true},
		}
	default:
		return nil
	}
}
