package main

import (
	"bufio"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSOCKS5 is a minimal scriptable SOCKS5 server for tests. In forward mode
// it dials the requested target and pipes bytes; otherwise it accepts the
// CONNECT request and records the target without dialing, which lets tests
// assert that names arrive as host names (remote DNS) without needing real
// resolution.
type fakeSOCKS5 struct {
	ln       net.Listener
	received chan string
	mu       sync.Mutex

	forward    bool
	requirePwd bool
	authUser   string
	authPass   string
	failReply  byte // non-zero reply code to send instead of success
}

func newFakeSOCKS5(t *testing.T) *fakeSOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeSOCKS5{ln: ln, received: make(chan string, 16)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	return f
}

func (f *fakeSOCKS5) addr() string { return f.ln.Addr().String() }

func (f *fakeSOCKS5) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	if f.requirePwd {
		if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
			return
		}
		auth := make([]byte, 2)
		if _, err := io.ReadFull(br, auth); err != nil || auth[0] != 0x01 {
			return
		}
		user := make([]byte, auth[1])
		if _, err := io.ReadFull(br, user); err != nil {
			return
		}
		plen := make([]byte, 1)
		if _, err := io.ReadFull(br, plen); err != nil {
			return
		}
		pass := make([]byte, plen[0])
		if _, err := io.ReadFull(br, pass); err != nil {
			return
		}
		if string(user) != f.authUser || string(pass) != f.authPass {
			c.Write([]byte{0x01, 0x01})
			return
		}
		c.Write([]byte{0x01, 0x00})
	} else if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(br, l); err != nil {
			return
		}
		name := make([]byte, l[0])
		if _, err := io.ReadFull(br, name); err != nil {
			return
		}
		host = string(name)
	case 0x04:
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		return
	}
	portB := make([]byte, 2)
	if _, err := io.ReadFull(br, portB); err != nil {
		return
	}
	target := net.JoinHostPort(host, itoa(int(portB[0])<<8|int(portB[1])))
	f.mu.Lock()
	f.received <- target
	f.mu.Unlock()

	if f.failReply != 0 {
		c.Write([]byte{0x05, f.failReply, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	if !f.forward {
		return
	}
	up, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, br); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	<-done
}

func (f *fakeSOCKS5) nextReceived(t *testing.T) string {
	t.Helper()
	select {
	case s := <-f.received:
		return s
	case <-time.After(3 * time.Second):
		t.Fatal("fake SOCKS5 recorded no request")
		return ""
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// fakeHTTPProxy is a minimal CONNECT proxy: it records the CONNECT target,
// verifies Proxy-Authorization against wantAuth, and pipes like fakeSOCKS5.
type fakeHTTPProxy struct {
	ln       net.Listener
	received chan string

	wantAuth string // "" disables the check; otherwise the exact Basic token
}

func newFakeHTTPProxy(t *testing.T) *fakeHTTPProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeHTTPProxy{ln: ln, received: make(chan string, 16)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	return f
}

func (f *fakeHTTPProxy) addr() string { return f.ln.Addr().String() }

func (f *fakeHTTPProxy) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := readHTTPRequest(br)
	if err != nil || req.Method != "CONNECT" {
		return
	}
	f.received <- req.Target
	if f.wantAuth != "" && req.auth != f.wantAuth {
		c.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n"))
		return
	}
	if _, err := c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	up, err := net.DialTimeout("tcp", req.Target, 3*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, br); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	<-done
}

func (f *fakeHTTPProxy) nextReceived(t *testing.T) string {
	t.Helper()
	select {
	case s := <-f.received:
		return s
	case <-time.After(3 * time.Second):
		t.Fatal("fake HTTP proxy recorded no request")
		return ""
	}
}

type httpConnectReq struct {
	Method string
	Target string
	auth   string
}

// readHTTPRequest parses just the request line and the proxy auth header.
func readHTTPRequest(br *bufio.Reader) (httpConnectReq, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return httpConnectReq{}, err
	}
	parts := strings.Fields(strings.TrimSpace(line))
	if len(parts) < 2 {
		return httpConnectReq{}, io.ErrUnexpectedEOF
	}
	r := httpConnectReq{Method: parts[0], Target: parts[1]}
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			return httpConnectReq{}, err
		}
		h = strings.TrimSpace(h)
		if h == "" {
			return r, nil
		}
		if strings.HasPrefix(h, "Proxy-Authorization:") {
			r.auth = strings.TrimSpace(strings.TrimPrefix(h, "Proxy-Authorization:"))
		}
	}
}
