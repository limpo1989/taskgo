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

package benchmarks

import (
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This file ports the scenario suite of the taskpool comparison benchmarks
// (github.com/lesismal/fib/taskpool/benchmark) so taskgo with and without
// worker reuse runs the same loads those pools are compared with:
//
//   - Handoff        one submitter, one task at a time, waiting for each: the
//     round trip of a lightly loaded server.
//   - ParallelTiny   every P submits empty tasks at once: contention on the
//     pool itself.
//   - LoopCPUShort   GOMAXPROCS/4 submitters, as event loops, feeding
//     CPU-bound tasks of ~50 rounds.
//   - LoopCPULong    the same with ~2000 rounds.
//   - LoopBlocking   the same with tasks that sleep 1ms: how fast the pool
//     fans out.
//   - LoopMixed      one task in ten sleeps 500µs, the rest spin 500 rounds.
//   - Bursts         rounds of 256 short tasks with a 2ms idle gap, left out
//     of the timing: reuse of warm workers.
//
// Each reports ns/op and cpu-ns/op, the process CPU time spent per task.
// Run from this directory:
//
//	go test -run '^$' -bench 'BenchmarkScenarios' -benchtime 1s

// scenarioCeiling is the concurrency limit every engine gets, the default of
// the taskpool suite the scenarios come from: 1000 workers per P.
func scenarioCeiling() int { return 1000 * runtime.GOMAXPROCS(0) }

// scenarios lists the loads in the order the suite runs them.
var scenarios = []struct {
	name string
	run  func(b *testing.B, p pool)
}{
	{"Handoff", scenarioHandoff},
	{"ParallelTiny", scenarioParallelTiny},
	{"LoopCPUShort", func(b *testing.B, p pool) { scenarioLoops(b, p, func() { scenarioSpin(50) }) }},
	{"LoopCPULong", func(b *testing.B, p pool) { scenarioLoops(b, p, func() { scenarioSpin(2000) }) }},
	{"LoopBlocking", func(b *testing.B, p pool) { scenarioLoops(b, p, func() { time.Sleep(time.Millisecond) }) }},
	{"LoopMixed", scenarioLoopMixed},
	{"Bursts", scenarioBursts},
	{"ProdSparseSlow", scenarioProdSparseSlow},
	{"SlowFanout", scenarioSlowFanout},
	{"FastBurst", scenarioFastBurst},
	{"MixedIOJitter", scenarioMixedIOJitter},
	{"LingeringBurst", scenarioLingeringBurst},
}

// BenchmarkScenarios runs every load against every engine, as
// BenchmarkScenarios/<scenario>/<engine>. Engines without worker reuse park
// nothing; the taskgo-Reuse engine parks its workers for a second, as the
// taskpool suite configures the pools it compares.
func BenchmarkScenarios(b *testing.B) {
	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			for _, eng := range engines() {
				b.Run(eng.name, func(b *testing.B) {
					p := eng.make(scenarioCeiling())
					defer p.stop()
					runtime.GC()
					peak := samplePeakGoroutines(runtime.NumGoroutine())
					start := cpuTime()
					b.ResetTimer()
					sc.run(b, p)
					b.StopTimer()
					b.ReportMetric(float64(cpuTime()-start)/float64(b.N), "cpu-ns/op")
					b.ReportMetric(float64(peak.stop()), "peak-goroutines")
				})
			}
		})
	}
}

var scenarioSink atomic.Uint64

// scenarioSpin burns CPU for n rounds of a generator the compiler cannot
// drop, the task shape of the CPU-bound loads.
func scenarioSpin(n int) {
	x := uint64(n)
	for i := 0; i < n; i++ {
		x = x*6364136223846793005 + 1442695040888963407
	}
	scenarioSink.Add(x & 1)
}

// scenarioHandoff submits one task at a time and waits for it: the latency of
// a lightly loaded server.
func scenarioHandoff(b *testing.B, p pool) {
	done := make(chan struct{})
	for i := 0; i < b.N; i++ {
		p.submit(func() { done <- struct{}{} })
		<-done
	}
}

// scenarioParallelTiny has every P submit empty tasks at once: raw contention
// on the pool's own structures.
func scenarioParallelTiny(b *testing.B, p pool) {
	var wg sync.WaitGroup
	wg.Add(b.N)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			p.submit(wg.Done)
		}
	})
	wg.Wait()
}

