package netproxy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

func (px *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := connectTarget(r.Host)
	a, ok := px.admitRequest(w, r, host, port, err)
	if !ok {
		return
	}
	idx := a.idx
	upstream, err := dial(r.Context(), a.addrs)
	if err != nil {
		px.setReason(idx, err.Error())
		refuse(w, http.StatusBadGateway, host, port, "dial failed")
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		px.setReason(idx, "connection cannot be hijacked")
		http.Error(w, "connect unsupported on this connection", http.StatusInternalServerError)
		closeQuietly(upstream)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		px.setReason(idx, "hijack: "+err.Error())
		closeQuietly(upstream)
		return
	}
	if !px.track(client, upstream) {
		closeQuietly(client)
		closeQuietly(upstream)
		return
	}
	defer px.untrack(client, upstream)
	// Clear the header read deadline set by http.Server.
	if err := client.SetDeadline(time.Time{}); err != nil {
		px.setReason(idx, "clear client deadline: "+err.Error())
		return
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		px.setReason(idx, "write connect response: "+err.Error())
		return
	}
	up, down := splice(client, buf.Reader, upstream)
	px.addBytes(idx, up, down)
}

func (px *Proxy) track(conns ...net.Conn) bool {
	px.mu.Lock()
	defer px.mu.Unlock()
	if px.closed {
		return false
	}
	for _, c := range conns {
		px.tunnels[c] = struct{}{}
	}
	return true
}

func (px *Proxy) untrack(conns ...net.Conn) {
	px.mu.Lock()
	defer px.mu.Unlock()
	for _, c := range conns {
		delete(px.tunnels, c)
		closeQuietly(c)
	}
}

func closeQuietly(c net.Conn) {
	// Called on connections that are being abandoned, where a close error
	// carries no information the caller could act on.
	_ = c.Close()
}

// splice copies in both directions until both sides finish or the tunnel
// sees no traffic in either direction for idleTimeout. The client side is
// read through clientBuf, which may hold bytes sent before the 200 reply.
func splice(client net.Conn, clientBuf io.Reader, upstream net.Conn) (up, down int64) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	var wg sync.WaitGroup
	wg.Go(func() { up = pump(upstream, client, clientBuf, &last) })
	down = pump(client, upstream, upstream, &last)
	wg.Wait()
	return up, down
}

// pump copies src to dst. On a clean EOF it half-closes dst so the peer
// sees the end of stream, on any other error it closes both connections so
// the opposite pump ends too.
func pump(dst, src net.Conn, r io.Reader, last *atomic.Int64) int64 {
	buf := make([]byte, 32<<10)
	var total int64
	for {
		if err := src.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
			break
		}
		n, err := r.Read(buf)
		if n > 0 {
			last.Store(time.Now().UnixNano())
			if werr := writeAll(dst, buf[:n]); werr != nil {
				break
			}
			total += int64(n)
		}
		if errors.Is(err, io.EOF) {
			closeWrite(dst)
			return total
		}
		if err != nil && !(isTimeout(err) && time.Since(time.Unix(0, last.Load())) < idleTimeout) {
			break
		}
	}
	closeQuietly(src)
	closeQuietly(dst)
	return total
}

func writeAll(dst net.Conn, b []byte) error {
	if err := dst.SetWriteDeadline(time.Now().Add(idleTimeout)); err != nil {
		return err
	}
	_, err := dst.Write(b)
	return err
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		if cw.CloseWrite() == nil {
			return
		}
	}
	closeQuietly(c)
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}
