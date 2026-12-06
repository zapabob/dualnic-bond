package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func mkHop(t *testing.T, proxy string, value, weight int64) *upstream {
	t.Helper()
	u, err := parseUpstream(upstreamConfig{Proxy: proxy, Value: value, Weight: weight})
	if err != nil {
		t.Fatalf("parseUpstream(%q): %v", proxy, err)
	}
	return u
}

func hopAddrs(hops []*upstream) []string {
	out := make([]string, len(hops))
	for i, h := range hops {
		out[i] = h.hostPort
	}
	return out
}

func TestPlanChainKnapsack(t *testing.T) {
	a := mkHop(t, "socks5://10.0.0.1:1080", 60, 100)
	b := mkHop(t, "socks5://10.0.0.2:1080", 100, 200)
	c := mkHop(t, "socks5://10.0.0.3:1080", 120, 300)
	pool := []*upstream{a, b, c}

	got := planChain(pool, chainConf{MaxHops: 2, MaxCostMs: 500}.normalize(3))
	if strings.Join(hopAddrs(got), ",") != "10.0.0.2:1080,10.0.0.3:1080" {
		t.Fatalf("2-hop budget should pick the two best-value hops, got %v", hopAddrs(got))
	}
	got = planChain(pool, chainConf{MaxHops: 1, MaxCostMs: 500}.normalize(3))
	if len(got) != 1 || got[0].hostPort != "10.0.0.3:1080" {
		t.Fatalf("single hop should pick the highest value, got %v", hopAddrs(got))
	}
	got = planChain(pool, chainConf{MaxHops: 2, MaxCostMs: 250}.normalize(3))
	if len(got) != 1 || got[0].hostPort != "10.0.0.2:1080" {
		t.Fatalf("tight budget admits only the best single hop that fits, got %v", hopAddrs(got))
	}
	got = planChain(pool, chainConf{MaxHops: 3, MaxCostMs: 700}.normalize(3))
	if len(got) != 3 {
		t.Fatalf("3-hop budget should chain all candidates, got %v", hopAddrs(got))
	}
}

func TestPlanChainBucketGranularity(t *testing.T) {
	a := mkHop(t, "socks5://10.0.0.1:1080", 60, 1)
	b := mkHop(t, "socks5://10.0.0.2:1080", 70, 1)
	pool := []*upstream{a, b}

	got := planChain(pool, chainConf{MaxHops: 2, MaxCostMs: 10}.normalize(2))
	if len(got) != 1 || got[0].hostPort != "10.0.0.2:1080" {
		t.Fatalf("one bucket admits one hop, got %v", hopAddrs(got))
	}
	got = planChain(pool, chainConf{MaxHops: 2, MaxCostMs: 20}.normalize(2))
	if len(got) != 2 {
		t.Fatalf("two buckets admit both hops, got %v", hopAddrs(got))
	}
}

func TestPlanChainKeepsAnonymityWhenNothingAffordable(t *testing.T) {
	a := mkHop(t, "socks5://10.0.0.1:1080", 100, 5000)
	got := planChain([]*upstream{a}, chainConf{MaxHops: 3, MaxCostMs: 100}.normalize(1))
	if len(got) != 1 || got[0].hostPort != "10.0.0.1:1080" {
		t.Fatalf("over-budget pool must still keep one hop instead of going direct, got %v", hopAddrs(got))
	}
}

func TestOrderChainExitIsDensest(t *testing.T) {
	cheap := mkHop(t, "socks5://10.0.0.1:1080", 100, 100) // density 1.0
	dense := mkHop(t, "socks5://10.0.0.2:1080", 100, 50)  // density 2.0
	got := orderChain([]*upstream{dense, cheap})
	if got[0].hostPort != "10.0.0.1:1080" || got[1].hostPort != "10.0.0.2:1080" {
		t.Fatalf("densest hop must exit last, got %v", hopAddrs(got))
	}
}