// scenarioLoops submits b.N tasks from GOMAXPROCS/4 goroutines, as an
// engine's event loops do, and waits for them all.
func scenarioLoops(b *testing.B, p pool, task func()) {
	n := max(1, runtime.GOMAXPROCS(0)/4)
	per := (b.N + n - 1) / n
	var wg sync.WaitGroup
	wg.Add(per * n)
	f := func() { task(); wg.Done() }
	for l := 0; l < n; l++ {
		go func() {
			for i := 0; i < per; i++ {
				p.submit(f)
			}
		}()
	}
	wg.Wait()
}

// scenarioLoopMixed is scenarioLoops with one task in ten blocking for 500µs
// and the rest CPU-bound.
func scenarioLoopMixed(b *testing.B, p pool) {
	var count atomic.Uint64
	scenarioLoops(b, p, func() {
		if count.Add(1)%10 == 0 {
			time.Sleep(500 * time.Microsecond)
		} else {
			scenarioSpin(500)
		}
	})
}

// scenarioBursts submits rounds of 256 short tasks separated by an idle gap,
// which is left out of the timing. A pool that parks or lingers its workers
// serves the next round from warm goroutines; one that retires them at once
// forks again.
func scenarioBursts(b *testing.B, p pool) {
	const round, gap = 256, 2 * time.Millisecond
	var wg sync.WaitGroup
	f := func() { scenarioSpin(200); wg.Done() }
	for done := 0; done < b.N; done += round {
		wg.Add(round)
		for i := 0; i < round; i++ {
			p.submit(f)
		}
		wg.Wait()
		b.StopTimer()
		time.Sleep(gap)
		b.StartTimer()
	}
}

// scenarioProdSparseSlow is the production bizapp profile behind the goroutine
// spike: periodic bursts of sub-millisecond fast tasks (a resource-tick sweep)
// plus a sparse trickle of long blocking slow tasks (club UpdateClub runs serial
// WordFilter checks, ~5s in prod, scaled down here). The legitimate slow-task
// concurrency is tiny, so the peak-goroutines metric exposes whether the pool
// sizes to the load or over-expands to the transient backlog. Fast tasks make up
// b.N; slow tasks arrive on a wall-clock ticker while the bursts run. Watch
// peak-goroutines, not ns/op, when tuning the sizer for this load.
func scenarioProdSparseSlow(b *testing.B, p pool) {
	const (
		burstSize = 2000
		period    = 25 * time.Millisecond
		fastCost  = 100 * time.Microsecond
		slowEvery = 50 * time.Millisecond
		slowHold  = 300 * time.Millisecond
		slowPer   = 2
	)
	var fastDone sync.WaitGroup
	fastDone.Add(b.N)
	fast := func() { scenarioBusy(fastCost); fastDone.Done() }

	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	defer release()
	var slowDone sync.WaitGroup
	slowStop := make(chan struct{})
	slowTickerDone := make(chan struct{})
	go func() {
		defer close(slowTickerDone)
		tk := time.NewTicker(slowEvery)
		defer tk.Stop()
		for {
			select {
			case <-slowStop:
				return
			case <-tk.C:
				for i := 0; i < slowPer; i++ {
					slowDone.Add(1)
					p.submit(func() {
						defer slowDone.Done()
						select {
						case <-releaseSlow:
						case <-time.After(slowHold):
						}
					})
				}
			}
		}
	}()

	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for submitted := 0; submitted < b.N; {
		n := burstSize
		if submitted+n > b.N {
			n = b.N - submitted
		}
		for i := 0; i < n; i++ {
			p.submit(fast)
		}
		submitted += n
		if submitted < b.N {
			<-ticker.C
		}
	}
	fastDone.Wait()
	close(slowStop)
	<-slowTickerDone // no further slowDone.Add before Wait
	release()
	slowDone.Wait()
}

