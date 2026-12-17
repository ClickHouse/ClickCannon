package sink

import (
	"context"
	"sync/atomic"

	"clickcannon/internal/block"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/plan"
)

// Output is the delivery path of one table: the pool its blocks come from and
// the queue the full ones go to.
type Output struct {
	Table  Table
	Name   string // the table's name
	Layout Layout
	Pool   *Pool
	// Queue takes full blocks. With no queue, blocks are counted and dropped:
	// a dry run.
	Queue chan block.SharedColumns

	rows   atomic.Uint64
	blocks atomic.Uint64
}

// NewOutput makes the output of a table with a pool of the given number of
// blocks. With queue set, full blocks are queued for a consumer, which must
// release each to Pool; the queue holds every block, so queueing one never
// waits.
func NewOutput(t Table, name string, l Layout, blocks int, queue bool) *Output {
	o := &Output{Table: t, Name: name, Layout: l}
	o.Pool = NewPool(blocks, o.NewBlock)
	if queue {
		o.Queue = make(chan block.SharedColumns, blocks)
	}
	return o
}

// NewBlock makes an empty block of the table.
func (o *Output) NewBlock() block.SharedColumns {
	switch o.Table {
	case Logs:
		return NewLogColumns(o.Layout)
	case Traces:
		return NewTraceColumns()
	}
	return NewMetricColumns(o.Table, o.Layout)
}

// Rows returns the number of rows handed on so far.
func (o *Output) Rows() uint64 { return o.rows.Load() }

// Blocks returns the number of blocks handed on so far.
func (o *Output) Blocks() uint64 { return o.blocks.Load() }

// Close ends the output: the consumer sees the queue close once it has taken
// every block. Every Writer must have been flushed first.
func (o *Output) Close() {
	if o.Queue != nil {
		close(o.Queue)
	}
}

// Writer is where one generator thread writes. It fills one block per table
// and hands each on as it fills. A Writer is not safe for concurrent use.
//
// Writer implements engine.MetricWriter, engine.LogWriter and
// engine.SpanWriter.
type Writer struct {
	ctx   context.Context
	limit int
	outs  [NumTables]*Output

	logs    *LogColumns
	traces  *TraceColumns
	metrics [NumTables]*MetricColumns

	// stopped is set once ctx has ended: rows are dropped from then on.
	stopped bool
}

// NewWriter makes a writer to the given outputs; a nil output drops the
// table's rows. Blocks are handed on at blockRows rows. When ctx ends, the
// writer stops waiting for blocks and drops what it is given.
func NewWriter(ctx context.Context, outs [NumTables]*Output, blockRows int) *Writer {
	if blockRows < 1 {
		blockRows = 1
	}
	return &Writer{ctx: ctx, limit: blockRows, outs: outs}
}

// Stopped reports whether the writer has given up because its context ended.
func (w *Writer) Stopped() bool { return w.stopped }

func (w *Writer) acquire(t Table) block.SharedColumns {
	o := w.outs[t]
	if o == nil || w.stopped {
		return nil
	}
	b, err := o.Pool.AcquireContext(w.ctx)
	if err != nil {
		w.stopped = true
		return nil
	}
	b.Reset()
	return b
}

func (w *Writer) push(t Table, b block.SharedColumns, rows int) {
	o := w.outs[t]
	o.rows.Add(uint64(rows))
	o.blocks.Add(1)
	if o.Queue == nil {
		o.Pool.Release(b)
		return
	}
	select {
	case o.Queue <- b:
	case <-w.ctx.Done():
		o.Pool.Release(b)
		w.stopped = true
	}
}

func (w *Writer) metricBlock(t Table) *MetricColumns {
	if b := w.metrics[t]; b != nil {
		return b
	}
	b, _ := w.acquire(t).(*MetricColumns)
	w.metrics[t] = b
	return b
}

func (w *Writer) metricDone(t Table, b *MetricColumns) {
	if b.Rows() >= w.limit {
		w.metrics[t] = nil
		w.push(t, b, b.Rows())
	}
}

// Gauge implements engine.MetricWriter.
func (w *Writer) Gauge(s *plan.Series, start, ts int64, v float64) {
	if b := w.metricBlock(Gauge); b != nil {
		b.AppendGauge(s, start, ts, v)
		w.metricDone(Gauge, b)
	}
}

// Sum implements engine.MetricWriter.
func (w *Writer) Sum(s *plan.Series, start, ts int64, v float64) {
	if b := w.metricBlock(Sum); b != nil {
		b.AppendSum(s, start, ts, v)
		w.metricDone(Sum, b)
	}
}

// Histogram implements engine.MetricWriter.
func (w *Writer) Histogram(s *plan.Series, start, ts int64, h *engine.Hist) {
	if b := w.metricBlock(Histogram); b != nil {
		b.AppendHistogram(s, start, ts, h)
		w.metricDone(Histogram, b)
	}
}

// Log implements engine.LogWriter.
func (w *Writer) Log(r *engine.LogRecord) {
	b := w.logs
	if b == nil {
		if b, _ = w.acquire(Logs).(*LogColumns); b == nil {
			return
		}
		w.logs = b
	}
	b.Append(r)
	if b.Rows() >= w.limit {
		w.logs = nil
		w.push(Logs, b, b.Rows())
	}
}

// Span implements engine.SpanWriter.
func (w *Writer) Span(s *engine.Span) {
	b := w.traces
	if b == nil {
		if b, _ = w.acquire(Traces).(*TraceColumns); b == nil {
			return
		}
		w.traces = b
	}
	b.Append(s)
	if b.Rows() >= w.limit {
		w.traces = nil
		w.push(Traces, b, b.Rows())
	}
}

// Flush hands on every block the writer has rows in, full or not.
func (w *Writer) Flush() {
	if b := w.logs; b != nil {
		w.logs = nil
		w.flush(Logs, b, b.Rows())
	}
	if b := w.traces; b != nil {
		w.traces = nil
		w.flush(Traces, b, b.Rows())
	}
	for _, t := range [...]Table{Gauge, Sum, Histogram} {
		if b := w.metrics[t]; b != nil {
			w.metrics[t] = nil
			w.flush(t, b, b.Rows())
		}
	}
}

func (w *Writer) flush(t Table, b block.SharedColumns, rows int) {
	if rows == 0 {
		w.outs[t].Pool.Release(b)
		return
	}
	w.push(t, b, rows)
}
