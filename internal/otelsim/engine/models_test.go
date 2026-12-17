package engine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

// The window the model tests run over: three hours, the middle one an
// incident on everything. An incident ramps up over the first 12% of its
// length, so it is at full strength between calm and busy.
var (
	modelStart    = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	modelIncident = modelStart.Add(time.Hour)
	fullFrom      = modelIncident.Add(15 * time.Minute).Unix()
	fullTo        = modelIncident.Add(45 * time.Minute).Unix()
)

// modelPlan plans the units the overlays are for, with those overlays and no
// others, under one incident. A zero incident means none.
func modelPlan(t *testing.T, overlays map[string]string, inc world.Incident) *plan.Plan {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	sp := spec.Default(cat)
	sp.Incidents = nil
	if inc != (world.Incident{}) {
		inc.Name, inc.Target = "test", "*"
		inc.Start, inc.Duration = modelIncident.Format(time.RFC3339), time.Hour
		sp.Incidents = []world.Incident{inc}
	}
	ovs := map[string]*plan.Overlay{}
	for unit, text := range overlays {
		ov, err := plan.ParseOverlay([]byte(text))
		if err != nil {
			t.Fatalf("overlay %s: %v", unit, err)
		}
		ovs[unit] = ov
	}
	for id, u := range sp.Units {
		_, on := overlays[id]
		u.Enabled = &on
	}
	topo, err := world.DefaultTopology()
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	w, err := world.Build("model-test", sp.World, sp.Load, sp.Incidents, topo, modelStart, modelStart.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	p, err := plan.Build(plan.Options{Catalog: cat, Spec: sp, World: w, Overlays: ovs})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return p
}

type sample struct {
	t int64 // Unix seconds
	v float64
	h Hist // a copy, for a histogram
}

// history runs every stream that carries the metric over the three hours and
// returns what each of its series reported.
func history(t *testing.T, p *plan.Plan, metric string) map[*plan.Series][]sample {
	t.Helper()
	out := map[*plan.Series][]sample{}
	rec := &histRecorder{metric: metric, out: out}
	for _, st := range p.Streams {
		has := false
		for _, s := range st.Series {
			has = has || s.Metric.Name == metric
		}
		if !has {
			continue
		}
		ms := NewMetricStream(st, modelStart.Unix())
		for ms.Next < modelStart.Unix()+3*3600 {
			ms.Step(rec)
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s reports nothing", metric)
	}
	return out
}

type histRecorder struct {
	metric string
	out    map[*plan.Series][]sample
}

func (r *histRecorder) add(s *plan.Series, ts int64, v float64, h *Hist) {
	if s.Metric.Name != r.metric {
		return
	}
	x := sample{t: ts / 1e9, v: v}
	if h != nil {
		x.h = *h
		x.h.Buckets = append([]uint64(nil), h.Buckets...)
	}
	r.out[s] = append(r.out[s], x)
}
func (r *histRecorder) Gauge(s *plan.Series, start, ts int64, v float64) { r.add(s, ts, v, nil) }
func (r *histRecorder) Sum(s *plan.Series, start, ts int64, v float64)   { r.add(s, ts, v, nil) }
func (r *histRecorder) Histogram(s *plan.Series, start, ts int64, h *Hist) {
	r.add(s, ts, float64(h.Count), h)
}

// one returns the only series of a history.
func one(t *testing.T, h map[*plan.Series][]sample) []sample {
	t.Helper()
	if len(h) != 1 {
		t.Fatalf("%d series, want one", len(h))
	}
	for _, v := range h {
		return v
	}
	return nil
}

// between returns the samples reported in [from, to).
func between(all []sample, from, to int64) []sample {
	var out []sample
	for _, x := range all {
		if x.t >= from && x.t < to {
			out = append(out, x)
		}
	}
	return out
}

// perSecond is the growth of a counter per second over some samples.
func perSecond(xs []sample) float64 {
	if len(xs) < 2 {
		return 0
	}
	a, b := xs[0], xs[len(xs)-1]
	return (b.v - a.v) / float64(b.t-a.t)
}

func mean(xs []sample) float64 {
	sum := 0.0
	for _, x := range xs {
		sum += x.v
	}
	return sum / float64(len(xs))
}

// A surge is nothing while all is well and the amount the rule gives when an
// incident of the rule's kind is at full strength.
func TestSurge(t *testing.T) {
	overlay := map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.evictions: {model: rate, base: 0, surge: 50, role: saturation, noise: 0}
  memcached.connections.total: {model: rate, base: 2, load: 0, surge: 30, role: errors, noise: 0}
  memcached.connections.current: {model: level, base: 0, surge: 500, role: saturation, noise: 0}
  memcached.threads: {model: level, base: 4, load: 0, noise: 0}
logs:
  - {rate: 0, surge: 2, role: saturation, severity: warn, body: "Too many open connections"}
  - {rate: 0.5, load: 0, severity: info, body: "routine"}
`}
	calm := modelStart.Unix()
	p := modelPlan(t, overlay, world.Incident{Saturation: 1})

	ev := one(t, history(t, p, "memcached.evictions"))
	if got := between(ev, calm, modelIncident.Unix()); got[len(got)-1].v != 0 {
		t.Errorf("evictions before the incident: %v, want none", got[len(got)-1].v)
	}
	if r := perSecond(between(ev, fullFrom, fullTo)); math.Abs(r-50) > 2.5 {
		t.Errorf("evictions at full saturation: %.2f a second, want 50", r)
	}
	after := between(ev, modelIncident.Unix()+3600+60, calm+3*3600)
	if r := perSecond(after); r != 0 {
		t.Errorf("evictions after the incident: %.2f a second, want none", r)
	}

	cur := one(t, history(t, p, "memcached.connections.current"))
	for _, x := range between(cur, calm, modelIncident.Unix()) {
		if x.v != 0 {
			t.Fatalf("a level of 0 with a surge reports %v before the incident", x.v)
		}
	}
	for _, x := range between(cur, fullFrom, fullTo) {
		if x.v != 500 {
			t.Fatalf("a surge of 500 at full saturation reports %v", x.v)
		}
	}

	// A saturation incident is not an errors incident: a surge of another
	// role stays away, and so does everything without one.
	tot := one(t, history(t, p, "memcached.connections.total"))
	if r := perSecond(between(tot, fullFrom, fullTo)); math.Abs(r-2) > 0.2 {
		t.Errorf("a surge for errors during saturation: %.2f a second, want the base of 2", r)
	}
	for _, x := range one(t, history(t, p, "memcached.threads")) {
		if x.v != 4 {
			t.Fatalf("a level without a role reports %v during an incident, want 4", x.v)
		}
	}

	// The same plan under an errors incident: the other surge.
	p = modelPlan(t, overlay, world.Incident{Errors: 0.4})
	tot = one(t, history(t, p, "memcached.connections.total"))
	// errors multiplies the base by 1 + 0.4/0.02 and the surge adds 30 × 0.4.
	if r, want := perSecond(between(tot, fullFrom, fullTo)), 2*21+30*0.4; math.Abs(r-want) > 0.05*want {
		t.Errorf("a surge for errors at 40%% errors: %.2f a second, want %.2f", r, want)
	}
	if r := perSecond(between(one(t, history(t, p, "memcached.evictions")), fullFrom, fullTo)); r != 0 {
		t.Errorf("a surge for saturation during an errors incident: %.2f a second, want none", r)
	}

	// Log lines.
	p = modelPlan(t, overlay, world.Incident{Saturation: 1})
	counts := map[string][3]int{} // body -> lines before, at full strength, after
	for _, src := range p.Logs {
		ls := NewLogStream(src)
		for ts := calm; ts < calm+3*3600; ts++ {
			w := &logCounter{}
			ls.Step(ts, ts+1, w)
			c := counts[w.body]
			switch {
			case w.n == 0:
				continue
			case ts < modelIncident.Unix():
				c[0] += w.n
			case ts >= fullFrom && ts < fullTo:
				c[1] += w.n
			case ts >= modelIncident.Unix()+3600:
				c[2] += w.n
			}
			counts[w.body] = c
		}
	}
	c := counts["Too many open connections"]
	if c[0] != 0 || c[2] != 0 {
		t.Errorf("a line with only a surge is written %d times before and %d after the incident", c[0], c[2])
	}
	if want := 2.0 * float64(fullTo-fullFrom); math.Abs(float64(c[1])-want) > 0.1*want {
		t.Errorf("a surge of 2 lines a second writes %d lines in %d s", c[1], fullTo-fullFrom)
	}
	c = counts["routine"]
	if want := 0.5 * float64(fullTo-fullFrom); math.Abs(float64(c[1])-want) > 0.15*want || c[0] == 0 || c[2] == 0 {
		t.Errorf("a line without a role: %d before, %d during (want about %.0f), %d after", c[0], c[1], want, c[2])
	}
}

type logCounter struct {
	n    int
	body string
}

func (c *logCounter) Log(r *LogRecord) { c.n, c.body = c.n+1, r.Body }

// The age model is a sawtooth: it climbs a second a second and falls back to
// nothing once every period.
func TestAgeSawtooth(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.bytes: {model: age, period: 600}
`}, world.Incident{})
	xs := one(t, history(t, p, "memcached.bytes"))
	// An entity that started before the window is somewhere in a period.
	drops, top := 0, 0.0
	for i := 1; i < len(xs); i++ {
		a, b := xs[i-1], xs[i]
		step := float64(b.t - a.t)
		switch {
		case b.v == a.v+step:
		case b.v < a.v:
			drops++
			if b.v >= step {
				t.Fatalf("an age falls to %v at %d: the event is no more than %v s old", b.v, b.t, step)
			}
		default:
			t.Fatalf("an age goes from %v to %v in %v s", a.v, b.v, step)
		}
		top = math.Max(top, b.v)
	}
	if want := 3 * 3600 / 600; drops < want-1 || drops > want {
		t.Errorf("%d resets in three hours with a period of 600 s, want %d", drops, want)
	}
	if top >= 600 || top < 600-120 {
		t.Errorf("the age peaks at %v, want just under the period of 600", top)
	}
}