// scenarioSlowFanout is the converse of ProdSparseSlow: tasks that genuinely
// block must make the pool fan out promptly, or the fast tasks queued behind
// them starve. It occupies every base worker with a blocking task, then submits
// b.N fast tasks and reports the p99 submit-to-start wait (fast-start-p99-ns):
// a pool that expands promptly keeps it low; one that brakes growth too hard
// lets fast tasks wait behind the blocked workers. peak-goroutines shows the
// pool did grow to cover the blocked workers. Together with ProdSparseSlow
// (must NOT over-expand) this brackets the sizer's discrimination: expand for
// real blocking, not for a transient fast backlog.
func scenarioSlowFanout(b *testing.B, p pool) {
	slow := runtime.GOMAXPROCS(0) // occupy every base worker
	release := make(chan struct{})
	var releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer doRelease()
	started := make(chan struct{}, slow)
	for i := 0; i < slow; i++ {
		p.submit(func() { started <- struct{}{}; <-release })
	}
	for i := 0; i < slow; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			b.Fatal("slow task did not start")
		}
	}

	// Sample the first sampleCap fast tasks: they cover the fan-out transient,
	// and bounding the slice keeps memory flat however large b.N grows.
	const sampleCap = 100000
	latencies := make([]time.Duration, min(b.N, sampleCap))
	var done sync.WaitGroup
	done.Add(b.N)
	releaseTimer := time.AfterFunc(50*time.Millisecond, doRelease)
	defer releaseTimer.Stop()
	for i := 0; i < b.N; i++ {
		submitted := time.Now()
		idx := i
		p.submit(func() {
			if idx < sampleCap {
				latencies[idx] = time.Since(submitted)
			}
			done.Done()
		})
	}
	done.Wait()
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p99 := latencies[len(latencies)*99/100]
	b.ReportMetric(float64(p99.Nanoseconds()), "fast-start-p99-ns")
}

// scenarioFastBurst pins pure fast-burst sizing with NO slow tasks: periodic
// bursts of sub-millisecond tasks, the stress-env shape (no WordFilter). It
// reports burst-demand — the Little's-law sustained demand burstSize*cost/period,
// the workers needed to keep up — so peak-goroutines / burst-demand reads as the
// overshoot factor. A sizer that sizes to the load keeps that ratio near 1; one
// that sizes to the transient backlog pushes it far above. This guards against
// regressing into backlog-driven over-expansion on pure fast bursts. The larger residual seen in the full stress service (~9x)
// involves GC jitter and heterogeneous task costs beyond this simple queue;
// ProdSparseSlow captures the slow-task mean-inflation side of it.
func scenarioFastBurst(b *testing.B, p pool) {
	const (
		burstSize = 2000
		period    = 25 * time.Millisecond
		fastCost  = 100 * time.Microsecond
	)
	var done sync.WaitGroup
	done.Add(b.N)
	fast := func() { scenarioBusy(fastCost); done.Done() }
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for submitted := 0; submitted < b.N; {
		n := burstSize
		if submitted+n > b.N {
			n = b.N - submitted
		}
		for i := 0; i < n; i++ {
			p.submit(fast)
		}
		submitted += n
		if submitted < b.N {
			<-ticker.C
		}
	}
	done.Wait()
	b.ReportMetric(float64(burstSize)*float64(fastCost)/float64(period), "burst-demand")
}

// scenarioMixedIOJitter models a production RPC+tick service where most tasks
// are short CPU work (~50µs) and ~5% perform blocking I/O (normally 1ms, but
// during periodic 60ms downstream jitter waves I/O stretches to 30ms, holding
// ~150-300 workers concurrently). It reports fast-start-p99-ns alongside
// peak-goroutines so sizer changes are judged on both overshoot and tail latency.
func scenarioMixedIOJitter(b *testing.B, p pool) {
	const (
		sliceEvery   = 5 * time.Millisecond
		perSlice     = 200 // 40k tasks/s
		fastCost     = 50 * time.Microsecond
		ioMod        = 20 // 5% I/O tasks
		ioNormal     = time.Millisecond
		ioJitter     = 30 * time.Millisecond
		jitterPeriod = 250 * time.Millisecond
		jitterWidth  = 60 * time.Millisecond
		sampleCap    = 100000
	)
	latencies := make([]time.Duration, 0, min(b.N, sampleCap))
	var latMu sync.Mutex
	var done sync.WaitGroup
	done.Add(b.N)

	start := time.Now()
	ticker := time.NewTicker(sliceEvery)
	defer ticker.Stop()
	for submitted := 0; submitted < b.N; {
		n := perSlice
		if submitted+n > b.N {
			n = b.N - submitted
		}
		elapsed := time.Since(start)
		inJitter := (elapsed % jitterPeriod) < jitterWidth
		for i := 0; i < n; i++ {
			idx := submitted + i
			isIO := idx%ioMod == 0
			ioDur := ioNormal
			if inJitter {
				ioDur = ioJitter
			}
			enqAt := time.Now()
			sample := !isIO && idx < sampleCap
			p.submit(func() {
				if sample {
					w := time.Since(enqAt)
					latMu.Lock()
					latencies = append(latencies, w)
					latMu.Unlock()
				}
				if isIO {
					time.Sleep(ioDur)
				} else {
					scenarioBusy(fastCost)
				}
				done.Done()
			})
		}
		submitted += n
		if submitted < b.N {
			<-ticker.C
		}
	}
	done.Wait()
	if len(latencies) > 0 {
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		p99 := latencies[len(latencies)*99/100]
		b.ReportMetric(float64(p99.Nanoseconds()), "fast-start-p99-ns")
	}
}

