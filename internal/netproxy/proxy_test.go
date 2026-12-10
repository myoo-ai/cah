package netproxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newProxy(t *testing.T, p Policy, socket string, lookup lookupFunc) *Proxy {
	t.Helper()
	if lookup == nil {
		lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
			return nil, fmt.Errorf("lookup %s: no resolver in this test", host)
		}
	}
	px, err := start(p, socket, lookup)
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	t.Cleanup(func() {
		if err := px.Close(); err != nil {
			t.Errorf("close proxy: %v", err)
		}
	})
	return px
}

func resolveTo(ips ...string) lookupFunc {
	return func(context.Context, string) ([]netip.Addr, error) {
		addrs := make([]netip.Addr, len(ips))
		for i, ip := range ips {
			addrs[i] = netip.MustParseAddr(ip)
		}
		return addrs, nil
	}
}

func proxyClient(t *testing.T, px *Proxy, base *http.Transport) *http.Client {
	t.Helper()
	u, err := url.Parse(px.URL())
	if err != nil {
		t.Fatalf("parse proxy url %q: %v", px.URL(), err)
	}
	tr := base.Clone()
	tr.Proxy = http.ProxyURL(u)
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func authLine(px *Proxy) string {
	u, err := url.Parse(px.URL())
	if err != nil {
		panic(err)
	}
	pass, _ := u.User.Password()
	creds := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pass))
	return "Proxy-Authorization: Basic " + creds + "\r\n"
}

// rawConnect sends a CONNECT for target over conn and returns the reply
// and the reader positioned after its header.
func rawConnect(t *testing.T, conn net.Conn, target, auth string) (*http.Response, *bufio.Reader) {
	t.Helper()
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", target, target, auth); err != nil {
		t.Fatalf("write CONNECT %s: %v", target, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT %s reply: %v", target, err)
	}
	return resp, br
}

func dialProxy(t *testing.T, px *Proxy) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(px.Port())))
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func echoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return l.Addr().String()
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func TestConnectTLSEndToEnd(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello over tls")
	}))
	t.Cleanup(srv.Close)
	target := srv.Listener.Addr().String()
	px := newProxy(t, Policy{Allow: []string{target}, AllowPrivate: true}, "", nil)

	client := proxyClient(t, px, srv.Client().Transport.(*http.Transport))
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET %s through proxy: %v", srv.URL, err)
	}
	if body := readBody(t, resp); body != "hello over tls" {
		t.Errorf("body = %q, want %q", body, "hello over tls")
	}
	client.CloseIdleConnections()
	if err := px.Close(); err != nil {
		t.Fatalf("close proxy: %v", err)
	}
	entries := px.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %+v, want 1", entries)
	}
	e := entries[0]
	host, port, _ := connectTarget(target)
	if e.Method != http.MethodConnect || e.Host != host || e.Port != port || !e.Allowed {
		t.Errorf("entry = %+v, want allowed CONNECT to %s", e, target)
	}
	if e.BytesUp == 0 || e.BytesDown == 0 {
		t.Errorf("entry bytes up %d down %d, want both > 0", e.BytesUp, e.BytesDown)
	}
}

