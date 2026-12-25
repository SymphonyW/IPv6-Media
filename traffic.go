package main

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"
)

const (
	appDouyin = iota
	appNetease
	appWeChat
	appCount
)

var appKeys = [appCount]string{"douyin", "netease", "wechat"}

const (
	trafficRecentWindow = 5 * time.Second
	trafficSamplePeriod = time.Second
)

type trafficAmount struct {
	Up   uint64 `json:"up"`
	Down uint64 `json:"down"`
}

func (a trafficAmount) total() uint64 {
	if a.Up > ^uint64(0)-a.Down {
		return ^uint64(0)
	}
	return a.Up + a.Down
}

// trafficState is the per-application snapshot consumed by the dashboard.
// Status is determined from traffic seen in the last few seconds, not from
// whether the application was launched by Hexis.
type trafficState struct {
	Key     string        `json:"key"`
	Name    string        `json:"name"`
	Running bool          `json:"running"`
	Status  string        `json:"status"`
	IPv4    trafficAmount `json:"ipv4"`
	IPv6    trafficAmount `json:"ipv6"`
}

const (
	trafficIPv6        = "ipv6"
	trafficDual        = "dual"
	trafficIPv4        = "ipv4"
	trafficIdle        = "idle"
	trafficNotRunning  = "not-running"
	trafficOff         = "off"
	trafficUnavailable = "unavailable"
)

type trafficTotals struct {
	v4Up, v4Down uint64
	v6Up, v6Down uint64
}

type trafficDelta struct {
	App    int    `json:"app"`
	V4Up   uint64 `json:"v4Up"`
	V4Down uint64 `json:"v4Down"`
	V6Up   uint64 `json:"v6Up"`
	V6Down uint64 `json:"v6Down"`
}

type trafficCounterSet struct {
	v4Up   atomic.Uint64
	v4Down atomic.Uint64
	v6Up   atomic.Uint64
	v6Down atomic.Uint64
}

func (c *trafficCounterSet) totals() trafficTotals {
	return trafficTotals{
		v4Up: c.v4Up.Load(), v4Down: c.v4Down.Load(),
		v6Up: c.v6Up.Load(), v6Down: c.v6Down.Load(),
	}
}

func (c *trafficCounterSet) take() trafficTotals {
	return trafficTotals{
		v4Up: c.v4Up.Swap(0), v4Down: c.v4Down.Swap(0),
		v6Up: c.v6Up.Swap(0), v6Down: c.v6Down.Swap(0),
	}
}

func (c *trafficCounterSet) clear() {
	for _, counter := range []*atomic.Uint64{&c.v4Up, &c.v4Down, &c.v6Up, &c.v6Down} {
		counter.Store(0)
	}
}

type trafficPoint struct {
	at time.Time
	v4 uint64
	v6 uint64
}

// trafficMonitor combines bytes observed by the local proxy with direct
// network bytes reported by the elevated ETW collector. Counters are atomic so
// proxy read/write goroutines never block the UI thread.
type trafficMonitor struct {
	counters     [appCount]trafficCounterSet
	directMedia  atomic.Bool
	directWechat atomic.Bool

	prev    [appCount]trafficTotals
	history [appCount][]trafficPoint
}

func newTrafficMonitor() *trafficMonitor {
	return &trafficMonitor{}
}

func (m *trafficMonitor) addProxyBytes(app int, ipv6 bool, up, down uint64) {
	if m == nil || app < 0 || app >= appCount {
		return
	}
	counter := &m.counters[app]
	if ipv6 {
		if up != 0 {
			counter.v6Up.Add(up)
		}
		if down != 0 {
			counter.v6Down.Add(down)
		}
		return
	}
	if up != 0 {
		counter.v4Up.Add(up)
	}
	if down != 0 {
		counter.v4Down.Add(down)
	}
}

func (m *trafficMonitor) addDelta(delta trafficDelta) bool {
	if m == nil || delta.App < 0 || delta.App >= appCount {
		return false
	}
	counter := &m.counters[delta.App]
	if delta.V4Up != 0 {
		counter.v4Up.Add(delta.V4Up)
	}
	if delta.V4Down != 0 {
		counter.v4Down.Add(delta.V4Down)
	}
	if delta.V6Up != 0 {
		counter.v6Up.Add(delta.V6Up)
	}
	if delta.V6Down != 0 {
		counter.v6Down.Add(delta.V6Down)
	}
	return true
}

