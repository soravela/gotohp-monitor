package transfer

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// throttleProxy is a loopback HTTP/HTTPS CONNECT proxy that applies a shared
// RateLimiter to outbound (upload) traffic and optionally chains to an upstream proxy.
type throttleProxy struct {
	ln       net.Listener
	upstream string
	lim      *RateLimiter
	meter    atomic.Pointer[speedMeter]
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func (p *throttleProxy) SetMeter(m *speedMeter) {
	if p != nil {
		p.meter.Store(m)
	}
}

func (p *throttleProxy) currentMeter() *speedMeter {
	if p == nil {
		return nil
	}
	return p.meter.Load()
}

func startThrottleProxy(upstreamProxy string, lim *RateLimiter) (*throttleProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	tp := &throttleProxy{
		ln:       ln,
		upstream: strings.TrimSpace(upstreamProxy),
		lim:      lim,
		ctx:      ctx,
		cancel:   cancel,
	}
	tp.wg.Add(1)
	go tp.acceptLoop()
	return tp, nil
}

func (p *throttleProxy) URL() string {
	if p == nil || p.ln == nil {
		return ""
	}
	return "http://" + p.ln.Addr().String()
}

func (p *throttleProxy) Close() error {
	if p == nil {
		return nil
	}
	p.cancel()
	var err error
	if p.ln != nil {
		err = p.ln.Close()
	}
	p.wg.Wait()
	return err
}

func (p *throttleProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			p.serveConn(c)
		}(conn)
	}
}

func (p *throttleProxy) serveConn(client net.Conn) {
	defer client.Close()
	br := bufio.NewReader(client)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if strings.EqualFold(req.Method, http.MethodConnect) {
		p.handleConnect(client, br, req.Host)
		return
	}
	p.handleHTTP(client, req)
}

func (p *throttleProxy) handleConnect(client net.Conn, br *bufio.Reader, target string) {
	upstreamConn, err := dialViaUpstream(p.ctx, p.upstream, target)
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upstreamConn.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	relayCtx, cancelRelay := context.WithCancel(p.ctx)
	defer cancelRelay()

	var wg sync.WaitGroup
	wg.Add(2)
	// Client -> Target (outbound upload bytes): throttled by RateLimiter.
	go func() {
		defer wg.Done()
		defer cancelRelay()
		if tcp, ok := upstreamConn.(*net.TCPConn); ok {
			defer func() { _ = tcp.CloseWrite() }()
		}
		_, _ = throttledCopyWithMeter(relayCtx, upstreamConn, br, p.lim, p.currentMeter())
	}()
	// Target -> Client (API responses): unthrottled.
	go func() {
		defer wg.Done()
		defer cancelRelay()
		if tcp, ok := client.(*net.TCPConn); ok {
			defer func() { _ = tcp.CloseWrite() }()
		}
		_, _ = io.Copy(client, upstreamConn)
	}()
	// Close both sockets if proxy shuts down while relays are blocked.
	done := make(chan struct{})
	go func() {
		select {
		case <-relayCtx.Done():
			_ = upstreamConn.Close()
			_ = client.Close()
		case <-done:
		}
	}()
	wg.Wait()
	close(done)
}

type throttledReadCloser struct {
	ctx   context.Context
	rc    io.ReadCloser
	lim   *RateLimiter
	meter *speedMeter
}

func (t *throttledReadCloser) Read(b []byte) (int, error) {
	n, err := t.rc.Read(b)
	if n > 0 {
		if werr := t.lim.WaitN(t.ctx, n); werr != nil {
			return n, werr
		}
		if t.meter != nil {
			t.meter.Add(int64(n))
		}
	}
	return n, err
}

func (t *throttledReadCloser) Close() error { return t.rc.Close() }