func TestDeniedHostLogged(t *testing.T) {
	var lookupCalled atomic.Bool
	px := newProxy(t, Policy{Allow: []string{"api.anthropic.com"}}, "", func(context.Context, string) ([]netip.Addr, error) {
		lookupCalled.Store(true)
		return nil, errors.New("lookup must not run for a denied host")
	})

	resp, _ := rawConnect(t, dialProxy(t, px), "blocked.test:443", authLine(px))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("CONNECT status = %d, want 403", resp.StatusCode)
	}
	if body := readBody(t, resp); !strings.Contains(body, "blocked.test") {
		t.Errorf("CONNECT body = %q, want it to name the host", body)
	}

	client := proxyClient(t, px, http.DefaultTransport.(*http.Transport))
	resp, err := client.Get("http://other.test/x")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("GET status = %d, want 403", resp.StatusCode)
	}
	if body := readBody(t, resp); !strings.Contains(body, "other.test") {
		t.Errorf("GET body = %q, want it to name the host", body)
	}

	if lookupCalled.Load() {
		t.Error("lookup ran for a denied host")
	}
	entries := px.Entries()
	want := []Entry{
		{Method: http.MethodConnect, Host: "blocked.test", Port: 443, Reason: "host not in allowlist"},
		{Method: http.MethodGet, Host: "other.test", Port: 80, Reason: "host not in allowlist"},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %d", entries, len(want))
	}
	for i, e := range entries {
		e.Time = time.Time{}
		if e != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, e, want[i])
		}
	}
}

func TestProxyAuthRequired(t *testing.T) {
	px := newProxy(t, Policy{Allow: []string{"api.anthropic.com"}}, "", nil)
	for _, auth := range []string{"", "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("cah:wrong")) + "\r\n"} {
		resp, _ := rawConnect(t, dialProxy(t, px), "api.anthropic.com:443", auth)
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Errorf("CONNECT with auth %q status = %d, want 407", auth, resp.StatusCode)
		}
		if got := resp.Header.Get("Proxy-Authenticate"); !strings.HasPrefix(got, "Basic") {
			t.Errorf("Proxy-Authenticate = %q, want Basic", got)
		}
	}
	if entries := px.Entries(); len(entries) != 0 {
		t.Errorf("entries = %+v, want none for unauthenticated requests", entries)
	}
}

func TestWildcardAndPortRules(t *testing.T) {
	type seen struct {
		host   string
		header http.Header
	}
	got := make(chan seen, 10)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Host, r.Header.Clone()}
		w.Header().Set("Connection", "X-Hop")
		w.Header().Set("X-Hop", "1")
		_, _ = io.WriteString(w, "fixture")
	}))
	t.Cleanup(backend.Close)
	_, port, _ := net.SplitHostPort(backend.Listener.Addr().String())
	px := newProxy(t, Policy{Allow: []string{"*.fixture.test:" + port}, AllowPrivate: true}, "", resolveTo("127.0.0.1"))
	client := proxyClient(t, px, http.DefaultTransport.(*http.Transport))

	tests := []struct {
		url    string
		status int
	}{
		{"http://a.fixture.test:" + port + "/ok", http.StatusOK},
		{"http://A.b.Fixture.test:" + port + "/ok", http.StatusOK},
		{"http://fixture.test:" + port + "/", http.StatusForbidden},
		{"http://a.fixture.test/", http.StatusForbidden},
		{"http://a.fixture.test:1/", http.StatusForbidden},
	}
	for _, tt := range tests {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", tt.url, err)
		}
		req.Header.Set("Connection", "X-Secret")
		req.Header.Set("X-Secret", "1")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", tt.url, err)
		}
		body := readBody(t, resp)
		if resp.StatusCode != tt.status {
			t.Errorf("GET %s status = %d, want %d (body %q)", tt.url, resp.StatusCode, tt.status, body)
		}
		if tt.status != http.StatusOK {
			continue
		}
		if resp.Header.Get("X-Hop") != "" {
			t.Errorf("GET %s response kept hop-by-hop header X-Hop", tt.url)
		}
		s := <-got
		if s.header.Get("X-Secret") != "" || s.header.Get("Proxy-Authorization") != "" {
			t.Errorf("GET %s backend saw hop-by-hop headers %v", tt.url, s.header)
		}
		if want, _ := url.Parse(tt.url); s.host != want.Host {
			t.Errorf("GET %s backend Host = %q, want %q", tt.url, s.host, want.Host)
		}
	}
}

