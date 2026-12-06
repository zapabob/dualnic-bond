// Command dualnic-bond runs a local HTTP proxy that distributes outbound TCP
// connections across multiple physical network interfaces, and exposes a
// range-split accelerated download endpoint for large HTTP(S) files.
//
// Design notes:
//   - A single TCP stream can only use one interface, so the proxy improves
//     aggregate throughput when clients open many connections (browsers,
//     agents, download managers) by spreading them over the configured NICs.
//   - The /fetch?url= endpoint splits one large download into HTTP Range
//     segments bound to different interfaces, which speeds up single-file
//     downloads from servers that support ranges.
//   - Direct mode (no upstreams configured) is NOT anonymous: destinations
//     see the ISP-assigned exit address and the ISP sees the destinations.
//   - With upstreams configured, every connection is chained through proxy
//     hops (SOCKS5/HTTP CONNECT, e.g. free VPN clients). Destination names
//     are resolved at the exit hop, the destination sees only the exit
//     address, and the ISP sees only the first hop.
//   - Listens on loopback only; the address is validated and there is no
//     authentication because the proxy is not intended to be reachable from
//     other hosts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// config is the on-disk configuration shape.
type config struct {
	Listen     string         `json:"listen"`     // e.g. "127.0.0.1:3128" (loopback only)
	Strategy   string         `json:"strategy"`   // "balanced", "round-robin" or "latency"
	Interfaces []ifaceConfig  `json:"interfaces"` // physical NICs to use
	FetchSplit fetchSplitConf `json:"fetchSplit"`
	Probe      probeConf      `json:"probe"` // RTT/loss probing for the latency strategy
	// Anonymity mode: hop candidates. Both forms are merged into one pool;
	// upstreamProxy is the single-hop shorthand, upstreams the pool that the
	// knapsack planner chooses from.
	UpstreamProxy string           `json:"upstreamProxy"` // e.g. "socks5://127.0.0.1:9050"
	Upstreams     []upstreamConfig `json:"upstreams"`     // candidate hops
	Chain         chainConf        `json:"chain"`         // planner bounds

	hops []*upstream // parsed pool, filled by loadConfig
}

type ifaceConfig struct {
	Name string `json:"name"` // human-readable label for logs
	IP   string `json:"ip"`   // source IPv4 assigned to the NIC
}

type fetchSplitConf struct {
	MinBytes     int64 `json:"minBytes"`       // do not split files smaller than this
	Segments     int   `json:"segments"`       // range segments per download
	ProbeTimeout int   `json:"probeTimeoutMs"` // range-probe timeout in ms
}

// iface is a runtime NIC with its own bound dialer/transport and metrics.
type iface struct {
	cfg       ifaceConfig
	inflight  atomic.Int64
	bytes     atomic.Int64
	transport *http.Transport
	health    *health
}

// newIface builds the per-NIC dialer and transport. LocalAddr binding makes
// every connection opened through this iface go out over that physical NIC.
//
// When ch is non-nil (anonymity mode) the transport dials through the hop
// chain instead: the NIC source address only pins the connection toward the
// first hop, and name resolution happens at the exit hop.
func newIface(cfg ifaceConfig, ch *chain) (*iface, error) {
	ip := net.ParseIP(cfg.IP)
	if ip == nil {
		return nil, fmt.Errorf("interface %q: invalid IP %q", cfg.Name, cfg.IP)
	}
	local := &net.TCPAddr{IP: ip}
	var dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	switch {
	case ch == nil:
		dialer := &net.Dialer{LocalAddr: local, Timeout: 15 * time.Second}
		dialContext = dialer.DialContext
	case isLoopbackHost(ch.hops[0].hostPort):
		// Loopback first hop (local VPN client): binding a WAN source address
		// would make the loopback route unreachable.
		dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return ch.dial(ctx, addr, "")
		}
	default:
		dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return ch.dial(ctx, addr, cfg.IP)
		}
	}
	transport := &http.Transport{
		DialContext:         dialContext,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
	return &iface{cfg: cfg, transport: transport, health: &health{}}, nil
}

