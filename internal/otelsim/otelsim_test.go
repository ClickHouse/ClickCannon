package otelsim

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/insert"
	otelexport "clickcannon/internal/otel"
	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/spec"

	"github.com/goccy/go-yaml"
)

// testNow is when the test runs' backfill windows end.
var testNow = time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// writeSpec writes a spec file: the default spec with a fixed seed and a short
// window ending at testNow, not live, and whatever edit changes.
func writeSpec(t testing.TB, edit func(*spec.Spec)) string {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	sp := spec.Default(cat)
	sp.Seed = "root-test"
	sp.Time.End = testNow.Format(time.RFC3339)
	sp.Time.Backfill = "4m"
	if testing.Short() {
		sp.Time.Backfill = "2m"
	}
	sp.Time.Live = false
	if edit != nil {
		edit(sp)
	}
	path := filepath.Join(t.TempDir(), "otelsim.yaml")
	if err := os.WriteFile(path, spec.Render(sp, cat), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// digest sums up the rows of one table in a way that does not depend on
// their order.
type digest struct {
	rows        uint64
	sum, xor    uint64
	first, last int64 // the earliest and latest row time, Unix nanoseconds
}

func (d *digest) add(h uint64, at int64) {
	if d.rows == 0 || at < d.first {
		d.first = at
	}
	if d.rows == 0 || at > d.last {
		d.last = at
	}
	d.rows++
	d.xor ^= h
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	d.sum += h
}

// rowHasher hashes a row, field by field.
type rowHasher struct{ buf []byte }

func (h *rowHasher) str(s string) { h.buf = append(append(h.buf, s...), 0) }
func (h *rowHasher) num(v int64)  { h.buf = append(strconv.AppendInt(h.buf, v, 10), 0) }
func (h *rowHasher) float(v float64) {
	h.buf = append(strconv.AppendFloat(h.buf, v, 'g', -1, 64), 0)
}
func (h *rowHasher) kvs(a []block.KV) {
	for i := range a {
		h.str(a[i].Key)
		h.str(a[i].Value)
	}
	h.buf = append(h.buf, 1)
}
func (h *rowHasher) done() uint64 {
	const offset, prime = 14695981039346656037, 1099511628211
	x := uint64(offset)
	for _, c := range h.buf {
		x = (x ^ uint64(c)) * prime
	}
	h.buf = h.buf[:0]
	return x
}

// capture is what a run generated: a digest of each table, and the typed
// attribute values that were not in the form the OTLP path would store.
type capture struct {
	digests [sink.NumTables]digest

	mu  sync.Mutex
	bad map[string]string // attribute key -> an offending value
}

// canonical reports whether a value of a typed attribute is written the way
// it comes back from an OTLP round trip. Only then do the native and the
// OTLP path store the same thing.
func canonical(typ otelexport.AttrType, s string) bool {
	name := map[otelexport.AttrType]string{
		otelexport.AttrInt: catalog.TypeInt, otelexport.AttrDouble: catalog.TypeDouble, otelexport.AttrBool: catalog.TypeBool,
		otelexport.AttrStringArray: catalog.TypeStringArray, otelexport.AttrIntArray: catalog.TypeIntArray,
		otelexport.AttrDoubleArray: catalog.TypeDoubleArray, otelexport.AttrBoolArray: catalog.TypeBoolArray,
	}[typ]
	c, ok := catalog.Canonical(name, s)
	return ok && c == s
}

func (c *capture) check(types otelexport.AttrTypes, attrs []block.KV) {
	for i := range attrs {
		typ, ok := types[attrs[i].Key]
		if !ok || canonical(typ, attrs[i].Value) {
			continue
		}
		c.mu.Lock()
		if c.bad == nil {
			c.bad = map[string]string{}
		}
		c.bad[attrs[i].Key] = attrs[i].Value
		c.mu.Unlock()
	}
}

// consume reads the blocks of one table until its queue closes.
func (c *capture) consume(o *sink.Output, types otelexport.AttrTypes) {
	d := &c.digests[o.Table]
	var h rowHasher
	var (
		mr block.MetricRow
		lr block.LogRow
		tr block.TraceRow
	)
	for b := range o.Queue {
		switch r := b.(type) {
		case block.MetricsReader:
			for i := 0; i < r.Rows(); i++ {
				r.ReadMetricRow(i, &mr)
				c.check(types, mr.ResourceAttrs)
				c.check(types, mr.Attrs)
				h.str(mr.ServiceName)
				h.kvs(mr.ResourceAttrs)
				h.str(mr.ScopeName)
				h.str(mr.ScopeVersion)
				h.str(mr.Name)
				h.str(mr.Unit)
				h.kvs(mr.Attrs)
				h.num(mr.StartTime.UnixNano())
				h.num(mr.Time.UnixNano())
				h.float(mr.Value)
				h.num(int64(mr.Temporality))
				h.num(int64(mr.Count))
				h.float(mr.Sum)
				h.float(mr.Min)
				h.float(mr.Max)
				for _, n := range mr.BucketCounts {
					h.num(int64(n))
				}
				for _, f := range mr.ExplicitBounds {
					h.float(f)
				}
				d.add(h.done(), mr.Time.UnixNano())
			}
		case block.LogsReader:
			for i := 0; i < r.Rows(); i++ {
				r.ReadLogRow(i, &lr)
				c.check(types, lr.ResourceAttrs)
				c.check(types, lr.LogAttrs)
				h.num(lr.Timestamp.UnixNano())
				h.str(lr.TraceID)
				h.str(lr.SpanID)
				h.str(lr.SeverityText)
				h.num(int64(lr.SeverityNumber))
				h.str(lr.ServiceName)
				h.str(lr.Body)
				h.kvs(lr.ResourceAttrs)
				h.str(lr.ScopeName)
				h.kvs(lr.LogAttrs)
				h.str(lr.EventName)
				d.add(h.done(), lr.Timestamp.UnixNano())
			}
		case block.TracesReader:
			for i := 0; i < r.Rows(); i++ {
				r.ReadTraceRow(i, &tr)
				c.check(types, tr.ResourceAttrs)
				c.check(types, tr.SpanAttrs)
				h.num(tr.Timestamp.UnixNano())
				h.str(tr.TraceID)
				h.str(tr.SpanID)
				h.str(tr.ParentSpanID)
				h.str(tr.SpanName)
				h.str(tr.SpanKind)
				h.str(tr.ServiceName)
				h.kvs(tr.ResourceAttrs)
				h.str(tr.ScopeName)
				h.kvs(tr.SpanAttrs)
				h.num(int64(tr.Duration))
				h.str(tr.StatusCode)
				h.str(tr.StatusMessage)
				for j := range tr.Events {
					c.check(types, tr.Events[j].Attrs)
					h.num(tr.Events[j].Timestamp.UnixNano())
					h.str(tr.Events[j].Name)
					h.kvs(tr.Events[j].Attrs)
				}
				for j := range tr.Links {
					c.check(types, tr.Links[j].Attrs)
					h.str(tr.Links[j].TraceID)
					h.str(tr.Links[j].SpanID)
					h.kvs(tr.Links[j].Attrs)
				}
				// A span counts as of when it ended: that is when it is
				// reported.
				d.add(h.done(), tr.Timestamp.UnixNano()+int64(tr.Duration))
			}
		}
		o.Pool.Release(b)
	}
}

// generate plans a run and has its generator threads write into queues the
// test reads, in place of a sink. setup, if given, sees the run before its
// threads start; stop ends it, as an interrupt would.
func generate(t testing.TB, cfg Config, specPath string, setup func(s *Sim, stop context.CancelFunc)) (*Sim, *capture) {
	t.Helper()
	cfg.Enabled, cfg.Spec = true, specPath
	s, err := New(context.Background(), discardLog(), Options{Config: cfg, Now: testNow})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c := &capture{}
	types := attrTypes(s.Catalog)
	var consumers sync.WaitGroup
	for tab, o := range s.outs {
		if o == nil {
			continue
		}
		q := sink.NewOutput(o.Table, o.Name, o.Layout, 32, true)
		s.outs[tab] = q
		consumers.Go(func() { c.consume(q, types) })
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	if setup != nil {
		setup(s, stop)
	}
	s.buildWorkers(context.Background())
	var gen sync.WaitGroup
	for _, wk := range s.workers {
		gen.Go(func() { wk.run(ctx) })
	}
	gen.Wait()
	for _, o := range s.outs {
		if o != nil {
			o.Close()
		}
	}
	consumers.Wait()
	for tab, o := range s.outs {
		if o != nil && o.Rows() != c.digests[tab].rows {
			t.Errorf("%s: the run counts %d rows; %d arrived", sink.Table(tab), o.Rows(), c.digests[tab].rows)
		}
	}
	return s, c
}

func sameData(t *testing.T, what string, a, b *capture) {
	t.Helper()
	for _, tab := range sink.Tables {
		x, y := a.digests[tab], b.digests[tab]
		if x != y {
			t.Errorf("%s: %s differs: %d rows from %s to %s against %d rows from %s to %s", what, tab,
				x.rows, time.Unix(0, x.first).UTC().Format(time.RFC3339Nano), time.Unix(0, x.last).UTC().Format(time.RFC3339Nano),
				y.rows, time.Unix(0, y.first).UTC().Format(time.RFC3339Nano), time.Unix(0, y.last).UTC().Format(time.RFC3339Nano))
		}
	}
}

// The data a run generates depends on its spec and seed and on nothing else:
// not on the number of threads, not on the size of the blocks.
func TestThreadsDoNotChangeTheData(t *testing.T) {
	path := writeSpec(t, nil)
	s, base := generate(t, Config{Threads: 1}, path, nil)
	for _, tab := range sink.Tables {
		d := base.digests[tab]
		if d.rows == 0 {
			t.Fatalf("%s: the default spec generates no rows", tab)
		}
		// A request under way when the window ends is reported when it is
		// over, with the logs written in it; nothing else is later than the
		// window.
		late := int64(0)
		if tab == sink.Traces || tab == sink.Logs {
			late = 120e9
		}
		if d.first < s.Start*1e9 || d.last > s.End*1e9+late {
			t.Errorf("%s: rows run from %s to %s, outside the window", tab, time.Unix(0, d.first).UTC(), time.Unix(0, d.last).UTC())
		}
	}
	if len(base.bad) > 0 {
		var keys []string
		for k, v := range base.bad {
			keys = append(keys, k+"="+strconv.Quote(v))
		}
		sort.Strings(keys)
		t.Errorf("%d typed attributes have values an OTLP round trip would store differently: %s", len(keys), strings.Join(keys, ", "))
	}
	for _, cfg := range []Config{{Threads: 3}, {Threads: 8, BlockRows: 500}, {Threads: 2, BlockRows: 1}} {
		if testing.Short() && cfg.BlockRows == 1 {
			continue
		}
		_, got := generate(t, cfg, path, nil)
		sameData(t, "with "+strconv.Itoa(cfg.Threads)+" threads", base, got)
	}

	// Another seed is another run.
	other := writeSpec(t, func(sp *spec.Spec) { sp.Seed = "another" })
	_, got := generate(t, Config{Threads: 3}, other, nil)
	for _, tab := range sink.Tables {
		if got.digests[tab].sum == base.digests[tab].sum {
			t.Errorf("%s: another seed generates the same rows", tab)
		}
	}
}

// fakeClock stands in for the clock and for waiting on it, so that a live
// run can be followed without waiting. Every reading moves it on a little,
// as work does.
type fakeClock struct {
	mu   sync.Mutex
	t    time.Time
	last time.Time // the last reading given
	// onSleep is called before each wait with the time and the wait's length;
	// returning false ends the run.
	onSleep func(now time.Time, d time.Duration) bool
	stop    context.CancelFunc
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = c.t
	c.t = c.t.Add(100 * time.Microsecond)
	return c.last
}

func (c *fakeClock) sleep(ctx context.Context, d time.Duration) bool {
	c.mu.Lock()
	now := c.t
	c.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if c.onSleep != nil && !c.onSleep(now, d) {
		c.stop()
		return false
	}
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return true
}

// A live run generates each second once it is over, plus the lag; hands rows
// on at the flush interval; catches up without waiting when it is behind;
// and writes exactly what a backfill of the same seconds writes.
func TestLiveFollowsTheClock(t *testing.T) {
	const (
		liveSeconds = 45
		behind      = 10 * time.Second // how long the backfill "took"
		lag         = 2 * time.Second
		every       = 3 * time.Second
	)
	path := writeSpec(t, func(sp *spec.Spec) {
		sp.Time.Live = true
		sp.Time.Backfill = "2m"
	})
	cfg := Config{Threads: 1, BlockRows: 1_000_000, Live: LiveConfig{Lag: lag, FlushInterval: every}}

	var (
		clock      = &fakeClock{}
		sleeps     int
		firstPos   int64
		flushes    []time.Time // when rows were seen to have been handed on
		lastBlocks uint64
		problems   []string
		end        int64
	)
	live, got := generate(t, cfg, path, func(s *Sim, stop context.CancelFunc) {
		end = s.End
		clock.t = time.Unix(s.End, 0).Add(behind)
		clock.stop = stop
		s.now, s.sleep = clock.now, clock.sleep
		clock.onSleep = func(now time.Time, d time.Duration) bool {
			pos := s.workers[0].pos.Load()
			if sleeps == 0 {
				firstPos = pos
			}
			sleeps++
			if d <= 0 {
				problems = append(problems, "a wait of "+d.String())
			}
			// Nothing is generated before it is over, plus the lag.
			if pos > s.End && time.Unix(pos, 0).Add(lag).After(now) {
				problems = append(problems, "second "+strconv.FormatInt(pos-1-s.End, 10)+" was generated "+time.Unix(pos, 0).Add(lag).Sub(now).String()+" early")
			}
			// The wait ends when the next second is over, plus the lag.
			if wake, want := now.Add(d), time.Unix(pos+1, 0).Add(lag); wake.Before(want) || wake.Sub(want) > 10*time.Millisecond {
				problems = append(problems, "the wait for second "+strconv.FormatInt(pos-s.End, 10)+" ends "+wake.Sub(want).String()+" from when it is due")
			}
			var blocks uint64
			for _, o := range s.outs {
				if o != nil {
					blocks += o.Blocks()
				}
			}
			if blocks != lastBlocks {
				flushes = append(flushes, now)
				lastBlocks = blocks
			}
			return pos < s.End+liveSeconds
		}
	})
	for _, p := range problems {
		t.Error(p)
	}
	if !live.live {
		t.Fatal("the run is not live")
	}
	// Behind by ten seconds with a lag of two, the seconds up to eight ago
	// are generated at once.
	if want := end + int64((behind-lag)/time.Second); firstPos != want {
		t.Errorf("the run first waited at second %d of the live part; want %d, once it had caught up", firstPos-end, want-end)
	}
	if want := liveSeconds - int(firstPos-end) + 1; sleeps != want {
		t.Errorf("%d waits; want %d, one a second once caught up", sleeps, want)
	}
	// Rows are handed on every flush interval: never later, and not on
	// every second.
	if len(flushes) < 2 {
		t.Fatalf("rows were handed on %d times in %d live seconds", len(flushes), liveSeconds)
	}
	for i := 1; i < len(flushes); i++ {
		if gap := flushes[i].Sub(flushes[i-1]); gap > every+time.Second+10*time.Millisecond {
			t.Errorf("%s passed between rows being handed on; the flush interval is %s", gap, every)
		}
	}
	steady := liveSeconds - int(firstPos-end)
	if n := len(flushes); n > steady/int(every/time.Second)+3 {
		t.Errorf("rows were handed on %d times in %d seconds with a flush interval of %s", n, steady, every)
	}
	for _, tab := range sink.Tables {
		d := got.digests[tab]
		if want := (end + liveSeconds) * 1e9; d.last > want || d.last < want-90e9 {
			t.Errorf("%s: the last row is of %s; the run stopped having generated up to %s", tab, time.Unix(0, d.last).UTC().Format(time.RFC3339Nano), time.Unix(end+liveSeconds, 0).UTC().Format(time.RFC3339))
		}
	}

	t.Logf("caught up at second %d, then %d waits; rows handed on %d times; %d log, %d span and %d metric rows",
		firstPos-end, sleeps, len(flushes), got.digests[sink.Logs].rows, got.digests[sink.Traces].rows,
		got.digests[sink.Gauge].rows+got.digests[sink.Sum].rows+got.digests[sink.Histogram].rows)

	// The same seconds as a backfill.
	stopped := clock.last
	_, want := generate(t, cfg, path, func(s *Sim, _ context.CancelFunc) {
		s.live = false
		s.End += liveSeconds
		s.now = func() time.Time { return stopped }
	})
	sameData(t, "live against backfill", want, got)
}

func TestSleep(t *testing.T) {
	if !sleep(context.Background(), time.Millisecond) {
		t.Error("a wait that was seen through is reported as cut short")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- sleep(ctx, time.Hour) }()
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Error("a wait that was cut short is reported as seen through")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not end with its context")
	}
}

// A dry run generates everything and sends nothing; an interrupt ends it.
func TestRunDry(t *testing.T) {
	path := writeSpec(t, func(sp *spec.Spec) { sp.Time.Backfill = "2m" })
	opts := Options{Config: Config{Enabled: true, Spec: path, Threads: 2}, Now: testNow}
	s, err := New(context.Background(), discardLog(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if s.mode != modeDry {
		t.Fatalf("with no sink the run is %s", s.mode)
	}
	if err := s.Run(context.Background(), context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	_, want := generate(t, opts.Config, path, nil)
	rows, total := s.Rows()
	var sum uint64
	for _, tab := range sink.Tables {
		if rows[tab] != want.digests[tab].rows {
			t.Errorf("%s: the dry run counts %d rows; want %d", tab, rows[tab], want.digests[tab].rows)
		}
		sum += rows[tab]
	}
	if total != sum || total == 0 {
		t.Errorf("the dry run counts %d rows in all; its tables add up to %d", total, sum)
	}
	if free, size := s.Pools().Stats(); free != size || size == 0 {
		t.Errorf("%d of %d blocks are back in their pools", free, size)
	}

	// Stopped before it starts, it generates nothing and still ends cleanly.
	s, err = New(context.Background(), discardLog(), opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Run(ctx, context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, total := s.Rows(); total != 0 {
		t.Errorf("a run stopped before it started generated %d rows", total)
	}
}

// A run whose sink gives up on some of what it was sent is not the run the
// spec describes: it ends with an error that says how much may be missing.
func TestRunSaysWhatTheSinkLost(t *testing.T) {
	var requests atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer ts.Close()

	path := writeSpec(t, func(sp *spec.Spec) {
		sp.Time.Backfill = "1m"
		sp.Signals.Metrics, sp.Signals.Traces = false, false
	})
	opts := Options{
		Config: Config{Enabled: true, Spec: path, Threads: 2},
		OTel:   &otelexport.Config{Enabled: true, Protocol: "http", URL: ts.URL, Threads: 1, BatchSize: 1 << 20},
		Now:    testNow,
	}
	s, err := New(context.Background(), discardLog(), opts)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Run(context.Background(), context.Background(), nil)
	_, total := s.Rows()
	if total == 0 || requests.Load() == 0 {
		t.Fatalf("the run generated %d rows and made %d requests", total, requests.Load())
	}
	if err == nil || !strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), fmt.Sprintf("up to %d of the %d rows", total, total)) {
		t.Errorf("a run whose every export was refused ended with %v; want an error saying that up to %d rows are missing", err, total)
	}
	if free, size := s.Pools().Stats(); free != size || size == 0 {
		t.Errorf("%d of %d blocks are back in their pools", free, size)
	}
}

func TestNewErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  Config
		want string
	}{
		"no such spec":    {Config{Spec: filepath.Join(t.TempDir(), "missing.yaml")}, "missing.yaml"},
		"no such catalog": {Config{Catalog: filepath.Join(t.TempDir(), "nocatalog")}, "catalog"},
		"nothing to generate": {Config{Spec: writeSpec(t, func(sp *spec.Spec) {
			sp.Signals.Metrics, sp.Signals.Traces, sp.Signals.Logs = false, false, false
		})}, ""},
		"every unit off": {Config{Spec: writeSpec(t, func(sp *spec.Spec) {
			sp.Signals.Traces, sp.Signals.Logs = false, false
			for _, u := range sp.Units {
				off := false
				u.Enabled = &off
			}
		})}, "leaves nothing to generate"},
	} {
		tc.cfg.Enabled = true
		_, err := New(context.Background(), discardLog(), Options{Config: tc.cfg, Now: testNow})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v; want one saying %q", name, err, tc.want)
		}
	}
}

// Signals and units that are off leave their tables out.
func TestTablesFollowTheSpec(t *testing.T) {
	path := writeSpec(t, func(sp *spec.Spec) {
		sp.Signals.Traces = false
		sp.Time.Backfill = "2m"
	})
	s, got := generate(t, Config{Threads: 2}, path, nil)
	if s.outs[sink.Traces] != nil || got.digests[sink.Traces].rows != 0 {
		t.Errorf("with traces off, %d spans were generated", got.digests[sink.Traces].rows)
	}
	for _, tab := range []sink.Table{sink.Logs, sink.Gauge, sink.Sum, sink.Histogram} {
		if got.digests[tab].rows == 0 {
			t.Errorf("with traces off, %s has no rows", tab)
		}
	}

	path = writeSpec(t, func(sp *spec.Spec) {
		sp.Signals.Metrics, sp.Signals.Logs = false, false
		sp.Time.Backfill = "2m"
	})
	s, got = generate(t, Config{Threads: 2}, path, nil)
	for _, tab := range []sink.Table{sink.Logs, sink.Gauge, sink.Sum, sink.Histogram} {
		if s.outs[tab] != nil || got.digests[tab].rows != 0 {
			t.Errorf("with only traces on, %s has %d rows", tab, got.digests[tab].rows)
		}
	}
	if got.digests[sink.Traces].rows == 0 {
		t.Error("with only traces on there are no spans")
	}
}

func TestConfig(t *testing.T) {
	ok := []Config{
		{},
		{Enabled: true},
		{Enabled: true, Threads: 256, BlockRows: 1_000_000, Tables: TablesConfig{Logs: "l", Traces: "t", MetricsGauge: "g", MetricsSum: "s", MetricsHistogram: "h"}},
		// Nothing is checked in a section that is off.
		{Threads: -1, BlockRows: -1},
	}
	for _, c := range ok {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for want, c := range map[string]Config{
		"threads must be between":                  {Threads: 257},
		"threads must be":                          {Threads: -1},
		"block_rows must be between":               {BlockRows: 1_000_001},
		"block_rows must be":                       {BlockRows: -5},
		"lag must not be negative":                 {Live: LiveConfig{Lag: -time.Second}},
		"flush_interval must not be negative":      {Live: LiveConfig{FlushInterval: -1}},
		"progress_interval must not be negative":   {ProgressInterval: -1},
		"drain_timeout must not be negative":       {DrainTimeout: -1},
		"logs and metrics_sum are both events":     {Tables: TablesConfig{Logs: "events", MetricsSum: "events"}},
		"metrics_gauge and metrics_histogram are ": {Tables: TablesConfig{MetricsGauge: "m", MetricsHistogram: "m"}},
	} {
		c.Enabled = true
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: error %v; want one saying %q", c, err, want)
		}
	}

	d := Config{}.withDefaults()
	if d.Threads < 1 || d.Threads > 4 || d.BlockRows != 8192 || d.Live.Lag != 2*time.Second || d.Live.FlushInterval != time.Second ||
		d.ProgressInterval != 10*time.Second || d.DrainTimeout != 2*time.Minute {
		t.Errorf("the defaults are %+v", d)
	}
	set := Config{Threads: 9, BlockRows: 10, Live: LiveConfig{Lag: time.Minute, FlushInterval: time.Hour}, ProgressInterval: time.Second, DrainTimeout: time.Second}
	if got := set.withDefaults(); got != set {
		t.Errorf("defaults changed what was set: %+v", got)
	}
}

// A table's name is the one otelsim.tables gives it, else the one
// insert.clickhouse gives logs and traces, else the standard one.
func TestTableName(t *testing.T) {
	s := &Sim{cfg: Config{Tables: TablesConfig{Logs: "my_logs", MetricsSum: "my_sums"}}}
	s.opts.Insert = &insert.Config{}
	s.opts.Insert.ClickHouse.LogsTable, s.opts.Insert.ClickHouse.TracesTable = "ch_logs", "ch_traces"
	for tab, want := range map[sink.Table]string{
		sink.Logs: "my_logs", sink.Traces: "ch_traces", sink.Gauge: "otel_metrics_gauge", sink.Sum: "my_sums", sink.Histogram: "otel_metrics_histogram",
	} {
		if got := s.tableName(tab); got != want {
			t.Errorf("%s goes to %s; want %s", tab, got, want)
		}
	}
	s = &Sim{}
	for _, tab := range sink.Tables {
		if got := s.tableName(tab); got != tab.DefaultName() {
			t.Errorf("with nothing set, %s goes to %s", tab, got)
		}
	}
}

// The catalog's attribute types are what the OTLP path needs to restore.
func TestAttrTypesFromCatalog(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	types := attrTypes(cat)
	for key, want := range map[string]otelexport.AttrType{
		"http.response.status_code":       otelexport.AttrInt,
		"server.port":                     otelexport.AttrInt,
		"gen_ai.request.temperature":      otelexport.AttrDouble,
		"gen_ai.response.finish_reasons":  otelexport.AttrStringArray,
		"messaging.destination.temporary": otelexport.AttrBool,
	} {
		if got, ok := types[key]; !ok || got != want {
			t.Errorf("%s is of type %d, %v; want %d", key, got, ok, want)
		}
	}
	for _, key := range []string{"service.name", "http.request.method", "db.system.name", "url.path"} {
		if typ, ok := types[key]; ok {
			t.Errorf("%s, a string, is listed with type %d", key, typ)
		}
	}
	for want, cases := range map[bool][]struct {
		typ otelexport.AttrType
		s   string
	}{
		true: {
			{otelexport.AttrInt, "200"}, {otelexport.AttrInt, "-1"}, {otelexport.AttrInt, "0"},
			{otelexport.AttrDouble, "0.5"}, {otelexport.AttrDouble, "100"}, {otelexport.AttrDouble, "0.000001"}, {otelexport.AttrDouble, "1e-7"},
			{otelexport.AttrBool, "true"}, {otelexport.AttrStringArray, `["stop"]`}, {otelexport.AttrIntArray, `[1,2]`},
			{otelexport.AttrString, "anything"},
		},
		false: {
			{otelexport.AttrInt, "200.0"}, {otelexport.AttrInt, "+5"}, {otelexport.AttrInt, "007"}, {otelexport.AttrInt, ""},
			{otelexport.AttrDouble, "0.0000001"}, {otelexport.AttrDouble, "0.50"}, {otelexport.AttrDouble, "1.0"}, {otelexport.AttrDouble, ".5"},
			{otelexport.AttrDouble, "NaN"},
			{otelexport.AttrBool, "True"}, {otelexport.AttrBool, "1"},
			{otelexport.AttrStringArray, `[ "stop" ]`}, {otelexport.AttrStringArray, `stop`}, {otelexport.AttrIntArray, `[1, 2]`},
		},
	} {
		for _, c := range cases {
			if got := canonical(c.typ, c.s); got != want {
				t.Errorf("canonical(%d, %q) = %v", c.typ, c.s, got)
			}
		}
	}
}

// The otelsim section of example.yaml, which documents every option, names
// only options there are, and gives each the value it has by default.
func TestExampleConfig(t *testing.T) {
	data, err := os.ReadFile("../../example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	section, err := yaml.Marshal(doc["otelsim"])
	if err != nil || doc["otelsim"] == nil {
		t.Fatalf("example.yaml has no otelsim section: %v", err)
	}
	var cfg Config
	if err := yaml.UnmarshalWithOptions(section, &cfg, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("the otelsim section of example.yaml: %v", err)
	}
	if cfg.Enabled || cfg.Spec != "otelsim.yaml" {
		t.Errorf("the example is enabled (%v) or names the spec %q", cfg.Enabled, cfg.Spec)
	}
	cfg.Enabled = true
	if err := cfg.Validate(); err != nil {
		t.Errorf("the example does not validate: %v", err)
	}
	// What the example spells out is what leaving it out gives.
	want := Config{Enabled: true, Spec: cfg.Spec}.withDefaults()
	for _, table := range sink.Tables {
		if got := cfg.Tables.name(table); got != table.DefaultName() {
			t.Errorf("the example names the %s table %q; the default is %q", table, got, table.DefaultName())
		}
	}
	cfg.Tables = TablesConfig{}
	if got := cfg.withDefaults(); got != want {
		t.Errorf("the example's values are\n %+v\nthe defaults are\n %+v", got, want)
	}

	// The insert section documents the age limit a live run relies on.
	var ins struct {
		Insert insert.Config `yaml:"insert"`
	}
	if err := yaml.Unmarshal(data, &ins); err != nil {
		t.Fatal(err)
	}
	if ins.Insert.BatchMaxAge != 0 || !strings.Contains(string(data), "batch_max_age: 0s") {
		t.Errorf("example.yaml gives insert.batch_max_age as %v", ins.Insert.BatchMaxAge)
	}
}
