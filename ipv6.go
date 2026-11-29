package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ipv6AttemptDelay = 250 * time.Millisecond
	ipv6AttemptLimit = 3
	ipv6RecentTTL    = 3 * time.Minute
	ipv6RecentLimit  = 512
)

var (
	publicIPv6 = netip.MustParsePrefix("2000::/3")
	errNoIPv6  = errors.New("没有可用的 IPv6 地址")
)

type ipv6Selector struct {
	mu     sync.Mutex
	recent map[string]recentIPv6
}

type recentIPv6 struct {
	ip netip.Addr
	at time.Time
}

func (s *ipv6Selector) dial(ctx context.Context, address string, lookup func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error), log func(string, string)) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 {
		return nil, errors.New("invalid port")
	}

	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ips, err = lookup(ctx, "ip6", host)
		if err != nil {
			var dns *net.DNSError
			if ctx.Err() == nil && errors.As(err, &dns) && dns.IsNotFound && !dns.Timeout() && !dns.Temporary() {
				return nil, errNoIPv6
			}
			if !errors.Is(ctx.Err(), context.Canceled) {
				log(host, "IPv6 查询异常，已阻止 IPv4")
			}
			return nil, err
		}
	}

	key := net.JoinHostPort(strings.ToLower(strings.TrimSuffix(host, ".")), strconv.Itoa(int(portNumber)))
	candidates := s.candidates(key, ips, time.Now())
	if len(candidates) == 0 {
		return nil, errNoIPv6
	}
	conn, ip, err := connectIPv6Candidates(ctx, candidates, port, dial)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			log(host, "IPv6 连接失败，已阻止 IPv4")
		}
		return nil, err
	}
	s.remember(key, ip, time.Now())
	log(host, "IPv6 已连接 "+ip.String())
	return conn, nil
}

func (s *ipv6Selector) candidates(key string, ips []netip.Addr, now time.Time) []netip.Addr {
	candidates := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if publicIPv6.Contains(ip) && ip.Zone() == "" && !slices.Contains(candidates, ip) {
			candidates = append(candidates, ip)
		}
	}

	s.mu.Lock()
	previous, found := s.recent[key]
	if found && now.Sub(previous.at) >= ipv6RecentTTL {
		delete(s.recent, key)
		found = false
	}
	s.mu.Unlock()
	// A previous winner is a hint, and must still appear in the latest DNS result.
	if found {
		if index := slices.Index(candidates, previous.ip); index > 0 {
			copy(candidates[1:index+1], candidates[:index])
			candidates[0] = previous.ip
		}
	}
	return candidates
}

func (s *ipv6Selector) remember(key string, ip netip.Addr, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recent == nil {
		s.recent = make(map[string]recentIPv6)
	}
	if previous, found := s.recent[key]; found && previous.at.After(now) {
		return
	}
	if _, found := s.recent[key]; !found && len(s.recent) >= ipv6RecentLimit {
		oldest := key
		oldestTime := now
		for k, entry := range s.recent {
			if oldest == key || entry.at.Before(oldestTime) {
				oldest, oldestTime = k, entry.at
			}
		}
		delete(s.recent, oldest)
	}
	s.recent[key] = recentIPv6{ip: ip, at: now}
}

func connectIPv6Candidates(ctx context.Context, candidates []netip.Addr, port string, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, netip.Addr, error) {
	if len(candidates) == 0 {
		return nil, netip.Addr{}, errNoIPv6
	}
	if len(candidates) == 1 {
		ip := candidates[0]
		conn, err := dial(ctx, "tcp6", net.JoinHostPort(ip.String(), port))
		return conn, ip, err
	}

	type result struct {
		conn net.Conn
		ip   netip.Addr
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan result)
	timer := time.NewTimer(ipv6AttemptDelay)
	defer timer.Stop()
	next, pending := 0, 0
	start := func() {
		ip := candidates[next]
		next++
		pending++
		timer.Reset(ipv6AttemptDelay)
		go func() {
			conn, err := dial(ctx, "tcp6", net.JoinHostPort(ip.String(), port))
			select {
			case results <- result{conn: conn, ip: ip, err: err}:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		}()
	}

	start()
	var lastErr error
	for pending > 0 {
		var tick <-chan time.Time
		if next < len(candidates) && pending < ipv6AttemptLimit {
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return nil, netip.Addr{}, ctx.Err()
		case <-tick:
			start()
		case attempt := <-results:
			pending--
			if attempt.err == nil {
				if err := ctx.Err(); err != nil {
					attempt.conn.Close()
					return nil, netip.Addr{}, err
				}
				return attempt.conn, attempt.ip, nil
			}
			lastErr = attempt.err
			if pending == 0 && next < len(candidates) {
				// There is no reason to wait after the only pending attempt fails.
				start()
			}
		}
	}
	return nil, netip.Addr{}, lastErr
}
