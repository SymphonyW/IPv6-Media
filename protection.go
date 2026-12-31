package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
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

// Each family gets its own timeout within the caller's overall deadline.
func (p *mediaProtection) connectWithPolicy(ctx context.Context, address string, policy appPolicy) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 || host == "" {
		return nil, errors.New("invalid host or port")
	}
	reason := "仅 IPv4"
	if policy.allowsIPv6() {
		conn, detail, err := p.ipv6.dial(ctx, host, port, p.lookup, p.dial, p.log)
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !policy.allowsIPv4() {
			p.log(host, detail+"（仅 IPv6）")
			return nil, err
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil && ip.Unmap().Is6() {
			p.log(host, detail+"（目标为 IPv6 地址）")
			return nil, err
		}
		reason = detail
	}
	if !policy.allowsIPv4() {
		return nil, errNoIPv6
	}
	return p.connectIPv4(ctx, host, port, reason)
}

func (p *mediaProtection) connectIPv4(ctx context.Context, host, port, reason string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
			p.log(host, "IPv4 已连接 "+ip.String()+"（"+reason+"）")
			return conn, nil
		}
	}
	p.log(host, "IPv4 连接失败")
	return nil, err
}
