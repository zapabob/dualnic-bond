package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func makeIfaces(t *testing.T, ips ...string) []*iface {
	t.Helper()
	var out []*iface
	for i, ip := range ips {
		f, err := newIface(ifaceConfig{Name: string(rune('a' + i)), IP: ip}, nil)
		if err != nil {
			t.Fatalf("newIface(%q): %v", ip, err)
		}
		out = append(out, f)
	}
	return out
}

func TestNewIfaceRejectsInvalidIP(t *testing.T) {
	if _, err := newIface(ifaceConfig{Name: "bad", IP: "999.1.1.1"}, nil); err == nil {
		t.Fatal("expected error for invalid IP")
	}
	if _, err := newIface(ifaceConfig{Name: "bad", IP: "not-an-ip"}, nil); err == nil {
		t.Fatal("expected error for non-IP string")
	}
}

func TestPickRoundRobin(t *testing.T) {
	ifaces := makeIfaces(t, "10.0.0.1", "10.0.0.2", "10.0.0.3")
	var rr atomic.Uint64
	var sticky atomic.Pointer[iface]
	seen := make(map[*iface]bool)
	for i := 0; i < 6; i++ {
		f := pick(ifaces, "round-robin", &rr, &sticky, probeConf{})
		if f == nil {
			t.Fatal("pick returned nil")
		}
		seen[f] = true
	}
	if len(seen) != 3 {
		t.Fatalf("round-robin should rotate across all ifaces, got %d", len(seen))
	}
}

func TestPickBalancedPrefersLeastInflight(t *testing.T) {
	ifaces := makeIfaces(t, "10.0.0.1", "10.0.0.2")
	var rr atomic.Uint64
	var sticky atomic.Pointer[iface]
	ifaces[0].inflight.Add(5)
	got := pick(ifaces, "balanced", &rr, &sticky, probeConf{})
	if got != ifaces[1] {
		t.Fatal("balanced should prefer the iface with fewer in-flight connections")
	}
	ifaces[1].inflight.Add(10)
	if got := pick(ifaces, "balanced", &rr, &sticky, probeConf{}); got != ifaces[0] {
		t.Fatal("balanced should switch back when load changes")
	}
}

func TestPickLatencyExcludesDegraded(t *testing.T) {
	ifaces := makeIfaces(t, "10.0.0.1", "10.0.0.2")
	var rr atomic.Uint64
	var sticky atomic.Pointer[iface]
	pc := probeConf{MaxRttMs: 150, MaxLossPct: 20}.normalize()
	ifaces[0].health.rttUs.Store(10_000) // 10 ms, healthy
	ifaces[1].health.rttUs.Store(5_000)  // 5 ms but...
	ifaces[1].health.lossPct.Store(100)  // ...100% loss => degraded
	for i := 0; i < 3; i++ {
		if got := pick(ifaces, "latency", &rr, &sticky, pc); got != ifaces[0] {
			t.Fatal("latency must avoid the degraded interface")
		}
	}
}

func TestPickLatencyPrefersLowerRtt(t *testing.T) {
	ifaces := makeIfaces(t, "10.0.0.1", "10.0.0.2")
	var rr atomic.Uint64
	var sticky atomic.Pointer[iface]
	pc := probeConf{MaxRttMs: 150, MaxLossPct: 20}.normalize()
	ifaces[0].health.rttUs.Store(100_000) // 100 ms
	ifaces[1].health.rttUs.Store(10_000)  // 10 ms
	if got := pick(ifaces, "latency", &rr, &sticky, pc); got != ifaces[1] {
		t.Fatal("latency should prefer the lower-RTT interface")
	}
}

func TestPickLatencyStickinessAvoidsFlapping(t *testing.T) {
	ifaces := makeIfaces(t, "10.0.0.1", "10.0.0.2")
	var rr atomic.Uint64
	var sticky atomic.Pointer[iface]
	pc := probeConf{MaxRttMs: 150, MaxLossPct: 20}.normalize()
	ifaces[0].health.rttUs.Store(10_000) // 10 ms
	ifaces[1].health.rttUs.Store(12_000) // 12 ms
	if got := pick(ifaces, "latency", &rr, &sticky, pc); got != ifaces[0] {
		t.Fatal("should pick the lower-RTT iface first")
	}
	ifaces[1].health.rttUs.Store(9_000) // 10% better: within stickiness band
	if got := pick(ifaces, "latency", &rr, &sticky, pc); got != ifaces[0] {
		t.Fatal("should keep the current iface for marginal improvements")
	}
	ifaces[1].health.rttUs.Store(2_000) // 5x better: switch
	if got := pick(ifaces, "latency", &rr, &sticky, pc); got != ifaces[1] {
		t.Fatal("should switch when the alternative is far better")
	}
}

