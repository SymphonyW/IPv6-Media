package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/tailscale/wf"
)

// TestEveryApplicationFamilyMatrix exercises, for every monitored application
// (抖音 / 网易云音乐 / 微信) and every policy (仅 IPv6 / 仅 IPv4 / 混用), both
// sides of the protection pipeline:
//
//   - the local proxy must resolve and connect using exactly the allowed
//     address families (assertProxyRoutingForPolicy); and
//   - the WFP firewall must block exactly the disallowed families
//     (assertFirewallRulesForPolicy).
//
// The application name is carried in the sub-test name for traceability; the
// routing and rule logic is shared across applications, which is exactly what
// the per-app switches rely on.
func TestEveryApplicationFamilyMatrix(t *testing.T) {
	applications := []struct {
		index int
		name  string
	}{
		{appDouyin, "douyin"},
		{appNetease, "netease"},
		{appWeChat, "wechat"},
	}
	policies := []struct {
		name   string
		policy appPolicy
	}{
		{"ipv6-only", policyIPv6Only},
		{"ipv4-only", policyIPv4Only},
		{"mixed", policyMixed},
	}

	for _, app := range applications {
		for _, pol := range policies {
			t.Run(app.name+"/"+pol.name, func(t *testing.T) {
				assertProxyRoutingForPolicy(t, pol.policy)
				assertFirewallRulesForPolicy(t, pol.policy)
			})
		}
	}
}

// assertProxyRoutingForPolicy drives mediaProtection.connectWithPolicy against a
// dual-stack, an IPv4-only, and an IPv6-only host, and asserts which DNS lookups
// and dials each policy performs.
func assertProxyRoutingForPolicy(t *testing.T, policy appPolicy) {
	t.Helper()
	const address = "media.example:443"
	v6 := netip.MustParseAddr("2001:db8::1")
	v4 := netip.MustParseAddr("192.0.2.1")
	noAAAA := &net.DNSError{IsNotFound: true}

	scenarios := []struct {
		name     string
		v6Answer []netip.Addr
		v6Err    error
		v4Answer []netip.Addr
	}{
		{name: "dual-stack host", v6Answer: []netip.Addr{v6}, v4Answer: []netip.Addr{v4}},
		{name: "IPv4-only host", v6Err: noAAAA, v4Answer: []netip.Addr{v4}},
		{name: "IPv6-only host", v6Answer: []netip.Addr{v6}},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var lookups, dials []string
			p := &mediaProtection{
				lookup: func(_ context.Context, network, _ string) ([]netip.Addr, error) {
					lookups = append(lookups, network)
					if network == "ip6" {
						return sc.v6Answer, sc.v6Err
					}
					return sc.v4Answer, nil
				},
				dial: func(_ context.Context, network, address string) (net.Conn, error) {
					dials = append(dials, network+" "+address)
					conn, peer := net.Pipe()
					t.Cleanup(func() { conn.Close(); peer.Close() })
					return conn, nil
				},
				log: func(string, string) {},
			}

			conn, err := p.connectWithPolicy(context.Background(), address, policy)
			if conn != nil {
				conn.Close()
			}

			want := expectRouting(policy, sc.name)
			if want.wantErr != (err != nil) {
				t.Fatalf("error = %v, want error %v", err, want.wantErr)
			}
			if want.errIs != nil && !errors.Is(err, want.errIs) {
				t.Fatalf("error = %v, want %v", err, want.errIs)
			}
			if !slices.Equal(lookups, want.lookups) {
				t.Fatalf("lookups = %v, want %v", lookups, want.lookups)
			}
			if !slices.Equal(dials, want.dials) {
				t.Fatalf("dials = %v, want %v", dials, want.dials)
			}
		})
	}
}

type routingExpectation struct {
	lookups []string
	dials   []string
	wantErr bool
	errIs   error
}