// A whole-number level that holds still reports one value, and a small one
// is rounded up as often as its fraction says.
func TestIntegerLevels(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.threads: {model: level, base: 1000.4, load: 0, noise: 0}
  memcached.connections.current: {model: level, base: 0.3, load: 0, noise: 0}
  memcached.current_items: {model: level, base: 7.5, load: 0, noise: 0}
`}, world.Incident{})
	for _, x := range one(t, history(t, p, "memcached.threads")) {
		if x.v != 1000 {
			t.Fatalf("a steady level of 1000.4 reports %v", x.v)
		}
	}
	small := one(t, history(t, p, "memcached.connections.current"))
	for _, x := range small {
		if x.v != 0 && x.v != 1 {
			t.Fatalf("a level of 0.3 reports %v", x.v)
		}
	}
	if m := mean(small); math.Abs(m-0.3) > 0.1 {
		t.Errorf("a level of 0.3 averages %.3f over %d reports", m, len(small))
	}
	mid := one(t, history(t, p, "memcached.current_items"))
	for _, x := range mid {
		if x.v != 7 && x.v != 8 {
			t.Fatalf("a level of 7.5 reports %v", x.v)
		}
	}
	if m := mean(mid); math.Abs(m-7.5) > 0.12 {
		t.Errorf("a level of 7.5 averages %.3f over %d reports", m, len(mid))
	}
}

// Twins move together: a whole-number metric and a fractional one that share
// a stream report the same thing, to the rounding.
func TestTwinsTrack(t *testing.T) {
	p := modelPlan(t, map[string]string{"chrony": `
unit: chrony
metrics:
  ntp.stratum: {model: level, base: 100000, load: 0, noise: 0.2}
  ntp.skew: {model: level, base: 100000, load: 0, noise: 0.2, twin: ntp.stratum}
  ntp.time.rms_offset: {model: level, base: 3, load: 0, noise: 0.3}
  ntp.time.root_delay: {model: level, base: 3, load: 0, noise: 0.3, twin: ntp.time.rms_offset}
`}, world.Incident{})
	// The series of a metric and of its twin pair up by their attributes.
	pairs := func(a, b string) [][2][]sample {
		byAttrs := map[string][]sample{}
		for s, xs := range history(t, p, b) {
			byAttrs[s.Emitter.Resource.Fingerprint()+"|"+s.Attrs.Fingerprint()] = xs
		}
		var out [][2][]sample
		for s, xs := range history(t, p, a) {
			other := byAttrs[s.Emitter.Resource.Fingerprint()+"|"+s.Attrs.Fingerprint()]
			if len(other) != len(xs) || len(xs) < 100 {
				t.Fatalf("%s reports %d times and its twin %s %d times", a, len(xs), b, len(other))
			}
			out = append(out, [2][]sample{xs, other})
		}
		return out
	}
	moved := false
	for _, pair := range pairs("ntp.stratum", "ntp.skew") {
		whole, frac := pair[0], pair[1]
		for i := range whole {
			if whole[i].v != math.Round(frac[i].v) {
				t.Fatalf("report %d: the whole twin is %v and the fractional one %v", i, whole[i].v, frac[i].v)
			}
			moved = moved || whole[i].v != whole[0].v
		}
	}
	if !moved {
		t.Error("the twins never move")
	}
	for _, pair := range pairs("ntp.time.rms_offset", "ntp.time.root_delay") {
		for i := range pair[0] {
			if pair[0][i].v != pair[1][i].v {
				t.Fatalf("report %d: twins of one kind report %v and %v", i, pair[0][i].v, pair[1][i].v)
			}
		}
	}
}

// A histogram with no boundaries is one bucket that holds every observation.
func TestSingleBucketHistogram(t *testing.T) {
	p := modelPlan(t, map[string]string{"v8js": `
unit: v8js
metrics:
  v8js.gc.duration: {model: distribution, median: 0.004, bounds: []}
`}, world.Incident{})
	n := 0
	for s, xs := range history(t, p, "v8js.gc.duration") {
		if len(s.Model.Bounds) != 0 {
			t.Fatalf("bounds: [] is planned with boundaries %v", s.Model.Bounds)
		}
		for _, x := range xs {
			if len(x.h.Buckets) != 1 || len(x.h.Bounds) != 0 {
				t.Fatalf("%d buckets and %d boundaries, want one bucket", len(x.h.Buckets), len(x.h.Bounds))
			}
			if x.h.Buckets[0] != x.h.Count {
				t.Fatalf("the bucket holds %d of %d observations", x.h.Buckets[0], x.h.Count)
			}
			if x.h.Count > 0 && (x.h.Sum <= 0 || x.h.Min > x.h.Max) {
				t.Fatalf("%d observations with sum %v, min %v and max %v", x.h.Count, x.h.Sum, x.h.Min, x.h.Max)
			}
			n++
		}
	}
	if n == 0 {
		t.Fatal("no histogram point was reported")
	}
}

// A split with a part that takes the rest fills under saturation as a
// utilisation ratio does, unless the rule says role: none; one without such
// a part keeps its proportions.
func TestShareSaturation(t *testing.T) {
	const total = 1 << 30
	overlay := func(extra string) map[string]string {
		return map[string]string{"host": `
unit: host
metrics:
  system.memory.usage: {model: share, by: state, total: 1Gi, shares: {used: 0.5}, slack: free, load: 0, noise: 0` + extra + `}
  system.memory.utilization: {model: ratio, base: 0.5, load: 0, noise: 0, role: saturation}
`}
	}
	part := func(p *plan.Plan, metric, state string) []sample {
		for s, xs := range history(t, p, metric) {
			if v, _ := s.Attrs.Get("state"); v == state || v == "" && state == "" {
				return xs
			}
		}
		t.Fatalf("%s has no state %q", metric, state)
		return nil
	}

	p := modelPlan(t, overlay(""), world.Incident{Saturation: 1})
	used, free := part(p, "system.memory.usage", "used"), part(p, "system.memory.usage", "free")
	for _, x := range between(used, modelStart.Unix(), modelIncident.Unix()) {
		if x.v != total/2 {
			t.Fatalf("the used half reports %v at rest", x.v)
		}
	}
	for i, x := range between(used, fullFrom, fullTo) {
		if math.Abs(x.v-0.97*total) > 1 {
			t.Fatalf("report %d: the used part is %.4f of the total at full saturation, want 0.97", i, x.v/total)
		}
	}
	for i := range used {
		if math.Abs(used[i].v+free[i].v-total) > 1 {
			t.Fatalf("report %d: used and free add up to %v of %v", i, used[i].v+free[i].v, float64(total))
		}
	}
	// The utilisation of the same thing agrees with the split.
	var ratio []sample
	for s, xs := range history(t, p, "system.memory.utilization") {
		if v, _ := s.Attrs.Get("state"); v == "used" || len(ratio) == 0 {
			ratio = xs
		}
	}
	for _, x := range between(ratio, fullFrom, fullTo) {
		if math.Abs(x.v-0.97) > 1e-9 {
			t.Fatalf("a ratio of 0.5 reports %v at full saturation, want 0.97", x.v)
		}
	}

	p = modelPlan(t, overlay(", role: none"), world.Incident{Saturation: 1})
	for _, x := range part(p, "system.memory.usage", "used") {
		if x.v != total/2 {
			t.Fatalf("role: none: the used half reports %v during an incident", x.v)
		}
	}

	// No part takes the rest: the proportions hold whatever happens.
	p = modelPlan(t, map[string]string{"host": `
unit: host
metrics:
  system.memory.usage: {model: share, by: state, total: 1Gi, shares: {used: 3, free: 1}, slack: none, load: 0, noise: 0}
`}, world.Incident{Saturation: 1})
	for _, x := range part(p, "system.memory.usage", "used") {
		if x.v != 0.75*total {
			t.Fatalf("three parts in four report %v of the total", x.v/total)
		}
	}
	for _, x := range part(p, "system.memory.usage", "free") {
		if x.v != 0.25*total {
			t.Fatalf("one part in four reports %v of the total", x.v/total)
		}
	}
}

func TestMalformedPlaceholders(t *testing.T) {
	for text, want := range map[string]string{
		"{int:5}":                    "{int:5}",
		"{int:9:1}":                  "{int:9:1}",
		"took {lognorm:fast} ms":     "{lognorm:fast}",
		"{hex}":                      "{hex}",
		"{n=int}":                    "{n=int}",
		"{float:1:2:x}":              "{float:1:2:x}",
		"{pick}":                     "{pick}",
		"{int:1:5} then {int:1:5:x}": "{int:1:5:x}",
		"in {took:fast} s":           "{took:fast}",
		"{count:many}":               "{count:many}",
		"{n=spent:0:0.2}":            "{n=spent:0:0.2}",
	} {
		got := Malformed(text)
		if len(got) != 1 || !strings.HasPrefix(got[0], want+" is not a placeholder, so it is written as it stands; ") {
			t.Errorf("Malformed(%q) = %q, want one complaint about %s", text, got, want)
		}
	}
	for _, text := range []string{
		"", "plain text", "{int:1:5}", "{n=int:1:5} of {n}", "{float:0:1:3}", "{lognorm:0.045:0.7:3}",
		"{hex:16}", "{uuid}", "{ip}", "{pick:a|b|c}", "{time:clf}", "{seq}", "{instance}", "{port}",
		`{"json": "object", "n": 1}`, "SELECT {columns} FROM t", "{db.namespace}",
		"{took:0.05:0.4:3}", "{took}", "{tr=took:40:0.5:0}", "{which=pick:a|b} {which}",
		"{count:420:0.2:0}", "{count}", "{n=count:13:0.2:0} of {n}", "{spent:1.3:0.25:4}", "{spent}",
	} {
		if got := Malformed(text); len(got) != 0 {
			t.Errorf("Malformed(%q) = %q, want nothing", text, got)
		}
	}
	// A placeholder ends at the first closing brace: a pick of two kept
	// values is a pick of "{a" and some text, which nobody meant.
	for _, text := range []string{"{a=int:1:3} {b=int:7:9} {pick:{a}|{b}}", "{x=pick:GET|{verb}}"} {
		got := Malformed(text)
		if len(got) != 1 || !strings.Contains(got[0], "is a {pick} with a brace among its alternatives") {
			t.Errorf("Malformed(%q) = %q, want one complaint about the pick", text, got)
		}
	}

	src := &plan.LogSource{
		Unit:  "riak",
		Body:  []string{"ok {int:1:5}", "bad {int:5}"},
		Label: "log 1",
		Attrs: []plan.LogAttr{{Key: "riak.vnode", Values: []string{"{hex}"}}},
	}
	warns := LintTemplates([]*plan.LogSource{src, src})
	if len(warns) != 2 {
		t.Fatalf("%d warnings, want one for the body and one for the attribute, each once: %q", len(warns), warns)
	}
	joined := strings.Join(warns, "\n")
	for _, want := range []string{"unit riak", "{int:5} is not a placeholder", "{hex} is not a placeholder", "riak.vnode"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the warnings do not say %q:\n%s", want, joined)
		}
	}
}

// A negative surge is what an incident takes away: the value falls by that
// much at full strength, no further than its floor, and the role multiplies
// nothing.
func TestSurgeTakesAway(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.current: {model: level, base: 128, load: 0, noise: 0, surge: -120, role: saturation}
  memcached.threads: {model: level, base: 5, load: 0, noise: 0, surge: -50, role: saturation}
  memcached.operation_hit_ratio: {base: 94, load: 0, noise: 0, surge: -30, role: saturation, attrs: {operation: [get]}}
`}, world.Incident{Saturation: 1})
	for metric, want := range map[string][2]float64{
		"memcached.connections.current": {128, 8},
		"memcached.threads":             {5, 0},
		"memcached.operation_hit_ratio": {94, 64},
	} {
		xs := one(t, history(t, p, metric))
		for _, x := range between(xs, modelStart.Unix(), modelIncident.Unix()) {
			if math.Abs(x.v-want[0]) > 1e-9 {
				t.Fatalf("%s reports %v at rest, want %v", metric, x.v, want[0])
			}
		}
		for _, x := range between(xs, fullFrom, fullTo) {
			if math.Abs(x.v-want[1]) > 1e-9 {
				t.Fatalf("%s reports %v at full saturation, want %v", metric, x.v, want[1])
			}
		}
		// Between the two it is on its way down, never up.
		for _, x := range between(xs, modelIncident.Unix(), fullFrom) {
			if x.v > want[0]+1e-9 || x.v < want[1]-1e-9 {
				t.Fatalf("%s reports %v as the incident builds, outside %v to %v", metric, x.v, want[1], want[0])
			}
		}
	}
}

