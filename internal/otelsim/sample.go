package otelsim

import (
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/sink"
)

func cliSample(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("sample", "[flags] [spec]", "Generates a short stretch of what a spec describes and prints some of it, to\nsee what the data looks like before sending any. With --unit it prints that\nunit's metrics and logs, with --trace one trace and the logs written in it,\nand with neither a count of everything. Without a spec, uses the default one.", stderr)
	mf := addModelFlags(fs)
	unit := fs.String("unit", "", "print the metrics and logs of this unit")
	metric := fs.String("metric", "", "with --unit: only metrics whose name contains this")
	trace := fs.String("trace", "", `print a trace whose first span's name contains this, such as "POST /checkout"; "any" takes the first`)
	failed := fs.Bool("failed", false, "with --trace: only a trace with a failed span")
	seconds := fs.Int("seconds", 600, "simulated time to generate, in seconds, ending where the backfill ends")
	series := fs.Int("series", 3, "with --unit: series to print per metric")
	points := fs.Int("points", 6, "with --unit: data points to print per series")
	logs := fs.Int("logs", 3, "with --unit: records to print of each kind of log line and event")
	rest, err := parse(fs, args, stderr, 1)
	if err != nil {
		return err
	}
	if *seconds < 1 {
		return fmt.Errorf("--seconds must be at least 1")
	}
	m, err := mf.build(specArg(rest))
	if err != nil {
		return err
	}
	for _, w := range m.Warnings {
		fmt.Fprintln(stderr, "warning:", w)
	}
	from, to := m.End-int64(*seconds), m.End
	switch {
	case *unit != "":
		return sampleUnit(stdout, m, *unit, *metric, from, to, *series, *points, *logs)
	case *trace != "" || *failed:
		return sampleTrace(stdout, m, *trace, *failed, from, to)
	}
	sampleAll(stdout, m, from, to)
	return nil
}

// seriesSample collects the points of one series.
type seriesSample struct {
	s      *plan.Series
	values []float64
	hist   *engine.Hist // the latest point of a histogram
	first  int64
}

// metricSample collects the points of some series. It implements
// engine.MetricWriter.
type metricSample struct {
	by    map[*plan.Series]*seriesSample
	order []*seriesSample
	keep  func(*plan.Series) bool
	// points counts the points written, by table.
	points [sink.NumTables]int
}

func (c *metricSample) get(s *plan.Series, ts int64) *seriesSample {
	if c.keep != nil && !c.keep(s) {
		return nil
	}
	ss := c.by[s]
	if ss == nil {
		ss = &seriesSample{s: s, first: ts}
		c.by[s] = ss
		c.order = append(c.order, ss)
	}
	return ss
}

func (c *metricSample) Gauge(s *plan.Series, _, ts int64, v float64) {
	c.points[sink.Gauge]++
	if ss := c.get(s, ts); ss != nil {
		ss.values = append(ss.values, v)
	}
}

func (c *metricSample) Sum(s *plan.Series, _, ts int64, v float64) {
	c.points[sink.Sum]++
	if ss := c.get(s, ts); ss != nil {
		ss.values = append(ss.values, v)
	}
}

func (c *metricSample) Histogram(s *plan.Series, _, ts int64, h *engine.Hist) {
	c.points[sink.Histogram]++
	if ss := c.get(s, ts); ss != nil {
		ss.values = append(ss.values, float64(h.Count))
		cp := *h
		cp.Buckets = append([]uint64(nil), h.Buckets...)
		ss.hist = &cp
	}
}

// recordSample collects log records and spans. It implements
// engine.LogWriter and engine.SpanWriter.
type recordSample struct {
	logs     []engine.LogRecord
	spans    []engine.Span
	keepLogs int // most log records to keep; negative keeps all
	keepSpan bool
	nLogs    int
	nSpans   int
}

func (c *recordSample) Log(r *engine.LogRecord) {
	c.nLogs++
	if c.keepLogs >= 0 && len(c.logs) >= c.keepLogs {
		return
	}
	x := *r
	x.Attrs = append(kv.Set(nil), r.Attrs...)
	c.logs = append(c.logs, x)
}

