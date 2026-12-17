package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestIPv6CandidatesPreferRecentAddressFromCurrentDNS(t *testing.T) {
	var selector ipv6Selector
	key := "media.example:443"
	first := netip.MustParseAddr("2001:db8::1")
	second := netip.MustParseAddr("2001:db8::2")
	third := netip.MustParseAddr("2001:db8::3")
	now := time.Now()
	selector.remember(key, second, now)

	answers := []netip.Addr{
		netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("::ffff:192.0.2.1"),
		netip.MustParseAddr("fe80::1"), netip.MustParseAddr("2001:db8::4%1"), first, second, first, third,
	}
	linkLocal := netip.MustParseAddr("fe80::1")
	scoped := netip.MustParseAddr("2001:db8::4%1")
	if got := selector.candidates(key, answers, now); !slices.Equal(got, []netip.Addr{second, linkLocal, scoped, first, third}) {
		t.Fatalf("recent candidate order = %v", got)
	}
	if got := selector.candidates(key, []netip.Addr{first, third}, now); !slices.Equal(got, []netip.Addr{first, third}) {
		t.Fatalf("candidate missing from current DNS was reused: %v", got)
	}
	if got := selector.candidates(key, answers, now.Add(ipv6RecentTTL)); !slices.Equal(got, []netip.Addr{linkLocal, scoped, first, second, third}) {
		t.Fatalf("expired candidate was preferred: %v", got)
	}
}

func TestIPv6RaceStartsAlternativeAndClosesLosingConnection(t *testing.T) {
	slow := netip.MustParseAddr("2001:db8::1")
	fast := netip.MustParseAddr("2001:db8::2")
	started := make(chan struct{})
	slowConn, slowPeer := net.Pipe()
	defer slowConn.Close()
	defer slowPeer.Close()
	fastConn, fastPeer := net.Pipe()
	defer fastConn.Close()
	defer fastPeer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := slowPeer.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	conn, winner, err := connectIPv6Candidates(ctx, []netip.Addr{slow, fast}, "443", func(attempt context.Context, network, address string) (net.Conn, error) {
		if network != "tcp6" {
			t.Errorf("dial used %s", network)
		}
		if address == "[2001:db8::1]:443" {
			close(started)
			<-attempt.Done()
			// Simulate a socket completing just as the dial was canceled.
			return slowConn, nil
		}
		select {
		case <-started:
			return fastConn, nil
		case <-attempt.Done():
			return nil, attempt.Err()
		}
	})
	if err != nil || winner != fast || conn != fastConn {
		t.Fatalf("winner = %v, err = %v", winner, err)
	}
	t.Logf("second candidate connected after %v", time.Since(begin).Round(time.Millisecond))
	if _, err := slowPeer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("losing connection was left open: %v", err)
	}
}