// Jitter moves a level by an amount, not a proportion, so that one which
// rests at nothing still moves, and below zero when its floor allows.
func TestJitter(t *testing.T) {
	p := modelPlan(t, map[string]string{"chrony": `
unit: chrony
metrics:
  ntp.time.last_offset: {model: level, base: 0, load: 0, noise: 0, jitter: 0.00002, min: -1, attrs: {leap.status: [normal]}}
  ntp.time.rms_offset: {model: level, base: 0, load: 0, noise: 0, jitter: 0.00002, attrs: {leap.status: [normal]}}
  ntp.frequency.offset: {model: level, base: 8, load: 0, noise: 0, jitter: 0.5, attrs: {leap.status: [normal]}}
`}, world.Incident{})
	for _, xs := range history(t, p, "ntp.time.last_offset") {
		below, above, size := 0, 0, 0.0
		for _, x := range xs {
			if x.v < 0 {
				below++
			} else if x.v > 0 {
				above++
			}
			size += math.Abs(x.v)
			if math.Abs(x.v) > 6*0.00002 {
				t.Fatalf("a jitter of 0.00002 moves the level to %v", x.v)
			}
		}
		n := float64(len(xs))
		if float64(below) < 0.3*n || float64(above) < 0.3*n {
			t.Errorf("%d reports below zero and %d above, of %d", below, above, len(xs))
		}
		// The drift is about one in size, so its mean distance from zero is
		// about 0.8.
		if m := size / n; m < 0.5*0.00002 || m > 1.1*0.00002 {
			t.Errorf("the level is %v from zero on average, want about %v", m, 0.8*0.00002)
		}
	}
	// Without a floor below zero it stops at zero.
	for _, xs := range history(t, p, "ntp.time.rms_offset") {
		zero, moved := 0, false
		for _, x := range xs {
			if x.v < 0 {
				t.Fatalf("a level with no floor given reports %v", x.v)
			}
			if x.v == 0 {
				zero++
			}
			moved = moved || x.v > 0
		}
		if !moved || zero == 0 {
			t.Errorf("%d of %d reports at zero, moved %v", zero, len(xs), moved)
		}
	}
	// Around a value that is not zero it stays around that value.
	for _, xs := range history(t, p, "ntp.frequency.offset") {
		if m := mean(xs); math.Abs(m-8) > 0.4 {
			t.Errorf("a level of 8 with jitter averages %v", m)
		}
	}
}

// An age with a base is a sawtooth of what has piled up since the last
// occurrence, at so many a second.
func TestAgeWithBase(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.current_items: {model: age, period: 300, base: 2, load: 0}
`}, world.Incident{})
	xs := one(t, history(t, p, "memcached.current_items"))
	drops, top := 0, 0.0
	for i := 1; i < len(xs); i++ {
		a, b := xs[i-1], xs[i]
		step := float64(b.t - a.t)
		switch {
		case b.v == a.v+2*step:
		case b.v < a.v:
			drops++
		default:
			t.Fatalf("what has piled up goes from %v to %v in %v s at 2 a second", a.v, b.v, step)
		}
		top = math.Max(top, b.v)
	}
	if drops < 3*3600/300-1 || top >= 600 || top < 600-240 {
		t.Errorf("%d resets and a peak of %v, want one every 300 s and a peak just under 600", drops, top)
	}
}

// A saturated utilisation sits just under its limit and still moves a
// little, unless it was told to have no noise at all.
func TestSaturatedRatioMoves(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.operation_hit_ratio: {base: 40, load: 0, noise: 0.05, role: saturation, attrs: {operation: [get]}}
`}, world.Incident{Saturation: 1})
	xs := between(one(t, history(t, p, "memcached.operation_hit_ratio")), fullFrom, fullTo)
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, x := range xs {
		lo, hi = math.Min(lo, x.v), math.Max(hi, x.v)
	}
	if lo < 94 || hi > 99.2 {
		t.Errorf("a saturated ratio of 100 ranges from %v to %v, want it within 94 to 99.2", lo, hi)
	}
	if hi-lo < 0.2 {
		t.Errorf("a saturated ratio with noise is flat: %v to %v", lo, hi)
	}
}

// A rate with a max never counts faster than it, whatever an incident makes
// of its base: a container cannot use more CPU time than its limit.
func TestRateMax(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.cpu.usage: {model: rate, base: 0.5, load: 0, noise: 0, role: saturation, max: 0.8, attrs: {state: [user]}}
`}, world.Incident{Saturation: 1})
	cpu := one(t, history(t, p, "memcached.cpu.usage"))
	if r := perSecond(between(cpu, modelStart.Unix(), modelIncident.Unix())); math.Abs(r-0.5) > 1e-6 {
		t.Errorf("before the incident: %v a second, want the base of 0.5", r)
	}
	// Saturation would take it to 2.5 a second.
	if r := perSecond(between(cpu, fullFrom, fullTo)); math.Abs(r-0.8) > 1e-6 {
		t.Errorf("at full saturation: %v a second, want the max of 0.8", r)
	}
}

// A counter of things that happen (requests, evictions) arrives as whole
// events with the scatter of arrivals. A counter of an amount (bytes,
// seconds) that is reported in whole numbers carries its fraction instead:
// it is the amount so far, rounded down.
func TestWholeAmountsCarry(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.network: {model: rate, base: 0.01, load: 0, noise: 0}
  memcached.evictions: {model: rate, base: 5, load: 0, noise: 0}
  memcached.connections.total: {model: rate, base: 0.01, load: 0, noise: 0}
`}, world.Incident{})
	for s, xs := range history(t, p, "memcached.network") {
		if !s.Metric.Int || s.Metric.UnitStr != "By" {
			t.Fatalf("memcached.network is %+v, want whole bytes", s.Metric)
		}
		step := float64(xs[1].t - xs[0].t)
		for i := 1; i < len(xs); i++ {
			if d := xs[i].v - xs[i-1].v; d != 0 && d != 1 {
				t.Fatalf("a hundredth of a byte a second adds %v in one report", d)
			}
		}
		// Everything since the stream began, which is up to one report
		// before the first, and nothing more or less.
		last := xs[len(xs)-1]
		lo := 0.01 * float64(last.t-xs[0].t)
		if last.v < math.Floor(lo) || last.v > math.Floor(lo+0.01*step)+1 {
			t.Errorf("%v bytes after %d s at 0.01 a second", last.v, last.t-xs[0].t)
		}
	}
	// Events at the same mean rate come as arrivals do: not the same number
	// in every report.
	ev := one(t, history(t, p, "memcached.evictions"))
	same := true
	for i := 2; i < len(ev); i++ {
		same = same && ev[i].v-ev[i-1].v == ev[1].v-ev[0].v
	}
	if same {
		t.Errorf("evictions arrive %v in every report, without the scatter of arrivals", ev[1].v-ev[0].v)
	}
	if r := perSecond(ev); math.Abs(r-5) > 0.25 {
		t.Errorf("evictions: %v a second, want about 5", r)
	}
	// A rare event is still a whole event, now and then.
	rare := one(t, history(t, p, "memcached.connections.total"))
	if last := rare[len(rare)-1].v; last != math.Trunc(last) || last < 60 || last > 160 {
		t.Errorf("%v connections in three hours at 0.01 a second, want about 108", last)
	}
}

// Series that share a seed draw the same numbers at every report, whatever
// each did with them before: twin histograms count the same observations
// even where their buckets differ and the number of draws with them.
func TestTwinDistributionsKeepStep(t *testing.T) {
	p := modelPlan(t, map[string]string{"v8js": `
unit: v8js
metrics:
  v8js.gc.duration: {model: distribution, base: 0.4, load: 0.9, median: 0.004, attrs: {v8js.gc.type: [major]}}
`}, world.Incident{})
	n := 0
	for _, st := range p.Streams {
		var twins []*plan.Series
		for _, s := range st.Series {
			if s.Metric.Name != "v8js.gc.duration" {
				continue
			}
			def := *s.Metric
			def.Name = "twin"
			tw := *s
			tw.Metric = &def
			tw.Model.Bounds = []float64{0.001, 0.01}
			twins = append(twins, &tw)
			n++
		}
		st.Series = append(st.Series, twins...)
	}
	if n == 0 {
		t.Fatal("v8js.gc.duration is not planned")
	}
	bySeed := map[uint64][]sample{}
	for s, xs := range history(t, p, "twin") {
		bySeed[s.Seed] = xs
	}
	few, many := false, false
	for s, xs := range history(t, p, "v8js.gc.duration") {
		tw := bySeed[s.Seed]
		if len(tw) != len(xs) {
			t.Fatalf("a histogram reports %d times and its twin %d times", len(xs), len(tw))
		}
		for i := range xs {
			if xs[i].h.Count != tw[i].h.Count {
				t.Fatalf("report %d: %d observations and its twin %d", i, xs[i].h.Count, tw[i].h.Count)
			}
			if i > 0 {
				d := xs[i].h.Count - xs[i-1].h.Count
				few, many = few || (d > 0 && d <= 24), many || d > 24
			}
		}
	}
	if !few || !many {
		t.Errorf("the test wants reports of a few observations and of many (few %v, many %v)", few, many)
	}
}

// plus is a part of a level, a rate or a distribution's rate that the load
// does not move.
func TestPlus(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.current: {model: level, base: 1000, load: 1, noise: 0, plus: 40}
  memcached.current_items: {model: level, base: 1000, load: 1, noise: 0}
  memcached.cpu.usage: {model: rate, base: 0, plus: 0.25, noise: 0, attrs: {state: [user]}}
  memcached.connections.total: {model: rate, base: 3, load: 1, noise: 0, plus: 2}
  memcached.evictions: {model: rate, base: 3, load: 1, noise: 0}
`, "v8js": `
unit: v8js
metrics:
  v8js.gc.duration: {model: distribution, base: 0, plus: 2, median: 0.004, attrs: {v8js.gc.type: [major]}}
`}, world.Incident{})
	with, without := one(t, history(t, p, "memcached.connections.current")), one(t, history(t, p, "memcached.current_items"))
	moved := false
	for i := range with {
		if with[i].v-without[i].v != 40 {
			t.Fatalf("report %d: %v with a plus of 40 and %v without", i, with[i].v, without[i].v)
		}
		moved = moved || without[i].v != without[0].v
	}
	if !moved {
		t.Error("the level never moves with the load")
	}
	if r := perSecond(one(t, history(t, p, "memcached.cpu.usage"))); math.Abs(r-0.25) > 1e-6 {
		t.Errorf("a rate that is all plus: %v a second, want 0.25 whatever the load", r)
	}
	a, b := one(t, history(t, p, "memcached.connections.total")), one(t, history(t, p, "memcached.evictions"))
	if d := perSecond(a) - perSecond(b); math.Abs(d-2) > 0.15 {
		t.Errorf("a plus of 2 adds %v a second to a rate", d)
	}
	for _, xs := range history(t, p, "v8js.gc.duration") {
		if r := perSecond(xs); math.Abs(r-2) > 0.2 {
			t.Errorf("a distribution that is all plus: %v observations a second, want 2", r)
		}
	}
}

type bodies struct{ all []string }

func (b *bodies) Log(r *LogRecord) { b.all = append(b.all, r.Body) }

// A name a record saves stands for what the record saved, also where the
// instance has a variable of that name: a port drawn for a client is not the
// port the server listens on.
func TestSavedNameShadowsVariable(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - {rate: 1, load: 0, severity: info, body: "client {port=int:20000:60000} then {port} on {instance}"}
  - {rate: 1, load: 0, severity: info, body: "server on {port}"}
`}, world.Incident{})
	var b bodies
	for _, src := range p.Logs {
		ls := NewLogStream(src)
		for ts := modelStart.Unix(); ts < modelStart.Unix()+600; ts++ {
			ls.Step(ts, ts+1, &b)
		}
	}
	clients, servers := 0, 0
	for _, body := range b.all {
		f := strings.Fields(body)
		switch f[0] {
		case "client":
			clients++
			if f[1] != f[3] || len(f[1]) != 5 || !strings.HasPrefix(f[5], "memcached") {
				t.Fatalf("a saved port is not the port used again: %q", body)
			}
		case "server":
			servers++
			if f[2] != "11211" {
				t.Fatalf("the instance's own port: %q", body)
			}
		}
	}
	if clients == 0 || servers == 0 {
		t.Fatalf("%d client lines and %d server lines", clients, servers)
	}
}

