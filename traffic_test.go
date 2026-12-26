package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func TestTrafficMonitorClassifiesRecentAddressFamilies(t *testing.T) {
	monitor := newTrafficMonitor()
	now := time.Now()
	running := [appCount]bool{true, true, true}
	enabled := [appCount]bool{true, true, true}
	observed := [appCount]bool{true, true, true}

	states := monitor.snapshot(now, running, enabled, observed)
	if len(states) != appCount || states[appDouyin].Status != trafficIdle {
		t.Fatalf("idle snapshot = %+v", states)
	}

	monitor.addDelta(trafficDelta{App: appDouyin, V6Up: 1000, V6Down: 9000})
	states = monitor.snapshot(now.Add(time.Second), running, enabled, observed)
	douyin := states[appDouyin]
	if douyin.Key != "douyin" || douyin.Status != trafficIPv6 ||
		douyin.IPv6.Up != 1000 || douyin.IPv6.Down != 9000 ||
		douyin.IPv4.Up != 0 || douyin.IPv4.Down != 0 {
		t.Fatalf("IPv6 snapshot = %+v", douyin)
	}

	monitor.addDelta(trafficDelta{App: appDouyin, V4Down: 2048})
	states = monitor.snapshot(now.Add(2*time.Second), running, enabled, observed)
	if got := states[appDouyin].Status; got != trafficDual {
		t.Fatalf("dual-stack status = %q", got)
	}
	if got := states[appDouyin].IPv4.Down; got != 2048 {
		t.Fatalf("IPv4 total = %d", got)
	}

	// The IPv6 sample has aged out of the recent window, while the IPv4 sample
	// is still recent, so the application is now classified as IPv4 only.
	states = monitor.snapshot(now.Add(7*time.Second), running, enabled, observed)
	if got := states[appDouyin].Status; got != trafficIPv4 {
		t.Fatalf("status after IPv6 window expires = %q", got)
	}
	// With no new bytes both families leave the recent window.
	monitor.addDelta(trafficDelta{App: appDouyin, V6Down: 1})
	states = monitor.snapshot(now.Add(8*time.Second), running, enabled, observed)
	if got := states[appDouyin].Status; got != trafficIPv6 {
		t.Fatalf("status after fresh IPv6 bytes = %q", got)
	}
	states = monitor.snapshot(now.Add(14*time.Second), running, enabled, observed)
	if got := states[appDouyin].Status; got != trafficIdle {
		t.Fatalf("status after all traffic ages out = %q", got)
	}
}

func TestTrafficMonitorReportsProtectionState(t *testing.T) {
	monitor := newTrafficMonitor()
	now := time.Now()
	running := [appCount]bool{true, true, true}
	enabled := [appCount]bool{false, true, true}
	observed := [appCount]bool{true, true, false}
	states := monitor.snapshot(now, running, enabled, observed)
	if states[appDouyin].Status != trafficOff {
		t.Errorf("disabled protection status = %q", states[appDouyin].Status)
	}
	if states[appWeChat].Status != trafficUnavailable {
		t.Errorf("missing direct observer status = %q", states[appWeChat].Status)
	}
	running[appNetease] = false
	states = monitor.snapshot(now.Add(time.Second), running, enabled, observed)
	if states[appNetease].Status != trafficNotRunning {
		t.Errorf("stopped application status = %q", states[appNetease].Status)
	}
}

func TestTrafficMonitorIgnoresSmallIPv4ShareForIPv6Status(t *testing.T) {
	monitor := newTrafficMonitor()
	monitor.addDelta(trafficDelta{App: appNetease, V6Down: 9900, V4Down: 100})
	states := monitor.snapshot(time.Now(), [appCount]bool{true, true, true},
		[appCount]bool{true, true, true}, [appCount]bool{true, true, true})
	if states[appNetease].Status != trafficIPv6 {
		t.Fatalf("IPv6-dominant status = %q", states[appNetease].Status)
	}
	if states[appNetease].IPv4.Down != 100 || states[appNetease].IPv6.Down != 9900 {
		t.Fatalf("byte totals were not kept separate: %+v", states[appNetease])
	}
}