// expectRouting is the single source of truth for which family each policy is
// allowed to resolve and dial. Mixed policy prefers IPv6 and falls back to IPv4
// only after DNS confirms there is no AAAA record.
func expectRouting(policy appPolicy, scenario string) routingExpectation {
	const v6dial = "tcp6 [2001:db8::1]:443"
	const v4dial = "tcp4 192.0.2.1:443"

	switch scenario {
	case "dual-stack host":
		switch policy {
		case policyIPv6Only:
			return routingExpectation{lookups: []string{"ip6"}, dials: []string{v6dial}}
		case policyIPv4Only:
			return routingExpectation{lookups: []string{"ip4"}, dials: []string{v4dial}}
		case policyMixed:
			return routingExpectation{lookups: []string{"ip6"}, dials: []string{v6dial}}
		}
	case "IPv4-only host":
		switch policy {
		case policyIPv6Only:
			return routingExpectation{lookups: []string{"ip6"}, wantErr: true, errIs: errNoIPv6}
		case policyIPv4Only:
			return routingExpectation{lookups: []string{"ip4"}, dials: []string{v4dial}}
		case policyMixed:
			return routingExpectation{lookups: []string{"ip6", "ip4"}, dials: []string{v4dial}}
		}
	case "IPv6-only host":
		switch policy {
		case policyIPv6Only:
			return routingExpectation{lookups: []string{"ip6"}, dials: []string{v6dial}}
		case policyIPv4Only:
			return routingExpectation{lookups: []string{"ip4"}, wantErr: true}
		case policyMixed:
			return routingExpectation{lookups: []string{"ip6"}, dials: []string{v6dial}}
		}
	}
	panic("unreachable scenario: " + scenario)
}

// assertFirewallRulesForPolicy checks the block/permit rules a policy installs
// in the kernel. IPv6-only blocks every IPv4 path (including loopback and
// inbound); IPv4-only blocks native IPv6 but permits IPv4-mapped IPv6; mixed
// and off install nothing.
func assertFirewallRulesForPolicy(t *testing.T, policy appPolicy) {
	t.Helper()
	rules := firewallRules(policy)
	switch policy {
	case policyIPv6Only:
		if len(rules) != 4 {
			t.Fatalf("IPv6-only rule count = %d, want 4", len(rules))
		}
		for _, rule := range rules {
			if rule.Action != wf.ActionBlock {
				t.Errorf("IPv6-only rule must block, got %v: %+v", rule.Action, rule)
			}
		}
	case policyIPv4Only:
		if len(rules) != 4 {
			t.Fatalf("IPv4-only rule count = %d, want 4", len(rules))
		}
		permits, blocks := 0, 0
		for _, rule := range rules {
			switch rule.Action {
			case wf.ActionPermit:
				permits++
			case wf.ActionBlock:
				blocks++
			}
		}
		if permits != 2 || blocks != 2 {
			t.Errorf("IPv4-only must permit mapped IPv6 twice and block native IPv6 twice: permits=%d blocks=%d", permits, blocks)
		}
	case policyMixed, policyOff:
		if len(rules) != 0 {
			t.Fatalf("%v policy must install no rules, got %d", policy, len(rules))
		}
	}
}

// TestProxyTunnelHonorsEveryPolicy drives a real mediaProxy through the CONNECT
// path against local IPv4 and IPv6 loopback endpoints. It proves the tunnel
// obeys the active policy end to end rather than only at the dial layer.
func TestProxyTunnelHonorsEveryPolicy(t *testing.T) {
	v4 := startEchoServer(t, "tcp4", "127.0.0.1:0")
	v6 := startEchoServer(t, "tcp6", "[::1]:0")

	proxy, err := newMediaProxy(0, false, func(string, string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	policies := []struct {
		name   string
		policy appPolicy
	}{
		{"ipv6-only", policyIPv6Only},
		{"ipv4-only", policyIPv4Only},
		{"mixed", policyMixed},
	}
	for _, pol := range policies {
		t.Run(pol.name, func(t *testing.T) {
			proxy.setPolicy(pol.policy)
			assertTunnel(t, proxy, v4.Addr().String(), pol.policy.allowsIPv4())
			assertTunnel(t, proxy, v6.Addr().String(), pol.policy.allowsIPv6())
		})
	}
}

func assertTunnel(t *testing.T, proxy *mediaProxy, target string, allowed bool) {
	t.Helper()
	conn, err := net.Dial("tcp6", proxy.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("CONNECT %s: %v", target, err)
	}
	if allowed && res.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT %s status = %d, want 200", target, res.StatusCode)
	}
	if !allowed && res.StatusCode != http.StatusBadGateway {
		t.Fatalf("CONNECT %s status = %d, want 502 (blocked)", target, res.StatusCode)
	}
	if !allowed {
		return
	}
	// Round-trip through the tunnel confirms the relay, not just the status.
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(reader, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("CONNECT %s relay = %q, %v", target, echo, err)
	}
}

func startEchoServer(t *testing.T, network, address string) net.Listener {
	t.Helper()
	listener, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				io.Copy(c, c)
			}(conn)
		}
	}()
	return listener
}