type records struct{ attrs []map[string][]string }

func (r *records) Log(rec *LogRecord) {
	m := map[string][]string{}
	for _, a := range rec.Attrs {
		m[a.Key] = append(m[a.Key], a.Value)
	}
	r.attrs = append(r.attrs, m)
}

// A set row that gives an attribute the rows gave replaces it: a record has
// an attribute once.
func TestSetOverridesRow(t *testing.T) {
	p := modelPlan(t, map[string]string{"sqlserver": `
unit: sqlserver
events:
  db.server.query_sample:
    rate: 2
    rows: [{sqlserver.command: SELECT, sqlserver.session_id: "51"}]
    sets:
      state: [{}, {sqlserver.command: IDLE_BLOCKER}]
`}, world.Incident{})
	var r records
	for _, src := range p.Logs {
		if src.EventName != "db.server.query_sample" {
			continue
		}
		ls := NewLogStream(src)
		for ts := modelStart.Unix(); ts < modelStart.Unix()+300; ts++ {
			ls.Step(ts, ts+1, &r)
		}
	}
	seen := map[string]int{}
	for _, m := range r.attrs {
		if len(m["sqlserver.command"]) != 1 || len(m["sqlserver.session_id"]) != 1 {
			t.Fatalf("a record with %d commands and %d session ids: %v", len(m["sqlserver.command"]), len(m["sqlserver.session_id"]), m)
		}
		seen[m["sqlserver.command"][0]]++
	}
	if seen["SELECT"] == 0 || seen["IDLE_BLOCKER"] == 0 || len(seen) != 2 {
		t.Errorf("commands seen: %v, want the row's and the set's", seen)
	}
}

type fullRecords struct {
	body  []string
	attrs []map[string]string
}

func (r *fullRecords) Log(rec *LogRecord) {
	m := map[string]string{}
	for _, a := range rec.Attrs {
		m[a.Key] = a.Value
	}
	r.body, r.attrs = append(r.body, rec.Body), append(r.attrs, m)
}

// logLines runs the plan's log sources for ten minutes and returns what they
// wrote.
func logLines(p *plan.Plan) *fullRecords {
	var r fullRecords
	for _, src := range p.Logs {
		ls := NewLogStream(src)
		for ts := modelStart.Unix(); ts < modelStart.Unix()+600; ts++ {
			ls.Step(ts, ts+1, &r)
		}
	}
	return &r
}

// A value a record keeps under a name can be used anywhere in the record,
// before or after the place that keeps it, and a time can go back by a kept
// number of seconds: something that took so long began that long ago.
func TestKeptValues(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - rate: 1
    load: 0
    severity: info
    body: "id {x} began {time:-took:unixms} ended {time:unixms}"
    attrs:
      a.first: "{x}"
      m.took: "{took=float:1:290:3}"
      z.last: "{x=int:100000:999999}"
`}, world.Incident{})
	r := logLines(p)
	if len(r.body) < 300 {
		t.Fatalf("%d lines", len(r.body))
	}
	ids := map[string]bool{}
	for i, body := range r.body {
		f := strings.Fields(body)
		a := r.attrs[i]
		if len(f[1]) != 6 || f[1] != a["a.first"] || f[1] != a["z.last"] {
			t.Fatalf("a kept value differs within one record: %q with %v", body, a)
		}
		ids[f[1]] = true
		began, err1 := strconv.ParseInt(f[3], 10, 64)
		ended, err2 := strconv.ParseInt(f[5], 10, 64)
		took, err3 := strconv.ParseFloat(a["m.took"], 64)
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("%q with %v", body, a)
		}
		if d := float64(ended-began) - took*1000; math.Abs(d) > 1 {
			t.Fatalf("took %v s, but began %d ms before it ended", took, ended-began)
		}
	}
	if len(ids) < 100 {
		t.Errorf("%d different ids in %d lines", len(ids), len(r.body))
	}

	// A time that goes back by a name nothing keeps is pointed out.
	p = modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - {rate: 1, severity: info, body: "began {time:-elapsed:iso}"}
`}, world.Incident{})
	w := LintTemplates(p.Logs)
	if len(w) != 1 || !strings.Contains(w[0], `{time:-elapsed} goes back by the number kept under "elapsed", and nothing in the record keeps one`) {
		t.Errorf("warnings: %q", w)
	}
}

// The rows of a log line are sets of values that belong together: every
// line takes one.
func TestLogRows(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - rate: 1
    load: 0
    severity: warn
    body: "error {code}: {text}"
    attrs: {error.code: "{code}"}
    rows:
      - {code: "833", text: "I/O requests taking longer than {int:15:60} seconds"}
      - {code: "17884", text: "New queries have not been picked up"}
`}, world.Incident{})
	r := logLines(p)
	seen := map[string]int{}
	for i, body := range r.body {
		code := r.attrs[i]["error.code"]
		seen[code]++
		switch {
		case code == "833" && strings.HasPrefix(body, "error 833: I/O requests taking longer than ") && !strings.Contains(body, "{"):
		case code == "17884" && body == "error 17884: New queries have not been picked up":
		default:
			t.Fatalf("a line that mixes its rows: %q with code %q", body, code)
		}
	}
	if seen["833"] < 100 || seen["17884"] < 100 {
		t.Errorf("lines by code: %v", seen)
	}
	for text, want := range map[string]string{
		`{rate: 1, body: "x {a}", rows: [{a: "1"}, {b: "2"}]}`: "row 2 does not name the same values as row 1",
		`{rate: 1, body: "x {a}", rows: [{a: "1"}, {}]}`:       "row 2 does not name the same values as row 1",
	} {
		if _, err := plan.ParseOverlay([]byte("unit: memcached\nlogs:\n  - " + text + "\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", text, err, want)
		}
	}
	p = modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - {rate: 1, body: "x {a}", rows: [{a: "1", b: "2"}]}
`}, world.Incident{})
	found := false
	for _, w := range p.Warnings {
		found = found || strings.Contains(w, `log 1: rows give "b" a value, but neither the body nor an attribute uses {b}`)
	}
	if !found {
		t.Errorf("no warning about a row value nothing uses: %q", p.Warnings)
	}
}

// An event follows the load as closely as its rule says.
func TestEventLoad(t *testing.T) {
	count := func(load string) (day, night int) {
		p := modelPlan(t, map[string]string{"sqlserver": `
unit: sqlserver
events:
  db.server.query_sample: {rate: 5` + load + `}
`}, world.Incident{})
		for _, src := range p.Logs {
			if src.EventName != "db.server.query_sample" {
				continue
			}
			ls := NewLogStream(src)
			// The model window starts at noon; half a day on it is night.
			for ts := modelStart.Unix(); ts < modelStart.Unix()+1800; ts++ {
				day += ls.Step(ts, ts+1, nopLogs{})
			}
			ls = NewLogStream(src)
			for ts := modelStart.Unix() + 14*3600; ts < modelStart.Unix()+14*3600+1800; ts++ {
				night += ls.Step(ts, ts+1, nopLogs{})
			}
		}
		return day, night
	}
	day, night := count(", load: 0")
	if math.Abs(float64(day-night)) > 0.08*float64(day) || math.Abs(float64(day)-9000) > 450 {
		t.Errorf("load 0: %d events by day and %d by night, want about 9000 of each", day, night)
	}
	day, night = count(", load: 1")
	if float64(night) > 0.8*float64(day) {
		t.Errorf("load 1: %d events by day and %d by night, want clearly fewer by night", day, night)
	}
}

type nopLogs struct{}

func (nopLogs) Log(*LogRecord) {}

// each makes a counter an amount that comes with events: so much for every
// one. As a twin of the counter of those events, with its rate, it grows
// only when they happen, and by exactly that much for each, on every series
// it has, whatever attributes it has that the events' counter lacks.
func TestEach(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 0.02, load: 0.9, noise: 0.3}
  memcached.network: {model: rate, base: 0.02, load: 0.9, noise: 0.3, each: 1500, twin: memcached.connections.total}
  memcached.cpu.usage: {model: rate, base: 0.02, load: 0.9, noise: 0.3, each: 0.004, twin: memcached.connections.total, attrs: {state: [user]}}
`}, world.Incident{})
	events := one(t, history(t, p, "memcached.connections.total"))
	idle := 0
	for i := 1; i < len(events); i++ {
		if events[i].v == events[i-1].v {
			idle++
		}
	}
	if idle < len(events)/10 || events[len(events)-1].v < 50 {
		t.Fatalf("%d of %d reports without an event, %v events in all: not much of a test", idle, len(events), events[len(events)-1].v)
	}
	bytes := history(t, p, "memcached.network")
	if len(bytes) != 2 {
		t.Fatalf("%d series of memcached.network, want one per direction", len(bytes))
	}
	for s, xs := range bytes {
		for i := range xs {
			if xs[i].v != 1500*events[i].v {
				t.Fatalf("report %d, %v: %v bytes for %v events at 1500 each", i, s.Attrs, xs[i].v, events[i].v)
			}
		}
	}
	for i, x := range one(t, history(t, p, "memcached.cpu.usage")) {
		if math.Abs(x.v-0.004*events[i].v) > 1e-9 {
			t.Fatalf("report %d: %v seconds for %v events at 0.004 each", i, x.v, events[i].v)
		}
	}
}

// With a sigma the events of an `each` are not all one size, and the amount
// still comes only with events.
func TestEachSigma(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 0.02, load: 0.9, noise: 0.3}
  memcached.network: {model: rate, base: 0.02, load: 0.9, noise: 0.3, each: 1500, sigma: 0.5, twin: memcached.connections.total, attrs: {direction: [sent]}}
`}, world.Incident{})
	events := one(t, history(t, p, "memcached.connections.total"))
	bytes := one(t, history(t, p, "memcached.network"))
	exact := 0
	for i := 1; i < len(events); i++ {
		n, b := events[i].v-events[i-1].v, bytes[i].v-bytes[i-1].v
		if (n == 0) != (b == 0) {
			t.Fatalf("report %d: %v bytes with %v events", i, b, n)
		}
		if n > 0 && b == 1500*n {
			exact++
		}
	}
	if exact > len(events)/20 {
		t.Errorf("%d of %d reports add exactly 1500 an event, with a sigma of 0.5", exact, len(events))
	}
	last := len(events) - 1
	if each := bytes[last].v / events[last].v; math.Abs(each-1500) > 150 {
		t.Errorf("%v bytes an event over the run, want about 1500", each)
	}
}

