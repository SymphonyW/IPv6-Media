package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

type mediaProtection struct {
	ipv6   ipv6Selector
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
	log    func(string, string)
}

func newMediaProtection(log func(string, string)) *mediaProtection {
	dialer := net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}
	return &mediaProtection{lookup: net.DefaultResolver.LookupNetIP, dial: dialer.DialContext, log: log}
}

func (p *mediaProtection) connect(ctx context.Context, _, address string) (net.Conn, error) {
	return p.connectWithPolicy(ctx, address, policyMixed)
}

// connectWithPolicy applies one application's allowed address families to an
// upstream connection. Mixed policy keeps the IPv6-first behavior and falls
// back to IPv4 only after DNS confirms there is no IPv6 address.
func (p *mediaProtection) connectWithPolicy(ctx context.Context, address string, policy appPolicy) (net.Conn, error) {
	if policy.allowsIPv6() {
		conn, err := p.ipv6.dial(ctx, address, p.lookup, p.dial, p.log)
		if err == nil {
			return conn, nil
		}
		if !policy.allowsIPv4() || !errors.Is(err, errNoIPv6) {
			return nil, err
		}
	}
	if !policy.allowsIPv4() {
		return nil, errNoIPv6
	}
	return p.connectIPv4(ctx, address, policy == policyIPv4Only)
}

func (p *mediaProtection) connectIPv4(ctx context.Context, address string, explicit bool) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, port, _ := net.SplitHostPort(address)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var ips []netip.Addr
	var err error
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		ips = []netip.Addr{ip.Unmap()}
	} else {
		ips, err = p.lookup(ctx, "ip4", host)
		if err != nil {
			p.log(host, "IPv4 查询失败")
			return nil, err
		}
	}

	err = errors.New("没有可用的 IPv4 地址")
	var conn net.Conn
	for _, ip := range ips {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ip = ip.Unmap()
		if !ip.Is4() {
			continue
		}
		conn, err = p.dial(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		if err == nil {
			if explicit {
				p.log(host, "IPv4 已连接 "+ip.String()+"（仅 IPv4）")
			} else {
				p.log(host, "IPv4 已连接 "+ip.String()+"（无 IPv6 地址）")
			}
			return conn, nil
		}
	}
	p.log(host, "IPv4 连接失败")
	return nil, err
}
