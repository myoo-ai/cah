// Package netproxy is the per-run egress proxy. It is an HTTP/1.1 forward
// proxy for CONNECT tunnels and absolute-URI plain HTTP that admits only
// allowlisted destinations and logs every decision.
package netproxy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	dialTimeout       = 10 * time.Second
	idleTimeout       = 5 * time.Minute
	readHeaderTimeout = 30 * time.Second
)

// Entry records one proxy decision.
type Entry struct {
	Time      time.Time `json:"time"`
	Method    string    `json:"method"` // CONNECT or the HTTP method
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Allowed   bool      `json:"allowed"`
	Reason    string    `json:"reason,omitempty"`
	BytesUp   int64     `json:"bytes_up"`
	BytesDown int64     `json:"bytes_down"`
}

type lookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// Proxy is a running proxy. Its methods are safe for concurrent use.
type Proxy struct {
	rules        ruleSet
	allowPrivate bool
	lookup       lookupFunc
	user, token  string
	port         int
	servers      []*http.Server
	transport    *http.Transport

	wg      sync.WaitGroup
	mu      sync.Mutex
	closed  bool
	entries []Entry
	tunnels map[net.Conn]struct{}
}

// Start listens on 127.0.0.1 at a free port and, when unixSocket is not
// empty, also on that Unix socket with mode 0600. Requests must carry the
// random basic-auth credentials embedded in [Proxy.URL], others get a 407.
func Start(p Policy, unixSocket string) (*Proxy, error) {
	return start(p, unixSocket, func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	})
}

func start(p Policy, unixSocket string, lookup lookupFunc) (*Proxy, error) {
	rules, err := compile(p.Allow)
	if err != nil {
		return nil, fmt.Errorf("compile proxy policy: %w", err)
	}
	px := &Proxy{
		rules:        rules,
		allowPrivate: p.AllowPrivate,
		lookup:       lookup,
		user:         "cah-" + strings.ToLower(rand.Text()[:8]),
		token:        rand.Text(),
		tunnels:      map[net.Conn]struct{}{},
	}
	px.transport = &http.Transport{
		DialContext:           px.dialResolved,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: idleTimeout,
		DisableCompression:    true,
	}
	listeners, err := listen(unixSocket)
	if err != nil {
		return nil, err
	}
	px.port = listeners[0].Addr().(*net.TCPAddr).Port
	for _, l := range listeners {
		srv := &http.Server{
			Handler:           px,
			ReadHeaderTimeout: readHeaderTimeout,
			IdleTimeout:       idleTimeout,
			ErrorLog:          log.New(io.Discard, "", 0),
		}
		px.servers = append(px.servers, srv)
		px.wg.Go(func() {
			// Serve always returns an error, ErrServerClosed after Close,
			// and anything else also means the listener is gone.
			_ = srv.Serve(l)
		})
	}
	return px, nil
}

func listen(unixSocket string) ([]net.Listener, error) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on 127.0.0.1: %w", err)
	}
	if unixSocket == "" {
		return []net.Listener{tcp}, nil
	}
	ul, err := net.Listen("unix", unixSocket)
	if err == nil {
		err = os.Chmod(unixSocket, 0o600)
		if err != nil {
			err = errors.Join(err, ul.Close())
		}
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("listen on %s: %w", unixSocket, err), tcp.Close())
	}
	return []net.Listener{tcp, ul}, nil
}

// Port is the TCP port on 127.0.0.1.
func (px *Proxy) Port() int { return px.port }

// URL is the proxy URL with credentials, for HTTPS_PROXY and the like.
func (px *Proxy) URL() string {
	u := url.URL{
		Scheme: "http",
		User:   url.UserPassword(px.user, px.token),
		Host:   net.JoinHostPort("localhost", strconv.Itoa(px.port)),
	}
	return u.String()
}

// Entries returns a copy of the log in request order. A CONNECT entry gets
// its byte counts when its tunnel closes.
func (px *Proxy) Entries() []Entry {
	px.mu.Lock()
	defer px.mu.Unlock()
	return append([]Entry(nil), px.entries...)
}

// Close stops the listeners, closes open tunnels and waits for running
// requests to end.
func (px *Proxy) Close() error {
	px.mu.Lock()
	if px.closed {
		px.mu.Unlock()
		return nil
	}
	px.closed = true
	conns := make([]net.Conn, 0, len(px.tunnels))
	for c := range px.tunnels {
		conns = append(conns, c)
	}
	px.mu.Unlock()

	var errs []error
	for _, srv := range px.servers {
		if err := srv.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close proxy listener: %w", err))
		}
	}
	for _, c := range conns {
		// The tunnel goroutines may have closed it already, and either
		// way the connection is gone.
		_ = c.Close()
	}
	px.transport.CloseIdleConnections()
	px.wg.Wait()
	return errors.Join(errs...)
}