// A counter that is the twin of a histogram, with its rate, counts exactly
// what the histogram observes: cold starts and their durations.
func TestCounterCountsHistogram(t *testing.T) {
	p := modelPlan(t, map[string]string{"faas": `
unit: faas
dimensions:
  faas.trigger:
    values: [http, timer]
    weights: {http: 1, timer: 0.004}
metrics:
  faas.init_duration: {model: distribution, base: 6, load: 0.9, noise: 0.2, median: 0.4}
  faas.coldstarts: {model: rate, twin: faas.init_duration, base: 6, load: 0.9, noise: 0.2, role: none}
`}, world.Incident{})
	counts := map[string]map[int64]float64{}
	for s, xs := range history(t, p, "faas.coldstarts") {
		at := map[int64]float64{}
		for _, x := range xs {
			at[x.t] = x.v
		}
		counts[s.Attrs.Fingerprint()] = at
	}
	few, many := false, false
	hists := history(t, p, "faas.init_duration")
	if len(hists) != 2 || len(counts) != 2 {
		t.Fatalf("%d histograms and %d counters, want one of each per trigger", len(hists), len(counts))
	}
	for s, xs := range hists {
		// A histogram reports from its first observation on; the counter
		// from the start, at zero.
		c := counts[s.Attrs.Fingerprint()]
		for i := range xs {
			if n, ok := c[xs[i].t]; !ok || float64(xs[i].h.Count) != n {
				t.Fatalf("%v, report %d: %d observations and a count of %v", s.Attrs, i, xs[i].h.Count, n)
			}
			var sum uint64
			for _, b := range xs[i].h.Buckets {
				sum += b
			}
			if sum != xs[i].h.Count {
				t.Fatalf("%v, report %d: the buckets hold %d of %d observations", s.Attrs, i, sum, xs[i].h.Count)
			}
			if i > 0 {
				d := xs[i].h.Count - xs[i-1].h.Count
				few, many = few || (d > 0 && d <= 24), many || d > 200
			}
		}
	}
	if !few || !many {
		t.Errorf("the test wants reports of a few observations and of very many (few %v, many %v)", few, many)
	}
}

// keep gives a record values it uses without writing them: a time that
// lies a kept number of seconds back, and the same value wherever its name
// is used.
func TestKeep(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - rate: 1
    load: 0
    severity: info
    keep:
      held: "{int:25:90}"
      who: "{pick:alice|bob}"
    body: "waited {waited=int:1:20} since {time:-waited:unix} behind {who} since {time:-held:unix} now {time:unix}"
    attrs:
      user.name: "{who}"
`}, world.Incident{})
	if w := LintTemplates(p.Logs); len(w) != 0 {
		t.Fatalf("warnings: %q", w)
	}
	r := logLines(p)
	if len(r.body) < 300 {
		t.Fatalf("%d lines", len(r.body))
	}
	spans := map[int64]bool{}
	for i, body := range r.body {
		f := strings.Fields(body)
		num := func(n int) int64 {
			v, err := strconv.ParseInt(f[n], 10, 64)
			if err != nil {
				t.Fatalf("%q: %v", body, err)
			}
			return v
		}
		waited, waitFrom, heldFrom, now := num(1), num(3), num(7), num(9)
		if now-waitFrom != waited {
			t.Fatalf("%q: the wait began %d s ago", body, now-waitFrom)
		}
		held := now - heldFrom
		if held < 25 || held > 90 {
			t.Fatalf("%q: held for %d s, want 25 to 90", body, held)
		}
		spans[held] = true
		if who := f[5]; (who != "alice" && who != "bob") || r.attrs[i]["user.name"] != who {
			t.Fatalf("%q with %v", body, r.attrs[i])
		}
		if len(r.attrs[i]) != 1 {
			t.Fatalf("a kept value was written as an attribute: %v", r.attrs[i])
		}
	}
	if len(spans) < 30 {
		t.Errorf("%d different kept values in %d lines", len(spans), len(r.body))
	}
}

// A line for each request that fails and a line for each that does not are,
// between them, a line for each request, whatever an incident does: what it
// fails moves from the one to the other. And a time that something took is
// longer while an incident slows whoever writes it.
func TestFailuresAndSuccessesAreTheCalls(t *testing.T) {
	overlay := map[string]string{"nginx": `
unit: nginx
logs:
  - rate: 1
    per: successes
    load: 0
    from_topology: {method: method, path: path, status: status, secs: seconds}
    body: "ok {method} {path} {status} {took:{secs}:0.3:4}"
  - rate: 1
    per: failures
    load: 0
    from_topology: {method: method, path: path, status: error_status, secs: seconds}
    body: "failed {method} {path} {status} {took:{secs}:0.3:4}"
`}
	type tally struct {
		ok, failed int
		secs       float64
	}
	count := func(p *plan.Plan, from, to int64) (map[string]*tally, float64) {
		by := map[string]*tally{}
		rate := 0.0
		for _, src := range p.Logs {
			rate += src.Rate
			var r fullRecords
			ls := NewLogStream(src)
			for ts := from; ts < to; ts++ {
				ls.Step(ts, ts+1, &r)
			}
			for _, body := range r.body {
				f := strings.Fields(body)
				if len(f) != 5 {
					t.Fatalf("line %q", body)
				}
				// Paths differ by the number in them; the method and the
				// path's first part tell the routes apart well enough.
				route := f[1] + " " + strings.SplitN(f[2], "/", 3)[1]
				c := by[route]
				if c == nil {
					c = &tally{}
					by[route] = c
				}
				secs, err := strconv.ParseFloat(f[4], 64)
				if err != nil {
					t.Fatalf("line %q: %v", body, err)
				}
				switch {
				case f[0] == "ok" && (f[3] == "200" || (f[3] == "201" && f[1] == "POST")):
					c.ok++
					c.secs += secs
				case f[0] == "failed" && f[3] == "500":
					c.failed++
				default:
					t.Fatalf("line %q", body)
				}
			}
		}
		return by, rate
	}
	quiet, rate := count(modelPlan(t, overlay, world.Incident{}), fullFrom, fullTo)
	incident, rate2 := count(modelPlan(t, overlay, world.Incident{Errors: 0.25, Latency: 3}), fullFrom, fullTo)
	if rate != rate2 || rate <= 0 {
		t.Fatalf("the plans differ: %g and %g lines a second", rate, rate2)
	}
	if len(quiet) < 5 || len(incident) != len(quiet) {
		t.Fatalf("%d routes without an incident, %d with one", len(quiet), len(incident))
	}
	want := rate * float64(fullTo-fullFrom)
	total := func(m map[string]*tally) (ok, failed int) {
		for _, c := range m {
			ok += c.ok
			failed += c.failed
		}
		return
	}
	for name, m := range map[string]map[string]*tally{"quiet": quiet, "incident": incident} {
		ok, failed := total(m)
		// Poisson: four standard deviations either side.
		if d := math.Abs(float64(ok+failed) - want); d > 4*math.Sqrt(want) {
			t.Errorf("%s: %d ok + %d failed lines, want about %.0f in all", name, ok, failed, want)
		}
	}
	qOK, qFailed := total(quiet)
	iOK, iFailed := total(incident)
	if share := float64(qFailed) / float64(qOK+qFailed); share > 0.02 {
		t.Errorf("without an incident %.1f%% of the lines are failures", 100*share)
	}
	if share := float64(iFailed) / float64(iOK+iFailed); share < 0.25 || share > 0.95 {
		t.Errorf("in the incident %.1f%% of the lines are failures", 100*share)
	}
	for route, q := range quiet {
		in := incident[route]
		if in == nil {
			t.Errorf("route %s has no lines in the incident", route)
			continue
		}
		// Route by route, the lines are still the route's requests.
		n := float64(q.ok + q.failed)
		if d := math.Abs(float64(in.ok+in.failed) - n); d > 5*math.Sqrt(2*n)+5 {
			t.Errorf("route %s: %d lines without an incident, %d with one", route, q.ok+q.failed, in.ok+in.failed)
		}
		if q.ok < 50 || in.ok < 20 {
			continue
		}
		// And each takes about three times as long.
		slow := (in.secs / float64(in.ok)) / (q.secs / float64(q.ok))
		if slow < 1.8 || slow > 4.5 {
			t.Errorf("route %s: the incident makes its requests %.2f times as long", route, slow)
		}
	}
}

// {took} with arguments is a duration; alone it is the value kept under
// that name, as before there was such a placeholder.
func TestTookIsAlsoAName(t *testing.T) {
	r := rnd.New(7)
	c := &Context{Rand: &r}
	out := string(Parse("{took=int:5:5} then {took}").Render(nil, c))
	if out != "5 then 5" {
		t.Errorf("a value kept as took: %q", out)
	}
	c.Saved = c.Saved[:0]
	c.Slow = 4
	slow, err := strconv.ParseFloat(string(Parse("{took:2:0:3}").Render(nil, c)), 64)
	if err != nil || slow != 8 {
		t.Errorf("{took:2:0:3} four times slower: %v %v", slow, err)
	}
	c.Slow = 0
	if got := string(Parse("{took:2:0:3}").Render(nil, c)); got != "2.000" {
		t.Errorf("{took:2:0:3} at rest: %q", got)
	}
}

// {count} follows how busy the writer is, {took} how slow it is, and {spent}
// both: the executions of a statement in a minute, how long one takes, and
// the time they take together.
func TestCountAndSpentFollowTheWriter(t *testing.T) {
	r := rnd.New(7)
	c := &Context{Rand: &r}
	render := func(text string) string { return string(Parse(text).Render(nil, c)) }
	if got := render("{count:40:0:0} {took:2:0:1} {spent:80:0:1}"); got != "40 2.0 80.0" {
		t.Errorf("as busy and as fast as usual: %q", got)
	}
	c.Busy, c.Slow = 1.5, 4
	if got := render("{count:40:0:0} {took:2:0:1} {spent:80:0:1}"); got != "60 8.0 480.0" {
		t.Errorf("half as busy again and four times slower: %q", got)
	}
	// A quiet hour has fewer of them; nothing is faster than usual.
	c.Busy, c.Slow = 0.5, 0.5
	if got := render("{count:40:0:0} {took:2:0:1} {spent:80:0:1}"); got != "20 2.0 40.0" {
		t.Errorf("half as busy: %q", got)
	}
	// Alone they are names, as before there were such placeholders.
	c.Reset()
	if got := render("{count=int:5:5} {spent=int:9:9} then {count} {spent}"); got != "5 9 then 5 9" {
		t.Errorf("values kept as count and spent: %q", got)
	}
	// The counts and times of one record share their scatter: with one
	// sigma the counts keep their proportions, record after record, and
	// the records differ. A time goes with them and has some scatter of
	// its own; a {lognorm} beside them scatters on its own altogether.
	c.Busy, c.Slow = 0, 0
	seen := map[string]bool{}
	apart, own := 0, 0
	for i := 0; i < 200; i++ {
		c.Reset()
		f := strings.Fields(render("{count:1000:0.3:6} {count:3000:0.3:6} {spent:20:0.3:8} {lognorm:1000:0.3:6}"))
		a, _ := strconv.ParseFloat(f[0], 64)
		b, _ := strconv.ParseFloat(f[1], 64)
		s, _ := strconv.ParseFloat(f[2], 64)
		l, _ := strconv.ParseFloat(f[3], 64)
		if math.Abs(b/a-3) > 1e-6 || s/a < 0.02*math.Exp(-0.75) || s/a > 0.02*math.Exp(0.75) {
			t.Fatalf("record %d: %v", i, f)
		}
		if math.Abs(l/a-1) > 0.05 {
			apart++
		}
		if math.Abs(s/a/0.02-1) > 0.01 {
			own++
		}
		seen[f[0]] = true
	}
	if len(seen) < 190 || apart < 150 || own < 150 {
		t.Errorf("%d different counts in 200 records, %d of them apart from the {lognorm} beside them; %d times not in the counts' proportion", len(seen), apart, own)
	}
}

// A statement's report on a timer follows the load and an incident in what
// it says, not in how often it comes.
func TestAReportOnATimerFollowsTheLoadInItsFigures(t *testing.T) {
	p := modelPlan(t, map[string]string{"postgresql": `
unit: postgresql
events:
  db.server.top_query:
    rate: 0.5
    per: row
    load: 0
    rows:
      - {db.query.text: "SELECT 1", postgresql.calls: "{count:600:0:0}", postgresql.total_exec_time: "{spent:6:0:3}"}
`}, world.Incident{Latency: 5})
	var src *plan.LogSource
	for _, s := range p.Logs {
		if s.EventName == "db.server.top_query" {
			src = s
		}
	}
	if src == nil {
		t.Fatal("no top query source")
	}
	ls := NewLogStream(src)
	n, slow, least, most := 0, 0, math.Inf(1), 0.0
	for ts := modelStart.Unix(); ts < modelStart.Unix()+3*3600; ts++ {
		var r fullRecords
		ls.Step(ts, ts+1, &r)
		a := src.Actor.Sample(ts)
		for _, attrs := range r.attrs {
			calls, err1 := strconv.ParseFloat(attrs["postgresql.calls"], 64)
			secs, err2 := strconv.ParseFloat(attrs["postgresql.total_exec_time"], 64)
			if err1 != nil || err2 != nil {
				t.Fatalf("record %v", attrs)
			}
			// What the record says is what the writer's state makes of
			// the row's figures.
			lat := math.Max(a.Latency, 1)
			if math.Abs(calls-600*a.Activity) > 0.51 || math.Abs(secs-6*a.Activity*lat) > 0.00051 {
				t.Fatalf("at activity %.3f and slow-down %.2f the report says %v calls and %v s", a.Activity, a.Latency, calls, secs)
			}
			n++
			least, most = math.Min(least, calls), math.Max(most, calls)
			if ts >= fullFrom && ts < fullTo {
				slow++
				// Five times slower is five times the time for each call.
				if per := secs / calls; math.Abs(per-0.05) > 0.0002 {
					t.Fatalf("in the incident a call takes %.5f s, not five times 0.01 s", per)
				}
			}
		}
	}
	// On a timer: as many records an hour whatever the load and the
	// incident, and not the same figures in all of them.
	if n < 4900 || n > 5900 || slow < 780 || slow > 1020 {
		t.Errorf("%d records in three hours, %d of them in half an hour of the incident", n, slow)
	}
	if most < 1.05*least {
		t.Errorf("calls a minute between %v and %v: they do not follow the load", least, most)
	}
}

// A rate's ceiling holds for what the counter really counts: the noise and
// the scatter of arrivals do not take it over.
func TestRateMaxHoldsUnderNoise(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.cpu.usage: {model: rate, base: 2, load: 0, noise: 0.2, max: 1, attrs: {state: [user]}}
  memcached.connections.total: {model: rate, base: 30, load: 0, noise: 0.3, max: 10}
`}, world.Incident{})
	for metric, most := range map[string]float64{"memcached.cpu.usage": 1, "memcached.connections.total": 10} {
		xs := one(t, history(t, p, metric))
		under := 0
		for i := 1; i < len(xs); i++ {
			r := (xs[i].v - xs[i-1].v) / float64(xs[i].t-xs[i-1].t)
			if r > most*(1+1e-9) {
				t.Fatalf("%s: %v a second in report %d, over its max of %v", metric, r, i, most)
			}
			if r < most*0.97 {
				under++
			}
		}
		if under > len(xs)/20 {
			t.Errorf("%s: %d of %d reports are well under a ceiling the rate is well over", metric, under, len(xs))
		}
	}
}