// pick returns the iface chosen by the strategy. rr is the round-robin cursor.
// sticky carries the previous latency-strategy choice across calls; pc holds
// the health thresholds used by the latency strategy.
func pick(ifaces []*iface, strategy string, rr *atomic.Uint64, sticky *atomic.Pointer[iface], pc probeConf) *iface {
	if len(ifaces) == 0 {
		return nil
	}
	if strategy == "latency" && len(ifaces) > 1 {
		return pickLatency(ifaces, rr, sticky, pc)
	}
	if strategy == "round-robin" || len(ifaces) == 1 {
		return ifaces[rr.Add(1)%uint64(len(ifaces))]
	}
	// balanced: least in-flight connections; ties broken by cursor for fairness.
	best := ifaces[0]
	bestLoad := best.inflight.Load()
	for _, f := range ifaces[1:] {
		if l := f.inflight.Load(); l < bestLoad {
			best, bestLoad = f, l
		}
	}
	return best
}

// pickLatency routes new connections to the healthy interface with the lowest
// smoothed RTT. Degraded interfaces (RTT or loss over threshold) are excluded;
// if every interface is degraded the round-robin cursor still routes traffic,
// because a degraded path beats no path. Stickiness avoids flapping: the
// current choice is kept unless another healthy iface is over 30% faster.
func pickLatency(ifaces []*iface, rr *atomic.Uint64, sticky *atomic.Pointer[iface], pc probeConf) *iface {
	maxRtt := time.Duration(pc.MaxRttMs) * time.Millisecond
	maxLoss := int64(pc.MaxLossPct)
	var best *iface
	var bestRtt int64 = 1 << 62
	for _, f := range ifaces {
		if !f.health.healthy(maxRtt, maxLoss) {
			continue
		}
		rtt := f.health.rttUs.Load()
		if rtt == 0 {
			rtt = bestRtt // no sample yet: eligible but not preferred
		}
		if rtt < bestRtt {
			best, bestRtt = f, rtt
		}
	}
	if best == nil {
		return ifaces[rr.Add(1)%uint64(len(ifaces))]
	}
	if s := sticky.Load(); s != nil && s.health.healthy(maxRtt, maxLoss) {
		if s.health.rttUs.Load() <= bestRtt*13/10 {
			return s
		}
	}
	sticky.Store(best)
	return best
}

// proxy holds runtime state shared by all handlers.
type proxy struct {
	ifaces    []*iface
	strategy  string
	rr        atomic.Uint64
	sticky    atomic.Pointer[iface] // last latency-strategy choice
	splitConf fetchSplitConf
	probeCfg  probeConf
	chain     *chain       // anonymity mode hop chain; nil = direct
	client    *http.Client // unbound fallback for resilience
}

// dialBound dials host:port through the next iface chosen by the strategy.
// If the bound dial fails (NIC down, DHCP changed the IP) it falls back to the
// system default route so that a dead NIC degrades service instead of ending it.
//
// In anonymity mode the hop chain owns the dial: connections only ever leave
// through the chain, and a failed chain never degrades to the bare ISP route.
func (p *proxy) dialBound(ctx context.Context, hostPort string) (net.Conn, *iface, error) {
	if p.chain != nil {
		return p.dialViaChain(ctx, hostPort)
	}
	for {
		f := pick(p.ifaces, p.strategy, &p.rr, &p.sticky, p.probeCfg)
		if f == nil {
			break
		}
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(f.cfg.IP)}, Timeout: 15 * time.Second}
		f.inflight.Add(1)
		c, err := d.DialContext(ctx, "tcp", hostPort)
		if err == nil {
			c = &countingConn{Conn: c, iface: f}
			return c, f, nil
		}
		f.inflight.Add(-1)
		slog.Warn("bound dial failed, falling back", "iface", f.cfg.Name, "ip", f.cfg.IP, "err", err)
		// Degrade gracefully: drop the failed NIC from rotation for this call by
		// retrying once without binding. A subsequent run re-tries the NIC.
		break
	}
	c, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", hostPort)
	return c, nil, err
}