// scenarioLingeringBurst models the post-spike regime where an initial blocking
// surge lifts target high (~300-600 workers), blocking then drops to a modest
// level (~40 concurrent), and periodic fast bursts keep arriving while target
// lingers. It exposes whether an underutilized high target self-inflates mean
// and ratchets goroutines further instead of staying bounded or shrinking.
func scenarioLingeringBurst(b *testing.B, p pool) {
	const (
		initSurge  = 300
		surgeHold  = 40 * time.Millisecond
		burstSize  = 3000
		burstEvery = 30 * time.Millisecond
		fastCost   = 100 * time.Microsecond
		tailSlow   = 20
		tailEvery  = 50 * time.Millisecond
		tailHold   = 100 * time.Millisecond
	)
	var surgeDone sync.WaitGroup
	surgeDone.Add(initSurge)
	for i := 0; i < initSurge; i++ {
		p.submit(func() {
			time.Sleep(surgeHold)
			surgeDone.Done()
		})
	}
	// Let the initial surge lift the pool's target before the fast bursts start.
	time.Sleep(surgeHold / 2)

	releaseTail := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTail) }) }
	defer release()
	var tailDone sync.WaitGroup
	tailStop := make(chan struct{})
	tailTickerDone := make(chan struct{})
	go func() {
		defer close(tailTickerDone)
		tk := time.NewTicker(tailEvery)
		defer tk.Stop()
		for {
			select {
			case <-tailStop:
				return
			case <-tk.C:
				for i := 0; i < tailSlow; i++ {
					tailDone.Add(1)
					p.submit(func() {
						defer tailDone.Done()
						select {
						case <-releaseTail:
						case <-time.After(tailHold):
						}
					})
				}
			}
		}
	}()

	var fastDone sync.WaitGroup
	fastDone.Add(b.N)
	fast := func() { scenarioBusy(fastCost); fastDone.Done() }
	ticker := time.NewTicker(burstEvery)
	defer ticker.Stop()
	for submitted := 0; submitted < b.N; {
		n := burstSize
		if submitted+n > b.N {
			n = b.N - submitted
		}
		for i := 0; i < n; i++ {
			p.submit(fast)
		}
		submitted += n
		if submitted < b.N {
			<-ticker.C
		}
	}
	fastDone.Wait()
	surgeDone.Wait()
	close(tailStop)
	<-tailTickerDone
	release()
	tailDone.Wait()
}

// scenarioBusy burns wall time for d without yielding the P: the busy-wait shape
// of a short CPU-bound task. time.Sleep would park the worker instead, changing
// the scheduling dynamics this scenario measures.
func scenarioBusy(d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
	}
}

// peakGoroutines samples the process-wide goroutine gauge (what Prometheus
// scrapes) above a baseline and records the peak until stop. It lets every
// scenario report the goroutine footprint of its load, not just throughput.
type peakGoroutines struct {
	peak   int64
	stopCh chan struct{}
	done   chan struct{}
}

func samplePeakGoroutines(baseline int) *peakGoroutines {
	pg := &peakGoroutines{stopCh: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(pg.done)
		tk := time.NewTicker(time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-pg.stopCh:
				return
			case <-tk.C:
				n := int64(runtime.NumGoroutine() - baseline)
				if n < 0 {
					n = 0
				}
				for {
					old := atomic.LoadInt64(&pg.peak)
					if n <= old || atomic.CompareAndSwapInt64(&pg.peak, old, n) {
						break
					}
				}
			}
		}
	}()
	return pg
}

func (pg *peakGoroutines) stop() int64 {
	close(pg.stopCh)
	<-pg.done
	return atomic.LoadInt64(&pg.peak)
}