func TestChainDialThroughTwoHops(t *testing.T) {
	echo := newEchoServer(t)
	defer echo.Close()
	hopA := newFakeSOCKS5(t)
	hopA.forward = true
	hopB := newFakeSOCKS5(t)
	hopB.forward = true

	ch := &chain{hops: []*upstream{
		mkHop(t, "socks5://"+hopA.addr(), 60, 10),
		mkHop(t, "socks5://"+hopB.addr(), 100, 10),
	}}
	port := echo.Addr().(*net.TCPAddr).Port
	target := net.JoinHostPort("localhost", itoa(port))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := ch.dial(ctx, target, "")
	if err != nil {
		t.Fatalf("chain dial: %v", err)
	}
	defer c.Close()
	if got := hopA.nextReceived(t); got != hopB.addr() {
		t.Fatalf("first hop must dial the second hop, got %q", got)
	}
	// The exit hop receives the destination as a name: DNS happens at the
	// proxy, so the ISP never sees it.
	if got := hopB.nextReceived(t); got != target {
		t.Fatalf("exit hop must receive the destination as a host name, got %q want %q", got, target)
	}
	if _, err := c.Write([]byte("hop")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := readFull(c, buf); err != nil {
		t.Fatalf("read through two hops: %v", err)
	}
	if string(buf) != "hop" {
		t.Fatalf("echo mismatch through the chain: %q", buf)
	}
}

func TestChainDialDegradesToSurvivingPrefix(t *testing.T) {
	echo := newEchoServer(t)
	defer echo.Close()
	hopA := newFakeSOCKS5(t)
	hopA.forward = true
	dead := mkHop(t, "socks5://127.0.0.1:1", 100, 10)

	ch := &chain{hops: []*upstream{mkHop(t, "socks5://"+hopA.addr(), 60, 10), dead}}
	port := echo.Addr().(*net.TCPAddr).Port
	target := net.JoinHostPort("localhost", itoa(port))

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	c, err := ch.dial(ctx, target, "")
	if err != nil {
		t.Fatalf("chain must degrade to the surviving prefix, got %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("ok!")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := readFull(c, buf); err != nil {
		t.Fatalf("read through surviving hop: %v", err)
	}
	if string(buf) != "ok!" {
		t.Fatalf("echo mismatch: %q", buf)
	}
}

func TestDialViaChainNeverFallsBackDirect(t *testing.T) {
	p := &proxy{
		ifaces:   makeIfaces(t, "127.0.0.1"),
		strategy: "round-robin",
		chain:    &chain{hops: []*upstream{mkHop(t, "socks5://127.0.0.1:1", 100, 10)}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := p.dialBound(ctx, "127.0.0.1:9"); err == nil {
		t.Fatal("a dead chain must fail the dial")
	} else if !strings.Contains(err.Error(), "no direct fallback") {
		t.Fatalf("direct fallback must be refused, got %v", err)
	}
}

func TestNewIfaceRoutesThroughChain(t *testing.T) {
	echo := newEchoServer(t)
	defer echo.Close()
	hopA := newFakeSOCKS5(t)
	hopA.forward = true
	hopB := newFakeSOCKS5(t)
	hopB.forward = true
	ch := &chain{hops: []*upstream{
		mkHop(t, "socks5://"+hopA.addr(), 60, 1),
		mkHop(t, "socks5://"+hopB.addr(), 100, 1),
	}}
	// A WAN source address must not break reaching a loopback hop.
	f, err := newIface(ifaceConfig{Name: "wan", IP: "10.0.0.1"}, ch)
	if err != nil {
		t.Fatal(err)
	}
	port := echo.Addr().(*net.TCPAddr).Port
	target := net.JoinHostPort("localhost", itoa(port))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := f.transport.DialContext(ctx, "tcp", target)
	if err != nil {
		t.Fatalf("transport dial through chain: %v", err)
	}
	defer c.Close()
	if got := hopB.nextReceived(t); got != target {
		t.Fatalf("exit hop target mismatch: %q", got)
	}
}

func TestBuildChainPlansAndOrders(t *testing.T) {
	hopA := newFakeSOCKS5(t)
	hopB := newFakeSOCKS5(t)
	ups := []upstreamConfig{
		{Proxy: "socks5://" + hopA.addr(), Value: 60},
		{Proxy: "socks5://" + hopB.addr(), Value: 100},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ch, err := buildChain(ctx, ups, chainConf{MaxHops: 3, MaxCostMs: 5000}, "")
	if err != nil {
		t.Fatalf("buildChain: %v", err)
	}
	if ch.depth() != 2 {
		t.Fatalf("both live hops should be chained, got %v", hopAddrs(ch.hops))
	}
	// The densest hop must exit toward the destination. Measured latency
	// differs per hop, so assert the ordering rather than a fixed winner.
	if density(ch.hops[1]) < density(ch.hops[0]) {
		t.Fatalf("the densest hop must be the exit, got %v (densities %v, %v)",
			hopAddrs(ch.hops), density(ch.hops[0]), density(ch.hops[1]))
	}
}

func TestBuildChainSingleHopShorthand(t *testing.T) {
	hopA := newFakeSOCKS5(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ch, err := buildChain(ctx, nil, chainConf{}, "socks5://"+hopA.addr())
	if err != nil {
		t.Fatalf("buildChain single: %v", err)
	}
	if ch.depth() != 1 || ch.hops[0].hostPort != hopA.addr() {
		t.Fatalf("single-hop shorthand must produce a one-hop chain, got %v", hopAddrs(ch.hops))
	}
}

func TestBuildChainDeduplicatesShorthand(t *testing.T) {
	hopA := newFakeSOCKS5(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ch, err := buildChain(ctx, []upstreamConfig{{Proxy: "socks5://" + hopA.addr(), Value: 70}},
		chainConf{}, "socks5://"+hopA.addr())
	if err != nil {
		t.Fatalf("buildChain: %v", err)
	}
	if ch.depth() != 1 {
		t.Fatalf("duplicate hop must be deduplicated, got %v", hopAddrs(ch.hops))
	}
}

func TestLoadConfigUpstreamsAndLoopbackGate(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := dir + "/c.json"
		if err := writeFile(p, body); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := `{"listen":"127.0.0.1:3128","strategy":"balanced","interfaces":[{"name":"a","ip":"127.0.0.1"}],
		"upstreams":[{"proxy":"socks5://127.0.0.1:9050","value":80,"weight":50}],
		"chain":{"maxHops":2,"maxCostMs":800}}`
	c, err := loadConfig(write(ok))
	if err != nil {
		t.Fatalf("valid upstream config: %v", err)
	}
	if len(c.hops) != 1 || c.hops[0].hostPort != "127.0.0.1:9050" {
		t.Fatalf("upstream pool not parsed: %+v", c.hops)
	}
	if c.Chain.MaxHops != 2 || c.Chain.MaxCostMs != 800 {
		t.Fatalf("chain bounds not preserved: %+v", c.Chain)
	}
	bad := `{"listen":"0.0.0.0:3128","strategy":"balanced","interfaces":[{"name":"a","ip":"127.0.0.1"}],
		"upstreams":[{"proxy":"socks5://127.0.0.1:9050"}]}`
	if _, err := loadConfig(write(bad)); err == nil {
		t.Fatal("non-loopback listen must be rejected")
	}
	badScheme := `{"listen":"127.0.0.1:3128","strategy":"balanced","interfaces":[{"name":"a","ip":"127.0.0.1"}],
		"upstreams":[{"proxy":"gopher://127.0.0.1:70"}]}`
	if _, err := loadConfig(write(badScheme)); err == nil {
		t.Fatal("bad upstream scheme must be rejected")
	}
}

func TestFetchStripsCredentialsTowardDestination(t *testing.T) {
	var (
		mu    sync.Mutex
		gotHd http.Header
	)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHd = r.Header.Clone()
		mu.Unlock()
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes 0-0/64")
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		w.Write([]byte("hello world"))
	}))
	defer origin.Close()

	u, _ := url.Parse(origin.URL)
	u.Path = "/file.bin"
	p := &proxy{
		ifaces:    makeIfaces(t, "127.0.0.1"),
		strategy:  "round-robin",
		splitConf: fetchSplitConf{MinBytes: 1, Segments: 1, ProbeTimeout: 3000},
	}
	req := httptest.NewRequest(http.MethodGet, "/fetch?url="+url.QueryEscape(u.String()), nil)
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Accept", "text/*")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch status %d: %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHd.Get("Cookie") != "" {
		t.Fatalf("caller Cookie must not be forwarded, got %q", gotHd.Get("Cookie"))
	}
	if gotHd.Get("Authorization") != "" {
		t.Fatalf("caller Authorization must not be forwarded, got %q", gotHd.Get("Authorization"))
	}
	if gotHd.Get("Accept") != "text/*" {
		t.Fatalf("allowlisted Accept header must survive, got %q", gotHd.Get("Accept"))
	}
}