// dialViaChain opens hostPort through the anonymizing hop chain. The chosen
// iface only pins the source address of the first hop connection (skipped for
// loopback hops), and a chain failure is returned as an error instead of
// falling back to a direct dial that would expose the ISP route.
func (p *proxy) dialViaChain(ctx context.Context, hostPort string) (net.Conn, *iface, error) {
	f := pick(p.ifaces, p.strategy, &p.rr, &p.sticky, p.probeCfg)
	bindIP := ""
	if f != nil {
		bindIP = f.cfg.IP
		f.inflight.Add(1)
	}
	c, err := p.chain.dial(ctx, hostPort, bindIP)
	if err != nil {
		if f != nil {
			f.inflight.Add(-1)
		}
		return nil, nil, fmt.Errorf("chain dial %s: %w (no direct fallback in anonymity mode)", hostPort, err)
	}
	if f != nil {
		c = &countingConn{Conn: c, iface: f}
	}
	return c, f, nil
}

// countingConn accounts per-NIC traffic for the balanced strategy and logs.
type countingConn struct {
	net.Conn
	iface *iface
	once  sync.Once
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.iface.bytes.Add(int64(n))
	return n, err
}

func (c *countingConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.iface.bytes.Add(int64(n))
	return n, err
}

func (c *countingConn) Close() error {
	c.once.Do(func() { c.iface.inflight.Add(-1) })
	return c.Conn.Close()
}

// ServeHTTP implements the HTTP proxy: CONNECT tunneling plus absolute-form
// plain HTTP requests.
func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/fetch") {
		p.handleFetch(w, r)
		return
	}
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	if r.URL.Host == "" {
		http.Error(w, "proxy: absolute-form request required", http.StatusBadRequest)
		return
	}
	p.handlePlainHTTP(w, r)
}