// A twin of a twin follows what that one follows.
func TestTwinsChain(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 2, load: 0.9, noise: 0.3}
  memcached.operations: {model: rate, base: 2, load: 0.9, noise: 0.3, each: 10, twin: memcached.connections.total, attrs: {type: [hit], operation: [get]}}
  memcached.commands: {model: rate, base: 2, load: 0.9, noise: 0.3, each: 100, twin: memcached.operations, attrs: {command: [get]}}
`}, world.Incident{})
	a := one(t, history(t, p, "memcached.connections.total"))
	b := one(t, history(t, p, "memcached.operations"))
	c := one(t, history(t, p, "memcached.commands"))
	if len(a) < 100 || len(b) != len(a) || len(c) != len(a) {
		t.Fatalf("%d, %d and %d reports", len(a), len(b), len(c))
	}
	for i := range a {
		if b[i].v != 10*a[i].v || c[i].v != 100*a[i].v {
			t.Fatalf("report %d: %v, its twin %v, and the twin of that %v", i, a[i].v, b[i].v, c[i].v)
		}
	}
}

// What an incident adds to a level moves as the level does, and a
// saturated ratio is not a ruled line however noisy it is.
func TestSurgesAreNotRuledLines(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.current: {model: level, base: 0, load: 0, noise: 0.3, role: saturation, surge: 300}
  memcached.threads: {model: ratio, base: 150, max: 1000, load: 0, noise: 0.3, role: saturation}
`}, world.Incident{Saturation: 0.8})
	for _, metric := range []string{"memcached.connections.current", "memcached.threads"} {
		xs := between(one(t, history(t, p, metric)), fullFrom, fullTo)
		if len(xs) < 20 {
			t.Fatalf("%s: %d reports in the incident", metric, len(xs))
		}
		values := map[float64]bool{}
		same, run := 1, 1
		for i, x := range xs {
			values[x.v] = true
			if i > 0 && x.v == xs[i-1].v {
				run++
				same = max(same, run)
			} else {
				run = 1
			}
		}
		if len(values) < len(xs)/2 || same > 2 {
			t.Errorf("%s: %d different values in %d reports, and %d the same in a row", metric, len(values), len(xs), same)
		}
	}
	for _, x := range between(one(t, history(t, p, "memcached.connections.current")), fullFrom, fullTo) {
		if x.v < 60 || x.v > 600 {
			t.Fatalf("a surge of 300 at saturation 0.8 reads %v", x.v)
		}
	}
}

// However much the events of an `each` differ in size, events that came
// added something.
func TestEachSigmaIsNeverNothing(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 0.01, load: 0, noise: 0}
  memcached.network: {model: rate, base: 0.01, load: 0, noise: 0, each: 1000000, sigma: 1.5, twin: memcached.connections.total, attrs: {direction: [sent]}}
`}, world.Incident{})
	events := one(t, history(t, p, "memcached.connections.total"))
	bytes := one(t, history(t, p, "memcached.network"))
	with := 0
	for i := 1; i < len(events); i++ {
		n, b := events[i].v-events[i-1].v, bytes[i].v-bytes[i-1].v
		if n > 0 {
			with++
			if b < 1 {
				t.Fatalf("report %d: %v bytes with %v events", i, b, n)
			}
		}
	}
	if with < 20 {
		t.Fatalf("%d reports with events", with)
	}
	last := len(events) - 1
	if each := bytes[last].v / events[last].v; each < 500000 || each > 2000000 {
		t.Errorf("%v bytes an event over the run, want about a million", each)
	}
}

// A row's value can name something of the instance, and what an incident
// adds for each call follows the calls there are.
func TestRowsAndSurgesFollowTheInstance(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 1, load: 1, noise: 0, per: calls, role: errors, surge: 1}
logs:
  - rate: 1
    load: 0
    rows:
      - {id: "abc{i}def", at: "{node_ip}"}
    body: "container {id} at {at}"
  - rate: 0
    surge: 1
    per: calls
    role: errors
    body: "failed"
  - rate: 0
    surge: 1
    role: errors
    body: "an alarm"
`}, world.Incident{Errors: 0.2})
	for _, src := range p.Logs {
		switch src.Label {
		case "log 1":
			if len(src.Body) != 1 || !strings.HasPrefix(src.Body[0], "container abc0def at 10.") {
				t.Errorf("log 1 writes %q", src.Body)
			}
		case "log 2":
			if src.SurgeLoad != 1 {
				t.Errorf("a surge for each call follows the load by %v", src.SurgeLoad)
			}
		case "log 3":
			if src.SurgeLoad != 0 {
				t.Errorf("a surge of its own follows the load by %v", src.SurgeLoad)
			}
		}
	}
	for _, st := range p.Streams {
		for _, s := range st.Series {
			if s.Metric.Name == "memcached.connections.total" && s.Model.SurgeLoad != 1 {
				t.Errorf("a metric's surge for each call follows the load by %v", s.Model.SurgeLoad)
			}
		}
	}
}

