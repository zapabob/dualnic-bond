package main

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseUpstream(t *testing.T) {
	if _, err := parseUpstream(upstreamConfig{Proxy: ""}); err == nil {
		t.Fatal("empty proxy must fail")
	}
	if _, err := parseUpstream(upstreamConfig{Proxy: "ftp://127.0.0.1:21"}); err == nil {
		t.Fatal("non-proxy scheme must fail")
	}
	if _, err := parseUpstream(upstreamConfig{Proxy: "socks5://127.0.0.1"}); err == nil {
		t.Fatal("missing port must fail")
	}
	if _, err := parseUpstream(upstreamConfig{Proxy: "http://:8080"}); err == nil {
		t.Fatal("missing host must fail")
	}
	u, err := parseUpstream(upstreamConfig{Proxy: "socks5h://127.0.0.1:9050"})
	if err != nil {
		t.Fatalf("socks5h alias must parse: %v", err)
	}
	if u.url.Scheme != "socks5" || u.hostPort != "127.0.0.1:9050" {
		t.Fatalf("alias not normalized: %+v", u)
	}
	u, err = parseUpstream(upstreamConfig{Proxy: "http://user:sec@127.0.0.1:8080"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.user != "user" || u.pass != "sec" {
		t.Fatalf("credentials from URL userinfo must be honoured, got %q/%q", u.user, u.pass)
	}
	u, err = parseUpstream(upstreamConfig{Proxy: "http://user:sec@127.0.0.1:8080", User: "alt", Pass: "altpw"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.user != "alt" || u.pass != "altpw" {
		t.Fatalf("explicit credentials must win over URL userinfo, got %q/%q", u.user, u.pass)
	}
	if u.value != 100 {
		t.Fatalf("default privacy tier must be 100, got %d", u.value)
	}
}

func TestSocks5HandshakeSendsDomainForRemoteDNS(t *testing.T) {
	f := newFakeSOCKS5(t)
	up, err := parseUpstream(upstreamConfig{Proxy: "socks5://" + f.addr()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := up.handshake(c, "example.invalid:443"); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if got := f.nextReceived(t); got != "example.invalid:443" {
		t.Fatalf("destination must be sent as a host name for the proxy to resolve, got %q", got)
	}
}

func TestSocks5HandshakeForwardsBytes(t *testing.T) {
	origin := newEchoServer(t)
	f := newFakeSOCKS5(t)
	f.forward = true
	defer origin.Close()
	up, err := parseUpstream(upstreamConfig{Proxy: "socks5://" + f.addr()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := up.handshake(c, origin.Addr().String()); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := readFull(c, buf); err != nil {
		t.Fatalf("read through chain: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("echo mismatch: %q", buf)
	}
	if got := f.nextReceived(t); got != origin.Addr().String() {
		t.Fatalf("proxy target mismatch: %q", got)
	}
}

func TestSocks5HandshakeReportsProxyErrors(t *testing.T) {
	f := newFakeSOCKS5(t)
	f.failReply = 0x05 // connection refused
	up, err := parseUpstream(upstreamConfig{Proxy: "socks5://" + f.addr()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = up.handshake(c, "example.invalid:443")
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected refuse error, got %v", err)
	}
}

func TestSocks5CredentialFlow(t *testing.T) {
	f := newFakeSOCKS5(t)
	f.requirePwd = true
	f.authUser = "u1"
	f.authPass = "p1"

	okUp, err := parseUpstream(upstreamConfig{Proxy: "socks5://" + f.addr(), User: "u1", Pass: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okUp.handshake(c, "example.invalid:443"); err != nil {
		t.Fatalf("valid credentials must pass: %v", err)
	}
	c.Close()

	badUp, err := parseUpstream(upstreamConfig{Proxy: "socks5://" + f.addr(), User: "u1", Pass: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if _, err := badUp.handshake(c2, "example.invalid:443"); err == nil {
		t.Fatal("wrong credentials must fail")
	}
}

func TestHTTPConnectHandshake(t *testing.T) {
	f := newFakeHTTPProxy(t)
	origin := newEchoServer(t)
	defer origin.Close()
	f.wantAuth = ""
	up, err := parseUpstream(upstreamConfig{Proxy: "http://" + f.addr()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tun, err := up.handshake(c, origin.Addr().String())
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if got := f.nextReceived(t); got != origin.Addr().String() {
		t.Fatalf("CONNECT target mismatch: %q", got)
	}
	if _, err := tun.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	tun.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := readFull(tun, buf); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(buf) != "hi" {
		t.Fatalf("echo mismatch: %q", buf)
	}
}

func TestHTTPConnectAuthFailure(t *testing.T) {
	f := newFakeHTTPProxy(t)
	f.wantAuth = "Basic dTpw"
	up, err := parseUpstream(upstreamConfig{Proxy: "http://other:creds@" + f.addr()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).Dial("tcp", f.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := up.handshake(c, "example.invalid:443"); err == nil {
		t.Fatal("407 must surface as an error")
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:1080", "localhost:9050", "[::1]:9050"} {
		if !isLoopbackHost(ok) {
			t.Fatalf("%q must be loopback", ok)
		}
	}
	for _, no := range []string{"10.0.0.5:1080", "203.0.113.7:443"} {
		if isLoopbackHost(no) {
			t.Fatalf("%q must not be loopback", no)
		}
	}
}

func TestUpstreamCostMsFloorsMeasuredZero(t *testing.T) {
	u, err := parseUpstream(upstreamConfig{Proxy: "socks5://127.0.0.1:9050", Weight: 42})
	if err != nil {
		t.Fatal(err)
	}
	if u.costMs() != 42 {
		t.Fatalf("unmeasured hop must use declared weight, got %d", u.costMs())
	}
	u.measured.Store(true)
	u.rttMs.Store(0)
	if got := u.costMs(); got != 1 {
		t.Fatalf("a measured 0 ms hop still costs one bucket, got %d", got)
	}
	u.rttMs.Store(37)
	if got := u.costMs(); got != 37 {
		t.Fatalf("live measurement must win over declared weight, got %d", got)
	}
}

func TestRequireLoopbackListen(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:3128", "localhost:3128", "[::1]:3128"} {
		if err := requireLoopbackListen(ok); err != nil {
			t.Fatalf("%q must be accepted: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:3128", ":3128", "192.168.1.5:3128", "not-an-addr"} {
		if err := requireLoopbackListen(bad); err == nil {
			t.Fatalf("%q must be rejected", bad)
		}
	}
}

// newEchoServer returns a TCP server that echoes everything it reads.
func newEchoServer(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				io.Copy(c, c)
			}(c)
		}
	}()
	return ln
}

func readFull(c net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := c.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

var _ = context.Background
