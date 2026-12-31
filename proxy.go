package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/mattn/go-ieproxy"
)

func startProxy() (*net.TCPListener, *http.Server, error) {
	proxy, err := newMediaProxy(0, true, report)
	if err != nil {
		return nil, nil, err
	}
	return proxy.listener, proxy.server, nil
}

type mediaProxy struct {
	listener    *net.TCPListener
	server      *http.Server
	protect     *mediaProtection
	lookupProxy func(*http.Request) (*url.URL, error)
	mu          sync.Mutex
	route       *proxyRoute
	traffic     *trafficMonitor
	trafficApp  int
}

type proxyRoute struct {
	context   context.Context
	cancel    context.CancelFunc
	transport *http.Transport
	forward   *httputil.ReverseProxy
	dial      func(context.Context, string, string) (net.Conn, error)
}

func newMediaProxy(port int, protected bool, log func(string, string)) (*mediaProxy, error) {
	listener, err := net.ListenTCP("tcp6", &net.TCPAddr{IP: net.IPv6loopback, Port: port})
	if err != nil {
		return nil, err
	}
	proxy := &mediaProxy{listener: listener, protect: newMediaProtection(log), lookupProxy: currentSystemProxy}
	proxy.setProtected(protected)
	proxy.server = &http.Server{
		ReadHeaderTimeout: 8 * time.Second,
		IdleTimeout:       45 * time.Second,
		Handler:           http.HandlerFunc(proxy.serveHTTP),
	}
	go proxy.server.Serve(listener)
	return proxy, nil
}

func (p *mediaProxy) setProtected(protected bool) {
	policy := policyOff
	if protected {
		policy = policyMixed
	}
	p.setPolicy(policy)
}

// go-ieproxy stores its Windows configuration globally. Serialize refresh and
// snapshot across all applications, but run PAC lookups outside the lock.
var systemProxyMu sync.Mutex

func currentSystemProxy(req *http.Request) (*url.URL, error) {
	systemProxyMu.Lock()
	ieproxy.ReloadConf()
	resolve := ieproxy.GetProxyFunc()
	systemProxyMu.Unlock()
	return resolve(req)
}

// setPolicy rebuilds the route so existing tunnels are closed and new
// connections follow the application's current IPv4/IPv6 permissions.
func (p *mediaProxy) setPolicy(policy appPolicy) {
	route := &proxyRoute{}
	route.context, route.cancel = context.WithCancel(context.Background())
	route.transport = &http.Transport{IdleConnTimeout: 45 * time.Second, ResponseHeaderTimeout: 20 * time.Second}
	if policy != policyOff {
		route.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
			// HTTP transports may keep dialing after a request ends. A policy
			// change must also stop these dials before they can fall back.
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(route.context, cancel)
			defer stop()
			if err := route.context.Err(); err != nil {
				return nil, err
			}
			return p.protect.connectWithPolicy(ctx, address, policy)
		}
	} else {
		// Resolve through Windows' current proxy configuration. This also
		// honors the bypass list when the machine uses a manual proxy.
		systemProxy := func(req *http.Request) (*url.URL, error) {
			upstream, err := p.lookupProxy(req)
			if upstream != nil && upstream.Scheme == "" {
				parsed := *upstream
				parsed.Scheme = "http"
				upstream = &parsed
			}
			if upstream != nil && upstream.Port() == strconv.Itoa(p.listener.Addr().(*net.TCPAddr).Port) &&
				(upstream.Hostname() == "::1" || upstream.Hostname() == "localhost" || upstream.Hostname() == "127.0.0.1") {
				return nil, errors.New("Windows proxy points back to this application")
			}
			return upstream, err
		}
		route.transport.Proxy = systemProxy
		route.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialNormal(ctx, address, systemProxy)
		}
		if p.traffic != nil {
			// Plain HTTP forwarded through the system proxy does not use
			// route.dial, so count its transport socket as well.
			dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
			route.transport.DialContext = p.traffic.wrapDial(p.trafficApp, dialer.DialContext)
		}
	}
	if p.traffic != nil {
		route.dial = p.traffic.wrapDial(p.trafficApp, route.dial)
	}
	if policy != policyOff {
		route.transport.DialContext = route.dial
	}
	route.forward = &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {}, Transport: route.transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "Upstream request failed", http.StatusBadGateway)
		},
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.route != nil {
		p.route.cancel()
		p.route.transport.CloseIdleConnections()
	}
	p.route = route
}