// A value a record keeps is the one its own parts make: with rows, a time
// that goes back by a number a row gives goes back by this record's row,
// not by the first row's, wherever in the line the number is written.
func TestKeptValuesFollowTheRow(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
logs:
  - rate: 1
    load: 0
    severity: info
    body: "start {time:-took:unixms} sent {sent} took {took=pick:{secs}} end {time:unixms}"
    rows:
      - {sent: a, secs: "0.11"}
      - {sent: b, secs: "2.87"}
      - {sent: c, secs: "41"}
    attrs:
      size: "{sent}"
`}, world.Incident{})
	if w := LintTemplates(p.Logs); len(w) != 0 {
		t.Fatalf("warnings: %q", w)
	}
	r := logLines(p)
	if len(r.body) < 300 {
		t.Fatalf("%d lines", len(r.body))
	}
	want := map[string]string{"a": "0.11", "b": "2.87", "c": "41"}
	seen := map[string]bool{}
	for i, body := range r.body {
		f := strings.Fields(body)
		if len(f) != 8 {
			t.Fatalf("line %q", body)
		}
		sent, took := f[3], f[5]
		seen[sent] = true
		if want[sent] != took || r.attrs[i]["size"] != sent {
			t.Fatalf("line %q with %v: row %s takes %s", body, r.attrs[i], sent, want[sent])
		}
		start, err1 := strconv.ParseInt(f[1], 10, 64)
		end, err2 := strconv.ParseInt(f[7], 10, 64)
		secs, err3 := strconv.ParseFloat(took, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("line %q", body)
		}
		if d := float64(end-start) - secs*1000; math.Abs(d) > 1 {
			t.Fatalf("line %q: it began %d ms before it ended", body, end-start)
		}
	}
	if len(seen) != 3 {
		t.Errorf("rows seen: %v", seen)
	}
}

// A counter that adds up a gauge grows by what the gauge reads, at rest and
// in an incident alike; and an amount that has reached its limit is not a
// ruled line.
func TestCounterAddsUpAGauge(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.bytes: {model: level, base: 1M, load: 0.8, noise: 0.2, role: saturation, max: 3M}
  memcached.cpu.usage: {adds_up: memcached.bytes, each: 0.001, attrs: {state: [user]}}
`}, world.Incident{Saturation: 0.8})
	g := one(t, history(t, p, "memcached.bytes"))
	c := one(t, history(t, p, "memcached.cpu.usage"))
	if len(g) < 100 || len(c) != len(g) {
		t.Fatalf("%d reports of the gauge and %d of the counter", len(g), len(c))
	}
	held := map[float64]bool{}
	for i := 1; i < len(g); i++ {
		got := (c[i].v - c[i-1].v) / float64(g[i].t-g[i-1].t)
		// The gauge reports whole bytes: half a byte is 0.0005 here.
		if want := 0.001 * g[i].v; math.Abs(got-want) > 0.001 {
			t.Fatalf("report %d: the counter grew by %v a second where the gauge reads %v (%v a second)", i, got, g[i].v, want)
		}
		if g[i].t >= fullFrom && g[i].t < fullTo {
			if g[i].v > 3e6 || g[i].v < 2.9e6 {
				t.Fatalf("report %d: a saturated level with a limit of 3M reads %v", i, g[i].v)
			}
			held[g[i].v] = true
		}
	}
	if len(held) < 10 {
		t.Errorf("an amount at its limit took only %d values in the incident", len(held))
	}
}

// A count of things that has reached its limit is exactly the limit: a full
// pool has all its connections in use.
func TestACountAtItsLimit(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.current: {model: level, base: 100, load: 0, noise: 0.2, role: saturation, max: 256}
`}, world.Incident{Saturation: 0.8})
	xs := between(one(t, history(t, p, "memcached.connections.current")), fullFrom, fullTo)
	if len(xs) < 20 {
		t.Fatalf("%d reports in the incident", len(xs))
	}
	for _, x := range xs {
		if x.v != 256 {
			t.Fatalf("a full pool of 256 reads %v", x.v)
		}
	}
}

// A counter that follows a histogram counts what the histogram observes,
// without repeating how it follows the load or how much it wanders, and
// through an incident that the histogram answers with longer observations
// and more of them.
func TestCounterBesideAHistogram(t *testing.T) {
	p := modelPlan(t, map[string]string{"faas": `
unit: faas
metrics:
  faas.init_duration: {base: 0.5, load: 0.7, noise: 0.25, median: 0.48, role: saturation, surge: 0.4, attrs: {faas.trigger: [http]}}
  faas.coldstarts: {twin: faas.init_duration, base: 0.5, role: saturation, surge: 0.4, attrs: {faas.trigger: [http]}}
`}, world.Incident{Saturation: 0.8})
	if len(p.Warnings) > 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	hs, cs := history(t, p, "faas.init_duration"), history(t, p, "faas.coldstarts")
	if len(hs) == 0 || len(hs) != len(cs) {
		t.Fatalf("%d histograms and %d counters", len(hs), len(cs))
	}
	for hsr, h := range hs {
		var c []sample
		for csr, xs := range cs {
			if csr.Emitter == hsr.Emitter {
				c = xs
			}
		}
		if len(h) < 100 || len(c) < len(h) {
			t.Fatalf("%d reports of the histogram and %d of the counter", len(h), len(c))
		}
		// The histogram reports from its first observation on; the counter
		// from the start.
		c = c[len(c)-len(h):]
		for i := range h {
			if h[i].t != c[i].t || float64(h[i].h.Count) != c[i].v {
				t.Fatalf("report %d: the histogram has %d observations and the counter %v", i, h[i].h.Count, c[i].v)
			}
		}
		rest := perSecond(between(c, modelStart.Unix(), modelIncident.Unix()))
		full := perSecond(between(c, fullFrom, fullTo))
		if full < rest+0.2 || full > rest+0.5 {
			t.Errorf("%v a second at rest and %v in the incident, where a surge of 0.4 at saturation 0.8 adds 0.32", rest, full)
		}
	}
}

// A twin follows the series of the entity that has the same values for what
// the two entity types have in common, and is as large as that series
// whatever attributes of its own it has.
func TestTwinsAcrossEntityTypes(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
entities:
  pool: {rows: [{pool: x}, {pool: y}]}
  front: {rows: [{pool: y}]}
metrics:
  memcached.connections.total: {entity: pool, model: rate, base: 2, noise: 0.3, spread: 0.6}
  memcached.evictions: {entity: front, model: rate, base: 2, spread: 0.6, twin: memcached.connections.total}
  memcached.commands: {entity: front, model: rate, base: 2, spread: 0.6, twin: memcached.connections.total, attrs: {command: [get]}}
`}, world.Incident{})
	var a []sample
	for s, xs := range history(t, p, "memcached.connections.total") {
		if v, _ := s.Emitter.Resource.Get("pool"); v == "y" {
			a = xs
		}
	}
	b := one(t, history(t, p, "memcached.evictions"))
	c := one(t, history(t, p, "memcached.commands"))
	if len(a) < 100 || len(b) != len(a) || len(c) != len(a) {
		t.Fatalf("%d, %d and %d reports", len(a), len(b), len(c))
	}
	for i := range a {
		if b[i].v != a[i].v || c[i].v != a[i].v {
			t.Fatalf("report %d: %v, and its twins on another entity type %v and %v", i, a[i].v, b[i].v, c[i].v)
		}
	}
}

// A ratio whose own base is at the end of its range is taken as written, a
// series weighted to nothing stays nothing in an incident, an age keeps to
// its max, and a sigma of nothing is no scatter at all.
func TestNumbersAsWritten(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.threads: {model: ratio, base: 399, max: 400, load: 0, noise: 0}
  memcached.operation_hit_ratio: {model: ratio, base: 94, max: 100, load: 0, surge: -18, role: saturation, weights: {operation: {decrement: 0}}}
  memcached.current_items: {model: age, period: 3600, max: 600}
`, "faas": `
unit: faas
metrics:
  faas.init_duration: {base: 5, load: 0, median: 0.48, sigma: 0, attrs: {faas.trigger: [http]}}
`}, world.Incident{Saturation: 0.8})
	for _, x := range one(t, history(t, p, "memcached.threads")) {
		if x.v != 399 {
			t.Fatalf("a ratio of 399 in 400 reads %v", x.v)
		}
	}
	for s, xs := range history(t, p, "memcached.operation_hit_ratio") {
		op, _ := s.Attrs.Get("operation")
		in := mean(between(xs, fullFrom, fullTo))
		switch {
		case op == "decrement" && in != 0:
			t.Errorf("an operation weighted to nothing has a hit ratio of %v in the incident", in)
		case op == "get" && (in < 70 || in > 90):
			t.Errorf("a hit ratio of 94 less 18 at saturation 0.8 reads %v", in)
		}
	}
	most := 0.0
	for _, x := range one(t, history(t, p, "memcached.current_items")) {
		most = math.Max(most, x.v)
	}
	if most != 600 {
		t.Errorf("an age with a max of 600 climbs to %v", most)
	}
	for _, xs := range history(t, p, "faas.init_duration") {
		last := xs[len(xs)-1].h
		if last.Count < 1000 || math.Abs(last.Min-0.48) > 1e-6 || math.Abs(last.Max-0.48) > 1e-6 {
			t.Fatalf("%d observations with a sigma of 0 run from %v to %v", last.Count, last.Min, last.Max)
		}
	}
}

// An amount that comes with the events of a count, and that a slow incident
// makes larger, moves only when the count does: the incident lengthens each
// event and adds none.
func TestEachGrowsWithoutMoreEvents(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 0.02, load: 0}
  memcached.cpu.usage: {model: rate, base: 0.02, load: 0, each: 0.5, role: latency, twin: memcached.connections.total, attrs: {state: [user]}}
`}, world.Incident{Latency: 3})
	n := one(t, history(t, p, "memcached.connections.total"))
	s := one(t, history(t, p, "memcached.cpu.usage"))
	if len(n) < 100 || len(s) != len(n) {
		t.Fatalf("%d reports of the count and %d of the time", len(n), len(s))
	}
	events := 0.0
	for i := 1; i < len(n); i++ {
		dn, ds := n[i].v-n[i-1].v, s[i].v-s[i-1].v
		each := 0.5
		if n[i].t >= fullFrom && n[i].t < fullTo {
			each = 1.5
			events += dn
		} else if n[i].t >= modelIncident.Unix() && n[i].t < modelIncident.Unix()+3600 {
			// On the way in and out, somewhere between the two.
			if ds < 0.5*dn-1e-9 || ds > 1.5*dn+1e-9 {
				t.Fatalf("report %d: %v events added %v", i, dn, ds)
			}
			continue
		}
		if math.Abs(ds-each*dn) > 1e-9 {
			t.Fatalf("report %d: %v events added %v, want %v each", i, dn, ds, each)
		}
	}
	if events < 10 {
		t.Fatalf("only %v events in the incident", events)
	}
}