func (m *trafficMonitor) setDirect(profile firewallProfile, active bool) {
	switch profile {
	case mediaFirewall:
		m.directMedia.Store(active)
	case wechatFirewall:
		m.directWechat.Store(active)
	case allFirewall:
		m.directMedia.Store(active)
		m.directWechat.Store(active)
	}
}

func (m *trafficMonitor) reset() {
	for index := range m.counters {
		m.counters[index].clear()
		m.prev[index] = trafficTotals{}
		m.history[index] = nil
	}
}

func exceededSubtract(now, before uint64) uint64 {
	if now < before {
		return 0
	}
	return now - before
}

func trafficTotalsDelta(now, before trafficTotals) trafficTotals {
	return trafficTotals{
		v4Up: exceededSubtract(now.v4Up, before.v4Up), v4Down: exceededSubtract(now.v4Down, before.v4Down),
		v6Up: exceededSubtract(now.v6Up, before.v6Up), v6Down: exceededSubtract(now.v6Down, before.v6Down),
	}
}

// snapshot samples counters and evaluates the address families used during the
// recent window. Call it from the UI thread (and from tests).
func (m *trafficMonitor) snapshot(now time.Time, running, enabled, observed [appCount]bool) []trafficState {
	states := make([]trafficState, 0, appCount)
	for index := 0; index < appCount; index++ {
		totals := m.counters[index].totals()
		delta := trafficTotalsDelta(totals, m.prev[index])
		m.prev[index] = totals
		if delta.v4Up != 0 || delta.v4Down != 0 || delta.v6Up != 0 || delta.v6Down != 0 {
			m.history[index] = append(m.history[index], trafficPoint{
				at: now,
				v4: delta.v4Up + delta.v4Down,
				v6: delta.v6Up + delta.v6Down,
			})
		}
		cutoff := now.Add(-trafficRecentWindow)
		recent := m.history[index][:0]
		for _, point := range m.history[index] {
			if !point.at.Before(cutoff) {
				recent = append(recent, point)
			}
		}
		m.history[index] = recent
		var recentV4, recentV6 uint64
		for _, point := range recent {
			recentV4 += point.v4
			recentV6 += point.v6
		}

		status := trafficIdle
		recentTotal := recentV4 + recentV6
		ipv6Share := 0.0
		if recentTotal != 0 {
			ipv6Share = float64(recentV6) / float64(recentTotal)
		}
		switch {
		case !enabled[index]:
			status = trafficOff
		case !running[index]:
			status = trafficNotRunning
		case !observed[index]:
			status = trafficUnavailable
		case recentTotal != 0 && ipv6Share >= 0.9:
			// Small amounts of IPv4 DNS or telemetry must not turn an otherwise
			// IPv6-only application into a false dual-stack result.
			status = trafficIPv6
		case recentTotal != 0 && ipv6Share <= 0.1:
			status = trafficIPv4
		case recentTotal != 0:
			status = trafficDual
		}

		app := monitoredApplication(index)
		states = append(states, trafficState{
			Key: appKeys[index], Name: app.name, Running: running[index], Status: status,
			IPv4: trafficAmount{Up: totals.v4Up, Down: totals.v4Down},
			IPv6: trafficAmount{Up: totals.v6Up, Down: totals.v6Down},
		})
	}
	return states
}

func monitoredApplication(index int) application {
	switch index {
	case appDouyin:
		return apps[0]
	case appNetease:
		return apps[1]
	case appWeChat:
		return wechatApp
	default:
		return application{}
	}
}

// trafficConn attributes bytes on an upstream connection to one application.
// The address family is the family actually used for the upstream socket.
type trafficConn struct {
	net.Conn
	monitor *trafficMonitor
	app     int
	ipv6    bool
}

func (c *trafficConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.monitor.addProxyBytes(c.app, c.ipv6, 0, uint64(n))
	}
	return n, err
}

func (c *trafficConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.monitor.addProxyBytes(c.app, c.ipv6, uint64(n), 0)
	}
	return n, err
}

func (c *trafficConn) CloseWrite() error {
	if writable, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return writable.CloseWrite()
	}
	return errors.New("connection does not support half-close")
}

// wrapDial counts only connections that succeeded, and infers IPv4 versus IPv6
// from the resolved remote socket rather than from the requested hostname.
func (m *trafficMonitor) wrapDial(app int, dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		ipv6 := false
		if remote, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
			ipv6 = remote.IP.To4() == nil
		}
		return &trafficConn{Conn: conn, monitor: m, app: app, ipv6: ipv6}, nil
	}
}