func (p *throttleProxy) handleHTTP(client net.Conn, req *http.Request) {
	tr := &http.Transport{}
	if p.upstream != "" {
		if u, err := url.Parse(p.upstream); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	defer tr.CloseIdleConnections()

	outReq := req.Clone(p.ctx)
	outReq.RequestURI = ""
	if outReq.URL.Scheme == "" {
		outReq.URL.Scheme = "http"
	}
	if outReq.URL.Host == "" {
		outReq.URL.Host = req.Host
	}
	if req.Body != nil {
		outReq.Body = &throttledReadCloser{ctx: p.ctx, rc: req.Body, lim: p.lim, meter: p.currentMeter()}
	}
	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer resp.Body.Close()
	_ = resp.Write(client)
}

func dialViaUpstream(ctx context.Context, upstreamProxy, target string) (net.Conn, error) {
	if upstreamProxy == "" {
		return (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, "tcp", target)
	}
	u, err := url.Parse(upstreamProxy)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		host := u.Host
		if !strings.Contains(host, ":") {
			if u.Scheme == "https" {
				host += ":443"
			} else {
				host += ":80"
			}
		}
		var conn net.Conn
		if u.Scheme == "https" {
			conn, err = (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 30 * time.Second}}).DialContext(ctx, "tcp", host)
		} else {
			conn, err = (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, "tcp", host)
		}
		if err != nil {
			return nil, err
		}
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		var sb strings.Builder
		fmt.Fprintf(&sb, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
		if u.User != nil {
			pw, _ := u.User.Password()
			cred := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pw))
			fmt.Fprintf(&sb, "Proxy-Authorization: Basic %s\r\n", cred)
		}
		sb.WriteString("\r\n")
		if _, err := io.WriteString(conn, sb.String()); err != nil {
			_ = conn.Close()
			return nil, err
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			_ = conn.Close()
			return nil, fmt.Errorf("upstream proxy HTTP %d", resp.StatusCode)
		}
		_ = conn.SetDeadline(time.Time{})
		if br.Buffered() > 0 {
			return &bufferedConn{Conn: conn, r: br}, nil
		}
		return conn, nil

	case "socks5", "socks5h":
		return dialSOCKS5(ctx, u, target)

	default:
		return nil, fmt.Errorf("unsupported upstream proxy scheme: %s", u.Scheme)
	}
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

func dialSOCKS5(ctx context.Context, u *url.URL, target string) (net.Conn, error) {
	proxyAddr := u.Host
	if !strings.Contains(proxyAddr, ":") {
		proxyAddr += ":1080"
	}
	conn, err := (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	cleanup := func(e error) (net.Conn, error) {
		_ = conn.Close()
		return nil, e
	}

	hasAuth := u.User != nil
	if hasAuth {
		_, err = conn.Write([]byte{0x05, 0x02, 0x00, 0x02})
	} else {
		_, err = conn.Write([]byte{0x05, 0x01, 0x00})
	}
	if err != nil {
		return cleanup(err)
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return cleanup(err)
	}
	if methodResp[0] != 0x05 {
		return cleanup(errors.New("invalid SOCKS5 version"))
	}
	switch methodResp[1] {
	case 0x00:
	case 0x02:
		if u.User == nil {
			return cleanup(errors.New("SOCKS5 proxy requires credentials"))
		}
		user := u.User.Username()
		pass, _ := u.User.Password()
		if len(user) > 255 || len(pass) > 255 {
			return cleanup(errors.New("SOCKS5 credentials too long"))
		}
		buf := make([]byte, 0, 3+len(user)+len(pass))
		buf = append(buf, 0x01, byte(len(user)))
		buf = append(buf, user...)
		buf = append(buf, byte(len(pass)))
		buf = append(buf, pass...)
		if _, err := conn.Write(buf); err != nil {
			return cleanup(err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return cleanup(err)
		}
		if authResp[1] != 0x00 {
			return cleanup(errors.New("SOCKS5 authentication failed"))
		}
	default:
		return cleanup(errors.New("SOCKS5 no acceptable auth method"))
	}

	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return cleanup(err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil || port <= 0 || port > 65535 {
		return cleanup(fmt.Errorf("invalid target port: %s", portStr))
	}
	if len(host) > 255 {
		return cleanup(errors.New("SOCKS5 target hostname too long"))
	}
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port&0xff))
	if _, err := conn.Write(req); err != nil {
		return cleanup(err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return cleanup(err)
	}
	if hdr[1] != 0x00 {
		return cleanup(fmt.Errorf("SOCKS5 connect failed: code %d", hdr[1]))
	}
	var addrLen int
	switch hdr[3] {
	case 0x01:
		addrLen = 4
	case 0x04:
		addrLen = 16
	case 0x03:
		var ln [1]byte
		if _, err := io.ReadFull(conn, ln[:]); err != nil {
			return cleanup(err)
		}
		addrLen = int(ln[0])
	default:
		return cleanup(errors.New("SOCKS5 unknown address type"))
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		return cleanup(err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}