func TestIPLiteralRefused(t *testing.T) {
	addr := echoServer(t)
	_, port, _ := net.SplitHostPort(addr)
	px := newProxy(t, Policy{Allow: []string{"localhost:" + port}, AllowPrivate: true}, "", resolveTo("127.0.0.1"))
	resp, _ := rawConnect(t, dialProxy(t, px), addr, authLine(px))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("CONNECT %s status = %d, want 403", addr, resp.StatusCode)
	}
	if e := px.Entries()[0]; e.Allowed || e.Reason != "ip literal not in allowlist" {
		t.Errorf("entry = %+v, want ip literal refusal", e)
	}
}

func TestPrivateRefused(t *testing.T) {
	addr := echoServer(t)
	_, port, _ := net.SplitHostPort(addr)
	tests := []struct {
		name   string
		target string
		lookup lookupFunc
	}{
		{"loopback literal", addr, nil},
		{"private name", "internal.test:" + port, resolveTo("10.0.0.5")},
		{"metadata name", "meta.test:" + port, resolveTo("169.254.169.254")},
		{"any private address", "mixed.test:" + port, resolveTo("1.1.1.1", "127.0.0.1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			px := newProxy(t, Policy{Allow: []string{tt.target}}, "", tt.lookup)
			resp, _ := rawConnect(t, dialProxy(t, px), tt.target, authLine(px))
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("CONNECT %s status = %d, want 403", tt.target, resp.StatusCode)
			}
			e := px.Entries()[0]
			if e.Allowed || !strings.Contains(e.Reason, "non-public address") {
				t.Errorf("entry = %+v, want non-public refusal", e)
			}
		})
	}
}

func echoThrough(t *testing.T, conn net.Conn, br *bufio.Reader, msg string) {
	t.Helper()
	if _, err := io.WriteString(conn, msg); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(buf) != msg {
		t.Errorf("echo = %q, want %q", buf, msg)
	}
}

func TestUnixSocketListener(t *testing.T) {
	dir, err := os.MkdirTemp("", "np")
	if err != nil {
		t.Fatalf("make temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "proxy.sock")
	addr := echoServer(t)
	px := newProxy(t, Policy{Allow: []string{addr}, AllowPrivate: true}, socket, nil)

	info, err := os.Stat(socket)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket mode = %o, want 600", perm)
	}
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial %s: %v", socket, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	resp, br := rawConnect(t, conn, addr, authLine(px))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT over unix socket status = %d, want 200", resp.StatusCode)
	}
	echoThrough(t, conn, br, "ping over unix")
}

func TestCloseEndsTunnels(t *testing.T) {
	addr := echoServer(t)
	px, err := start(Policy{Allow: []string{addr}, AllowPrivate: true}, "", nil)
	if err != nil {
		t.Fatalf("start proxy: %v", err)
	}
	conn := dialProxy(t, px)
	resp, br := rawConnect(t, conn, addr, authLine(px))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}
	echoThrough(t, conn, br, "before close")

	done := make(chan error, 1)
	go func() { done <- px.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("close proxy: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return with an open tunnel")
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := br.ReadByte(); isTimeout(err) || err == nil {
		t.Errorf("read after Close = %v, want the tunnel closed", err)
	}
	if e := px.Entries()[0]; e.BytesUp != int64(len("before close")) || e.BytesDown != e.BytesUp {
		t.Errorf("entry bytes up %d down %d, want %d each", e.BytesUp, e.BytesDown, len("before close"))
	}
}

func TestURL(t *testing.T) {
	px := newProxy(t, Policy{}, "", nil)
	u, err := url.Parse(px.URL())
	if err != nil {
		t.Fatalf("parse %q: %v", px.URL(), err)
	}
	pass, ok := u.User.Password()
	if u.Scheme != "http" || u.Hostname() != "localhost" || u.Port() != strconv.Itoa(px.Port()) || !ok || len(pass) < 20 {
		t.Errorf("URL() = %q, want http://<user>:<token>@localhost:%d", px.URL(), px.Port())
	}
}