func (c *recordSample) Span(s *engine.Span) {
	c.nSpans++
	if !c.keepSpan {
		return
	}
	x := *s
	x.Attrs = append(kv.Set(nil), s.Attrs...)
	x.Events = append([]engine.SpanEvent(nil), s.Events...)
	x.Links = append([]engine.SpanLink(nil), s.Links...)
	c.spans = append(c.spans, x)
}

// runTraces generates the requests of [from, to) and hands them to the
// writers.
func runTraces(m *Model, from, to int64, sw engine.SpanWriter, lw engine.LogWriter) (traces uint64) {
	if m.Traces == nil {
		return 0
	}
	for i := 0; i < m.Traces.Shards(); i++ {
		sh := m.Traces.Shard(i)
		for t := from; t < to; t++ {
			sh.Step(t, sw, lw)
		}
		sh.Drain(math.MaxInt64, sw, lw)
		n, _, _ := sh.Counts()
		traces += n
	}
	return traces
}

// traceStats is what the services' requests add up to, per second at mean
// load.
type traceStats struct {
	spans, logs   float64
	spansPerTrace float64
}

// measureTraces generates a stretch of requests to see how many spans and
// log records one makes.
func measureTraces(m *Model, seconds int64) traceStats {
	var st traceStats
	if m.Traces == nil {
		return st
	}
	rps := m.World.LoadCfg.RPS
	if rps > 0 {
		seconds = int64(math.Max(60, math.Min(3600, 1000/rps)))
	}
	c := &recordSample{}
	traces := runTraces(m, m.End-seconds, m.End, c, c)
	if traces == 0 {
		return st
	}
	st.spansPerTrace = float64(c.nSpans) / float64(traces)
	st.spans = rps * st.spansPerTrace
	st.logs = rps * float64(c.nLogs) / float64(traces)
	return st
}

