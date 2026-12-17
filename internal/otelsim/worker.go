package otelsim

import (
	"container/heap"
	"context"
	"sync/atomic"
	"time"

	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/tracesim"
)

// streamRef is a planned metric stream and its size, for sharing streams out
// between threads.
type streamRef struct {
	st     *plan.Stream
	series int
}

func (s *Sim) streamRefs() []*streamRef {
	out := make([]*streamRef, len(s.Plan.Streams))
	for i, st := range s.Plan.Streams {
		out[i] = &streamRef{st: st, series: len(st.Series)}
	}
	return out
}

// worker is one generator thread. It walks time forward a second at a time:
// each second it reports the metric streams due, writes the log sources'
// records and generates the requests that arrive, all into its own blocks.
type worker struct {
	id  int
	sim *Sim
	w   *sink.Writer

	streams []*engine.MetricStream
	due     streamHeap
	logs    []*engine.LogStream
	shards  []*tracesim.Shard
	// sw and lw are where traces and the logs written with them go; nil when
	// the signal is off.
	sw engine.SpanWriter
	lw engine.LogWriter

	// pos is the next second to generate, read by the progress report.
	pos atomic.Int64
}

// streamHeap orders metric streams by when they next report.
type streamHeap []streamItem

type streamItem struct {
	ms  *engine.MetricStream
	idx int
}

func (h streamHeap) Len() int { return len(h) }
func (h streamHeap) Less(i, j int) bool {
	if h[i].ms.Next != h[j].ms.Next {
		return h[i].ms.Next < h[j].ms.Next
	}
	return h[i].idx < h[j].idx
}
func (h streamHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *streamHeap) Push(x any)   { *h = append(*h, x.(streamItem)) }
func (h *streamHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

func (wk *worker) init() {
	wk.due = make(streamHeap, len(wk.streams))
	for i, ms := range wk.streams {
		wk.due[i] = streamItem{ms: ms, idx: i}
	}
	heap.Init(&wk.due)
}

// tick generates the second starting at t (Unix seconds).
func (wk *worker) tick(t int64) {
	for len(wk.due) > 0 && wk.due[0].ms.Next <= t {
		wk.due[0].ms.Step(wk.w)
		heap.Fix(&wk.due, 0)
	}
	for _, ls := range wk.logs {
		ls.Step(t, t+1, wk.w)
	}
	for _, sh := range wk.shards {
		sh.Step(t, wk.sw, wk.lw)
	}
}

// run generates the backfill window and then, for a live run, follows the
// clock until ctx ends.
func (wk *worker) run(ctx context.Context) {
	s := wk.sim
	t := s.Start
	for ; t < s.End; t++ {
		if ctx.Err() != nil || wk.w.Stopped() {
			break
		}
		wk.tick(t)
		wk.pos.Store(t + 1)
	}

	if s.live && ctx.Err() == nil && !wk.w.Stopped() {
		wk.w.Flush()
		wk.follow(ctx, t)
	}

	// Requests still in flight: the ones over by now are reported, the rest
	// never would have been.
	limit := s.now().UnixNano()
	if end := s.End * 1e9; end > limit {
		limit = end
	}
	for _, sh := range wk.shards {
		sh.Drain(limit, wk.sw, wk.lw)
	}
	wk.w.Flush()
}

// follow generates each second once it is over, plus the configured lag, and
// hands rows on at the flush interval. A thread that has fallen behind, as
// after the backfill, generates without waiting until it has caught up.
func (wk *worker) follow(ctx context.Context, t int64) {
	s := wk.sim
	lag, every := s.cfg.Live.Lag, s.cfg.Live.FlushInterval
	flushTicks := int(every / time.Second)
	if flushTicks < 1 {
		flushTicks = 1
	}
	ticks, lastFlush := 0, s.now()
	for ; ; t++ {
		wait := time.Unix(t+1, 0).Add(lag).Sub(s.now())
		if wait > 0 {
			if ticks > 0 && !s.now().Add(wait).Before(lastFlush.Add(every)) {
				// Nothing more is coming before the next flush is due.
				wk.w.Flush()
				ticks, lastFlush = 0, s.now()
			}
			if !s.sleep(ctx, wait) {
				return
			}
		} else if ctx.Err() != nil {
			return
		}
		if wk.w.Stopped() {
			return
		}
		wk.tick(t)
		wk.pos.Store(t + 1)
		ticks++
		if (wait > 0 && ticks >= flushTicks) || (wait <= 0 && s.now().Sub(lastFlush) >= every) {
			wk.w.Flush()
			ticks, lastFlush = 0, s.now()
		}
	}
}