// handleConnect tunnels TLS (or any TCP) traffic through a bound connection.
func (p *proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	dst, f, err := p.dialBound(ctx, r.Host)
	if err != nil {
		http.Error(w, "proxy: upstream dial: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer dst.Close()
	if f != nil {
		slog.Info("connect", "host", r.Host, "iface", f.cfg.Name)
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "proxy: hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, rw, err := hj.Hijack()
	if err != nil {
		http.Error(w, "proxy: hijack: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer clientConn.Close()
	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(dst, clientConn); done <- struct{}{} }()
	go func() { io.Copy(clientConn, dst); done <- struct{}{} }()
	<-done
}

// handlePlainHTTP forwards an absolute-form HTTP request through a bound transport.
// Large GET responses from range-capable servers are split across interfaces
// transparently, so plain-HTTP downloads get the same acceleration as /fetch
// without the client changing anything.
func (p *proxy) handlePlainHTTP(w http.ResponseWriter, r *http.Request) {
	f := pick(p.ifaces, p.strategy, &p.rr, &p.sticky, p.probeCfg)
	if f == nil {
		http.Error(w, "proxy: no interfaces configured", http.StatusBadGateway)
		return
	}
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	removeHopHeaders(outReq.Header)
	f.inflight.Add(1)
	resp, err := f.transport.RoundTrip(outReq)
	f.inflight.Add(-1)
	if err != nil {
		http.Error(w, "proxy: upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	slog.Info("http", "host", r.URL.Host, "status", resp.StatusCode, "iface", f.cfg.Name)

	if total, ok := p.autoSplitEligible(r, resp); ok {
		resp.Body.Close()
		slog.Info("auto-split", "host", r.URL.Host, "bytes", total, "segments", p.splitConf.Segments)
		copyHeaders(w.Header(), resp.Header)
		w.Header().Del("Transfer-Encoding")
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusOK)
		if err := p.splitDownload(r.Context(), outReq.URL, total, w); err != nil {
			slog.Warn("auto-split aborted", "err", err)
		}
		return
	}

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		slog.Warn("client copy aborted", "err", err)
	}
}

// autoSplitEligible decides whether a proxied response should be re-fetched as
// range segments. Requirements: plain GET, 200 response, no client Range
// header, server advertising byte ranges, known size over the split minimum,
// and at least two interfaces to spread the segments across.
func (p *proxy) autoSplitEligible(r *http.Request, resp *http.Response) (int64, bool) {
	if r.Method != http.MethodGet || resp.StatusCode != http.StatusOK || r.Header.Get("Range") != "" {
		return 0, false
	}
	if !strings.Contains(resp.Header.Get("Accept-Ranges"), "bytes") {
		return 0, false
	}
	if len(p.ifaces) < 2 || p.splitConf.Segments <= 1 {
		return 0, false
	}
	n, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil || n < p.splitConf.MinBytes {
		return 0, false
	}
	return n, true
}

var hopHeaders = []string{
	"Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade", "Connection",
}

func removeHopHeaders(h http.Header) {
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// handleFetch serves GET /fetch?url=... with an optional range-split download.
// The response body is the target file; Content-Length is preserved.
func (p *proxy) handleFetch(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, "fetch: url must be http(s) with a host", http.StatusBadRequest)
		return
	}
	ctx := r.Context()

	// Probe with a 1-byte range to learn size and range support.
	probeCtx, cancelProbe := context.WithTimeout(ctx, time.Duration(p.splitConf.ProbeTimeout)*time.Millisecond)
	defer cancelProbe()
	total, ok := p.probeSize(probeCtx, u)
	if !ok || total < p.splitConf.MinBytes || p.splitConf.Segments <= 1 {
		p.streamSingle(w, r, u, total)
		return
	}
	p.streamSplit(w, r, u, total)
}

// probeSize issues Range: bytes=0-0 and parses Content-Range for the total size.
func (p *proxy) probeSize(ctx context.Context, u *url.URL) (int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, false
	}
	f := pick(p.ifaces, p.strategy, &p.rr, &p.sticky, p.probeCfg)
	req.Header.Set("Range", "bytes=0-0")
	resp, err := f.transport.RoundTrip(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64))
	cr := resp.Header.Get("Content-Range") // "bytes 0-0/123456"
	if resp.StatusCode != http.StatusPartialContent || cr == "" {
		return 0, false
	}
	total, err := strconv.ParseInt(cr[strings.LastIndex(cr, "/")+1:], 10, 64)
	if err != nil || total <= 0 {
		return 0, false
	}
	return total, true
}

// fetchForwardHeaders is the explicit allowlist of client headers that /fetch
// relays to the destination. Credential-bearing headers (Cookie,
// Authorization, Proxy-Authorization) are deliberately excluded: /fetch is a
// download helper, not the caller's identity, and forwarding them would hand
// the destination identifiers the caller never meant to expose. This keeps
// the leak independent of the anonymity mode.
var fetchForwardHeaders = []string{"Accept", "Accept-Language"}

// filteredFetchRequest builds a fresh outbound request for u carrying only the
// allowlisted client headers, so nothing else can ride along to the
// destination.
func filteredFetchRequest(r *http.Request, u *url.URL) (*http.Request, error) {
	out, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	out.Host = u.Host
	for _, k := range fetchForwardHeaders {
		for _, v := range r.Header.Values(k) {
			out.Header.Add(k, v)
		}
	}
	return out, nil
}

// streamSingle proxies the whole file through one bound interface.
func (p *proxy) streamSingle(w http.ResponseWriter, r *http.Request, u *url.URL, total int64) {
	f := pick(p.ifaces, p.strategy, &p.rr, &p.sticky, p.probeCfg)
	req, err := filteredFetchRequest(r, u)
	if err != nil {
		http.Error(w, "fetch: "+err.Error(), http.StatusBadRequest)
		return
	}
	f.inflight.Add(1)
	resp, err := f.transport.RoundTrip(req)
	f.inflight.Add(-1)
	if err != nil {
		http.Error(w, "fetch: upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	slog.Info("fetch-single", "url", u.Host, "bytes", total, "iface", f.cfg.Name)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// streamSplit serves /fetch: it sets response headers and streams the file
// downloaded as range segments spread across the configured interfaces.
func (p *proxy) streamSplit(w http.ResponseWriter, r *http.Request, u *url.URL, total int64) {
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	slog.Info("fetch-split", "url", u.Host, "bytes", total, "segments", p.splitConf.Segments)
	if err := p.splitDownload(r.Context(), u, total, w); err != nil {
		slog.Warn("fetch-split aborted", "err", err)
	}
}

// splitDownload fetches [0,total) in N range segments, each bound to a
// different interface, buffering segments into temp files and then writing the
// merged result to dst in order. Headers are the caller's responsibility.
func (p *proxy) splitDownload(ctx context.Context, u *url.URL, total int64, dst io.Writer) error {
	nSeg := p.splitConf.Segments
	if nSeg > 16 {
		nSeg = 16 // cap fan-out to keep server load and temp disk bounded
	}
	segSize := total / int64(nSeg)

	type part struct {
		path string
		err  error
	}
	results := make([]part, nSeg)
	var wg sync.WaitGroup
	tmpDir, err := os.MkdirTemp("", "dualnic-bond-*")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	for i := 0; i < nSeg; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := int64(i) * segSize
			end := start + segSize - 1
			if i == nSeg-1 {
				end = total - 1 // last segment carries the remainder
			}
			f := p.ifaces[uint64(i)%uint64(len(p.ifaces))]
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
			if err != nil {
				results[i] = part{err: err}
				return
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
			f.inflight.Add(1)
			resp, err := f.transport.RoundTrip(req)
			f.inflight.Add(-1)
			if err != nil {
				results[i] = part{err: err}
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent {
				results[i] = part{err: fmt.Errorf("segment %d: status %d", i, resp.StatusCode)}
				return
			}
			path := filepath.Join(tmpDir, strconv.Itoa(i))
			out, err := os.Create(path)
			if err != nil {
				results[i] = part{err: err}
				return
			}
			defer out.Close()
			if _, err = io.Copy(out, resp.Body); err != nil {
				results[i] = part{err: err}
				return
			}
			results[i] = part{path: path}
		}(i)
	}
	wg.Wait()
	for i, res := range results {
		if res.err != nil {
			return fmt.Errorf("segment %d: %w", i, res.err)
		}
	}
	for _, res := range results {
		in, err := os.Open(res.path)
		if err != nil {
			return fmt.Errorf("merge open: %w", err)
		}
		_, err = io.Copy(dst, in)
		in.Close()
		if err != nil {
			return fmt.Errorf("merge copy: %w", err)
		}
	}
	return nil
}

// runFetchHelper downloads one URL through the local proxy's /fetch endpoint,
// which automatically picks a single stream or a range-split transfer. The
// output name defaults to the basename of the URL path.
func runFetchHelper(listen, rawURL, out string) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("url must be http(s) with a host")
	}
	if out == "" {
		out = filepath.Base(u.Path)
		if out == "" || out == "." || out == "/" {
			out = "download.bin"
		}
	}
	proxyURL := "http://" + listen + "/fetch?url=" + url.QueryEscape(rawURL)
	resp, err := http.Get(proxyURL)
	if err != nil {
		return fmt.Errorf("proxy request (is dualnic-bond running?): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("proxy status %s", resp.Status)
	}
	f, err := os.Create(out)
	if err != nil {
		return fmt.Errorf("create %s: %w", out, err)
	}
	defer f.Close()
	n, err := io.Copy(f, resp.Body)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	slog.Info("fetched", "url", u.Host, "file", out, "bytes", n)
	return nil
}

// loadConfig reads and validates the JSON configuration file.
func loadConfig(path string) (*config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:3128"
	}
	if c.Strategy != "balanced" && c.Strategy != "round-robin" && c.Strategy != "latency" {
		return nil, fmt.Errorf("strategy must be balanced|round-robin|latency, got %q", c.Strategy)
	}
	if len(c.Interfaces) == 0 {
		return nil, errors.New("at least one interface is required")
	}
	if err := requireLoopbackListen(c.Listen); err != nil {
		return nil, err
	}
	// Chain bounds stay as configured here; buildChain normalizes them against
	// the real candidate pool (which includes the single-hop shorthand).
	for _, ic := range c.Upstreams {
		u, err := parseUpstream(ic)
		if err != nil {
			return nil, err
		}
		c.hops = append(c.hops, u)
	}
	// The single-hop shorthand joins the same pool, deduplicated by address.
	if c.UpstreamProxy != "" {
		dup := false
		for _, u := range c.hops {
			if u.url.String() == c.UpstreamProxy {
				dup = true
				break
			}
		}
		if !dup {
			u, err := parseUpstream(upstreamConfig{Proxy: c.UpstreamProxy})
			if err != nil {
				return nil, err
			}
			c.hops = append(c.hops, u)
		}
	}
	if c.FetchSplit.Segments == 0 {
		c.FetchSplit.Segments = 4
	}
	if c.FetchSplit.MinBytes == 0 {
		c.FetchSplit.MinBytes = 8 << 20 // 8 MiB
	}
	if c.FetchSplit.ProbeTimeout == 0 {
		c.FetchSplit.ProbeTimeout = 8000
	}
	c.Probe = c.Probe.normalize()
	if c.Strategy == "latency" && len(c.Interfaces) < 2 {
		// Single interface: latency failover has nothing to switch to; keep it
		// explicit rather than silently degrading.
		slog.Warn("latency strategy with fewer than 2 interfaces; falling back to balanced")
		c.Strategy = "balanced"
	}
	return &c, nil
}

// requireLoopbackListen rejects listen addresses that would expose the
// unauthenticated proxy beyond this host. The proxy has no authentication, so
// a non-loopback bind is an open proxy for anything on the path.
func requireLoopbackListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen must be host:port, got %q: %v", addr, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen host %q is not loopback: this proxy has no authentication and must stay on 127.0.0.1/::1 (use SSH port forwarding for remote access)",
			host)
	}
	return nil
}

