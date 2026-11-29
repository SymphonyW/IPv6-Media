package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProtectionSelectsAddressFamily(t *testing.T) {
	for _, tt := range []struct {
		name, host, port, wantDial, wantLog string
		answer                              []netip.Addr
		dnsErr, dialErr                     error
	}{
		{name: "image without AAAA", host: "p3-pc.douyinpic.com", port: "443", wantDial: "tcp4", wantLog: "图片已使用限量 IPv4", dnsErr: &net.DNSError{IsNotFound: true}},
		{name: "image with AAAA", host: "p3-pc.douyinpic.com", port: "443", wantDial: "tcp6", wantLog: "IPv6 已连接", answer: []netip.Addr{netip.MustParseAddr("2001:db8::1")}},
		{name: "HTTPS timeout keeps IPv6", host: "p3-pc.douyinpic.com", port: "443", wantDial: "tcp6", wantLog: "IPv6 连接失败", answer: []netip.Addr{netip.MustParseAddr("2001:db8::1")}, dialErr: context.DeadlineExceeded},
		{name: "DNS timeout", host: "p3-pc.douyinpic.com", port: "443", wantLog: "IPv6 查询异常", dnsErr: &net.DNSError{IsTimeout: true}},
		{name: "video", host: "v26-web.douyinvod.com", port: "443", wantLog: "视频节点缺少 IPv6"},
		{name: "music", host: "m801.music.126.net", port: "443", wantLog: "音乐节点缺少 IPv6"},
		{name: "unknown host on apparent image domain", host: "unknown.douyinpic.com", port: "443", wantLog: "未确认是图片节点"},
		{name: "lookalike image host", host: "p3-pc.douyinpic.com.example.net", port: "443", wantLog: "未确认是图片节点"},
		{name: "IPv4 literal", host: "1.1.1.1", port: "443", wantLog: "已阻止 IPv4"},
		{name: "non web port", host: "p3-pc.douyinpic.com", port: "8443", wantLog: "已阻止 IPv4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var log string
			var dialed []string
			p := &mediaProtection{
				lookup: func(_ context.Context, network, _ string) ([]netip.Addr, error) {
					if network == "ip6" {
						return tt.answer, tt.dnsErr
					}
					return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("1.1.1.1")}, nil
				},
				dial: func(_ context.Context, network, address string) (net.Conn, error) {
					dialed = append(dialed, network)
					if network == "tcp4" && address != "1.1.1.1:443" {
						t.Fatalf("unsafe IPv4 address dialed: %s", address)
					}
					if tt.dialErr != nil {
						return nil, tt.dialErr
					}
					conn, peer := net.Pipe()
					t.Cleanup(func() { conn.Close(); peer.Close() })
					return conn, nil
				},
				log: func(_ string, detail string) { log = detail },
			}
			conn, err := p.connect(context.Background(), "tcp", net.JoinHostPort(tt.host, tt.port))
			var want []string
			if tt.wantDial != "" {
				want = []string{tt.wantDial}
			}
			if !slices.Equal(dialed, want) || !strings.Contains(log, tt.wantLog) {
				t.Fatalf("dialed %v, log %q, error %v", dialed, log, err)
			}
			if (conn != nil) != (tt.wantDial != "" && tt.dialErr == nil) {
				t.Fatalf("unexpected connection %v, error %v", conn, err)
			}
			if _, capped := conn.(*imageConn); capped != (tt.wantDial == "tcp4") {
				t.Fatalf("unexpected IPv4 limiter state %v", capped)
			}
		})
	}
}

func TestImageFallbackStopsAtSharedBudget(t *testing.T) {
	budget := &ipv4Budget{resetAt: time.Now().Add(time.Minute), left: 4}
	newConn := func() *imageConn {
		conn, peer := net.Pipe()
		go func() {
			defer peer.Close()
			io.WriteString(peer, "abcdefghijklmnopqrstuvwxyz")
		}()
		t.Cleanup(func() { conn.Close() })
		return &imageConn{Conn: conn, budget: budget, down: byteLimit{left: 3}, onLimit: func() {}}
	}
	for _, want := range []string{"abc", "a", ""} {
		body, err := io.ReadAll(newConn())
		if string(body) != want || !errors.Is(err, errIPv4Limit) {
			t.Fatalf("body %q, error %v, want %q and a limit error", body, err, want)
		}
	}
}
