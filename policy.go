package main

import (
	"errors"
	"strings"
)

// appPolicy records which address families an application is allowed to use.
// Zero means protection is off for that application.
type appPolicy uint8

const (
	allowIPv4 appPolicy = 1 << iota
	allowIPv6

	policyOff      appPolicy = 0
	policyIPv4Only appPolicy = allowIPv4
	policyIPv6Only appPolicy = allowIPv6
	policyMixed    appPolicy = allowIPv4 | allowIPv6
)

func (p appPolicy) allowsIPv4() bool { return p&allowIPv4 != 0 }
func (p appPolicy) allowsIPv6() bool { return p&allowIPv6 != 0 }

func (p appPolicy) toggle(family appPolicy) appPolicy {
	if p&family != 0 {
		return p &^ family
	}
	return p | family
}

func anyActivePolicy(policies [appCount]appPolicy) bool {
	for _, policy := range policies {
		if policy != policyOff {
			return true
		}
	}
	return false
}

// encodePolicySpec encodes the three per-application policies as three digits
// (bit 0 = IPv4, bit 1 = IPv6). It is passed to the elevated worker.
func encodePolicySpec(policies [appCount]appPolicy) string {
	return string([]byte{
		'0' + byte(policies[appDouyin]),
		'0' + byte(policies[appNetease]),
		'0' + byte(policies[appWeChat]),
	})
}

func parsePolicySpec(spec string) ([appCount]appPolicy, error) {
	var policies [appCount]appPolicy
	if len(spec) != appCount {
		return policies, errors.New("无效的流量保护策略")
	}
	for index := 0; index < appCount; index++ {
		value := spec[index]
		if value < '0' || value > '3' {
			return policies, errors.New("无效的流量保护策略")
		}
		policies[index] = appPolicy(value - '0')
	}
	return policies, nil
}

func policiesForProfile(profile firewallProfile) [appCount]appPolicy {
	var policies [appCount]appPolicy
	switch profile {
	case mediaFirewall:
		policies[appDouyin] = policyMixed
		policies[appNetease] = policyMixed
	case wechatFirewall:
		policies[appWeChat] = policyMixed
	case allFirewall:
		for index := range policies {
			policies[index] = policyMixed
		}
	}
	return policies
}

func policyFromName(name string) (appPolicy, bool) {
	switch strings.ToLower(name) {
	case "ipv4":
		return allowIPv4, true
	case "ipv6":
		return allowIPv6, true
	default:
		return 0, false
	}
}
