package netproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
)

type resolvedKey struct{}

// hopHeaders are the hop-by-hop headers of RFC 9110 section 7.6.1, plus
// the legacy Proxy-Connection.
var hopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func (px *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "cah proxy needs CONNECT or an absolute http URI", http.StatusBadRequest)
		return
	}
	host, port, err := urlTarget(r.URL)
	a, ok := px.admitRequest(w, r, host, port, err)
	if !ok {
		return
	}
	idx := a.idx
	out := r.Clone(context.WithValue(r.Context(), resolvedKey{}, a.addrs))
	out.RequestURI = ""
	out.Host = ""
	removeHopHeaders(out.Header)
	var body *countingReader
	if r.Body != nil && r.Body != http.NoBody {
		body = &countingReader{r: r.Body}
		out.Body = body
	}
	resp, err := px.transport.RoundTrip(out)
	if err != nil {
		px.setReason(idx, "upstream: "+err.Error())
		refuse(w, http.StatusBadGateway, host, port, "upstream request failed")
		return
	}
	defer closeBody(resp.Body)
	removeHopHeaders(resp.Header)
	for k, vs := range resp.Header {
		w.Header()[k] = vs
	}
	w.WriteHeader(resp.StatusCode)
	down, err := io.Copy(w, resp.Body)
	if err != nil {
		px.setReason(idx, "copy response: "+err.Error())
	}
	var up int64
	if body != nil {
		up = body.n.Load()
	}
	px.addBytes(idx, up, down)
}

func closeBody(b io.Closer) {
	// The body has been read or abandoned, a close error cannot change the
	// response the client already got.
	_ = b.Close()
}

func removeHopHeaders(h http.Header) {
	for _, field := range h.Values("Connection") {
		for name := range strings.SplitSeq(field, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopHeaders {
		h.Del(name)
	}
}

// dialResolved is the transport's dialer. It ignores the address the
// transport asks for and dials the addresses admit resolved and checked.
func (px *Proxy) dialResolved(ctx context.Context, _, addr string) (net.Conn, error) {
	addrs, ok := ctx.Value(resolvedKey{}).([]netip.AddrPort)
	if !ok || len(addrs) == 0 {
		return nil, fmt.Errorf("dial %s: no admitted address", addr)
	}
	return dial(ctx, addrs)
}

// countingReader counts request body bytes. The transport may read the body
// on its own goroutine, hence the atomic counter.
type countingReader struct {
	r io.ReadCloser
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (c *countingReader) Close() error { return c.r.Close() }