func sampleUnit(w io.Writer, m *Model, unit, metric string, from, to int64, nSeries, nPoints, nLogs int) error {
	if m.Catalog.Unit(unit) == nil {
		return fmt.Errorf("no unit %q in the catalog (\"clickcannon otelsim plan\" lists the units)", unit)
	}
	if !m.Spec.UnitEnabled(unit) {
		return fmt.Errorf("unit %q is disabled in the spec", unit)
	}

	ms := &metricSample{by: map[*plan.Series]*seriesSample{}}
	if metric != "" {
		ms.keep = func(s *plan.Series) bool { return strings.Contains(s.Metric.Name, metric) }
	}
	streams, interval := 0, int64(0)
	for _, st := range m.Plan.Streams {
		if st.Unit != unit {
			continue
		}
		streams++
		interval = st.Interval
		// Enough reports for the points asked for, however short the stretch.
		begin := min(from, to-st.Interval*int64(nPoints+1))
		str := engine.NewMetricStream(st, begin)
		for str.Next < to {
			str.Step(ms)
		}
	}
	// Log lines and events, by kind: every source that writes the same line
	// (one per instance or per entity) counts as one kind.
	type logKind struct {
		label   string
		sources int
		rate    float64
		every   int64 // the period of a kind that is on a timer
		each    int   // and the records one writer has each period
		surge   float64
		total   int
		kept    []engine.LogRecord
		// shown are records that were not written in the stretch sampled:
		// they show what an incident would write. staged says that the
		// records kept are those.
		shown  []engine.LogRecord
		staged bool
	}
	var kinds []*logKind
	byLabel := map[string]*logKind{}
	for _, src := range m.Plan.Logs {
		if src.Unit != unit {
			continue
		}
		k := byLabel[src.Label]
		if k == nil {
			k = &logKind{label: src.Label}
			byLabel[src.Label] = k
			kinds = append(kinds, k)
		}
		k.sources++
		k.rate += src.Rate
		k.surge += src.Surge
		if src.Every > 0 {
			k.every, k.each = src.Every, int(math.Round(src.Rate*float64(src.Every)))
		}
		// Every source keeps its first records; the kind then shows the
		// earliest of them all, so that a line with a source per route
		// shows its routes and not the first of them.
		ls := &recordSample{keepLogs: nLogs}
		str := engine.NewLogStream(src)
		for t := from; t < to; t++ {
			str.Step(t, t+1, ls)
		}
		k.total += ls.nLogs
		k.kept = append(k.kept, ls.logs...)
		// A line that only an incident brings on, or one for failures that
		// did not happen in this window: show what it would look like, by
		// writing it at its surge rate, or as if every call failed.
		stage := src.Surge
		if stage == 0 && src.Role == plan.RoleErrors && src.ErrBase > 0 {
			stage = src.Rate / src.ErrBase
		}
		if ls.nLogs == 0 && stage > 0 && len(k.kept) == 0 && len(k.shown) < nLogs {
			staged := *src
			staged.Rate, staged.Surge, staged.Role = stage, 0, plan.RoleNone
			ls := &recordSample{keepLogs: nLogs - len(k.shown)}
			str := engine.NewLogStream(&staged)
			for t := from; t < to && ls.nLogs < nLogs; t++ {
				str.Step(t, t+1, ls)
			}
			k.shown = append(k.shown, ls.logs...)
		}
	}
	for _, k := range kinds {
		if len(k.kept) == 0 && len(k.shown) > 0 {
			k.kept, k.staged = k.shown, true
		}
		sort.SliceStable(k.kept, func(i, j int) bool { return k.kept[i].Time < k.kept[j].Time })
		if len(k.kept) > nLogs {
			k.kept = k.kept[:nLogs]
		}
	}

	// Resources, named in the order they appear.
	labels := map[*plan.Emitter]string{}
	var emitters []*plan.Emitter
	label := func(e *plan.Emitter) string {
		l, ok := labels[e]
		if !ok {
			l = "R" + strconv.Itoa(len(labels)+1)
			labels[e] = l
			emitters = append(emitters, e)
		}
		return l
	}

	// Group the series by metric, in name order. Each instance of a unit
	// has its own definition of a metric, so the grouping is by what the
	// definition says and not by which one it is.
	type metricKey struct {
		name, unit string
		kind       plan.Kind
		monotonic  bool
	}
	byMetric := map[metricKey][]*seriesSample{}
	var metrics []*plan.Metric
	keyOf := func(m *plan.Metric) metricKey { return metricKey{m.Name, m.UnitStr, m.Kind, m.Monotonic} }
	for _, ss := range ms.order {
		k := keyOf(ss.s.Metric)
		if _, ok := byMetric[k]; !ok {
			metrics = append(metrics, ss.s.Metric)
		}
		byMetric[k] = append(byMetric[k], ss)
	}
	sort.SliceStable(metrics, func(i, j int) bool { return metrics[i].Name < metrics[j].Name })

	var body strings.Builder
	for _, mt := range metrics {
		all := byMetric[keyOf(mt)]
		kind := mt.Kind.String()
		if mt.Kind == plan.Sum {
			kind = "sum, cumulative"
			if mt.Monotonic {
				kind += ", monotonic"
			}
		}
		fmt.Fprintf(&body, "\n%s  (%s, unit %q)  %d series\n", mt.Name, kind, mt.UnitStr, len(all))
		if d := firstLine(mt.Description); d != "" {
			fmt.Fprintf(&body, "    %s\n", d)
		}
		fmt.Fprintf(&body, "    model %s\n", modelText(all[0].s))
		// The series to print: the first of every set of cases the rule
		// has, so that each case is seen, and as many of the others as
		// there is room for, in the order they come in.
		first := map[*seriesSample]bool{}
		seen := map[string]bool{}
		for _, ss := range all {
			if !seen[ss.s.Case] {
				seen[ss.s.Case], first[ss] = true, true
			}
		}
		room := nSeries - len(first)
		var show []*seriesSample
		for _, ss := range all {
			switch {
			case nSeries < 1:
			case first[ss]:
				show = append(show, ss)
			case room > 0:
				show = append(show, ss)
				room--
			}
		}
		// The model line above describes the first series. Where the cases
		// that apply change from one printed series to the next, say what
		// applies now and the model it makes.
		under := all[0].s.Case
		for _, ss := range show {
			vals := ss.values
			if len(vals) > nPoints {
				vals = vals[len(vals)-nPoints:]
			}
			fmt.Fprintf(&body, "  %-4s %s\n", label(ss.s.Emitter), attrText(ss.s.Attrs))
			if ss.s.Case != under {
				what := "no case"
				if ss.s.Case != "" {
					what = "case " + ss.s.Case
				}
				fmt.Fprintf(&body, "        %s: %s\n", what, modelOnly(ss.s))
			}
			under = ss.s.Case
			if ss.hist != nil {
				h := ss.hist
				fmt.Fprintf(&body, "        count  %s\n", valuesText(vals, true))
				if h.Count > 0 {
					fmt.Fprintf(&body, "        latest: sum %s, mean %s, min %s, max %s\n", fnum(h.Sum), fnum(h.Sum/float64(h.Count)), fnum(h.Min), fnum(h.Max))
					fmt.Fprintf(&body, "        buckets %s\n", bucketText(h))
				}
				continue
			}
			fmt.Fprintf(&body, "        %s\n", valuesText(vals, mt.Int))
		}
		if len(all) > len(show) {
			fmt.Fprintf(&body, "  ... and %d more series\n", len(all)-len(show))
		}
	}

	fmt.Fprintf(w, "unit %s: %d metrics, %d series from %d reporters, reported every %s\n", unit, len(metrics), len(ms.order), streams, (time.Duration(interval) * time.Second).String())
	if len(metrics) == 0 {
		fmt.Fprintln(w, "(no metric series: the unit has none enabled, or the filter matched none)")
	}
	var logLines strings.Builder
	for _, k := range kinds {
		sort.SliceStable(k.kept, func(i, j int) bool { return k.kept[i].Time < k.kept[j].Time })
		rate := fnum(k.rate) + " a second at mean load"
		if k.surge > 0 {
			rate += ", up to " + fnum(k.surge) + " more in an incident"
		}
		if k.every > 0 {
			// On a timer: how often, and how many each time.
			rate = "every " + period(k.every)
			if k.each > 1 {
				rate = strconv.Itoa(k.each) + " " + rate
			}
		}
		fmt.Fprintf(&logLines, "\n%s  (%s, %s; %d in %ds)\n", k.label, plural(k.sources, "source"), rate, k.total, to-from)
		if k.staged {
			logLines.WriteString("    none in this stretch; an incident would write:\n")
		}
		logLines.WriteString(logText(k.kept, label, 0))
	}
	if len(emitters) > 0 {
		fmt.Fprintln(w, "\nresources")
		for _, e := range emitters {
			fmt.Fprintf(w, "  %-4s scope %s %s\n       %s\n", labels[e], e.ScopeName, e.ScopeVersion, attrText(e.Resource))
		}
	}
	if body.Len() > 0 {
		fmt.Fprintf(w, "\nmetrics (the last %d points of each series)\n", nPoints)
		io.WriteString(w, body.String())
	}
	if len(kinds) > 0 {
		fmt.Fprintf(w, "\nlogs and events (up to %d of each kind)\n", nLogs)
		io.WriteString(w, logLines.String())
	}
	return nil
}

