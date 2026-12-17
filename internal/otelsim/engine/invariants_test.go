package engine

import (
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

// defaultPlan plans the default spec, incidents included, over a window long
// enough for the incidents to fall inside it.
func defaultPlan(t testing.TB) (*plan.Plan, int64, int64) {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	sp := spec.Default(cat)
	topo, err := world.DefaultTopology()
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	end := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	start := end.Add(-24 * time.Hour)
	if testing.Short() {
		start = end.Add(-6 * time.Hour)
	}
	w, err := world.Build("invariants", sp.World, sp.Load, sp.Incidents, topo, start, end)
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	p, err := plan.Build(plan.Options{Catalog: cat, Spec: sp, World: w})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return p, start.Unix(), end.Unix()
}

// seriesCheck follows one series through a run.
type seriesCheck struct {
	n       int
	lastTS  int64
	last    float64
	lastCnt uint64
}

// checker is a MetricWriter that checks what it is given.
type checker struct {
	t      *testing.T
	by     map[*plan.Series]*seriesCheck
	errs   map[string]int
	groups map[*plan.ShareGroup]map[int64]float64 // share members' values, by time
	points int
}

func (c *checker) fail(s *plan.Series, format string, a ...any) {
	key := s.Metric.Unit + " " + s.Metric.Name + ": " + format
	c.errs[key]++
	if c.errs[key] == 1 {
		c.t.Errorf(s.Metric.Unit+" "+s.Metric.Name+" "+s.Attrs.Fingerprint()+": "+format, a...)
	}
}

func (c *checker) point(s *plan.Series, start, ts int64, v float64) *seriesCheck {
	c.points++
	sc := c.by[s]
	if sc == nil {
		sc = &seriesCheck{}
		c.by[s] = sc
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		c.fail(s, "value is %v", v)
	}
	if sc.n > 0 && ts <= sc.lastTS {
		c.fail(s, "time does not advance: %d after %d", ts, sc.lastTS)
	}
	if start > ts {
		c.fail(s, "start time %d is after the point's time %d", start, ts)
	}
	if s.Metric.Int && v != math.Trunc(v) {
		c.fail(s, "an integer metric reports %v", v)
	}
	return sc
}

func (c *checker) Gauge(s *plan.Series, start, ts int64, v float64) {
	sc := c.point(s, start, ts, v)
	c.model(s, ts, v)
	sc.n, sc.lastTS, sc.last = sc.n+1, ts, v
}

func (c *checker) Sum(s *plan.Series, start, ts int64, v float64) {
	sc := c.point(s, start, ts, v)
	if s.Metric.Monotonic && !s.NotMonotonic {
		if v < 0 {
			c.fail(s, "a counter reports %v", v)
		}
		if sc.n > 0 && v < sc.last {
			c.fail(s, "a counter goes down: %v after %v", v, sc.last)
		}
	} else {
		c.model(s, ts, v)
	}
	sc.n, sc.lastTS, sc.last = sc.n+1, ts, v
}

// model checks a value against what its model promises.
func (c *checker) model(s *plan.Series, ts int64, v float64) {
	m := &s.Model
	switch m.Kind {
	case plan.Ratio:
		max := m.Max
		if max <= 0 {
			max = 1
		}
		if v < 0 || v > max {
			c.fail(s, "a ratio of at most %v reports %v", max, v)
		}
	case plan.Level:
		if lo := math.Ceil(m.Min); s.Metric.Int && v < lo-1e-9 {
			c.fail(s, "a level of at least %v reports %v", m.Min, v)
		} else if !s.Metric.Int && v < m.Min-1e-9 {
			c.fail(s, "a level of at least %v reports %v", m.Min, v)
		}
		if m.Max > 0 && v > m.Max+1e-9 {
			c.fail(s, "a level of at most %v reports %v", m.Max, v)
		}
	case plan.State:
		if v != 0 && v != 1 {
			c.fail(s, "a state reports %v", v)
		}
	case plan.Share:
		if v < 0 {
			c.fail(s, "a share reports %v", v)
		}
		g := c.groups[s.Group]
		if g == nil {
			g = map[int64]float64{}
			c.groups[s.Group] = g
		}
		g[ts] += v
	}
}

func (c *checker) Histogram(s *plan.Series, start, ts int64, h *Hist) {
	c.points++
	sc := c.by[s]
	if sc == nil {
		sc = &seriesCheck{}
		c.by[s] = sc
	}
	if len(h.Buckets) != len(h.Bounds)+1 {
		c.fail(s, "%d buckets for %d bounds", len(h.Buckets), len(h.Bounds))
	}
	for i := 1; i < len(h.Bounds); i++ {
		if h.Bounds[i] <= h.Bounds[i-1] {
			c.fail(s, "bucket bounds are not ascending: %v", h.Bounds)
			break
		}
	}
	var total uint64
	for _, b := range h.Buckets {
		total += b
	}
	if total != h.Count {
		c.fail(s, "buckets add up to %d, count is %d", total, h.Count)
	}
	if h.Count == 0 {
		c.fail(s, "an empty histogram is reported")
	}
	if math.IsNaN(h.Sum) || math.IsInf(h.Sum, 0) || h.Min > h.Max || math.IsInf(h.Min, 0) || math.IsInf(h.Max, 0) {
		c.fail(s, "sum %v, min %v, max %v", h.Sum, h.Min, h.Max)
	}
	if h.Min >= 0 && (h.Sum < h.Min*float64(h.Count)*(1-1e-9) || h.Sum > h.Max*float64(h.Count)*(1+1e-9)) {
		c.fail(s, "sum %v is outside count %d times [%v, %v]", h.Sum, h.Count, h.Min, h.Max)
	}
	if sc.n > 0 && (h.Count < sc.lastCnt || ts <= sc.lastTS) {
		c.fail(s, "count or time goes back: %d at %d after %d at %d", h.Count, ts, sc.lastCnt, sc.lastTS)
	}
	if start > ts {
		c.fail(s, "start time %d is after the point's time %d", start, ts)
	}
	sc.n, sc.lastTS, sc.lastCnt = sc.n+1, ts, h.Count
}

// Every series of the default plan behaves as its instrument and model
// promise, through quiet hours and through the example incidents.
func TestSeriesInvariants(t *testing.T) {
	p, start, end := defaultPlan(t)
	c := &checker{t: t, by: map[*plan.Series]*seriesCheck{}, errs: map[string]int{}, groups: map[*plan.ShareGroup]map[int64]float64{}}
	total := 0
	for _, st := range p.Streams {
		total += len(st.Series)
		ms := NewMetricStream(st, start)
		if ms.Next < start || ms.Next >= start+st.Interval {
			t.Fatalf("a stream of unit %s first reports at %d, outside [%d, %d)", st.Unit, ms.Next, start, start+st.Interval)
		}
		for ms.Next < end {
			ms.Step(c)
		}
	}
	if c.points < total*100 {
		t.Errorf("only %d points from %d series", c.points, total)
	}
	// Every series reports, each as often as its stream does.
	silent := map[string]int{}
	for _, st := range p.Streams {
		want := int((end - start) / st.Interval)
		for _, s := range st.Series {
			sc := c.by[s]
			switch {
			case (sc == nil || sc.n == 0) && s.Model.ErrSide:
				// The failures of a call that has not failed in this window:
				// an SDK has nothing to report either.
			case (sc == nil || sc.n == 0) && s.Metric.Kind == plan.Histogram && (s.Model.Base+s.Model.Plus)*float64(end-start) < 5:
				// Something that only happens in an incident that did not
				// come this way, or too seldom to have happened yet: a
				// histogram without an observation is not reported.
			case sc == nil || sc.n == 0:
				silent[s.Metric.Unit+" "+s.Metric.Name+" ("+s.Metric.Kind.String()+" with model "+s.Model.Kind.String()+")"]++
			case s.Metric.Kind != plan.Histogram && (sc.n < want-1 || sc.n > want+1):
				c.fail(s, "%d points in a window of %d reports", sc.n, want)
			}
		}
	}
	for what, n := range silent {
		t.Errorf("%s: %d series never report", what, n)
	}
	// The parts of a share add up to its total.
	for g, at := range c.groups {
		for ts, sum := range at {
			if tol := 1e-6*g.Total + float64(len(g.Shares)); math.Abs(sum-g.Total) > tol {
				t.Errorf("a share group of total %v adds up to %v at %d", g.Total, sum, ts)
				break
			}
		}
	}
	for key, n := range c.errs {
		if n > 1 {
			t.Logf("%s (%d times)", key, n)
		}
	}
}

// Two streams built from the same plan report the same points, wherever in
// time they start.
func TestStreamsAreReproducible(t *testing.T) {
	p, start, _ := defaultPlan(t)
	type point struct {
		ts int64
		v  float64
	}
	run := func(st *plan.Stream, from, to int64) map[*plan.Series][]point {
		out := map[*plan.Series][]point{}
		rec := &recorder{f: func(s *plan.Series, ts int64, v float64) { out[s] = append(out[s], point{ts, v}) }}
		ms := NewMetricStream(st, from)
		for ms.Next < to {
			ms.Step(rec)
		}
		return out
	}
	checked := 0
	for i, st := range p.Streams {
		if i%7 != 0 {
			continue
		}
		a := run(st, start, start+3600)
		b := run(st, start, start+3600)
		for s, pa := range a {
			pb := b[s]
			if len(pa) != len(pb) {
				t.Fatalf("%s: %d points, then %d", s.Metric.Name, len(pa), len(pb))
			}
			for k := range pa {
				if pa[k] != pb[k] {
					t.Fatalf("%s: point %d is %v, then %v", s.Metric.Name, k, pa[k], pb[k])
				}
			}
			checked++
		}
		// Reports fall on the same instants whenever the stream starts.
		later := run(st, start+1800, start+3600)
		for s, pl := range later {
			if len(pl) == 0 {
				continue
			}
			found := false
			for _, x := range a[s] {
				if x.ts == pl[0].ts {
					found = true
				}
			}
			if !found && len(a[s]) > 0 {
				t.Fatalf("%s: a stream started later reports at %d, which the earlier one does not", s.Metric.Name, pl[0].ts)
			}
		}
	}
	if checked == 0 {
		t.Fatal("nothing was compared")
	}
}

type recorder struct {
	f func(s *plan.Series, ts int64, v float64)
}

func (r *recorder) Gauge(s *plan.Series, start, ts int64, v float64) { r.f(s, ts, v) }
func (r *recorder) Sum(s *plan.Series, start, ts int64, v float64)   { r.f(s, ts, v) }
func (r *recorder) Histogram(s *plan.Series, start, ts int64, h *Hist) {
	r.f(s, ts, float64(h.Count)+h.Sum)
}

// A placeholder the template engine would have filled had it been written
// correctly, or one the planner should have filled.
var leftover = regexp.MustCompile(`\{(?:[a-z_][a-z0-9_.-]*=)?(?:int|float|lognorm|hex|uuid|ip|pick|time|seq)(?::[^{}]*)?\}|\{(?:instance|address|port|node|cluster|env|region|version|i)\}|\{[a-z][a-z0-9_]*(?:\.[a-z0-9_]+)+\}`)

type logCheck struct {
	t        *testing.T
	src      *plan.LogSource
	from, to int64
	last     int64
	n        int
	errs     map[string]bool
	// types are the attributes whose values are not strings.
	types map[string]string
}

func (c *logCheck) fail(format string, a ...any) {
	key := c.src.Unit + "/" + c.src.Label + ": " + format
	if !c.errs[key] {
		c.errs[key] = true
		c.t.Errorf(c.src.Unit+" "+c.src.Label+": "+format, a...)
	}
}

func (c *logCheck) Log(r *LogRecord) {
	c.n++
	if r.Time < c.from*1e9 || r.Time >= c.to*1e9 {
		c.fail("a record at %d is outside its step [%d, %d)", r.Time, c.from, c.to)
	}
	if r.Time < c.last {
		c.fail("records are out of order")
	}
	c.last = r.Time
	if r.Body == "" && r.EventName == "" {
		c.fail("a log record has no body")
	}
	if r.SeverityNumber == 0 || r.SeverityText == "" {
		c.fail("a record has no severity")
	}
	if m := leftover.FindString(r.Body); m != "" {
		c.fail("the body keeps a placeholder %s: %q", m, r.Body)
	}
	if strings.ContainsAny(r.Body, "\x00") {
		c.fail("the body holds a NUL byte")
	}
	seen := map[string]bool{}
	for _, a := range r.Attrs {
		if seen[a.Key] {
			c.fail("attribute %s is set twice", a.Key)
		}
		seen[a.Key] = true
		if m := leftover.FindString(a.Value); m != "" {
			c.fail("attribute %s keeps a placeholder %s: %q", a.Key, m, a.Value)
		}
		// A typed attribute's value is one of its type, written the way an
		// OTLP round trip writes it.
		if typ := c.types[a.Key]; typ != "" {
			if canon, ok := catalog.Canonical(typ, a.Value); !ok || canon != a.Value {
				c.fail("attribute %s is of type %s and has the value %q", a.Key, typ, a.Value)
			}
		}
	}
}

// Every log line and event of the default plan renders completely.
func TestLogInvariants(t *testing.T) {
	p, _, end := defaultPlan(t)
	if len(p.Logs) == 0 {
		t.Fatal("the default plan has no log sources")
	}
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	types := cat.AttrTypes()
	// What can be told about the types without writing a record is told
	// when planning.
	for _, w := range LintLogTypes(p.Logs, types) {
		t.Errorf("warning: %s", w)
	}
	errs := map[string]bool{}
	for _, src := range p.Logs {
		// Long enough that even a rare line is very likely written: at least
		// 30 expected records, between ten minutes and a day.
		span := int64(30 / src.Rate)
		if span < 600 {
			span = 600
		}
		if span > 86400 {
			span = 86400
		}
		c := &logCheck{t: t, src: src, errs: errs, types: types}
		ls := NewLogStream(src)
		step := int64(1)
		if span > 7200 {
			step = 60
		}
		for ts := end - span; ts < end; ts += step {
			c.from, c.to = ts, ts+step
			ls.Step(ts, ts+step, c)
		}
		if c.n == 0 && src.Rate*float64(span) >= 30 && src.Role == plan.RoleNone && src.Load == 0 {
			c.fail("no record in %d s at %v a second", span, src.Rate)
		}
	}
}

// LintLogTypes tells what can be told about a value's type from its
// template.
func TestLintLogTypes(t *testing.T) {
	types := map[string]string{
		"n": catalog.TypeInt, "d": catalog.TypeDouble, "b": catalog.TypeBool, "tags": catalog.TypeStringArray, "ns": catalog.TypeIntArray,
	}
	for _, tc := range []struct{ key, value, want string }{
		// Values with no placeholder are checked as they are.
		{"n", "7", ""},
		{"n", "007", `write "007" as "7"`},
		{"n", "seven", `the value "seven" is not one`},
		{"d", "0.5", ""},
		{"d", "0.50", `write "0.50" as "0.5"`},
		{"b", "true", ""},
		{"b", "yes", `the value "yes" is not one`},
		{"tags", `["a","b"]`, ""},
		{"tags", `a,b`, `the value "a,b" is not one`},
		{"tags", `[ "a" ]`, `write "[ \"a\" ]" as "[\"a\"]"`},
		{"ns", `[1,2]`, ""},
		// A value that is one placeholder is checked by what the placeholder
		// gives.
		{"n", "{int:1:9}", ""},
		{"n", "{seq}", ""},
		{"n", "{lognorm:40:1:0}", ""},
		{"n", "{float:0:9:0}", ""},
		{"n", "{rows=lognorm:40:1:0}", ""},
		{"n", "{lognorm:40:1:2}", `"{lognorm:40:1:2}" gives numbers with decimals`},
		{"n", "{float:0:9}", `gives numbers with decimals`},
		{"n", "{hex:8}", `"{hex:8}" does not give one`},
		{"n", "{uuid}", `does not give one`},
		{"n", "{time:unix}", ""},
		{"n", "{time:unixms}", ""},
		{"n", "{time}", `"{time}" does not give one`},
		{"n", "{pick:1|2|3}", ""},
		{"n", "{pick:1|02|3}", `write "02" as "2"`},
		{"n", "{pick:1|two}", `the value "two" is not one`},
		{"d", "{float:0:1:3}", ""},
		{"d", "{lognorm:2:1}", ""},
		{"d", "{int:0:100}", ""},
		{"d", "{ip}", `"{ip}" does not give one`},
		{"b", "{pick:true|false}", ""},
		{"b", "{pick:true|no}", `the value "no" is not one`},
		{"b", "{int:0:1}", `"{int:0:1}" does not give one`},
		{"tags", `{pick:["a"]|["a","b"]}`, ""},
		{"tags", "{int:1:5}", `does not give one`},
		// A variable holds whatever it holds, and text around a placeholder
		// cannot be told.
		{"n", "{rows}", ""},
		{"n", "{int:1:9}{int:0:9}", ""},
		{"tags", `["tag-{int:1:5}"]`, ""},
		// An attribute that is a string takes anything.
		{"s", "{hex:8}", ""},
		{"s", "007", ""},
	} {
		src := &plan.LogSource{Unit: "widget", Label: "log 1", Attrs: []plan.LogAttr{{Key: tc.key, Values: []string{"{int:1:1}", tc.value}}}}
		if tc.key != "n" && tc.key != "d" {
			src.Attrs[0].Values = []string{tc.value}
		}
		got := LintLogTypes([]*plan.LogSource{src}, types)
		switch {
		case tc.want == "" && len(got) > 0:
			t.Errorf("%s = %q: %v; want no warning", tc.key, tc.value, got)
		case tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want) ||
			!strings.HasPrefix(got[0], "unit widget: log 1: attribute "+tc.key+" is of type "+types[tc.key]+"; ")):
			t.Errorf("%s = %q: %q; want one warning saying %q", tc.key, tc.value, got, tc.want)
		}
	}

	// Rows are checked like independent attributes, and an attribute of a
	// unit is reported once however many sources and values get it wrong.
	a := &plan.LogSource{Unit: "widget", Label: "log 1", RowSets: [][]kv.Set{{
		{{Key: "n", Value: "1"}, {Key: "b", Value: "true"}},
		{{Key: "n", Value: "x"}, {Key: "b", Value: "maybe"}},
		{{Key: "n", Value: "y"}, {Key: "b", Value: "true"}},
	}}}
	b := &plan.LogSource{Unit: "widget", Label: "widget.broken", EventName: "widget.broken", Attrs: []plan.LogAttr{{Key: "n", Values: []string{"z"}}}}
	c := &plan.LogSource{Unit: "gadget", Label: "log 2", Attrs: []plan.LogAttr{{Key: "n", Values: []string{"z"}}}}
	got := LintLogTypes([]*plan.LogSource{a, b, c}, types)
	want := []string{
		`unit gadget: log 2: attribute n is of type int; the value "z" is not one`,
		`unit widget: log 1: attribute b is of type bool; the value "maybe" is not one`,
		`unit widget: log 1: attribute n is of type int; the value "x" is not one`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the warnings are\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if got := LintLogTypes([]*plan.LogSource{a, b, c}, nil); len(got) != 0 {
		t.Errorf("with no types: %v", got)
	}
}