// What has piled up since something last happened only grows until it
// happens again, however the load falls meanwhile, and piles up faster in
// an incident its role answers.
func TestAPileOnlyGrows(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.current_items: {model: age, period: 2400, base: 3, load: 1, role: latency}
`}, world.Incident{Latency: 3})
	xs := one(t, history(t, p, "memcached.current_items"))
	if len(xs) < 100 {
		t.Fatalf("%d reports", len(xs))
	}
	falls, most, mostIn := 0, 0.0, 0.0
	for i := 1; i < len(xs); i++ {
		if xs[i].v < xs[i-1].v {
			falls++
			if xs[i].v > 0.2*xs[i-1].v {
				t.Fatalf("report %d: %v after %v: a pile shrank without starting again", i, xs[i].v, xs[i-1].v)
			}
		}
		if xs[i].t >= fullFrom && xs[i].t < fullTo {
			mostIn = math.Max(mostIn, xs[i].v)
		} else if xs[i].t < modelIncident.Unix() {
			most = math.Max(most, xs[i].v)
		}
	}
	if falls < 3 || falls > 5 {
		t.Errorf("%d falls in three hours of something that happens every forty minutes", falls)
	}
	if mostIn < 2*most {
		t.Errorf("a pile reaches %v at rest and %v where everything takes three times as long", most, mostIn)
	}
}

// What a counter of the calls that do not fail gets whatever the calls do
// (plus: the scrapes, the health checks) is not theirs to fail: an incident
// takes its share of the rest and leaves that.
func TestPlusIsNotTheCallsToFail(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.cpu.usage:
    model: rate
    base: 1
    per: successes
    load: 0
    noise: 0
    spread: 0
    attrs: {state: [user, system]}
    cases:
      - when: {state: system}
        plus: 40
`}, world.Incident{Errors: 0.5})
	var plain, with []sample
	for s, xs := range history(t, p, "memcached.cpu.usage") {
		if v, _ := s.Attrs.Get("state"); v == "system" {
			with = xs
		} else {
			plain = xs
		}
	}
	if len(plain) < 100 || len(with) != len(plain) {
		t.Fatalf("%d and %d reports", len(plain), len(with))
	}
	for i := 1; i < len(plain); i++ {
		dt := float64(plain[i].t - plain[i-1].t)
		more := (with[i].v - with[i-1].v) - (plain[i].v - plain[i-1].v)
		if math.Abs(more-40*dt) > 1e-6*40*dt {
			t.Fatalf("report %d (%s): the counter with a plus of 40 a second grew by %v more in %v seconds",
				i, time.Unix(plain[i].t, 0).UTC().Format("15:04"), more, dt)
		}
	}
	before, during := perSecond(between(plain, modelStart.Unix(), modelIncident.Unix())), perSecond(between(plain, fullFrom, fullTo))
	if before <= 0 || math.Abs(during/before-0.5) > 0.01 {
		t.Errorf("the calls that do not fail: %v a second at rest and %v where half of them fail", before, during)
	}
}

// What an incident adds to a gauge for each call follows the calls there
// are, as it does for a counter of the same thing: a gauge of failures a
// second reads what the counter of the failures grows by.
func TestSurgeOfALevelFollowsTheCalls(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 0, per: calls, load: 1, noise: 0, surge: 20, role: errors}
  memcached.connections.current: {model: level, base: 0, per: calls, load: 1, noise: 0, surge: 20, role: errors}
  memcached.current_items: {model: level, base: 0, per: calls, load: 0, noise: 0, surge: 20, role: errors}
`}, world.Incident{Errors: 0.4})
	counted := perSecond(between(one(t, history(t, p, "memcached.connections.total")), fullFrom, fullTo))
	follows := between(one(t, history(t, p, "memcached.connections.current")), fullFrom, fullTo)
	steady := between(one(t, history(t, p, "memcached.current_items")), fullFrom, fullTo)
	if len(follows) < 20 || len(steady) != len(follows) {
		t.Fatalf("%d and %d reports in the incident", len(follows), len(steady))
	}
	if counted <= 0 || math.Abs(mean(follows)/counted-1) > 0.03 {
		t.Errorf("the counter grows by %v a second in the incident and the gauge reads %v", counted, mean(follows))
	}
	// At one in the afternoon there are more calls than the day's mean: a
	// surge that follows them is that much larger than one that does not.
	if r := mean(follows) / mean(steady); r < 1.15 {
		t.Errorf("a surge for each call reads %v with load 1 and %v with load 0: %v times as much", mean(follows), mean(steady), r)
	}
	for _, x := range between(one(t, history(t, p, "memcached.connections.current")), modelStart.Unix(), modelIncident.Unix()) {
		if x.v != 0 {
			t.Fatalf("%v at rest, at %s", x.v, time.Unix(x.t, 0).UTC().Format("15:04"))
		}
	}
}

// Where a role makes each event add more (a time beside a count that does
// not answer the role), what the rule's surge adds is the incident's
// already and comes as written: it is not multiplied again.
func TestSurgeBesideALargerEach(t *testing.T) {
	p := modelPlan(t, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.total: {model: rate, base: 2, load: 0, noise: 0}
  memcached.cpu.usage: {model: rate, base: 2, load: 0, noise: 0, each: 0.5, role: latency, surge: 6, twin: memcached.connections.total, attrs: {state: [user]}}
`}, world.Incident{Latency: 3})
	xs := one(t, history(t, p, "memcached.cpu.usage"))
	// Three times slower wastes two thirds of the time: the surge adds 4
	// events a second to the usual 2. The usual ones each add three times
	// 0.5, the others 0.5: 5 a second between them, and for every event
	// that arrives five sixths.
	in := between(xs, fullFrom, fullTo)
	if got := perSecond(in); math.Abs(got-5) > 0.2 {
		t.Errorf("the time grows by %v a second in the incident, want about 5 (and 9 if the surge were multiplied too)", got)
	}
	for i := 1; i < len(in); i++ {
		events := (in[i].v - in[i-1].v) / (0.5 * 10 / 6)
		if math.Abs(events-math.Round(events)) > 1e-6 {
			t.Fatalf("report %d: grew by %v, which is %v events of five sixths", i, in[i].v-in[i-1].v, events)
		}
	}
	if got := perSecond(between(xs, modelStart.Unix(), modelIncident.Unix())); math.Abs(got-1) > 0.05 {
		t.Errorf("the time grows by %v a second at rest, want about 1", got)
	}
}

// A source on a timer writes once each period, at its moment in it, however
// busy its writer is and whatever an incident does; with per: row it writes
// every row each time, in order. What it writes does not depend on how the
// time is cut into steps.
func TestOnATimer(t *testing.T) {
	p := modelPlan(t, map[string]string{"postgresql": `
unit: postgresql
logs:
  - every: 5m
    at: 2m
    body: "checkpoint complete: wrote {count:400:0.3:0} buffers; write={took:12:0.2:3} s"
events:
  db.server.top_query:
    every: 1m
    per: row
    rows:
      - {db.query.text: "SELECT 1", postgresql.calls: "{count:600:0.2:0}"}
      - {db.query.text: "SELECT 2", postgresql.calls: "{count:60:0.2:0}"}
      - {db.query.text: "SELECT 3", postgresql.calls: "{count:6:0.2:0}"}
`}, world.Incident{Latency: 5, Errors: 0.3, Saturation: 0.9})
	type record struct {
		ts         int64
		body, text string
		calls      string
	}
	run := func(src *plan.LogSource, step int64) []record {
		var out []record
		ls := NewLogStream(src)
		w := logFunc(func(r *LogRecord) {
			rec := record{ts: r.Time, body: r.Body}
			for _, a := range r.Attrs {
				switch a.Key {
				case "db.query.text":
					rec.text = a.Value
				case "postgresql.calls":
					rec.calls = a.Value
				}
			}
			out = append(out, rec)
		})
		for ts := modelStart.Unix(); ts < modelStart.Unix()+3*3600; ts += step {
			ls.Step(ts, ts+step, w)
		}
		return out
	}
	seen := 0
	for _, src := range p.Logs {
		if src.Every == 0 {
			continue // the unit's other events, which come at a rate
		}
		recs := run(src, 1)
		// The same records, to the nanosecond, when the three hours are
		// cut into other steps.
		for _, step := range []int64{7, 60, 3600} {
			again := run(src, step)
			if len(again) != len(recs) {
				t.Fatalf("%s: %d records in steps of 1 s, %d in steps of %d s", src.Label, len(recs), len(again), step)
			}
			for i := range recs {
				if recs[i] != again[i] {
					t.Fatalf("%s: record %d is %v in steps of 1 s and %v in steps of %d s", src.Label, i, recs[i], again[i], step)
				}
			}
		}
		switch src.Label {
		case "log 1":
			seen++
			if len(recs) != 36 {
				t.Fatalf("a line every 5m: %d in three hours", len(recs))
			}
			slower := 0
			for i, r := range recs {
				// Two minutes into each five, and not long after.
				at := time.Unix(0, r.ts).UTC()
				late := r.ts - at.Truncate(time.Minute).UnixNano()
				if at.Minute()%5 != 2 || late < 0 || late >= timerJitter {
					t.Errorf("line %d at %s", i, at.Format("15:04:05.000"))
				}
				var buffers int
				var secs float64
				if _, err := fmt.Sscanf(r.body, "checkpoint complete: wrote %d buffers; write=%f s", &buffers, &secs); err != nil {
					t.Fatalf("line %q: %v", r.body, err)
				}
				// What it says still follows the incident: five times
				// slower while that is at full strength, and as usual
				// outside its hour.
				sec := r.ts / 1e9
				switch {
				case sec >= fullFrom && sec < fullTo:
					if secs > 30 {
						slower++
					}
				case sec < modelIncident.Unix() || sec >= modelIncident.Unix()+3600:
					if secs > 30 {
						t.Errorf("line %q outside the incident", r.body)
					}
				}
			}
			if slower != 6 {
				t.Errorf("%d of the 6 checkpoints at the height of the incident are slow", slower)
			}
		case "event db.server.top_query":
			seen++
			if len(recs) != 3*180 {
				t.Fatalf("three rows every minute: %d records in three hours", len(recs))
			}
			phase := int64(-1)
			counts := map[int]bool{}
			defer func() {
				if len(counts) < 100 {
					t.Errorf("only %d different counts in 180 ticks", len(counts))
				}
			}()
			for i := 0; i < len(recs); i += 3 {
				a, b, c := recs[i], recs[i+1], recs[i+2]
				if a.text != "SELECT 1" || b.text != "SELECT 2" || c.text != "SELECT 3" {
					t.Fatalf("tick %d reports %q, %q, %q", i/3, a.text, b.text, c.text)
				}
				// One after another, within a few milliseconds.
				if !(a.ts < b.ts && b.ts < c.ts && c.ts-a.ts < 10e6) {
					t.Errorf("tick %d: rows at %d, +%d ns, +%d ns", i/3, a.ts, b.ts-a.ts, c.ts-a.ts)
				}
				// At the same moment of every minute, give or take the
				// timer's jitter.
				into := a.ts % 60e9
				if phase < 0 {
					phase = into
				}
				if d := into - phase; d > timerJitter || d < -timerJitter {
					t.Errorf("tick %d is %d ns into its minute, the first %d ns", i/3, into, phase)
				}
				if i > 0 {
					if gap := a.ts - recs[i-3].ts; gap < 60e9-timerJitter || gap > 60e9+timerJitter {
						t.Errorf("tick %d comes %d ns after the one before", i/3, gap)
					}
				}
				// The figures are each row's own, and a minute that had
				// more of one statement had more of the others: the rows
				// of one tick share their scatter.
				n1, _ := strconv.Atoi(a.calls)
				n2, _ := strconv.Atoi(b.calls)
				n3, _ := strconv.Atoi(c.calls)
				if n1 < 200 || n1 > 1800 || n3 > 18 {
					t.Errorf("tick %d: %s and %s calls", i/3, a.calls, c.calls)
				}
				if math.Abs(float64(n1)/10-float64(n2)) > 0.56 {
					t.Errorf("tick %d: %d calls of the first statement and %d of the second, which has a tenth as many", i/3, n1, n2)
				}
				counts[n1] = true
			}
		}
	}
	if seen != 2 {
		t.Fatalf("%d of the two sources", seen)
	}
}

type logFunc func(r *LogRecord)

func (f logFunc) Log(r *LogRecord) { f(r) }
