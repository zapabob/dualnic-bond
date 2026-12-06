// chain.go — hop planning and chained dialing.
//
// Multiple configured upstreams are treated as a candidate pool and the
// runtime chain is chosen by 0/1 knapsack planning: each hop has a cost
// (measured or declared latency) and a value (configured privacy tier), the
// chain budget is bounded by maxHops and by a total latency ceiling, and the
// planner maximises total value. The chosen hops are then dialed in sequence
// (nested CONNECT/SOCKS5), so the ISP sees only the first hop and the
// destination is resolved and reached from the exit hop.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"sync"
	"time"
)

// costBucketMs is the latency granularity of the knapsack cost dimension.
const costBucketMs int64 = 10

// chainConf bounds the planner.
type chainConf struct {
	MaxHops   int   `json:"maxHops"`   // maximum hops in the chain
	MaxCostMs int64 `json:"maxCostMs"` // total latency budget in ms
}

// normalize fills defaults. maxHops is clamped to the candidate-pool size so
// the planner never budgets for hops that do not exist.
func (c chainConf) normalize(pool int) chainConf {
	if c.MaxHops <= 0 {
		c.MaxHops = 3
	}
	if pool > 0 && c.MaxHops > pool {
		c.MaxHops = pool
	}
	if c.MaxCostMs <= 0 {
		c.MaxCostMs = 2500
	}
	return c
}

// chain is the planned hop sequence. hops[0] is contacted from the local
// host; the last hop exits toward the destination.
type chain struct {
	hops    []*upstream
	maxCost int64
}

// depth reports the number of hops in the chain.
func (ch *chain) depth() int {
	if ch == nil {
		return 0
	}
	return len(ch.hops)
}

// pinFirstHop reports whether the connection toward the first hop may be
// pinned to a physical NIC source address. Direct mode pins every dial;
// a loopback first hop (local VPN client) rejects the bind because binding a
// WAN source address makes the loopback route unreachable.
func (ch *chain) pinFirstHop(bindIP string) bool {
	if bindIP == "" {
		return false
	}
	if ch.depth() == 0 {
		return true
	}
	return !isLoopbackHost(ch.hops[0].hostPort)
}

// dial opens a connection to target through every hop in order.
//
// A handshake failure inside the chain degrades to the surviving prefix, which
// keeps the remaining hops and therefore the anonymity. Only a first-hop
// failure errors out: falling back past the last configured proxy would
// silently expose the ISP route, the exact thing chaining is meant to hide.
func (ch *chain) dial(ctx context.Context, target, bindIP string) (net.Conn, error) {
	if ch.depth() == 0 {
		return nil, errors.New("chain: no hops configured")
	}
	var lastErr error
	for depth := len(ch.hops); depth >= 1; depth-- {
		c, err := ch.dialOnce(ctx, ch.hops[:depth], target, bindIP)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if depth == 1 {
			break
		}
		slog.Warn("chain hop failed, degrading to shorter chain",
			"attempted_depth", depth, "falling_back_to", depth-1, "err", err)
	}
	return nil, lastErr
}

// dialOnce opens the chain prefix hops in order, then hands the last hop the
// real target. bindIP, when set and the first hop is not on loopback, pins
// the connection toward the first hop to a physical NIC.
func (ch *chain) dialOnce(ctx context.Context, hops []*upstream, target, bindIP string) (net.Conn, error) {
	d := &net.Dialer{Timeout: proxyDialTimeout}
	if bindIP != "" && !isLoopbackHost(hops[0].hostPort) {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(bindIP)}
	}
	conn, err := d.DialContext(ctx, "tcp", hops[0].hostPort)
	if err != nil {
		return nil, fmt.Errorf("first hop %s: %w", hops[0].hostPort, err)
	}
	for i := 1; i < len(hops); i++ {
		next, err := hops[i-1].handshake(conn, hops[i].hostPort)
		if err != nil {
			// A failed handshake returns a nil conn, so close the previous
			// hop's connection itself instead of the nil result.
			conn.Close()
			return nil, fmt.Errorf("hop %d (%s): %w", i, hops[i-1].url.Scheme, err)
		}
		conn = next
	}
	next, err := hops[len(hops)-1].handshake(conn, target)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("exit hop: %w", err)
	}
	return next, nil
}

// measureCandidates records a live connect cost per hop so the planner can
// trade hops against the latency budget. Hops whose endpoint cannot be
// reached keep no sample and are planned against their declared weight.
func measureCandidates(ctx context.Context, cands []*upstream) {
	var wg sync.WaitGroup
	for _, u := range cands {
		wg.Add(1)
		go func(u *upstream) {
			defer wg.Done()
			var best int64
			var ok bool
			for i := 0; i < 2; i++ {
				start := time.Now()
				c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", u.hostPort)
				if err != nil {
					continue
				}
				rtt := time.Since(start).Milliseconds()
				c.Close()
				ok = true
				if best == 0 || rtt < best {
					best = rtt
				}
			}
			if ok {
				u.rttMs.Store(best) // loopback hops measure 0 ms; costMs floors it at 1
				u.measured.Store(true)
			}
		}(u)
	}
	wg.Wait()
}