// modelOnly is modelText without the note on which series it describes.
func modelOnly(s *plan.Series) string {
	t := modelText(s)
	if i := strings.LastIndex(t, "  (first series"); i >= 0 {
		t = t[:i]
	}
	return t
}

// period writes a timer's period the way an overlay gives it.
func period(secs int64) string {
	switch {
	case secs%3600 == 0:
		return strconv.FormatInt(secs/3600, 10) + "h"
	case secs%60 == 0:
		return strconv.FormatInt(secs/60, 10) + "m"
	}
	return strconv.FormatInt(secs, 10) + "s"
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func attrText(s kv.Set) string {
	if len(s) == 0 {
		return "{}"
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, a := range s {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(a.Key)
		b.WriteByte('=')
		b.WriteString(clip(a.Value, 60))
	}
	b.WriteByte('}')
	return b.String()
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", "\\n")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func fnum(v float64) string {
	a := math.Abs(v)
	switch {
	case v == math.Trunc(v) && a < 1e15:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case a >= 1000:
		return strconv.FormatFloat(v, 'f', 1, 64)
	case a >= 1:
		return strconv.FormatFloat(v, 'f', 3, 64)
	}
	return strconv.FormatFloat(v, 'g', 4, 64)
}

func valuesText(vals []float64, integer bool) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		if integer {
			parts[i] = strconv.FormatFloat(v, 'f', 0, 64)
		} else {
			parts[i] = fnum(v)
		}
	}
	return strings.Join(parts, "  ")
}

// bucketText lists a histogram's non-empty buckets by their upper bounds.
func bucketText(h *engine.Hist) string {
	var parts []string
	for i, n := range h.Buckets {
		if n == 0 {
			continue
		}
		bound := "+Inf"
		if i < len(h.Bounds) {
			bound = fnum(h.Bounds[i])
		}
		parts = append(parts, "≤"+bound+": "+strconv.FormatUint(n, 10))
	}
	return strings.Join(parts, ", ")
}

