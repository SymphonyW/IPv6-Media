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
	if len(rules) != 2 || rules[0].Layer != wf.LayerALEAuthConnectV4 || rules[1].Layer != wf.LayerALEAuthConnectV6 {
		t.Fatalf("IPv6-only rules = %+v", rules)
	}
	if rules[0].Action != wf.ActionBlock || len(rules[0].Conditions) != 0 {
		t.Errorf("the IPv4 rule must block loopback as well as remote IPv4: %+v", rules[0])
	}
	mapped := rules[1].Conditions
	if rules[1].Action != wf.ActionBlock || len(mapped) != 1 ||
		mapped[0].Field != wf.FieldIPRemoteAddress || mapped[0].Op != wf.MatchTypeEqual ||
		mapped[0].Value != netip.MustParsePrefix("::ffff:0:0/96") {
		t.Errorf("the IPv6 rule must block all mapped IPv4 addresses, including loopback: %+v", mapped)
	}
}

func TestIPv4OnlyRulesBlockNativeIPv6AndPermitMapped(t *testing.T) {
	rules := firewallRules(policyIPv4Only)
	if len(rules) != 2 {
		t.Fatalf("IPv4-only rule count = %d", len(rules))
	}
	var permit, block *wf.Rule
	for index := range rules {
		rule := &rules[index]
		if rule.Layer != wf.LayerALEAuthConnectV6 || !hasRemoteMask(*rule) {
			t.Fatalf("IPv4-only rule has unexpected layer/conditions: %+v", *rule)
		}
		switch rule.Action {
		case wf.ActionPermit:
			permit = rule
		case wf.ActionBlock:
			block = rule
		}
	}
	if permit == nil || block == nil {
		t.Fatal("IPv4-only rules need both a mapped-address permit and an IPv6 block")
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
		t.Error("the permit rule must target IPv4-mapped IPv6 addresses")
	}
	if len(block.Conditions) != 1 {
		t.Errorf("the IPv6 block rule should cover all non-loopback IPv6: %+v", block.Conditions)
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