// enter registers a running request so that Close waits for it. It reports
// false once the proxy is closing.
func (px *Proxy) enter() bool {
	px.mu.Lock()
	defer px.mu.Unlock()
	if px.closed {
		return false
	}
	px.wg.Add(1)
	return true
}

// ServeHTTP answers CONNECT and absolute-URI requests that carry the
// proxy credentials.
func (px *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !px.enter() {
		http.Error(w, "proxy is shutting down", http.StatusServiceUnavailable)
		return
	}
	defer px.wg.Done()
	if !px.authorized(r.Header.Get("Proxy-Authorization")) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="cah"`)
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		px.connect(w, r)
		return
	}
	px.forward(w, r)
}

func (px *Proxy) authorized(header string) bool {
	scheme, encoded, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "basic") {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return false
	}
	want := px.user + ":" + px.token
	return subtle.ConstantTimeCompare(decoded, []byte(want)) == 1
}

type admission struct {
	idx    int // index of the log entry
	addrs  []netip.AddrPort
	status int // HTTP status to refuse with, 0 when the request may proceed
	reason string
}

// admit applies the policy to host:port, resolves allowed names, checks the
// resolved addresses and logs the decision.
func (px *Proxy) admit(ctx context.Context, method, host string, port int) admission {
	var a admission
	if a.reason = px.rules.check(host, port); a.reason != "" {
		a.status = http.StatusForbidden
	} else {
		a.addrs, a.reason, a.status = px.resolve(ctx, host, port)
	}
	e := Entry{
		Time:    time.Now(),
		Method:  method,
		Host:    host,
		Port:    port,
		Allowed: a.status != http.StatusForbidden,
		Reason:  a.reason,
	}
	px.mu.Lock()
	defer px.mu.Unlock()
	px.entries = append(px.entries, e)
	a.idx = len(px.entries) - 1
	return a
}

// admitRequest admits the target of r, which the caller parsed into host
// and port with parseErr. It answers the client itself and reports false
// when the request cannot proceed.
func (px *Proxy) admitRequest(w http.ResponseWriter, r *http.Request, host string, port int, parseErr error) (admission, bool) {
	if parseErr != nil {
		http.Error(w, parseErr.Error(), http.StatusBadRequest)
		return admission{}, false
	}
	a := px.admit(r.Context(), r.Method, host, port)
	if a.status != 0 {
		refuse(w, a.status, host, port, a.reason)
		return a, false
	}
	return a, true
}

func (px *Proxy) resolve(ctx context.Context, host string, port int) ([]netip.AddrPort, string, int) {
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ctx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		ips, err = px.lookup(ctx, host)
		if err != nil {
			return nil, "dns lookup failed: " + err.Error(), http.StatusBadGateway
		}
		if len(ips) == 0 {
			return nil, "dns lookup returned no addresses", http.StatusBadGateway
		}
	}
	if !px.allowPrivate {
		if reason := refusePrivate(ips); reason != "" {
			return nil, reason, http.StatusForbidden
		}
	}
	addrs := make([]netip.AddrPort, len(ips))
	for i, ip := range ips {
		addrs[i] = netip.AddrPortFrom(ip.Unmap(), uint16(port))
	}
	return addrs, "", 0
}

func refusePrivate(ips []netip.Addr) string {
	for _, ip := range ips {
		if !publicAddr(ip) {
			return "resolves to non-public address " + ip.String()
		}
	}
	local, err := localAddrs()
	if err != nil {
		return err.Error()
	}
	for _, ip := range ips {
		if local[ip.Unmap().WithZone("")] {
			return "resolves to this host's address " + ip.String()
		}
	}
	return ""
}

func (px *Proxy) setReason(idx int, reason string) {
	px.mu.Lock()
	defer px.mu.Unlock()
	px.entries[idx].Reason = reason
}

func (px *Proxy) addBytes(idx int, up, down int64) {
	px.mu.Lock()
	defer px.mu.Unlock()
	px.entries[idx].BytesUp += up
	px.entries[idx].BytesDown += down
}

func refuse(w http.ResponseWriter, status int, host string, port int, reason string) {
	msg := fmt.Sprintf("cah proxy refused %s (%s)", net.JoinHostPort(host, strconv.Itoa(port)), reason)
	http.Error(w, msg, status)
}

// dial connects to the first reachable address. The addresses were
// resolved and checked by admit, so no second lookup can change them.
func dial(ctx context.Context, addrs []netip.AddrPort) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	var errs []error
	for _, a := range addrs {
		c, err := d.DialContext(ctx, "tcp", a.String())
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
	}
	return nil, fmt.Errorf("dial %v: %w", addrs, errors.Join(errs...))
}
