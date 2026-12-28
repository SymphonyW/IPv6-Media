package main

import (
	"net/netip"
	"testing"

	"github.com/tailscale/wf"
)

func hasRemoteMask(rule wf.Rule) bool {
	for _, cond := range rule.Conditions {
		if cond.Field == wf.FieldFlags && cond.Op == wf.MatchTypeFlagsNoneSet && cond.Value == uint32(firewallNotLoopback) {
			return true
		}
	}
	return false
}

func TestIPv6OnlyRulesBlockAllIPv4IncludingLoopbackProxyBypass(t *testing.T) {
	rules := firewallRules(policyIPv6Only)
	if len(rules) != 4 {
		t.Fatalf("IPv6-only rule count = %d: %+v", len(rules), rules)
	}
	byLayer := make(map[wf.LayerID]wf.Rule)
	for _, rule := range rules {
		if rule.Action != wf.ActionBlock {
			t.Errorf("IPv6-only rule must block: %+v", rule)
		}
		byLayer[rule.Layer] = rule
	}
	for _, layer := range []wf.LayerID{wf.LayerALEAuthConnectV4, wf.LayerALEAuthRecvAcceptV4} {
		rule, ok := byLayer[layer]
		if !ok || len(rule.Conditions) != 0 {
			t.Errorf("the IPv4 rule must block loopback, inbound LAN multicast, and remote IPv4: %+v", rule)
		}
	}
	for _, layer := range []wf.LayerID{wf.LayerALEAuthConnectV6, wf.LayerALEAuthRecvAcceptV6} {
		rule, ok := byLayer[layer]
		if !ok || len(rule.Conditions) != 1 {
			t.Fatalf("missing mapped-IPv4 block on %v: %+v", layer, rule)
		}
		mapped := rule.Conditions[0]
		if mapped.Field != wf.FieldIPRemoteAddress || mapped.Op != wf.MatchTypeEqual ||
			mapped.Value != netip.MustParsePrefix("::ffff:0:0/96") {
			t.Errorf("the IPv6 rule must block all mapped IPv4 addresses, including loopback: %+v", mapped)
		}
	}
}

func TestIPv4OnlyRulesBlockNativeIPv6AndPermitMapped(t *testing.T) {
	rules := firewallRules(policyIPv4Only)
	if len(rules) != 4 {
		t.Fatalf("IPv4-only rule count = %d", len(rules))
	}
	for _, layer := range []wf.LayerID{wf.LayerALEAuthConnectV6, wf.LayerALEAuthRecvAcceptV6} {
		var permit, block *wf.Rule
		for index := range rules {
			rule := &rules[index]
			if rule.Layer != layer {
				continue
			}
			switch rule.Action {
			case wf.ActionPermit:
				permit = rule
			case wf.ActionBlock:
				block = rule
			}
		}
		if permit == nil || block == nil {
			t.Fatalf("%v needs both a mapped-address permit and an IPv6 block", layer)
		}
		if permit.Weight <= block.Weight {
			t.Fatalf("mapped permit weight %d must exceed block weight %d", permit.Weight, block.Weight)
		}
		var mapped bool
		for _, cond := range permit.Conditions {
			mapped = mapped || cond.Field == wf.FieldIPRemoteAddress && cond.Op == wf.MatchTypeEqual &&
				cond.Value == netip.MustParsePrefix("::ffff:0:0/96")
		}
		if !mapped {
			t.Errorf("%v permit rule must target IPv4-mapped IPv6 addresses", layer)
		}
		if layer == wf.LayerALEAuthConnectV6 {
			if !hasRemoteMask(*permit) || !hasRemoteMask(*block) || len(block.Conditions) != 1 {
				t.Errorf("outbound IPv6 rules should preserve loopback: %+v", *block)
			}
		} else if len(block.Conditions) != 0 {
			t.Errorf("inbound IPv6 block should not exempt loopback: %+v", block.Conditions)
		}
	}
}

func TestMixedAndOffPoliciesHaveNoBlockingRules(t *testing.T) {
	if rules := firewallRules(policyMixed); len(rules) != 0 {
		t.Fatalf("mixed policy rules = %+v", rules)
	}
	if rules := firewallRules(policyOff); len(rules) != 0 {
		t.Fatalf("off policy rules = %+v", rules)
	}
}
