package main

import (
	"net/netip"
	"testing"

	"github.com/tailscale/wf"
)

func TestWeChatFirewallBlocksIPv4AndLocalProxy(t *testing.T) {
	rules := firewallRules(0)
	for _, layer := range []wf.LayerID{wf.LayerALEAuthConnectV4, wf.LayerALEAuthRecvAcceptV4} {
		if !hasFirewallRule(rules, layer, nil) {
			t.Errorf("%v has no unconditional IPv4 block", layer)
		}
	}
	for _, layer := range []wf.LayerID{wf.LayerALEAuthConnectV6, wf.LayerALEAuthRecvAcceptV6} {
		for _, address := range []any{netip.MustParsePrefix("::ffff:0:0/96"), netip.IPv6Loopback()} {
			if !hasFirewallRule(rules, layer, address) {
				t.Errorf("%v does not block %v for all ports and protocols", layer, address)
			}
		}
		if hasFirewallRule(rules, layer, nil) {
			t.Errorf("%v blocks native IPv6", layer)
		}
	}
	if hasFirewallRule(firewallRules(8080), wf.LayerALEAuthConnectV6, netip.IPv6Loopback()) {
		t.Error("media firewall blocks its IPv6 loopback proxy")
	}
}

func hasFirewallRule(rules []wf.Rule, layer wf.LayerID, address any) bool {
	for _, rule := range rules {
		if rule.Layer != layer {
			continue
		}
		if address == nil && len(rule.Conditions) == 0 {
			return true
		}
		if len(rule.Conditions) == 1 {
			match := rule.Conditions[0]
			if match.Field == wf.FieldIPRemoteAddress && match.Op == wf.MatchTypeEqual && match.Value == address {
				return true
			}
		}
	}
	return false
}
