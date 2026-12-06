// upstream.go — anonymizing upstream proxy hops.
//
// A "hop" is one proxy endpoint (SOCKS5 or HTTP CONNECT, e.g. a free VPN
// client) that this proxy can chain through. Direct mode (no hops configured)
// keeps the original behaviour: connections leave from a physical NIC, so
// destinations see the ISP-assigned exit address and the ISP sees the
// destinations. That is load balancing, not anonymity.
//
// Every hop handshake runs on an already-established connection, so hops
// compose into chains: dial hop1, CONNECT/SOCKS5 to hop2 over that
// connection, and so on to the destination. Destination names are always sent
// as host names, never pre-resolved, so the exit hop performs the DNS lookup
// and the ISP never sees the destination in cleartext.
package main

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const proxyDialTimeout = 15 * time.Second

// upstream is one configured and validated proxy hop.
type upstream struct {
	url      *url.URL
	user     string
	pass     string
	hostPort string
	value    int64        // privacy tier; non-zero drives hop selection
	weight   int64        // declared cost (ms), used only when unmeasured
	rttMs    atomic.Int64 // live measured connect cost in ms
	measured atomic.Bool  // a live sample was taken (even if it was 0 ms)
}

// costMs is the hop's effective cost: the live measurement when one was
// taken (loopback hops measure as 0 ms and still count as one cost bucket),
// otherwise the declared weight. Zero means "unbudgetable".
func (u *upstream) costMs() int64 {
	if u.measured.Load() {
		return max(u.rttMs.Load(), 1)
	}
	return u.weight
}

// upstreamConfig is the on-disk hop definition.
type upstreamConfig struct {
	Proxy  string `json:"proxy"`  // socks5://host:port or http(s)://host:port
	User   string `json:"user"`   // optional credentials
	Pass   string `json:"pass"`   // optional credentials
	Value  int64  `json:"value"`  // privacy tier for the knapsack planner (higher = preferred)
	Weight int64  `json:"weight"` // declared latency in ms, used when the startup measurement fails
}

