// probe.go — per-interface RTT/loss health probing and EWMA bookkeeping.
//
// Each configured interface gets a background probe loop that opens a TCP
// connection to a probe target through that interface's source address and
// records the connect round-trip time. EWMA smoothes samples; a picker using
// the "latency" strategy avoids interfaces whose EWMA RTT or loss exceeds the
// configured thresholds, which implements RTT-driven dynamic failover.
package main

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"time"
)

// probeConf controls the health probing cadence and degradation thresholds.
type probeConf struct {
	Target     string `json:"target"`     // host:port for TCP connect probes
	IntervalMs int    `json:"intervalMs"` // probe cadence in milliseconds
	MaxRttMs   int    `json:"maxRttMs"`   // EWMA RTT above this marks an iface degraded
	MaxLossPct int    `json:"maxLossPct"` // EWMA loss above this marks an iface degraded
}

// normalize fills zero-valued fields with operational defaults.
func (c probeConf) normalize() probeConf {
	if c.Target == "" {
		c.Target = "1.1.1.1:443"
	}
	if c.IntervalMs <= 0 {
		c.IntervalMs = 5000
	}
	if c.MaxRttMs <= 0 {
		c.MaxRttMs = 150
	}
	if c.MaxLossPct <= 0 {
		c.MaxLossPct = 20
	}
	return c
}

// health holds smoothed per-interface quality signals. All fields are atomics
// because the probe loop writes them while pickers read them concurrently.
type health struct {
	rttUs    atomic.Int64 // EWMA TCP-connect RTT in microseconds; 0 = no sample yet
	lossPct  atomic.Int64 // EWMA loss in whole percent
	degraded atomic.Bool  // current classification, used to log transitions only
	probesOK atomic.Int64 // successful probe counter (observability)
}

// healthy reports whether the interface currently qualifies for routing.
func (h *health) healthy(maxRtt time.Duration, maxLossPct int64) bool {
	if h.lossPct.Load() > maxLossPct {
		return false
	}
	if v := h.rttUs.Load(); v > 0 && time.Duration(v)*time.Microsecond > maxRtt {
		return false
	}
	return true
}

// ewma blends a new sample into the running average with weight 1/4.
func ewma(old, sample int64) int64 {
	if old == 0 {
		return sample
	}
	return old*3/4 + sample/4
}

// probeLoop measures TCP-connect RTT through the interface's bound source
// address until ctx is cancelled. State transitions are logged once, not per
// sample, to keep the log useful under sustained degradation.
//
// In anonymity mode the target is the first chain hop: once all egress leaves
// through the chain, that is the only per-NIC path traffic actually uses, so
// probing an internet address would measure a route no request travels.
func probeLoop(ctx context.Context, f *iface, cfg probeConf, ch *chain) {
	interval := time.Duration(cfg.IntervalMs) * time.Millisecond
	timeout := interval
	if timeout < 3*time.Second {
		timeout = 3 * time.Second
	}
	target := cfg.Target
	if ch.depth() > 0 {
		target = ch.hops[0].hostPort
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	runProbe := func() {
		start := time.Now()
		d := net.Dialer{
			Timeout: timeout,
		}
		// Pinning a WAN source address toward a loopback hop would break
		// routing, so the bind is skipped exactly in that case.
		if ch.pinFirstHop(f.cfg.IP) {
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(f.cfg.IP)}
		}
		c, err := d.DialContext(ctx, "tcp", target)
		rtt := time.Since(start)
		if err == nil {
			c.Close()
		}
		switch {
		case err != nil:
			h := f.health
			prev := h.degraded.Load()
			h.lossPct.Store(ewma(h.lossPct.Load(), 100))
			h.classify(cfg, f, prev)
		default:
			h := f.health
			prev := h.degraded.Load()
			h.probesOK.Add(1)
			h.lossPct.Store(ewma(h.lossPct.Load(), 0))
			h.rttUs.Store(ewma(h.rttUs.Load(), rtt.Microseconds()))
			h.classify(cfg, f, prev)
		}
	}
	runProbe() // first sample immediately so the picker starts informed
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runProbe()
		}
	}
}

// classify updates the degraded flag and logs the transition exactly once.
func (h *health) classify(cfg probeConf, f *iface, prev bool) {
	now := h.healthy(time.Duration(cfg.MaxRttMs)*time.Millisecond, int64(cfg.MaxLossPct))
	h.degraded.Store(!now)
	if prev != !now {
		if now {
			slog.Info("iface recovered", "iface", f.cfg.Name,
				"rtt_ms", h.rttUs.Load()/1000, "loss_pct", h.lossPct.Load())
		} else {
			slog.Warn("iface degraded", "iface", f.cfg.Name,
				"rtt_ms", h.rttUs.Load()/1000, "loss_pct", h.lossPct.Load())
		}
	}
}
