package main

import (
	"net/netip"
	"testing"
	"time"

	"github.com/tailscale/wf"
)

func TestCompatibilityPreservesLoopback(t *testing.T) {
	rules := firewallRules()
	if len(rules) != 2 || rules[0].Layer != wf.LayerALEAuthConnectV4 || rules[1].Layer != wf.LayerALEAuthConnectV6 {
		t.Fatalf("expected two outgoing rules, got %+v", rules)
	}
	for _, rule := range rules {
		var skipsLoopback bool
		for _, cond := range rule.Conditions {
			skipsLoopback = skipsLoopback ||
				cond.Field == wf.FieldFlags && cond.Op == wf.MatchTypeFlagsNoneSet && cond.Value == uint32(1)
		}
		if !skipsLoopback {
			t.Errorf("%v would block the local proxy", rule.Layer)
		}
	}
	mapped := rules[1].Conditions
	if len(mapped) != 2 || mapped[0].Field != wf.FieldIPRemoteAddress || mapped[0].Op != wf.MatchTypeEqual ||
		mapped[0].Value != netip.MustParsePrefix("::ffff:0:0/96") {
		t.Error("the IPv6 rule must only match mapped IPv4 addresses")
	}
}

func TestCompatibilityRestoresAfterIPv4Block(t *testing.T) {
	since := time.Now()
	now := since.Add(time.Second)
	apps := map[string]string{"weixin.exe": "微信"}
	ignored := []*wf.DropEvent{
		{Timestamp: since, AppID: "weixin.exe", RemoteAddr: netip.MustParseAddrPort("192.0.2.1:443")},
		{Timestamp: now, AppID: "other.exe", RemoteAddr: netip.MustParseAddrPort("192.0.2.1:443")},
		{Timestamp: now, AppID: "weixin.exe", RemoteAddr: netip.MustParseAddrPort("127.0.0.1:7890")},
		{Timestamp: now, AppID: "weixin.exe", RemoteAddr: netip.MustParseAddrPort("[::ffff:127.0.0.1]:7890")},
		{Timestamp: now, AppID: "weixin.exe", RemoteAddr: netip.MustParseAddrPort("[2001:db8::1]:443")},
	}
	if event := blockedIPv4Connection(ignored, apps, since); event != nil {
		t.Fatalf("unrelated connection %s triggered recovery", event.RemoteAddr)
	}
	for _, endpoint := range []string{"192.0.2.1:443", "[::ffff:192.0.2.1]:443"} {
		address := netip.MustParseAddrPort(endpoint)
		events := append(ignored, &wf.DropEvent{Timestamp: now, AppID: "WEIXIN.EXE", RemoteAddr: address})
		if got := blockedIPv4Connection(events, apps, since); got == nil || got.RemoteAddr != address {
			t.Errorf("blocked IPv4 connection %s triggered recovery for %v", address, got)
		}
	}
}

func TestOnlyWeChatRestoresAfterBlockedIPv4(t *testing.T) {
	for _, tt := range []struct {
		profile firewallProfile
		want    bool
	}{
		{profile: wechatFirewall, want: true},
		{profile: mediaFirewall, want: false},
		{profile: allFirewall, want: false},
	} {
		if got := tt.profile.restoresOnBlockedIPv4(); got != tt.want {
			t.Errorf("profile %q: restoresOnBlockedIPv4() = %v, want %v", tt.profile, got, tt.want)
		}
	}
}