// setTrafficMonitor attributes bytes on the proxy's upstream connections to one
// application. Counting is independent of the application's protection
// switches; the wrapped socket reports the family actually used for that hop.
func (p *mediaProxy) setTrafficMonitor(monitor *trafficMonitor, app int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.traffic = monitor
	p.trafficApp = app
}

func (p *mediaProxy) close() {
	p.mu.Lock()
	p.route.cancel()
	p.route.transport.CloseIdleConnections()
	p.mu.Unlock()
	p.server.Close()
}

func (p *mediaProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	route := p.route
	p.mu.Unlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(route.context, cancel)
	defer stop()
	if route.context.Err() != nil {
		http.Error(w, "Network mode changed", http.StatusServiceUnavailable)
		return
	}
	r = r.WithContext(ctx)
	if r.Method == http.MethodConnect {
		tunnel(w, r, route.dial)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" || r.URL.User != nil {
		http.Error(w, "Expected an HTTP proxy request", http.StatusBadRequest)
		return
	}
	route.forward.ServeHTTP(w, r)
}

func tunnel(w http.ResponseWriter, r *http.Request, dial func(context.Context, string, string) (net.Conn, error)) {
	upstream, err := dial(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, "Upstream connection failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	stop := context.AfterFunc(r.Context(), func() {
		client.Close()
		upstream.Close()
	})
	defer stop()
	client.SetWriteDeadline(time.Now().Add(8 * time.Second))
	if _, err := buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := buffer.Flush(); err != nil {
		return
	}
	client.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(upstream, buffer.Reader)
		if writable, ok := upstream.(interface{ CloseWrite() error }); ok {
			writable.CloseWrite()
		}
	}()
	io.Copy(client, upstream)
	client.Close()
	upstream.Close()
	<-done
}

func dialNormal(ctx context.Context, address string, proxy func(*http.Request) (*url.URL, error)) (net.Conn, error) {
	if _, _, err := net.SplitHostPort(address); err != nil {
		return nil, err
	}
	req := (&http.Request{Method: http.MethodConnect, Host: address,
		URL: &url.URL{Scheme: "https", Host: address}, Header: make(http.Header)}).WithContext(ctx)
	upstream, err := proxy(req)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	if upstream == nil {
		return dialer.DialContext(ctx, "tcp", address)
	}
	if upstream.Scheme != "http" {
		return nil, fmt.Errorf("unsupported Windows proxy scheme: %s", upstream.Scheme)
	}
	port := upstream.Port()
	if port == "" {
		port = "80"
	}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(upstream.Hostname(), port))
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(8 * time.Second))
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if upstream.User != nil {
		password, _ := upstream.User.Password()
		req.SetBasicAuth(upstream.User.Username(), password)
		req.Header.Set("Proxy-Authorization", req.Header.Get("Authorization"))
		req.Header.Del("Authorization")
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("Windows proxy returned %s", res.Status)
	}
	conn.SetDeadline(time.Time{})
	return &bufferedTunnel{TCPConn: conn.(*net.TCPConn), reader: reader}, nil
}

type bufferedTunnel struct {
	*net.TCPConn
	reader *bufio.Reader
}

func (t *bufferedTunnel) Read(p []byte) (int, error) {
	return t.reader.Read(p)
}

var reports = struct {
	sync.Mutex
	seen map[string]time.Time
}{seen: make(map[string]time.Time)}

func report(host, detail string) {
	reports.Lock()
	defer reports.Unlock()
	now := time.Now()
	key := host + " " + detail
	if now.Sub(reports.seen[key]) < time.Minute {
		return
	}
	for entry, last := range reports.seen {
		if now.Sub(last) >= time.Minute {
			delete(reports.seen, entry)
		}
	}
	reports.seen[key] = now
	fmt.Printf("\n[%s] %s  %s\n", now.Format("15:04:05"), detail, host)
}