func TestTrafficCountersAccumulateWhileProtectionSwitchesAreOff(t *testing.T) {
	monitor := newTrafficMonitor()
	now := time.Now()
	running := [appCount]bool{true, true, true}
	enabled := [appCount]bool{false, false, false}
	observed := [appCount]bool{false, false, false}
	monitor.addDelta(trafficDelta{App: appDouyin, V4Up: 100, V6Down: 200})
	states := monitor.snapshot(now, running, enabled, observed)
	if states[appDouyin].Status != trafficOff {
		t.Fatalf("status with switches off = %q", states[appDouyin].Status)
	}
	if states[appDouyin].IPv4.Up != 100 || states[appDouyin].IPv6.Down != 200 {
		t.Fatalf("traffic with switches off was not accumulated: %+v", states[appDouyin])
	}
	monitor.addDelta(trafficDelta{App: appDouyin, V6Up: 300})
	states = monitor.snapshot(now.Add(time.Second), running, enabled, observed)
	if states[appDouyin].IPv6.Up != 300 || states[appDouyin].IPv6.Down != 200 ||
		states[appDouyin].IPv4.Up != 100 {
		t.Fatalf("traffic stopped accumulating with switches off: %+v", states[appDouyin])
	}
}

func TestTrafficMonitorResetAndNewBytes(t *testing.T) {
	monitor := newTrafficMonitor()
	now := time.Now()
	running := [appCount]bool{true, true, true}
	enabled := [appCount]bool{true, true, true}
	observed := [appCount]bool{true, true, true}
	monitor.addDelta(trafficDelta{App: appWeChat, V4Up: 500, V6Down: 700})
	monitor.snapshot(now, running, enabled, observed)
	monitor.reset()
	states := monitor.snapshot(now.Add(time.Second), running, enabled, observed)
	if states[appWeChat].IPv4.Up != 0 || states[appWeChat].IPv6.Down != 0 || states[appWeChat].Status != trafficIdle {
		t.Fatalf("snapshot after reset = %+v", states[appWeChat])
	}
	monitor.addDelta(trafficDelta{App: appWeChat, V6Up: 12})
	states = monitor.snapshot(now.Add(2*time.Second), running, enabled, observed)
	if states[appWeChat].IPv6.Up != 12 || states[appWeChat].Status != trafficIPv6 {
		t.Fatalf("snapshot after new bytes = %+v", states[appWeChat])
	}
}

func TestTrafficMonitorCountsResolvedUpstreamFamily(t *testing.T) {
	for _, tt := range []struct {
		name      string
		network   string
		bind      string
		wantIPv6  bool
		wantState string
	}{
		{name: "IPv4", network: "tcp4", bind: "127.0.0.1:0", wantState: trafficIPv4},
		{name: "IPv6", network: "tcp6", bind: "[::1]:0", wantIPv6: true, wantState: trafficIPv6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listener, err := net.Listen(tt.network, tt.bind)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				request := make([]byte, 5)
				if _, err := io.ReadFull(conn, request); err != nil {
					return
				}
				_, _ = conn.Write([]byte("ok"))
			}()

			monitor := newTrafficMonitor()
			dial := monitor.wrapDial(appDouyin, (&net.Dialer{}).DialContext)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			conn, err := dial(ctx, "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write([]byte("hello")); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, 2)
			if _, err := io.ReadFull(conn, reply); err != nil {
				t.Fatal(err)
			}
			conn.Close()
			<-serverDone

			states := monitor.snapshot(time.Now(), [appCount]bool{true, true, true},
				[appCount]bool{true, true, true}, [appCount]bool{true, true, true})
			douyin := states[appDouyin]
			if douyin.Status != tt.wantState {
				t.Fatalf("status = %q, want %q (%+v)", douyin.Status, tt.wantState, douyin)
			}
			if tt.wantIPv6 {
				if douyin.IPv6.Up != 5 || douyin.IPv6.Down != 2 || douyin.IPv4.Up != 0 || douyin.IPv4.Down != 0 {
					t.Fatalf("IPv6 traffic = %+v, IPv4 = %+v", douyin.IPv6, douyin.IPv4)
				}
			} else if douyin.IPv4.Up != 5 || douyin.IPv4.Down != 2 || douyin.IPv6.Up != 0 || douyin.IPv6.Down != 0 {
				t.Fatalf("IPv4 traffic = %+v, IPv6 = %+v", douyin.IPv4, douyin.IPv6)
			}
		})
	}
}