func main() {
	cfgPath := flag.String("config", "config.json", "path to JSON config")
	fetchURL := flag.String("fetch", "", "download a URL through the running proxy with automatic range-split, then exit; '-' reads the URL from stdin so signed URLs stay out of process listings")
	outPath := flag.String("o", "", "output file for -fetch (default: basename of the URL path)")
	showPlan := flag.Bool("plan", false, "print the planned anonymity chain and exit")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		slog.Error("config error", "err", err)
		os.Exit(1)
	}
	if *showPlan {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ch, err := buildChain(ctx, cfg.Upstreams, cfg.Chain, cfg.UpstreamProxy)
		if err != nil {
			slog.Error("chain planning failed", "err", err)
			os.Exit(1)
		}
		if ch.depth() == 0 {
			fmt.Println("no upstreams configured: direct mode (not anonymous)")
			return
		}
		for i, u := range ch.hops {
			fmt.Printf("hop %d: %s (%s) cost=%dms value=%d\n", i+1, u.hostPort, u.url.Scheme, u.costMs(), u.value)
		}
		return
	}
	if *fetchURL != "" {
		if *fetchURL == "-" {
			line, err := io.ReadAll(os.Stdin)
			if err != nil {
				slog.Error("reading URL from stdin failed", "err", err)
				os.Exit(1)
			}
			*fetchURL = strings.TrimSpace(string(line))
			if *fetchURL == "" {
				slog.Error("empty URL on stdin")
				os.Exit(1)
			}
		}
		if err := runFetchHelper(cfg.Listen, *fetchURL, *outPath); err != nil {
			slog.Error("fetch failed", "err", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Anonymity mode: parse and measure the hop pool, then plan the chain.
	// buildChain returns nil only when no upstream is configured, which keeps
	// the direct (non-anonymous) default behaviour.
	ch, err := buildChain(ctx, cfg.Upstreams, cfg.Chain, cfg.UpstreamProxy)
	if err != nil {
		slog.Error("chain error", "err", err)
		os.Exit(1)
	}

	p := &proxy{strategy: cfg.Strategy, splitConf: cfg.FetchSplit, probeCfg: cfg.Probe, chain: ch}
	p.client = &http.Client{Timeout: 5 * time.Minute}
	for _, ic := range cfg.Interfaces {
		f, err := newIface(ic, ch)
		if err != nil {
			slog.Error("interface config error", "err", err)
			os.Exit(1)
		}
		p.ifaces = append(p.ifaces, f)
		slog.Info("interface ready", "name", ic.Name, "ip", ic.IP)
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Health probes keep per-interface RTT/loss fresh so the latency strategy
	// can fail over between NICs dynamically. In anonymity mode they measure
	// the first hop, which is the only per-NIC path that exists.
	for _, f := range p.ifaces {
		go probeLoop(ctx, f, cfg.Probe, ch)
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	slog.Info("proxy listening", "addr", cfg.Listen, "strategy", cfg.Strategy,
		"ifaces", len(p.ifaces), "chain_depth", ch.depth())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
	for _, f := range p.ifaces {
		slog.Info("iface totals", "name", f.cfg.Name, "bytes", f.bytes.Load())
	}
}
