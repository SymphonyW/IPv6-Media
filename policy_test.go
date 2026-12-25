package main

import "testing"

func TestPolicySpecRoundTrip(t *testing.T) {
	for _, policies := range [][appCount]appPolicy{
		{policyOff, policyOff, policyOff},
		{policyIPv6Only, policyMixed, policyIPv4Only},
		{policyMixed, policyIPv6Only, policyIPv4Only},
		{policyIPv4Only, policyOff, policyIPv6Only},
	} {
		spec := encodePolicySpec(policies)
		parsed, err := parsePolicySpec(spec)
		if err != nil || parsed != policies {
			t.Fatalf("round trip %q: %+v, %v", spec, parsed, err)
		}
	}
	for _, invalid := range []string{"", "0", "0000", "004", "0a0", "999"} {
		if _, err := parsePolicySpec(invalid); err == nil {
			t.Errorf("invalid policy spec %q was accepted", invalid)
		}
	}
}

func TestPolicyTogglesBothAddressFamilies(t *testing.T) {
	policy := policyOff
	policy = policy.toggle(allowIPv6)
	if policy != policyIPv6Only || policy.allowsIPv4() || !policy.allowsIPv6() {
		t.Fatalf("IPv6-only toggle = %v", policy)
	}
	policy = policy.toggle(allowIPv4)
	if policy != policyMixed || !policy.allowsIPv4() || !policy.allowsIPv6() {
		t.Fatalf("mixed toggle = %v", policy)
	}
	policy = policy.toggle(allowIPv6)
	if policy != policyIPv4Only || !policy.allowsIPv4() || policy.allowsIPv6() {
		t.Fatalf("IPv4-only toggle = %v", policy)
	}
	policy = policy.toggle(allowIPv4)
	if policy != policyOff || policy.allowsIPv4() || policy.allowsIPv6() {
		t.Fatalf("off toggle = %v", policy)
	}
}

func TestAnyActivePolicy(t *testing.T) {
	if anyActivePolicy([appCount]appPolicy{}) {
		t.Fatal("all-off policy reported active")
	}
	if !anyActivePolicy([appCount]appPolicy{policyOff, policyIPv6Only, policyOff}) {
		t.Fatal("single active application was not detected")
	}
}
