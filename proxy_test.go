package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestSystemProxyToggleOnSameRoute(t *testing.T) {
	endpoint := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, label)
		}))
	}
	origin := endpoint("direct")
	defer origin.Close()
	upstream := endpoint("proxy")
	defer upstream.Close()
	p, err := newMediaProxy(0, true, func(string, string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	var enabled atomic.Bool
	p.lookupProxy = func(*http.Request) (*url.URL, error) {
		if enabled.Load() {
			return &url.URL{Host: upstream.Listener.Addr().String()}, nil
		}
		return nil, nil
	}
	p.setPolicy(policyOff)
	route := p.route
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, target := range []*httptest.Server{origin, upstream, origin} {
		enabled.Store(target == upstream)
		want := "direct"
		if target == upstream {
			want = "proxy"
		}
		req, err := http.NewRequestWithContext(ctx, "GET", origin.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := route.transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || string(body) != want {
			t.Fatalf("HTTP got %q, %v, want %s", body, err, want)
		}
		conn, err := route.dial(ctx, "tcp", origin.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		got := conn.RemoteAddr().String()
		conn.Close()
		if got != target.Listener.Addr().String() {
			t.Fatalf("CONNECT reached %s, want %s", got, target.Listener.Addr())
		}
	}
}

func TestToggleClosesOldTunnelAndAllowsIPv4Targets(t *testing.T) {
	ipv4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ipv4.Close()
	go func() {
		for {
			conn, err := ipv4.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()
	proxy, err := newMediaProxy(0, false, func(string, string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	connect := func(want int) (net.Conn, *bufio.Reader) {
		t.Helper()
		conn, err := net.Dial("tcp6", proxy.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ipv4.Addr(), ipv4.Addr())
		reader := bufio.NewReader(conn)
		res, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Fatalf("CONNECT status = %d, want %d", res.StatusCode, want)
		}
		return conn, reader
	}
	open, in := connect(http.StatusOK)
	fmt.Fprint(open, "ping")
	ping := make([]byte, 4)
	if _, err := io.ReadFull(in, ping); err != nil || string(ping) != "ping" {
		t.Fatalf("IPv4 tunnel did not relay before enabling: %q, %v", ping, err)
	}
	proxy.setProtected(true)
	open.SetDeadline(time.Now().Add(time.Second))
	if _, err := in.ReadByte(); err != io.EOF {
		t.Fatalf("old tunnel was not closed after enabling: %v", err)
	}
	connect(http.StatusOK)
	proxy.setProtected(false)
	connect(http.StatusOK)
}

func TestIPv4ProxyTransfersRequestAndResponseWithoutLimit(t *testing.T) {
	const size = 33 << 20
	payload := bytes.Repeat([]byte("a"), size)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != size {
			t.Errorf("received %d bytes: %v", n, err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Errorf("response transfer failed: %v", err)
		}
	}))
	defer origin.Close()
	proxy, err := newMediaProxy(0, true, func(string, string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	proxyURL := &url.URL{Scheme: "http", Host: proxy.listener.Addr().String()}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   10 * time.Second,
	}
	defer client.CloseIdleConnections()
	resp, err := client.Post(origin.URL+"/file", "application/octet-stream", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n != size || resp.StatusCode != http.StatusOK {
		t.Fatalf("response: HTTP %d, %d bytes: %v", resp.StatusCode, n, err)
	}
}

func TestNormalConnectUsesSystemProxy(t *testing.T) {
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	got := make(chan string, 1)
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		got <- req.Method + " " + req.Host
		fmt.Fprint(conn, "HTTP/1.1 200 Connection Established\r\n\r\nfirst")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := dialNormal(ctx, "media.example:443", func(req *http.Request) (*url.URL, error) {
		return &url.URL{Scheme: "http", Host: upstream.Addr().String()}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if request := <-got; request != "CONNECT media.example:443" {
		t.Fatal(request)
	}
	first := make([]byte, 5)
	if _, err := io.ReadFull(conn, first); err != nil || string(first) != "first" {
		t.Fatalf("buffered tunnel payload = %q, %v", first, err)
	}
}
