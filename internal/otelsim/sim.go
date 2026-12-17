package otelsim

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/insert"
	"clickcannon/internal/metrics"
	otelexport "clickcannon/internal/otel"
	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/sink"
)

// Options is what a run needs beside its own section of the configuration.
type Options struct {
	Config Config
	// Insert is the native ClickHouse sink, when it is enabled, and OTel the
	// OTLP sink. With both, OTLP is used, as elsewhere in ClickCannon. With
	// neither the run is a dry run: everything is generated and counted, and
	// nothing is sent.
	Insert *insert.Config
	OTel   *otelexport.Config
	// Seed is the seed of the run when the spec has none.
	Seed string
	// Now is when the run starts. Zero means the present.
	Now time.Time
}

// Sink modes.
const (
	modeDry    = "dry-run"
	modeNative = "clickhouse"
	modeOTLP   = "otlp"
)

// Sim is one run: a planned model, the tables it writes to and the threads
// that generate it.
type Sim struct {
	log  *slog.Logger
	cfg  Config
	opts Options
	mode string
	*Model

	outs    [sink.NumTables]*sink.Output
	workers []*worker
	live    bool
	// now is the clock live generation follows, and sleep how it waits for
	// that clock: for d, or until ctx ends, which it reports by returning
	// false.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) bool
}

// sleep waits for d, or until ctx ends. It reports whether the wait was seen
// through.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// New plans a run and prepares its tables. With the native sink it connects
// to ClickHouse to look at the tables, creating them first if the
// configuration says so.
func New(ctx context.Context, log *slog.Logger, o Options) (*Sim, error) {
	cfg := o.Config.withDefaults()
	log = log.With("component", "otelsim")
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}

	m, err := BuildModel(ModelOptions{CatalogDir: cfg.Catalog, SpecPath: cfg.Spec, Seed: o.Seed, Now: now})
	if err != nil {
		return nil, err
	}
	s := &Sim{log: log, cfg: cfg, opts: o, Model: m, mode: modeDry, live: m.Spec.Time.Live, now: time.Now, sleep: sleep}
	switch {
	case o.OTel != nil:
		s.mode = modeOTLP
		if o.Insert != nil {
			log.Warn("both insert and otel are enabled; otelsim exports over OTLP and does not insert")
		}
	case o.Insert != nil:
		s.mode = modeNative
		if s.live && o.Insert.BatchMaxAge == 0 {
			// Rows are only visible once their INSERT ends, and at live
			// rates an INSERT can take a long time to reach batch_size.
			ins := *o.Insert
			ins.BatchMaxAge = defaultLiveBatchAge
			s.opts.Insert = &ins
			log.Info("live run: ending each INSERT after " + defaultLiveBatchAge.String() + " so that rows show up promptly (set insert.batch_max_age to change it)")
		}
	}
	for _, w := range m.Warnings {
		log.Warn(w)
	}

	consumers := 0
	switch s.mode {
	case modeNative:
		consumers = s.opts.Insert.Threads
	case modeOTLP:
		consumers = o.OTel.Threads
	}
	blocks := (cfg.Threads + consumers) * 2

	// A retention is given to the tables this run creates, and only to
	// those: a table that is already there may hold someone's data.
	retention, err := cfg.retention()
	if err != nil {
		return nil, err
	}
	switch {
	case retention == 0:
	case s.mode != modeNative || !cfg.CreateTables:
		log.Warn("otelsim.retention has no effect on this run: it is given to the tables that create_tables creates, over native inserts", "retention", cfg.Retention)
		retention = 0
	case now.Sub(time.Unix(m.Start, 0)) > retention:
		log.Warn("the backfill starts further back than otelsim.retention: ClickHouse deletes rows older than the retention",
			"backfill_from", time.Unix(m.Start, 0).UTC().Format(time.RFC3339), "retention", cfg.Retention)
	}

	var schema *sink.Schema
	if s.mode == modeNative {
		if schema, err = sink.OpenSchema(ctx, &s.opts.Insert.ClickHouse); err != nil {
			return nil, err
		}
		defer schema.Close()
	}
	need := m.Tables()
	var names []string
	for _, t := range sink.Tables {
		if !need[t] {
			continue
		}
		name := s.tableName(t)
		layout := sink.DefaultLayout(t)
		if schema != nil {
			if cfg.CreateTables {
				existed, err := schema.Create(ctx, t, name, retention)
				if err != nil {
					return nil, err
				}
				if existed && retention > 0 {
					if err := s.checkRetention(ctx, schema, t, name, retention); err != nil {
						return nil, err
					}
				}
			}
			if layout, err = schema.Layout(ctx, t, name); err != nil {
				return nil, err
			}
		}
		s.outs[t] = sink.NewOutput(t, name, layout, blocks, s.mode != modeDry)
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, errors.New("otelsim: the spec leaves nothing to generate: every enabled signal is empty")
	}

	r := m.Rates()
	points := 0.0
	for _, p := range r.Points {
		points += p
	}
	log.Info("planned",
		"sink", s.mode,
		"seed", m.Seed,
		"catalog", catalogVersions(m.Catalog),
		"units", len(m.Plan.Units),
		"series", m.Plan.Series,
		"metric_points_per_sec", round1(points),
		"requests_per_sec", r.Requests,
		"backfill_from", time.Unix(m.Start, 0).UTC().Format(time.RFC3339),
		"backfill_to", time.Unix(m.End, 0).UTC().Format(time.RFC3339),
		"live", s.live,
		"threads", cfg.Threads,
		"tables", strings.Join(names, ","),
	)
	return s, nil
}

