package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestProtectionHonorsFamilyPolicy(t *testing.T) {
	noAAAA := &net.DNSError{IsNotFound: true}
	v6 := netip.MustParseAddr("2001:db8::1")
	for _, tt := range []struct {
		name       string
		policy     appPolicy
		answer     []netip.Addr
		dnsErr     error
		dialErr    error
		wantErr    error
		wantLookup []string
		wantDial   []string
		wantLog    string
	}{
		{
			name: "IPv4 only skips IPv6", policy: policyIPv4Only, answer: []netip.Addr{v6},
			wantLookup: []string{"ip4"}, wantDial: []string{"tcp4 192.0.2.1:443"}, wantLog: "仅 IPv4",
		},
		{
			name: "IPv6 only connects over IPv6", policy: policyIPv6Only, answer: []netip.Addr{v6},
			wantLookup: []string{"ip6"}, wantDial: []string{"tcp6 [2001:db8::1]:443"}, wantLog: "IPv6 已连接",
		},
		{
			name: "IPv6 only does not fall back", policy: policyIPv6Only, dnsErr: noAAAA, wantErr: errNoIPv6,
			wantLookup: []string{"ip6"},
		},
		{
			name: "IPv6 only does not fall back after connect failure", policy: policyIPv6Only, answer: []netip.Addr{v6},
			dialErr: context.DeadlineExceeded, wantLookup: []string{"ip6"}, wantDial: []string{"tcp6 [2001:db8::1]:443"},
		},
		{
			name: "mixed falls back when there is no IPv6", policy: policyMixed, dnsErr: noAAAA,
			wantLookup: []string{"ip6", "ip4"}, wantDial: []string{"tcp4 192.0.2.1:443"}, wantLog: "无 IPv6 地址",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var log string
			var lookups, dials []string
			p := &mediaProtection{
				lookup: func(_ context.Context, network, _ string) ([]netip.Addr, error) {
					lookups = append(lookups, network)
					if network == "ip6" {
						return tt.answer, tt.dnsErr
					}
					return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
				},
				dial: func(_ context.Context, network, address string) (net.Conn, error) {
					dials = append(dials, network+" "+address)
					if network == "tcp6" && tt.dialErr != nil {
						return nil, tt.dialErr
					}
					conn, peer := net.Pipe()
					t.Cleanup(func() { conn.Close(); peer.Close() })
					return conn, nil
				},
				log: func(_ string, detail string) { log = detail },
			}
			conn, err := p.connectWithPolicy(context.Background(), "media.example:443", tt.policy)
			if !slices.Equal(lookups, tt.wantLookup) || !slices.Equal(dials, tt.wantDial) ||
				(tt.wantLog != "" && !strings.Contains(log, tt.wantLog)) {
				t.Fatalf("lookups: %v, dials: %v, log: %q, error: %v", lookups, dials, log, err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && tt.dialErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			wantSuccess := len(tt.wantDial) > 0 && tt.dialErr == nil && tt.wantErr == nil
			if (err == nil) != wantSuccess || (conn != nil) != wantSuccess {
				t.Fatalf("unexpected connection %v, error %v", conn, err)
			}
		})
	}
}

func TestProtectionSelectsAddressFamily(t *testing.T) {
	noAAAA := &net.DNSError{IsNotFound: true}
	v6 := netip.MustParseAddr("2001:db8::1")
	for _, tt := range []struct {
		name, host, port, wantLog string
		answer                    []netip.Addr
		dnsErr, dialErr           error
		wantLookups, wantDials    []string
	}{
		{name: "video without AAAA", host: "video.example", port: "443", dnsErr: noAAAA, wantLookups: []string{"ip6", "ip4"}, wantDials: []string{"tcp4 192.0.2.1:443"}, wantLog: "IPv4 已连接"},
		{name: "file on a different port", host: "files.example", port: "8080", wantLookups: []string{"ip6", "ip4"}, wantDials: []string{"tcp4 192.0.2.1:8080"}, wantLog: "IPv4 已连接"},
		{name: "dual stack", host: "chat.example", port: "443", answer: []netip.Addr{v6}, wantLookups: []string{"ip6"}, wantDials: []string{"tcp6 [2001:db8::1]:443"}, wantLog: "IPv6 已连接"},
		{name: "IPv6 connection failure", host: "chat.example", port: "443", answer: []netip.Addr{v6}, dialErr: context.DeadlineExceeded, wantLookups: []string{"ip6", "ip4"}, wantDials: []string{"tcp6 [2001:db8::1]:443", "tcp4 192.0.2.1:443"}, wantLog: "IPv6 连接失败"},
		{name: "AAAA query timeout", host: "chat.example", port: "443", dnsErr: &net.DNSError{IsTimeout: true}, wantLookups: []string{"ip6", "ip4"}, wantDials: []string{"tcp4 192.0.2.1:443"}, wantLog: "IPv6 查询异常"},
		{name: "temporary not found", host: "chat.example", port: "443", dnsErr: &net.DNSError{IsNotFound: true, IsTemporary: true}, wantLookups: []string{"ip6", "ip4"}, wantDials: []string{"tcp4 192.0.2.1:443"}, wantLog: "IPv6 查询异常"},
		{name: "IPv4 literal", host: "127.0.0.1", port: "443", wantDials: []string{"tcp4 127.0.0.1:443"}, wantLog: "IPv4 已连接"},
		{name: "IPv4-mapped literal", host: "::ffff:192.0.2.1", port: "443", wantDials: []string{"tcp4 192.0.2.1:443"}, wantLog: "IPv4 已连接"},
		{name: "IPv6 literal", host: "fd00::1", port: "443", wantDials: []string{"tcp6 [fd00::1]:443"}, wantLog: "IPv6 已连接"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var log string
			var lookups, dials []string
			p := &mediaProtection{
				lookup: func(_ context.Context, network, _ string) ([]netip.Addr, error) {
					lookups = append(lookups, network)
					if network == "ip6" {
						return tt.answer, tt.dnsErr
					}
					return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
				},
				dial: func(_ context.Context, network, address string) (net.Conn, error) {
					dials = append(dials, network+" "+address)
					if network == "tcp6" && tt.dialErr != nil {
						return nil, tt.dialErr
					}
					conn, peer := net.Pipe()
					t.Cleanup(func() { conn.Close(); peer.Close() })
					return conn, nil
				},
				log: func(_ string, detail string) { log = detail },
			}
			conn, err := p.connect(context.Background(), "tcp", net.JoinHostPort(tt.host, tt.port))
			if !slices.Equal(lookups, tt.wantLookups) || !slices.Equal(dials, tt.wantDials) || !strings.Contains(log, tt.wantLog) {
				t.Fatalf("lookups: %v, dials: %v, log: %q, error: %v", lookups, dials, log, err)
			}
			wantSuccess := len(tt.wantDials) > 0
			if (err == nil) != wantSuccess || (conn != nil) != wantSuccess {
				t.Fatalf("unexpected connection %v, error %v", conn, err)
			}
		})
	}
}

func TestMixedCancellationStopsFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &mediaProtection{
		lookup: func(_ context.Context, network, _ string) ([]netip.Addr, error) {
			if network != "ip6" {
				t.Fatalf("unexpected lookup %s", network)
			}
			return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
		},
		dial: func(_ context.Context, _, _ string) (net.Conn, error) {
			cancel()
			return nil, context.Canceled
		},
		log: func(_, detail string) { t.Errorf("unexpected log %s", detail) },
	}
	if _, err := p.connect(ctx, "tcp", "media.example:443"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestMixedRetriesIPv6AfterFallback(t *testing.T) {
	v4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer v4.Close()
	_, port, _ := net.SplitHostPort(v4.Addr().String())
	p := newMediaProtection(func(_, detail string) { t.Log(detail) })
	p.lookup = func(_ context.Context, network, _ string) ([]netip.Addr, error) {
		if network == "ip6" {
			return []netip.Addr{netip.IPv6Loopback()}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	check := func(want string) {
		t.Helper()
		conn, err := p.connect(context.Background(), "tcp", "media.example:"+port)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if got := conn.RemoteAddr().String(); got != want {
			t.Fatalf("connected to %s, expected %s", got, want)
		}
	}
	check(v4.Addr().String())
	v6, err := net.Listen("tcp6", "[::1]:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer v6.Close()
	check(v6.Addr().String())
}