func TestEwmaBlendsSamples(t *testing.T) {
	if got := ewma(0, 100); got != 100 {
		t.Fatalf("first sample should replace zero state, got %d", got)
	}
	if got := ewma(100, 0); got != 75 {
		t.Fatalf("EWMA weight 1/4 expected, got %d", got)
	}
}

func TestProbeConfNormalize(t *testing.T) {
	c := probeConf{}.normalize()
	if c.Target != "1.1.1.1:443" || c.IntervalMs != 5000 || c.MaxRttMs != 150 || c.MaxLossPct != 20 {
		t.Fatalf("probe defaults not applied: %+v", c)
	}
}

func TestAutoSplitEligible(t *testing.T) {
	p := &proxy{
		ifaces:    makeIfaces(t, "10.0.0.1", "10.0.0.2"),
		splitConf: fetchSplitConf{MinBytes: 1 << 20, Segments: 4},
	}
	get := func() *http.Request { return httptest.NewRequest(http.MethodGet, "http://example.com/big.bin", nil) }
	rangeOK := http.Header{"Accept-Ranges": {"bytes"}, "Content-Length": {"2000000"}}
	resp := func(h http.Header, code int) *http.Response {
		return &http.Response{StatusCode: code, Header: h}
	}

	if _, ok := p.autoSplitEligible(get(), resp(rangeOK, http.StatusOK)); !ok {
		t.Fatal("large GET with ranges should be eligible")
	}
	if _, ok := p.autoSplitEligible(get(), resp(http.Header{"Content-Length": {"2000000"}}, http.StatusOK)); ok {
		t.Fatal("missing Accept-Ranges must be ineligible")
	}
	if _, ok := p.autoSplitEligible(get(), resp(http.Header{"Accept-Ranges": {"bytes"}, "Content-Length": {"1000"}}, http.StatusOK)); ok {
		t.Fatal("small body must be ineligible")
	}
	req := get()
	req.Header.Set("Range", "bytes=0-10")
	if _, ok := p.autoSplitEligible(req, resp(rangeOK, http.StatusOK)); ok {
		t.Fatal("client Range requests must be ineligible")
	}
	if _, ok := p.autoSplitEligible(get(), resp(rangeOK, http.StatusPartialContent)); ok {
		t.Fatal("non-200 must be ineligible")
	}
	single := &proxy{ifaces: makeIfaces(t, "10.0.0.1"), splitConf: p.splitConf}
	if _, ok := single.autoSplitEligible(get(), resp(rangeOK, http.StatusOK)); ok {
		t.Fatal("single interface must be ineligible")
	}
}

func TestLoadConfigValidation(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/bad.json"
	if err := writeFile(path, `{"strategy":"nope","interfaces":[{"name":"a","ip":"10.0.0.1"}]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("expected error for unknown strategy")
	}
	path = dir + "/noif.json"
	if err := writeFile(path, `{"strategy":"balanced","interfaces":[]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("expected error for empty interfaces")
	}
	path = dir + "/ok.json"
	if err := writeFile(path, `{"strategy":"balanced","interfaces":[{"name":"a","ip":"10.0.0.1"}]}`); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.Listen != "127.0.0.1:3128" || c.FetchSplit.Segments != 4 {
		t.Fatalf("defaults not applied: %+v", c)
	}
}

func TestRemoveHopHeaders(t *testing.T) {
	h := newTestHeader(map[string][]string{
		"Connection":       {"keep-alive"},
		"Proxy-Connection": {"close"},
		"X-Custom":         {"keep"},
	})
	removeHopHeaders(h)
	if h.Get("Connection") != "" || h.Get("Proxy-Connection") != "" {
		t.Fatal("hop-by-hop headers should be removed")
	}
	if h.Get("X-Custom") != "keep" {
		t.Fatal("end-to-end headers must survive")
	}
}

func TestCountingConnAccountsBytes(t *testing.T) {
	ifaces := makeIfaces(t, "10.0.0.1")
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	c := &countingConn{Conn: client, iface: ifaces[0]}
	go server.Write([]byte("hello"))
	buf := make([]byte, 5)
	if _, err := c.Read(buf); err != nil {
		t.Fatal(err)
	}
	if got := ifaces[0].bytes.Load(); got != 5 {
		t.Fatalf("bytes accounting: got %d want 5", got)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if v := ifaces[0].inflight.Load(); v != -1 {
		t.Fatalf("inflight should be decremented once, got %d", v)
	}
}
