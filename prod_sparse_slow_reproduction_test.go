/*
 * Copyright 2023 the taskgo project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package taskgo

import (
	"context"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This file pins the production bizapp goroutine-spike scenario observed on
// 2026-11-26 (see the prod diagnosis): a flood of sub-millisecond fast tasks plus
// a SPARSE handful of multi-second slow tasks (club UpdateClub runs >=2 serial
// WordFilter checks, ~5s; CreateClub ~2.5s; WordFilter ~1.6s, all at ~0.05-1.8
// QPS). The legitimate concurrent slow-task demand is only ~2 workers beyond the
// base, yet the live worker count (running+idle, the gauge Prometheus sees)
// sawtoothed 3k<->14916 with ~14352 idle workers at the peak.
//
// The sizer sizes workers from the BACKLOG and a self-inflating mean, not from
// the slow-task concurrency: stall doubling grows target by min(backlog, target)
// (sizer.go:193); the demand term (rate+backlog/drainNanos)*mean asks for enough
// workers to drain the backlog in 4ms (sizer.go:251); and winWork counts
// max(running, target) (sizer.go:210) so once the target grows while workers sit
// idle, the mean inflates and the next backlog pulse is amplified further. A
// transient backlog spike (in prod, a synchronized resource-tick sweep) therefore
// ratchets the pool to workers proportional to the backlog, orders of magnitude
// beyond the few slow tasks that actually need compensating. They park and the
// janitor reclaims them: pure churn, no throughput or latency benefit (schedule
// latency stayed 5-8ms).
//
// The test drives that profile through the real queue and asserts the live worker
// peak stays on the order of base + the slow concurrency. On the unbraked sizer it
// does not: the peak tracks the backlog and overshoots by orders of magnitude.

// sparseSlowProfile is the scaled-down production workload. Absolute times are
// shortened so the test runs in seconds, but the SHAPE is preserved: fast tasks
// dominate arrivals, slow tasks are sparse and long relative to fast ones, and
// the slow concurrency is tiny compared to the worker cap and the fast backlog.
type sparseSlowProfile struct {
	base        int           // soft worker target (one per P in prod)
	slow        int           // slow tasks per arrival (prod legit demand ~2)
	slowHold    time.Duration // how long a slow task blocks (prod ~1.6-5s)
	slowEvery   time.Duration // interval between slow-task arrivals (sparse)
	fastRate    int           // fast tasks per burst
	fastCost    time.Duration // per-fast-task work
	fastBursts  int           // number of fast bursts
	fastPeriod  time.Duration // wall time between fast bursts
	concurrency int           // hard worker cap (prod 100000)
}

func prodSparseSlowProfile() sparseSlowProfile {
	return sparseSlowProfile{
		base:        8,
		slow:        2,
		slowHold:    300 * time.Millisecond,
		slowEvery:   50 * time.Millisecond,
		fastRate:    2000,
		fastCost:    100 * time.Microsecond,
		fastBursts:  60,
		fastPeriod:  25 * time.Millisecond,
		concurrency: 100000,
	}
}

func envProfile() sparseSlowProfile {
	p := prodSparseSlowProfile()
	atoi := func(key string, dst *int) {
		if v := os.Getenv(key); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
			}
		}
	}
	atoi("TG_SLOW", &p.slow)
	atoi("TG_FAST", &p.fastRate)
	atoi("TG_BURSTS", &p.fastBursts)
	atoi("TG_BASE", &p.base)
	if v := os.Getenv("TG_FASTCOST_US"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			p.fastCost = time.Duration(n) * time.Microsecond
		}
	}
	return p
}

// runSparseSlow drives the profile through a real queue while sampling the live
// worker count, and returns the peak live count and the peak running count.
func runSparseSlow(t *testing.T, p sparseSlowProfile) (peakLive, peakRunning int) {
	t.Helper()
	q := New(WithConcurrency(p.concurrency), WithMaxIdle(time.Second))
	q.setBaseForTest(int64(p.base))

	// Sparse slow tasks block on a shared release channel, holding their workers
	// for slowHold like a serial WordFilter chain. They are the only legitimate
	// reason to grow past the base.
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	defer release()
	var slowInFlight, peakSlow int64
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		ticker := time.NewTicker(p.slowEvery)
		defer ticker.Stop()
		deadline := time.After(time.Duration(p.fastBursts) * p.fastPeriod)
		for {
			select {
			case <-deadline:
				return
			case <-ticker.C:
				for i := 0; i < p.slow; i++ {
					q.Push(func() {
						n := atomic.AddInt64(&slowInFlight, 1)
						for {
							old := atomic.LoadInt64(&peakSlow)
							if n <= old || atomic.CompareAndSwapInt64(&peakSlow, old, n) {
								break
							}
						}
						select {
						case <-releaseSlow:
						case <-time.After(p.slowHold):
						}
						atomic.AddInt64(&slowInFlight, -1)
					})
				}
			}
		}
	}()

	sampler := newLiveSampler(time.Millisecond, q.liveCount)
	sampler.start()
	runSampler := newLiveSampler(time.Millisecond, q.runningCount)
	runSampler.start()

	// Periodic fast-task sweeps (prod: resource-tick slots) create recurring
	// backlog pulses; between pulses the target lingers and workers idle, which
	// is what lets the mean self-inflate and ratchet.
	var completed int64
	total := int64(p.fastBursts) * int64(p.fastRate)
	ticker := time.NewTicker(p.fastPeriod)
	defer ticker.Stop()
	for b := 0; b < p.fastBursts; b++ {
		for i := 0; i < p.fastRate; i++ {
			q.Push(func() {
				busyFor(p.fastCost)
				atomic.AddInt64(&completed, 1)
			})
		}
		if b < p.fastBursts-1 {
			<-ticker.C
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for atomic.LoadInt64(&completed) < total && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	release()
	<-slowDone

	liveSamples := sampler.stop()
	runSamples := runSampler.stop()
	if err := q.Stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	for _, v := range liveSamples {
		if v > peakLive {
			peakLive = v
		}
	}
	for _, v := range runSamples {
		if v > peakRunning {
			peakRunning = v
		}
	}
	t.Logf("base=%d slow=%d hold=%v fast=%d@%v x%d/%v | peakLive=%d peakRunning=%d peakSlow=%d done=%d/%d",
		p.base, p.slow, p.slowHold, p.fastRate, p.fastCost, p.fastBursts, p.fastPeriod,
		peakLive, peakRunning, atomic.LoadInt64(&peakSlow), atomic.LoadInt64(&completed), total)
	return peakLive, peakRunning
}

// TestProdSparseSlowOverexpansion pins the production scenario: with only a
// couple of concurrent slow tasks, the live worker peak must stay on the order of
// base + slow concurrency, not track the fast backlog and explode to thousands.
// The bound is generous (8x the slow concurrency plus slack) so it only fails on
// a real overshoot.
func TestProdSparseSlowOverexpansion(t *testing.T) {
	if os.Getenv("TASKGO_RUN_PROD_REPRO") != "1" {
		t.Skip("set TASKGO_RUN_PROD_REPRO=1 to run the prod over-expansion reproduction (scheduler-dependent)")
	}
	p := envProfile()
	peakLive, peakRunning := runSparseSlow(t, p)

	bound := p.base + p.slow*8 + 64
	if peakLive > bound {
		t.Errorf("goroutine over-expansion reproduced: peak live workers = %d (peak running = %d), want <= %d "+
			"(base=%d, slow concurrency=%d); the sizer spawned ~%dx the legitimate slow-task demand",
			peakLive, peakRunning, bound, p.base, p.slow, peakLive/(p.base+p.slow))
	}
}

// TestProdSparseSlowTrace is an env-gated aid: it logs every sizer growth event
// (mean, throughput x, arrival rate, backlog, target->next) during a short run,
// to identify which path drives the overshoot.
func TestProdSparseSlowTrace(t *testing.T) {
	if os.Getenv("TG_TRACE") != "1" {
		t.Skip("set TG_TRACE=1 to trace sizer growth")
	}
	var mu sync.Mutex
	events := 0
	sizerDebug = func(s *sizer, now int64, mean, x, rate float64, backlog, target, next int64) {
		mu.Lock()
		defer mu.Unlock()
		if events < 60 {
			events++
			t.Logf("WIN t=%dms mean=%.3fms x=%.0f/s rate=%.0f/s backlog=%d target=%d next=%d want=%.0f",
				now/1e6, mean/1e6, x*1e9, rate*1e9, backlog, target, next, (rate+float64(backlog)/drainNanos)*mean)
		}
	}
	defer func() { sizerDebug = nil }()
	p := prodSparseSlowProfile()
	p.fastBursts = 30
	runSparseSlow(t, p)
}

// TestProdSparseSlowSweep is an env-gated exploration aid: it runs a grid of
// fast-task costs and slow concurrencies and logs the peaks, to find the regime
// that reproduces the production overshoot and to show whether the slow tasks
// amplify it beyond the fast backlog alone.
func TestProdSparseSlowSweep(t *testing.T) {
	if os.Getenv("TG_SWEEP") != "1" {
		t.Skip("set TG_SWEEP=1 to run the parameter sweep")
	}
	for _, cost := range []time.Duration{100 * time.Microsecond, 500 * time.Microsecond, time.Millisecond} {
		for _, slow := range []int{0, 2, 8} {
			p := prodSparseSlowProfile()
			p.fastCost = cost
			p.slow = slow
			peak, run := runSparseSlow(t, p)
			t.Logf("SWEEP cost=%v slow=%d => peakLive=%d peakRunning=%d", cost, slow, peak, run)
		}
	}
}