// checkRetention says so when a table that was already there does not have
// the retention the configuration asks for, and how to give it that. The
// table is left as it is.
func (s *Sim) checkRetention(ctx context.Context, schema *sink.Schema, t sink.Table, name string, retention time.Duration) error {
	have, err := schema.TableTTL(ctx, name)
	if err != nil {
		return err
	}
	want := sink.TTL(t, retention)
	if sink.SameTTL(have, want) {
		return nil
	}
	if have == "" {
		have = "none"
	}
	table := sink.QuoteTable(s.opts.Insert.ClickHouse.Database, name)
	s.log.Warn("the table already exists and keeps its own retention: otelsim.retention is only given to tables this run creates",
		"table", table, "table_ttl", have, "retention", s.cfg.Retention,
		"to_change_it", "ALTER TABLE "+table+" MODIFY TTL "+want)
	return nil
}

func catalogVersions(cat *catalog.Catalog) string {
	var parts []string
	for _, src := range cat.Lock.Sources {
		parts = append(parts, src.Name+" "+src.Version)
	}
	return strings.Join(parts, ", ")
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// tableName returns the name of the table a kind of row goes to.
func (s *Sim) tableName(t sink.Table) string {
	if name := s.cfg.Tables.name(t); name != "" {
		return name
	}
	if s.opts.Insert != nil {
		switch t {
		case sink.Logs:
			if name := s.opts.Insert.ClickHouse.LogsTable; name != "" {
				return name
			}
		case sink.Traces:
			if name := s.opts.Insert.ClickHouse.TracesTable; name != "" {
				return name
			}
		}
	}
	return t.DefaultName()
}

// Pools returns the block pools of the run's tables as one, for ClickCannon's
// own metrics.
func (s *Sim) Pools() block.Pool {
	var ps sink.Pools
	for _, o := range s.outs {
		if o != nil {
			ps = append(ps, o.Pool)
		}
	}
	return ps
}

// Rows returns the number of rows generated so far, by table.
func (s *Sim) Rows() (rows [sink.NumTables]uint64, total uint64) {
	for t, o := range s.outs {
		if o != nil {
			rows[t] = o.Rows()
			total += rows[t]
		}
	}
	return rows, total
}

// Run generates the run: the backfill window first, as fast as the sink takes
// it, then, for a live run, the present as it happens.
//
// When ctx ends, generation stops and what has been generated is sent before
// Run returns. When hard ends, everything stops at once and what is in flight
// is dropped. m may be nil.
func (s *Sim) Run(ctx, hard context.Context, m metrics.Store) error {
	if m == nil {
		m = metrics.NewDisabledStore()
	}
	sinkCtx, cancelSinks := context.WithCancel(hard)
	defer cancelSinks()

	// The sink: one set of ClickCannon's insert or export workers per table.
	// lost asks each what it failed to deliver.
	var sinks sync.WaitGroup
	var lost []func() (sends, rows uint64)
	types := attrTypes(s.Catalog)
	for _, o := range s.outs {
		if o == nil || o.Queue == nil {
			continue
		}
		var run func(context.Context) error
		switch s.mode {
		case modeNative:
			sch := insert.NewScheduler(s.log.With("table", o.Name), s.opts.Insert, o.Name, o.NewBlock, o.Pool, o.Queue, m)
			run, lost = sch.Run, append(lost, sch.Lost)
		case modeOTLP:
			sch := otelexport.NewScheduler(s.log.With("table", o.Table.String()), s.opts.OTel, o.Table.Signal(), o.Pool, o.Queue, m)
			sch.SetAttrTypes(types)
			run, lost = sch.Run, append(lost, sch.Lost)
		}
		sinks.Go(func() {
			if err := run(sinkCtx); err != nil && !errors.Is(err, context.Canceled) {
				s.log.Error("sink stopped", "table", o.Name, "err", err)
			}
		})
	}

	s.buildWorkers(hard)
	started := s.now()
	var gen sync.WaitGroup
	for _, wk := range s.workers {
		gen.Go(func() { wk.run(ctx) })
	}

	progressCtx, stopProgress := context.WithCancel(context.Background())
	var progress sync.WaitGroup
	progress.Go(func() { s.reportProgress(progressCtx, m, started) })

	gen.Wait()
	stopProgress()
	progress.Wait()

	// Everything generated is queued. Closing the queues lets the sink
	// workers finish once they have sent it.
	for _, o := range s.outs {
		if o != nil {
			o.Close()
		}
	}
	rows, total := s.Rows()
	elapsed := s.now().Sub(started)
	s.log.Info("generation finished", append([]any{
		"rows", total,
		"elapsed", elapsed.Round(time.Millisecond).String(),
		"rows_per_sec", int64(float64(total) / max(elapsed.Seconds(), 1e-9)),
	}, s.rowAttrs(rows)...)...)

	done := make(chan struct{})
	go func() { sinks.Wait(); close(done) }()
	select {
	case <-done:
	case <-hard.Done():
		<-done
	case <-time.After(s.cfg.DrainTimeout):
		s.log.Warn("the sink did not finish in time; dropping what is left", "drain_timeout", s.cfg.DrainTimeout.String())
		cancelSinks()
		<-done
	}
	if s.mode != modeDry {
		s.log.Info("sink finished", "elapsed", s.now().Sub(started).Round(time.Millisecond).String())
	}
	// A send the sink gave up on is not repeated: an INSERT the server failed
	// may have been kept in part, so sending it again could write rows twice.
	// The run is then not what the spec describes, and says so.
	var sends, missing uint64
	for _, f := range lost {
		n, r := f()
		sends, missing = sends+n, missing+r
	}
	if sends > 0 {
		return fmt.Errorf("the sink failed %d times and those sends were not repeated: up to %d of the %d rows generated are missing (see the warnings above for the cause)", sends, missing, total)
	}
	return nil
}

// rowAttrs returns the row counts of the run's tables as log attributes.
func (s *Sim) rowAttrs(rows [sink.NumTables]uint64) []any {
	var out []any
	for t, o := range s.outs {
		if o != nil {
			out = append(out, sink.Table(t).String(), rows[t])
		}
	}
	return out
}

// buildWorkers spreads the run's work over the generator threads. Every
// metric stream, log source and trace shard has its own random stream, so
// what is generated does not depend on how they are spread.
func (s *Sim) buildWorkers(hard context.Context) {
	n := s.cfg.Threads
	s.workers = make([]*worker, n)
	for i := range s.workers {
		wk := &worker{id: i, sim: s, w: sink.NewWriter(hard, s.outs, s.cfg.BlockRows)}
		wk.pos.Store(s.Start)
		s.workers[i] = wk
	}

	if s.Spec.Signals.Metrics {
		// Largest streams first, dealt round, so every thread gets a like
		// share of the series.
		streams := append([]*streamRef(nil), s.streamRefs()...)
		sort.SliceStable(streams, func(i, j int) bool { return streams[i].series > streams[j].series })
		for i, ref := range streams {
			wk := s.workers[i%n]
			wk.streams = append(wk.streams, engine.NewMetricStream(ref.st, s.Start))
		}
	}
	if s.Spec.Signals.Logs {
		for i, src := range s.Plan.Logs {
			wk := s.workers[i%n]
			wk.logs = append(wk.logs, engine.NewLogStream(src))
		}
	}
	if s.Traces != nil {
		for i := 0; i < s.Traces.Shards(); i++ {
			wk := s.workers[i%n]
			wk.shards = append(wk.shards, s.Traces.Shard(i))
		}
	}
	for _, wk := range s.workers {
		wk.init()
		if s.Spec.Signals.Traces {
			wk.sw = wk.w
		}
		if s.Spec.Signals.Logs {
			wk.lw = wk.w
		}
	}
}

// reportProgress logs how far the run has got, and feeds ClickCannon's own
// metrics.
func (s *Sim) reportProgress(ctx context.Context, m metrics.Store, started time.Time) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var (
		lastRows, lastBlocks uint64
		logRows              uint64
		logAt                = started
		logPos               = s.Start
	)
	count := func() {
		_, rows := s.Rows()
		var blocks uint64
		for _, o := range s.outs {
			if o != nil {
				blocks += o.Blocks()
			}
		}
		m.IncrementMetric(metrics.GenerateRowsTotal, rows-lastRows)
		m.IncrementMetric(metrics.GenerateBlocksTotal, blocks-lastBlocks)
		lastRows, lastBlocks = rows, blocks
	}
	defer count()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		count()
		now := s.now()
		if now.Sub(logAt) < s.cfg.ProgressInterval-100*time.Millisecond {
			continue
		}
		pos := s.position()
		rows, total := s.Rows()
		secs := now.Sub(logAt).Seconds()
		attrs := []any{
			"at", time.Unix(pos, 0).UTC().Format(time.RFC3339),
			"rows", total,
			"rows_per_sec", int64(float64(total-logRows) / secs),
		}
		if pos < s.End {
			attrs = append([]any{"phase", "backfill", "done", fmt.Sprintf("%.1f%%", 100*float64(pos-s.Start)/float64(max(s.End-s.Start, 1)))}, attrs...)
			if speed := float64(pos-logPos) / secs; speed > 0 {
				attrs = append(attrs, "eta", (time.Duration(float64(s.End-pos)/speed) * time.Second).String())
			}
		} else {
			attrs = append([]any{"phase", "live", "behind", now.Sub(time.Unix(pos, 0)).Round(100 * time.Millisecond).String()}, attrs...)
		}
		queued := 0
		for _, o := range s.outs {
			if o != nil && o.Queue != nil {
				queued += len(o.Queue)
			}
		}
		attrs = append(attrs, "queued_blocks", queued)
		s.log.Info("progress", append(attrs, s.rowAttrs(rows)...)...)
		logAt, logRows, logPos = now, total, pos
	}
}

// position returns the second every thread has generated up to.
func (s *Sim) position() int64 {
	pos := int64(0)
	for i, wk := range s.workers {
		if p := wk.pos.Load(); i == 0 || p < pos {
			pos = p
		}
	}
	return pos
}

// attrTypes lists the attributes whose values are not strings, from the
// catalog, so that the OTLP exporter can send them as what they are.
func attrTypes(cat *catalog.Catalog) otelexport.AttrTypes {
	out := otelexport.AttrTypes{}
	for name, typ := range cat.AttrTypes() {
		switch typ {
		case catalog.TypeInt:
			out[name] = otelexport.AttrInt
		case catalog.TypeDouble:
			out[name] = otelexport.AttrDouble
		case catalog.TypeBool:
			out[name] = otelexport.AttrBool
		case catalog.TypeStringArray:
			out[name] = otelexport.AttrStringArray
		case catalog.TypeIntArray:
			out[name] = otelexport.AttrIntArray
		case catalog.TypeDoubleArray:
			out[name] = otelexport.AttrDoubleArray
		case catalog.TypeBoolArray:
			out[name] = otelexport.AttrBoolArray
		}
	}
	return out
}