// planChain is the 0/1 knapsack planner: maximise total privacy value of the
// selected hop subset under a hop-count limit and a total cost ceiling. Costs
// are bucketed to costBucketMs so the table stays small; sub-bucket latency
// still costs at least one bucket.
func planChain(cands []*upstream, c chainConf) []*upstream {
	live := make([]*upstream, 0, len(cands))
	for _, u := range cands {
		if u.costMs() > 0 && u.costMs() <= c.MaxCostMs && u.value > 0 {
			live = append(live, u)
		}
	}
	if len(live) == 0 {
		// Nothing was measurable or affordable. Keep anonymity alive with the
		// cheapest candidate rather than silently going direct.
		return cheapestCandidate(cands)
	}
	if len(live) == 1 || c.MaxHops <= 1 {
		return []*upstream{bestSingle(live)}
	}

	maxHops := c.MaxHops
	if maxHops > len(live) {
		maxHops = len(live)
	}
	width := int(c.MaxCostMs/costBucketMs) + 1

	// dp[i][k][w] = best value using items i.. with k hops left and w cost
	// budget left. Reconstructed by comparing skip vs take at each cell.
	dp := make([][][]int64, len(live)+1)
	for i := range dp {
		dp[i] = make([][]int64, maxHops+1)
		for k := range dp[i] {
			dp[i][k] = make([]int64, width)
		}
	}
	for i := len(live) - 1; i >= 0; i-- {
		cw := bucketCost(live[i].costMs())
		for k := 0; k <= maxHops; k++ {
			for w := 0; w < width; w++ {
				best := dp[i+1][k][w]
				if k > 0 && cw <= int64(w) {
					if v := dp[i+1][k-1][w-int(cw)] + live[i].value; v > best {
						best = v
					}
				}
				dp[i][k][w] = best
			}
		}
	}

	var chosen []*upstream
	k, w := maxHops, width-1
	for i := 0; i < len(live) && k > 0; i++ {
		cw := bucketCost(live[i].costMs())
		if cw > 0 && cw <= int64(w) &&
			dp[i][k][w] == dp[i+1][k-1][w-int(cw)]+live[i].value &&
			dp[i][k][w] > dp[i+1][k][w] {
			chosen = append(chosen, live[i])
			k--
			w -= int(cw)
		}
	}
	if len(chosen) == 0 {
		// Unreachable with positive values, but never trade anonymity for a
		// planning corner case: fall through to the cheapest affordable hop.
		return cheapPrefix(live, 1)
	}
	return chosen
}

// bucketCost rounds a latency cost up into cost buckets, so a sub-bucket hop
// still consumes at least one bucket of budget.
func bucketCost(costMs int64) int64 {
	if costMs <= 0 {
		return 0
	}
	return (costMs + costBucketMs - 1) / costBucketMs
}

// cheapestCandidate returns the cheapest affordable pool member, used when
// the planner cannot find a budget-valid selection.
func cheapestCandidate(cands []*upstream) []*upstream {
	best := (*upstream)(nil)
	var bestCost int64
	for _, u := range cands {
		c := u.costMs()
		if c <= 0 {
			continue
		}
		if best == nil || c < bestCost {
			best, bestCost = u, c
		}
	}
	if best == nil {
		return nil
	}
	return []*upstream{best}
}

// cheapPrefix returns the len cheapest hops of c.
func cheapPrefix(c []*upstream, n int) []*upstream {
	if n >= len(c) {
		return c
	}
	sorted := append([]*upstream(nil), c...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].costMs() < sorted[j].costMs()
	})
	return sorted[:n]
}

// bestSingle returns the highest-value hop, breaking ties on lower cost. It is
// the answer when the hop budget allows exactly one hop.
func bestSingle(c []*upstream) *upstream {
	best := c[0]
	for _, u := range c[1:] {
		if u.value > best.value || (u.value == best.value && u.costMs() < best.costMs()) {
			best = u
		}
	}
	return best
}

// orderChain sorts the selection so the least value-dense hop is contacted
// first (what the ISP sees) and the densest hop exits toward the destination
// (what the destination sees: the exit address is the one that gets logged).
func orderChain(sel []*upstream) []*upstream {
	sort.SliceStable(sel, func(i, j int) bool {
		return density(sel[i]) < density(sel[j])
	})
	return sel
}

// density is privacy value per unit of latency cost.
func density(u *upstream) float64 {
	return float64(u.value) / float64(max(u.costMs(), 1))
}

// buildChain parses all configured candidate hops, measures them, plans the
// chain and orders it. It returns nil only when no hop is configured, which
// keeps the direct, non-anonymous default behaviour.
func buildChain(ctx context.Context, ups []upstreamConfig, c chainConf, single string) (*chain, error) {
	var cfgs []upstreamConfig
	seen := map[string]bool{}
	if single != "" {
		cfgs = append(cfgs, upstreamConfig{Proxy: single})
		seen[single] = true
	}
	for _, u := range ups {
		if u.Proxy == "" || seen[u.Proxy] {
			continue
		}
		seen[u.Proxy] = true
		cfgs = append(cfgs, u)
	}
	if len(cfgs) == 0 {
		return nil, nil
	}
	var pool []*upstream
	for _, cfg := range cfgs {
		u, err := parseUpstream(cfg)
		if err != nil {
			return nil, err
		}
		pool = append(pool, u)
	}
	if len(pool) == 1 {
		slog.Info("anonymity mode: single hop", "proxy", pool[0].hostPort)
		return &chain{hops: pool, maxCost: c.MaxCostMs}, nil
	}

	measureCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	measureCandidates(measureCtx, pool)

	c = c.normalize(len(pool))
	planned := planChain(pool, c)
	if len(planned) == 0 {
		return nil, errors.New("chain: no usable hop; refusing to fall back to a direct connection")
	}
	planned = orderChain(planned)
	var totalCost, totalValue int64
	var names []string
	for _, u := range planned {
		totalCost += u.costMs()
		totalValue += u.value
		names = append(names, u.hostPort)
	}
	slog.Info("anonymity chain planned",
		"hops", names, "depth", len(planned),
		"total_cost_ms", totalCost, "total_value", totalValue,
		"max_cost_ms", c.MaxCostMs)
	return &chain{hops: planned, maxCost: c.MaxCostMs}, nil
}