// logText renders log records, one per line with its attributes beneath.
// Times are shown relative to base when it is set.
func logText(logs []engine.LogRecord, label func(*plan.Emitter) string, base int64) string {
	var b strings.Builder
	for i := range logs {
		l := &logs[i]
		when := time.Unix(0, l.Time).UTC().Format("15:04:05.000")
		if base != 0 {
			when = fmt.Sprintf("%+.3fms", float64(l.Time-base)/1e6)
		}
		who := l.Emitter.Service
		if label != nil {
			who = label(l.Emitter)
		}
		what := l.Body
		if l.EventName != "" {
			what = "event " + l.EventName
			if l.Body != "" {
				what += ": " + l.Body
			}
		}
		fmt.Fprintf(&b, "  %s  %-5s %-8s %s\n", when, who, l.SeverityText, strings.ReplaceAll(what, "\n", "\n        "))
		for _, a := range l.Attrs {
			fmt.Fprintf(&b, "        %s = %s\n", a.Key, strings.ReplaceAll(a.Value, "\n", "\n          "))
		}
	}
	return b.String()
}

func sampleTrace(w io.Writer, m *Model, name string, failed bool, from, to int64) error {
	if m.Traces == nil {
		return fmt.Errorf("the spec generates no traces")
	}
	if name == "any" {
		name = ""
	}
	c := &recordSample{keepLogs: -1, keepSpan: true}
	runTraces(m, from, to, c, c)

	byTrace := map[[16]byte][]*engine.Span{}
	var order [][16]byte
	for i := range c.spans {
		s := &c.spans[i]
		if _, ok := byTrace[s.TraceID]; !ok {
			order = append(order, s.TraceID)
		}
		byTrace[s.TraceID] = append(byTrace[s.TraceID], s)
	}
	for _, id := range order {
		spans := byTrace[id]
		var root *engine.Span
		bad := false
		for _, s := range spans {
			if !s.HasParent {
				root = s
			}
			bad = bad || s.Status == engine.StatusError
		}
		if root == nil || !strings.Contains(root.Name, name) || (failed && !bad) {
			continue
		}
		printTrace(w, id, root, spans)
		var logs []engine.LogRecord
		for i := range c.logs {
			if c.logs[i].HasSpan && c.logs[i].TraceID == id {
				logs = append(logs, c.logs[i])
			}
		}
		sort.SliceStable(logs, func(i, j int) bool { return logs[i].Time < logs[j].Time })
		if len(logs) > 0 {
			fmt.Fprintf(w, "\nlogs and events written in the trace: %d\n", len(logs))
			io.WriteString(w, logText(logs, nil, root.Start))
		}
		return nil
	}
	what := "no trace"
	if failed {
		what = "no failed trace"
	}
	if name != "" {
		what += " starting with a span named like " + strconv.Quote(name)
	}
	return fmt.Errorf("%s among the %d generated in %ds (try a larger --seconds)", what, len(order), to-from)
}

func printTrace(w io.Writer, id [16]byte, root *engine.Span, spans []*engine.Span) {
	children := map[[8]byte][]*engine.Span{}
	for _, s := range spans {
		if s.HasParent {
			children[s.ParentID] = append(children[s.ParentID], s)
		}
	}
	fmt.Fprintf(w, "trace %s  %s  %d spans\n", hex.EncodeToString(id[:]), time.Unix(0, root.Start).UTC().Format(time.RFC3339Nano), len(spans))
	var walk func(s *engine.Span, depth int)
	walk = func(s *engine.Span, depth int) {
		ind := strings.Repeat("  ", depth)
		status := ""
		if s.Status != engine.StatusUnset {
			status = "  " + s.Status.String()
			if s.StatusMessage != "" {
				status += ": " + clip(s.StatusMessage, 90)
			}
		}
		fmt.Fprintf(w, "\n%s%s  %s  [%s]  +%.3fms  %.3fms%s\n", ind, s.Emitter.Service, s.Name, s.Kind,
			float64(s.Start-root.Start)/1e6, float64(s.Duration)/1e6, status)
		fmt.Fprintf(w, "%s    span %s  scope %s %s\n", ind, hex.EncodeToString(s.SpanID[:]), s.Emitter.ScopeName, s.Emitter.ScopeVersion)
		for _, a := range s.Attrs {
			fmt.Fprintf(w, "%s    %s = %s\n", ind, a.Key, clip(a.Value, 120))
		}
		for _, e := range s.Events {
			fmt.Fprintf(w, "%s    event %s  +%.3fms\n", ind, e.Name, float64(e.Time-root.Start)/1e6)
			for _, a := range e.Attrs {
				fmt.Fprintf(w, "%s      %s = %s\n", ind, a.Key, strings.ReplaceAll(a.Value, "\n", "\n"+ind+"        "))
			}
		}
		for _, l := range s.Links {
			fmt.Fprintf(w, "%s    link to span %s\n", ind, hex.EncodeToString(l.SpanID[:]))
		}
		cs := children[s.SpanID]
		sort.SliceStable(cs, func(i, j int) bool { return cs[i].Start < cs[j].Start })
		for _, ch := range cs {
			walk(ch, depth+1)
		}
	}
	walk(root, 0)
}