// parseUpstream validates one hop definition. Credentials may come from the
// URL userinfo or from the explicit user/pass fields, which win when set.
func parseUpstream(c upstreamConfig) (*upstream, error) {
	raw := strings.TrimSpace(c.Proxy)
	if raw == "" {
		return nil, errors.New("upstream: proxy is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("upstream %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		u.Scheme = "socks5" // socks5h is an alias: names always resolve at the proxy
	case "http", "https":
	default:
		return nil, fmt.Errorf("upstream scheme must be socks5|http|https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("upstream %q: host is required", raw)
	}
	if host, port, err := net.SplitHostPort(u.Host); err != nil || port == "" || host == "" {
		return nil, fmt.Errorf("upstream %q: host:port required", raw)
	}
	pass, hasPass := u.User.Password()
	up := &upstream{
		url:      u,
		hostPort: u.Host,
		user:     c.User,
		pass:     c.Pass,
		value:    c.Value,
		weight:   c.Weight,
	}
	if up.user == "" && u.User != nil {
		up.user = u.User.Username()
	}
	if up.pass == "" && hasPass {
		up.pass = pass
	}
	if up.value == 0 {
		up.value = 100 // default tier when the operator does not rank hops
	}
	return up, nil
}

// handshake performs this hop's protocol handshake over conn toward target.
func (u *upstream) handshake(conn net.Conn, target string) (net.Conn, error) {
	switch u.url.Scheme {
	case "socks5":
		return u.socks5Handshake(conn, target)
	default:
		return u.httpConnect(conn, target)
	}
}

// socks5Handshake performs the RFC 1928 greeting, optional user/password
// authentication (RFC 1929), and the CONNECT request. Symbolic host names are
// always sent as ATYP=3 so the proxy resolves them, keeping DNS off the wire.
func (u *upstream) socks5Handshake(conn net.Conn, target string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, fmt.Errorf("socks5: bad target %q: %w", target, err)
	}
	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		return nil, fmt.Errorf("socks5: bad port %q: %w", portStr, err)
	}
	br := bufio.NewReader(conn)
	// Greeting: offer no-auth, plus user/pass when credentials are configured.
	methods := []byte{0x00}
	if u.user != "" {
		methods = append(methods, 0x02)
	}
	if _, err := conn.Write(append([]byte{0x05, byte(len(methods))}, methods...)); err != nil {
		return nil, fmt.Errorf("socks5 greeting: %w", err)
	}
	sel := make([]byte, 2)
	if _, err := io.ReadFull(br, sel); err != nil {
		return nil, fmt.Errorf("socks5 method selection: %w", err)
	}
	if sel[0] != 0x05 {
		return nil, fmt.Errorf("socks5: unexpected protocol version %d", sel[0])
	}
	switch sel[1] {
	case 0x00:
	case 0x02:
		if err := u.socks5Auth(conn, br); err != nil {
			return nil, err
		}
	case 0xff:
		return nil, errors.New("socks5: proxy rejected all auth methods")
	default:
		return nil, fmt.Errorf("socks5: proxy selected unsupported auth method %d", sel[1])
	}
	// CONNECT request, address field keyed on whether host is already an IP.
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(req, 0x01)
			req = append(req, v4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		return nil, fmt.Errorf("socks5 connect: %w", err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(br, head); err != nil {
		return nil, fmt.Errorf("socks5 reply: %w", err)
	}
	if head[0] != 0x05 {
		return nil, fmt.Errorf("socks5: unexpected protocol version %d", head[0])
	}
	if head[1] != 0x00 {
		return nil, fmt.Errorf("socks5: connect rejected: %s", socksReplyName(head[1]))
	}
	switch head[3] {
	case 0x01:
		if _, err := io.ReadFull(br, make([]byte, 4)); err != nil {
			return nil, fmt.Errorf("socks5 reply addr: %w", err)
		}
	case 0x03:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(br, lenBuf); err != nil {
			return nil, fmt.Errorf("socks5 reply addr: %w", err)
		}
		if _, err := io.ReadFull(br, make([]byte, int(lenBuf[0]))); err != nil {
			return nil, fmt.Errorf("socks5 reply addr: %w", err)
		}
	case 0x04:
		if _, err := io.ReadFull(br, make([]byte, 16)); err != nil {
			return nil, fmt.Errorf("socks5 reply addr: %w", err)
		}
	default:
		return nil, fmt.Errorf("socks5: bad reply address type %d", head[3])
	}
	if _, err := io.ReadFull(br, make([]byte, 2)); err != nil {
		return nil, fmt.Errorf("socks5 reply port: %w", err)
	}
	return &bufferedConn{Conn: conn, r: br}, nil
}

// socks5Auth performs the RFC 1929 username/password subnegotiation.
func (u *upstream) socks5Auth(conn net.Conn, br *bufio.Reader) error {
	if len(u.user) > 255 || len(u.pass) > 255 {
		return errors.New("socks5: credentials longer than 255 bytes")
	}
	req := append([]byte{0x01, byte(len(u.user))}, []byte(u.user)...)
	req = append(req, byte(len(u.pass)))
	req = append(req, u.pass...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("socks5 auth: %w", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(br, resp); err != nil {
		return fmt.Errorf("socks5 auth reply: %w", err)
	}
	if resp[1] != 0x00 {
		return errors.New("socks5: proxy rejected credentials")
	}
	return nil
}

// httpConnect performs a CONNECT request toward target. The target name is
// sent verbatim, so the proxy resolves it. The returned conn is the tunnel,
// with any bytes buffered while parsing the status line preserved.
func (u *upstream) httpConnect(conn net.Conn, target string) (net.Conn, error) {
	if u.url.Scheme == "https" {
		host, _, err := net.SplitHostPort(u.hostPort)
		if err != nil {
			host = u.hostPort
		}
		tc := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tc.Handshake(); err != nil {
			return nil, fmt.Errorf("proxy tls: %w", err)
		}
		conn = tc
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if u.user != "" {
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.user+":"+u.pass)))
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("proxy connect: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("proxy connect response: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy connect refused: %s (Proxy-Authorization check)", resp.Status)
	}
	// The 200 to a CONNECT carries no body; reading it would block until the
	// tunnel closed. Any bytes the status parse read ahead stay in br, which
	// bufferedConn reattaches to the returned tunnel.
	return &bufferedConn{Conn: conn, r: br}, nil
}

// bufferedConn re-attaches the read-ahead left in a bufio.Reader after a
// proxy status line was parsed, so no pipelined tunnel bytes are lost.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// isLoopbackHost reports whether host:port points at this machine. Local
// source-address binding is skipped for loopback proxies, because binding to
// a WAN address would make the loopback route unreachable.
func isLoopbackHost(hostPort string) bool {
	h, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		h = hostPort
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// socksReplyName maps an RFC 1928 reply code to a short operator-facing label.
func socksReplyName(code byte) string {
	switch code {
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported"
	case 0x08:
		return "address type not supported"
	}
	return fmt.Sprintf("reply code %d", code)
}
