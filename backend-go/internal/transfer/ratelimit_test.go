package transfer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRateLimiterHotReloadAndCancel(t *testing.T) {
	lim := NewRateLimiter(256 * 1024) // 256 KiB/s (burst 256 KiB, tokens initially 128 KiB)
	ctx := context.Background()

	// Consuming first 64 KiB fits in initial tokens immediately.
	start := time.Now()
	if err := lim.WaitN(ctx, 64*1024); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("initial burst wait too long: %v", time.Since(start))
	}

	// Next 256 KiB requires waiting, but switching rate to 0 (unlimited) after 40ms must wake WaitN immediately.
	lim.SetRateBytesPerSec(32 * 1024)
	go func() {
		time.Sleep(40 * time.Millisecond)
		lim.SetRateMB(0)
	}()
	start = time.Now()
	if err := lim.WaitN(ctx, 512*1024); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("hot reload to unlimited did not wake WaitN promptly: %v", elapsed)
	}

	// Context cancellation aborts WaitN immediately.
	lim.SetRateBytesPerSec(1024)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := lim.WaitN(cctx, 1<<20); err == nil {
		t.Fatal("expected context deadline error")
	}
}

func TestThrottleProxyDirectAndUpstreamChain(t *testing.T) {
	// Echo TCP target server simulating Google upload endpoint.
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer targetLn.Close()
	go func() {
		for {
			c, err := targetLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// Start direct throttleProxy (rate = 512 KiB/s).
	lim := NewRateLimiter(512 * 1024)
	tp, err := startThrottleProxy("", lim)
	if err != nil {
		t.Fatal(err)
	}
	defer tp.Close()

	// Exercise CONNECT tunnel via net.Dial.
	proxyAddr := strings.TrimPrefix(tp.URL(), "http://")
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = io.WriteString(conn, "CONNECT "+targetLn.Addr().String()+" HTTP/1.1\r\nHost: "+targetLn.Addr().String()+"\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d", resp.StatusCode)
	}

	// Send payload through tunnel while hot-switching to unlimited mid-stream.
	payload := bytes.Repeat([]byte("A"), 128*1024)
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	lim.SetRateMB(0)
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("echo mismatch over direct throttleProxy")
	}
	_ = conn.Close()

	// Exercise HTTP upstream proxy chaining with Basic auth.
	var sawUpstream atomic.Bool
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upLn.Close()
	go func() {
		for {
			uc, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				ubr := bufio.NewReader(c)
				req, err := http.ReadRequest(ubr)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("u1:p2"))
				if req.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Auth Required\r\n\r\n")
					return
				}
				sawUpstream.Store(true)
				dst, err := net.DialTimeout("tcp", req.Host, 2*time.Second)
				if err != nil {
					return
				}
				defer dst.Close()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { _, _ = io.Copy(dst, ubr) }()
				_, _ = io.Copy(c, dst)
			}(uc)
		}
	}()

	tp2, err := startThrottleProxy("http://u1:p2@"+upLn.Addr().String(), NewRateLimiter(0))
	if err != nil {
		t.Fatal(err)
	}
	defer tp2.Close()

	conn2, err := net.DialTimeout("tcp", strings.TrimPrefix(tp2.URL(), "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	_, _ = io.WriteString(conn2, "CONNECT "+targetLn.Addr().String()+" HTTP/1.1\r\nHost: "+targetLn.Addr().String()+"\r\n\r\n")
	br2 := bufio.NewReader(conn2)
	resp2, err := http.ReadResponse(br2, &http.Request{Method: http.MethodConnect})
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("chained CONNECT failed: err=%v resp=%v", err, resp2)
	}
	_, _ = io.WriteString(conn2, "hello")
	buf := make([]byte, 5)
	if _, err := io.ReadFull(br2, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "hello" || !sawUpstream.Load() {
		t.Fatalf("chained relay mismatch: buf=%q sawUpstream=%v", string(buf), sawUpstream.Load())
	}

	// Plain HTTP proxy path through throttleProxy.
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
	}))
	defer httpSrv.Close()
	proxyURL, _ := url.Parse(tp.URL())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	postResp, err := client.Post(httpSrv.URL+"/echo", "text/plain", strings.NewReader("throttled-body"))
	if err != nil {
		t.Fatal(err)
	}
	defer postResp.Body.Close()
	rb, _ := io.ReadAll(postResp.Body)
	if string(rb) != "throttled-body" {
		t.Fatalf("plain HTTP proxy body = %q", string(rb))
	}
}