// sampleAll generates everything for the stretch and counts it.
func sampleAll(w io.Writer, m *Model, from, to int64) {
	secs := float64(to - from)
	ms := &metricSample{by: map[*plan.Series]*seriesSample{}, keep: func(*plan.Series) bool { return false }}
	if m.Spec.Signals.Metrics {
		for _, st := range m.Plan.Streams {
			str := engine.NewMetricStream(st, from)
			for str.Next < to {
				str.Step(ms)
			}
		}
	}
	points := ms.points
	infra := &recordSample{}
	for _, src := range m.Plan.Logs {
		str := engine.NewLogStream(src)
		for t := from; t < to; t++ {
			str.Step(t, t+1, infra)
		}
	}
	c := &recordSample{keepLogs: -1, keepSpan: true}
	var sw engine.SpanWriter
	var lw engine.LogWriter
	if m.Spec.Signals.Traces {
		sw = c
	}
	if m.Spec.Signals.Logs {
		lw = c
	}
	traces := runTraces(m, from, to, sw, lw)

	fmt.Fprintf(w, "%ds of simulated time ending %s\n\n", to-from, time.Unix(to, 0).UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "%-20s %12s %12s\n", "TABLE", "ROWS", "ROWS/S")
	row := func(name string, n int) {
		if n > 0 {
			fmt.Fprintf(w, "%-20s %12d %12.1f\n", name, n, float64(n)/secs)
		}
	}
	for _, t := range []sink.Table{sink.Gauge, sink.Sum, sink.Histogram} {
		row(t.String(), points[t])
	}
	row("traces", c.nSpans)
	row("logs", c.nLogs+infra.nLogs)

	if c.nSpans > 0 {
		kinds, failedSpans, roots, failedRoots := map[string]int{}, 0, 0, 0
		names := map[string]bool{}
		for i := range c.spans {
			s := &c.spans[i]
			kinds[s.Kind.String()]++
			names[s.Emitter.Service+"\x00"+s.Name] = true
			if s.Status == engine.StatusError {
				failedSpans++
			}
			if !s.HasParent {
				roots++
				if s.Status == engine.StatusError {
					failedRoots++
				}
			}
		}
		fmt.Fprintf(w, "\ntraces: %d (%.1f/s), %.1f spans each, %d distinct operations; %.2f%% of requests and %.2f%% of spans failed\n",
			traces, float64(traces)/secs, float64(c.nSpans)/float64(max(traces, 1)), len(names),
			100*float64(failedRoots)/float64(max(roots, 1)), 100*float64(failedSpans)/float64(c.nSpans))
		fmt.Fprintf(w, "span kinds: %s\n", countText(kinds))
	}
	if n := c.nLogs + infra.nLogs; n > 0 {
		sev, events := map[string]int{}, map[string]int{}
		for i := range c.logs {
			l := &c.logs[i]
			if l.EventName != "" {
				events[l.EventName]++
				continue
			}
			sev[strings.ToUpper(l.SeverityText)]++
		}
		fmt.Fprintf(w, "\nlogs: %d from the services' requests, %d from infrastructure\n", c.nLogs, infra.nLogs)
		if len(sev) > 0 {
			fmt.Fprintf(w, "service log severities: %s\n", countText(sev))
		}
		if len(events) > 0 {
			fmt.Fprintf(w, "service events: %s\n", countText(events))
		}
	}
}

