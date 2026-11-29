package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	ipv4ImageDownload = 4 << 20
	ipv4ImageUpload   = 512 << 10
	ipv4WindowBytes   = 32 << 20
	ipv4WindowLength  = 10 * time.Minute
)

var errIPv4Limit = errors.New("IPv4 image traffic limit reached")

type mediaProtection struct {
	ipv6   ipv6Selector
	budget ipv4Budget
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
	log    func(string, string)
}

func newMediaProtection(log func(string, string)) *mediaProtection {
	dialer := net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}
	return &mediaProtection{lookup: net.DefaultResolver.LookupNetIP, dial: dialer.DialContext, log: log}
}

func (p *mediaProtection) connect(ctx context.Context, _, address string) (net.Conn, error) {
	conn, err := p.ipv6.dial(ctx, address, p.lookup, p.dial, p.log)
	if !errors.Is(err, errNoIPv6) {
		return conn, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, port, _ := net.SplitHostPort(address)
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if (port != "80" && port != "443") || !isImageHost(name) {
		p.log(host, blockedIPv4Message(name))
		return nil, errNoIPv6
	}
	if !p.budget.available() {
		p.log(host, "图片 IPv4 额度已用完")
		return nil, errIPv4Limit
	}
	return p.connectImageIPv4(ctx, host, port)
}

func (p *mediaProtection) connectImageIPv4(ctx context.Context, host, port string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := p.lookup(ctx, "ip4", host)
	if err == nil {
		for _, ip := range ips {
			if !isPublicIPv4(ip) {
				continue
			}
			conn, dialErr := p.dial(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				p.log(host, "图片已使用限量 IPv4")
				return &imageConn{Conn: conn, budget: &p.budget,
					down: byteLimit{left: ipv4ImageDownload}, up: byteLimit{left: ipv4ImageUpload},
					onLimit: func() { p.log(host, "图片 IPv4 已达流量上限") }}, nil
			}
			err = dialErr
		}
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		p.log(host, "图片 IPv4 连接失败")
	}
	if err == nil {
		err = errors.New("no public IPv4 address for image host")
	}
	return nil, err
}

func isImageHost(host string) bool {
	switch host {
	case "p3-pc.douyinpic.com", "p3-pc-sign.douyinpic.com", "p9-pc-sign.douyinpic.com",
		"p3-sign.douyinpic.com", "p9-sign.douyinpic.com", "p11-sign.douyinpic.com", "p11.douyinpic.com",
		"p26-sign.douyinpic.com", "p26.douyinpic.com",
		"p1.music.126.net", "p2.music.126.net", "p3.music.126.net", "p4.music.126.net":
		return true
	default:
		return false
	}
}

func blockedIPv4Message(host string) string {
	switch {
	case strings.HasSuffix(host, ".douyinvod.com") || strings.HasSuffix(host, ".bytevod.com"):
		return "视频节点缺少 IPv6，已阻止 IPv4"
	case strings.HasSuffix(host, ".music.126.net") || strings.HasSuffix(host, ".music.127.net"):
		return "音乐节点缺少 IPv6，已阻止 IPv4"
	default:
		return "缺少 IPv6，未确认是图片节点，已阻止 IPv4"
	}
}

var specialIPv4 = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
}

func isPublicIPv4(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, prefix := range specialIPv4 {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

type ipv4Budget struct {
	mu      sync.Mutex
	resetAt time.Time
	left    int
}

func (b *ipv4Budget) reserve(want int) (int, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now := time.Now(); !now.Before(b.resetAt) {
		b.resetAt = now.Add(ipv4WindowLength)
		b.left = ipv4WindowBytes
	}
	grant := min(want, b.left)
	b.left -= grant
	return grant, b.resetAt
}

func (b *ipv4Budget) refund(amount int, resetAt time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.resetAt == resetAt {
		b.left += amount
	}
}

func (b *ipv4Budget) available() bool {
	grant, resetAt := b.reserve(1)
	b.refund(grant, resetAt)
	return grant != 0
}

type byteLimit struct {
	mu   sync.Mutex
	left int
}

type imageConn struct {
	net.Conn
	budget  *ipv4Budget
	down    byteLimit
	up      byteLimit
	onLimit func()
	limit   sync.Once
}

func (c *imageConn) Read(p []byte) (int, error) {
	return c.transfer(p, &c.down, c.Conn.Read)
}

func (c *imageConn) Write(p []byte) (int, error) {
	n, err := c.transfer(p, &c.up, c.Conn.Write)
	if n < len(p) && err == nil {
		return n, c.exceeded()
	}
	return n, err
}

func (c *imageConn) CloseWrite() error {
	if conn, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return conn.CloseWrite()
	}
	return c.Close()
}

func (c *imageConn) transfer(p []byte, side *byteLimit, op func([]byte) (int, error)) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	side.mu.Lock()
	defer side.mu.Unlock()
	grant, resetAt := c.budget.reserve(min(len(p), side.left))
	if grant == 0 {
		return 0, c.exceeded()
	}
	n, err := op(p[:grant])
	side.left -= n
	c.budget.refund(grant-n, resetAt)
	return n, err
}

func (c *imageConn) exceeded() error {
	c.limit.Do(func() {
		c.Close()
		c.onLimit()
	})
	return errIPv4Limit
}