// countText renders counts, largest first.
func countText(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + " " + strconv.Itoa(m[k])
	}
	return strings.Join(parts, ", ")
}

// modelText describes the value model of a series (the first of its metric),
// for someone deciding whether an overlay should change it.
func modelText(s *plan.Series) string {
	m := &s.Model
	var b strings.Builder
	b.WriteString(m.Kind.String())
	add := func(format string, a ...any) { fmt.Fprintf(&b, ", "+format, a...) }
	switch m.Kind {
	case plan.Constant:
		add("value %s", fnum(m.Base))
	case plan.Level:
		add("base %s", fnum(m.Base))
	case plan.Ratio:
		add("base %s of %s", fnum(m.Base), fnum(m.Max))
	case plan.Rate:
		if s.Of != nil {
			// What the counter is worked out from, and nothing else.
			if m.Each > 0 && m.Each != 1 {
				add("adds up %s times what %s reads", fnum(m.Each), s.Of.Metric.Name)
			} else {
				add("adds up what %s reads", s.Of.Metric.Name)
			}
			return b.String() + "  (first series)"
		}
		add("%s a second", fnum(m.Base))
		if m.Each > 0 {
			add("%s for each", fnum(m.Each))
			if m.Sigma > 0 {
				add("give or take %s of that", fnum(m.Sigma))
			}
		}
	case plan.Distribution:
		add("%s observations a second", fnum(m.Base))
		if m.Median > 0 {
			add("median %s, sigma %s", fnum(m.Median), fnum(m.Sigma))
		}
		if s.Metric.Kind == plan.Histogram {
			switch n := len(m.Bounds); {
			case n == 0:
				b.WriteString(", one bucket")
			case n <= 4:
				parts := make([]string, n)
				for i, v := range m.Bounds {
					parts[i] = fnum(v)
				}
				add("buckets at %s", strings.Join(parts, ", "))
			default:
				add("%d buckets from %s to %s", n+1, fnum(m.Bounds[0]), fnum(m.Bounds[n-1]))
			}
		}
	case plan.Share, plan.ShareRate:
		if s.Group != nil {
			add("total %s", fnum(s.Group.Total))
			if m.Kind == plan.ShareRate {
				b.WriteString(" a second")
			}
			add("load %s, noise %s", fnum(s.Group.Load), fnum(s.Group.Noise))
		}
	case plan.Timestamp, plan.Age:
		if m.Period > 0 {
			add("every %s s", fnum(m.Period))
		}
		if m.Kind == plan.Age && m.Base > 0 {
			add("%s a second pile up, load %s", fnum(m.Base), fnum(m.Load))
		}
	}
	switch m.Kind {
	case plan.Level, plan.Ratio, plan.Rate, plan.Distribution:
		add("load %s, noise %s", fnum(m.Load), fnum(m.Noise))
	}
	if m.Kind == plan.Level && (m.Min != 0 || m.Max != 0) {
		if m.Max != 0 {
			add("between %s and %s", fnum(m.Min), fnum(m.Max))
		} else {
			add("at least %s", fnum(m.Min))
		}
	}
	if (m.Kind == plan.Rate || m.Kind == plan.Distribution) && m.Max > 0 {
		add("at most %s a second", fnum(m.Max))
	}
	if m.Growth != 0 {
		add("growth %s a day", fnum(m.Growth))
	}
	if m.Role != plan.RoleNone {
		add("role %s", m.Role)
	}
	if m.Plus > 0 {
		add("plus %s whatever the load", fnum(m.Plus))
	}
	if m.Jitter > 0 {
		add("jitter %s", fnum(m.Jitter))
	}
	if m.Surge != 0 {
		add("surge %s", fnum(m.Surge))
	}
	if len(s.Terms) > 0 || plan.FromTopology(s.Metric.Unit, s.Metric.Name) {
		// What the simulated services do decides it, not a rule.
		b.WriteString(", follows the topology")
	}
	if s.NotMonotonic {
		b.WriteString(", a reading under a counter's declaration (not_monotonic)")
	}
	if s.Case != "" {
		return b.String() + "  (first series, case " + s.Case + ")"
	}
	return b.String() + "  (first series)"
}
