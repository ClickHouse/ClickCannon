package tracesim

import (
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

var testEnd = time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)

// testGenerator makes a generator for the default spec and topology. off
// names units to switch off.
func testGenerator(t testing.TB, off ...string) *Generator {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	sp := spec.Default(cat)
	sp.Incidents = nil
	// Only the application units matter to traces; the rest only slow the
	// plan down.
	app := map[string]bool{"http": true, "rpc": true, "db": true, "messaging": true, "gen_ai": true, "exception": true}
	for id, u := range sp.Units {
		v := app[id]
		u.Enabled = &v
	}
	for _, id := range off {
		v := false
		sp.Units[id].Enabled = &v
	}
	topo, err := world.DefaultTopology()
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	w, err := world.Build("trace-test", sp.World, sp.Load, sp.Incidents, topo, testEnd.Add(-time.Hour), testEnd)
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	p, err := plan.Build(plan.Options{Catalog: cat, Spec: sp, World: w})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	g, err := New(Options{World: w, Plan: p, Spans: true, Logs: true})
	if err != nil {
		t.Fatalf("generator: %v", err)
	}
	return g
}

type span struct {
	engine.Span
	end int64
}

type logRec struct {
	time    int64
	body    string
	traceID [16]byte
	spanID  [8]byte
	hasSpan bool
	sev     uint8
	event   string
	service string
}

// capture keeps copies of what it is given, and checks that nothing is
// written later than the limit it was told.
type capture struct {
	spans []span
	logs  []logRec
	limit int64 // Unix nanoseconds; zero means none
	late  int
}

func (c *capture) Span(s *engine.Span) {
	cp := span{Span: *s, end: s.Start + s.Duration}
	cp.Attrs = append(kv.Set(nil), s.Attrs...)
	cp.Events = append([]engine.SpanEvent(nil), s.Events...)
	cp.Links = append([]engine.SpanLink(nil), s.Links...)
	if c.limit > 0 && cp.end > c.limit {
		c.late++
	}
	c.spans = append(c.spans, cp)
}

func (c *capture) Log(r *engine.LogRecord) {
	if c.limit > 0 && r.Time > c.limit {
		c.late++
	}
	c.logs = append(c.logs, logRec{time: r.Time, body: r.Body, traceID: r.TraceID, spanID: r.SpanID, hasSpan: r.HasSpan,
		sev: r.SeverityNumber, event: r.EventName, service: r.Emitter.Service})
}

// run steps every shard of g through [from, to) and drains them.
func run(g *Generator, from, to int64, order []int) *capture {
	c := &capture{}
	if order == nil {
		for i := 0; i < g.Shards(); i++ {
			order = append(order, i)
		}
	}
	for _, i := range order {
		sh := g.Shard(i)
		for t := from; t < to; t++ {
			c.limit = (t + 1) * 1e9
			sh.Step(t, c, c)
		}
		c.limit = 0
		sh.Drain(math.MaxInt64, c, c)
	}
	return c
}

func byTrace(spans []span) map[[16]byte][]*span {
	out := map[[16]byte][]*span{}
	for i := range spans {
		s := &spans[i]
		out[s.TraceID] = append(out[s.TraceID], s)
	}
	return out
}

// Every trace is a tree: one root, every other span under a span of the same
// trace, and no span outliving the trace's root unless it is work a message
// started.
func TestTraceStructure(t *testing.T) {
	g := testGenerator(t)
	from := testEnd.Unix() - 600
	c := run(g, from, testEnd.Unix(), nil)
	if c.late > 0 {
		t.Errorf("%d spans or log records were written before they were over", c.late)
	}
	traces := byTrace(c.spans)
	if len(traces) < 1000 {
		t.Fatalf("only %d traces in ten minutes", len(traces))
	}
	ids := map[[8]byte]bool{}
	kinds := map[engine.SpanKind]int{}
	failed, linked, withEvents := 0, 0, 0
	for id, spans := range traces {
		if id == ([16]byte{}) {
			t.Fatal("a trace has a zero id")
		}
		byID := map[[8]byte]*span{}
		roots := 0
		for _, s := range spans {
			if s.SpanID == ([8]byte{}) {
				t.Fatalf("span %q has a zero id", s.Name)
			}
			if ids[s.SpanID] {
				t.Fatalf("span id %x is used twice", s.SpanID)
			}
			ids[s.SpanID] = true
			byID[s.SpanID] = s
			if !s.HasParent {
				roots++
				if s.Kind != engine.SpanServer {
					t.Errorf("root span %q is a %s span", s.Name, s.Kind)
				}
			}
		}
		if roots != 1 {
			t.Fatalf("trace %x has %d root spans", id, roots)
		}
		traceFailed := false
		for _, s := range spans {
			kinds[s.Kind]++
			if s.Name == "" || s.Emitter == nil || s.Emitter.Service == "" || s.Emitter.ScopeName == "" {
				t.Fatalf("span %q lacks a name, a service or a scope: %+v", s.Name, s.Emitter)
			}
			if s.Duration <= 0 {
				t.Errorf("span %q of %s lasts %d ns", s.Name, s.Emitter.Service, s.Duration)
			}
			if s.Start < from*1e9 {
				t.Errorf("span %q starts before the first second generated", s.Name)
			}
			seen := map[string]bool{}
			for _, a := range s.Attrs {
				if seen[a.Key] {
					t.Errorf("span %q sets %s twice", s.Name, a.Key)
				}
				seen[a.Key] = true
				if a.Value == "" && a.Key != "db.response.status_code" {
					t.Errorf("span %q has an empty %s", s.Name, a.Key)
				}
			}
			if s.Status == engine.StatusError {
				traceFailed = true
			}
			if len(s.Links) > 0 {
				linked++
			}
			if len(s.Events) > 0 {
				withEvents++
				for _, e := range s.Events {
					if e.Time < s.Start || e.Time > s.end {
						t.Errorf("event %q of span %q is outside the span", e.Name, s.Name)
					}
				}
			}
			if !s.HasParent {
				continue
			}
			par := byID[s.ParentID]
			if par == nil {
				t.Fatalf("span %q of trace %x has a parent that is not in the trace", s.Name, id)
			}
			if s.Start < par.Start {
				t.Errorf("span %q starts before its parent %q", s.Name, par.Name)
			}
			// A consumer picks a message up after it was sent, perhaps after
			// the sender has finished; everything else happens inside its
			// parent.
			if s.Kind != engine.SpanConsumer && s.end > par.end {
				t.Errorf("%s span %q (%s) ends %d ns after its parent %q (%s)", s.Kind, s.Name, s.Emitter.Service, s.end-par.end, par.Name, par.Emitter.Service)
			}
			// A client's server span is in another service; an internal span
			// in the same one.
			if s.Kind == engine.SpanInternal && s.Emitter.Service != par.Emitter.Service {
				t.Errorf("internal span %q is in %s, its parent %q in %s", s.Name, s.Emitter.Service, par.Name, par.Emitter.Service)
			}
			if s.Kind == engine.SpanServer && par.Kind != engine.SpanClient {
				t.Errorf("server span %q is under a %s span %q", s.Name, par.Kind, par.Name)
			}
		}
		if traceFailed {
			failed++
		}
	}
	for _, k := range []engine.SpanKind{engine.SpanServer, engine.SpanClient, engine.SpanInternal, engine.SpanProducer, engine.SpanConsumer} {
		if kinds[k] == 0 {
			t.Errorf("no %s spans in %d traces", k, len(traces))
		}
	}
	if failed == 0 || failed > len(traces)/10 {
		t.Errorf("%d of %d traces have a failed span", failed, len(traces))
	}
	if withEvents == 0 {
		t.Error("no span has an event")
	}

	// Logs written while handling a request point at a span of its trace and
	// were written while that span was open.
	spanByID := map[[8]byte]*span{}
	for i := range c.spans {
		spanByID[c.spans[i].SpanID] = &c.spans[i]
	}
	inSpan := 0
	for _, l := range c.logs {
		if l.body == "" && l.event == "" {
			t.Errorf("a log record of %s has neither a body nor an event name", l.service)
		}
		if l.sev == 0 || l.service == "" {
			t.Errorf("a log record lacks a severity or a service: %q", l.body)
		}
		if !l.hasSpan {
			continue
		}
		inSpan++
		s := spanByID[l.spanID]
		if s == nil {
			t.Fatalf("log %q names a span that was never written", l.body)
		}
		if s.TraceID != l.traceID {
			t.Errorf("log %q names a span of another trace", l.body)
		}
		if l.time < s.Start || l.time > s.end {
			t.Errorf("log %q of %s is %d ns outside its span %q", l.body, l.service, l.time-s.Start, s.Name)
		}
		if l.service != s.Emitter.Service {
			t.Errorf("log %q is written by %s in a span of %s", l.body, l.service, s.Emitter.Service)
		}
	}
	if len(c.logs) == 0 || inSpan < len(c.logs)/2 {
		t.Errorf("%d log records, %d of them in a span", len(c.logs), inSpan)
	}
	t.Logf("%d traces, %d spans (%d server, %d client, %d internal, %d producer, %d consumer), %d with links, %d with events; %d traces failed; %d log records, %d in a span",
		len(traces), len(c.spans), kinds[engine.SpanServer], kinds[engine.SpanClient], kinds[engine.SpanInternal], kinds[engine.SpanProducer], kinds[engine.SpanConsumer],
		linked, withEvents, failed, len(c.logs), inSpan)
}

func fingerprint(c *capture) []string {
	out := make([]string, 0, len(c.spans)+len(c.logs))
	for i := range c.spans {
		s := &c.spans[i]
		var b strings.Builder
		b.Write(s.TraceID[:])
		b.Write(s.SpanID[:])
		b.Write(s.ParentID[:])
		b.WriteString(s.Name)
		b.WriteString(s.Attrs.Fingerprint())
		b.WriteString(time.Unix(0, s.Start).String())
		b.WriteString(time.Duration(s.Duration).String())
		b.WriteString(s.Status.String())
		for _, e := range s.Events {
			b.WriteString(e.Name + e.Attrs.Fingerprint())
		}
		out = append(out, b.String())
	}
	for _, l := range c.logs {
		out = append(out, "log "+time.Unix(0, l.time).String()+l.body+string(l.spanID[:]))
	}
	sort.Strings(out)
	return out
}

// The output depends on the seed and the time alone: not on the order the
// shards are run in (so not on the number of threads), and a run that starts
// later generates the same requests from there on.
func TestTracesAreReproducible(t *testing.T) {
	from, to := testEnd.Unix()-120, testEnd.Unix()
	a := fingerprint(run(testGenerator(t), from, to, nil))
	g := testGenerator(t)
	var reversed []int
	for i := g.Shards() - 1; i >= 0; i-- {
		reversed = append(reversed, i)
	}
	b := fingerprint(run(g, from, to, reversed))
	if len(a) == 0 {
		t.Fatal("nothing was generated")
	}
	if len(a) != len(b) {
		t.Fatalf("%d rows, then %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("row %d differs between two runs", i)
		}
	}

	// A later start: the traces that begin after it are the same ones.
	whole := run(testGenerator(t), from, to, nil)
	part := run(testGenerator(t), from+60, to, nil)
	began := func(c *capture, since int64) map[[16]byte]int {
		out := map[[16]byte]int{}
		for id, spans := range byTrace(c.spans) {
			for _, s := range spans {
				if !s.HasParent && s.Start >= since*1e9 {
					out[id] = len(spans)
				}
			}
		}
		return out
	}
	w, p := began(whole, from+60), began(part, from+60)
	if len(p) == 0 || len(w) != len(p) {
		t.Fatalf("%d traces begin in the last minute of the long run, %d in the short one", len(w), len(p))
	}
	for id, n := range p {
		if w[id] != n {
			t.Fatalf("trace %x has %d spans in the short run and %d in the long one", id, n, w[id])
		}
	}
}

// Drain writes what is over by its limit and nothing else.
func TestDrain(t *testing.T) {
	g := testGenerator(t)
	from, to := testEnd.Unix()-60, testEnd.Unix()
	limit := to * 1e9
	cut, all := &capture{}, &capture{}
	pending := 0
	for i := 0; i < g.Shards(); i++ {
		a, b := g.Shard(i), g.Shard(i)
		for ts := from; ts < to; ts++ {
			a.Step(ts, cut, cut)
			b.Step(ts, all, all)
		}
		pending += a.Pending()
		cut.limit = limit
		a.Drain(limit, cut, cut)
		b.Drain(math.MaxInt64, all, all)
		if a.Pending() != 0 || b.Pending() != 0 {
			t.Fatalf("shard %d still holds traces after Drain", i)
		}
	}
	if cut.late > 0 {
		t.Errorf("Drain wrote %d rows later than its limit", cut.late)
	}
	if len(all.spans) <= len(cut.spans) && pending > 0 {
		t.Errorf("%d traces were in flight, yet a full drain wrote no more spans (%d) than a cut one (%d)", pending, len(all.spans), len(cut.spans))
	}
	// What the cut run wrote is whole traces.
	full := byTrace(all.spans)
	for id, spans := range byTrace(cut.spans) {
		if len(spans) != len(full[id]) {
			t.Fatalf("trace %x was written in part: %d of %d spans", id, len(spans), len(full[id]))
		}
	}
}

// A unit switched off takes its calls out of the traces.
func TestPruning(t *testing.T) {
	from, to := testEnd.Unix()-120, testEnd.Unix()
	has := func(c *capture, key string) int {
		n := 0
		for i := range c.spans {
			if _, ok := c.spans[i].Attrs.Get(key); ok {
				n++
			}
		}
		return n
	}
	full := run(testGenerator(t), from, to, nil)
	for _, key := range []string{"db.system.name", "messaging.system.name", "gen_ai.operation.name", "rpc.system.name"} {
		if has(full, key) == 0 {
			t.Errorf("no span carries %s with everything on", key)
		}
	}
	for unit, key := range map[string]string{"db": "db.system.name", "messaging": "messaging.system.name", "gen_ai": "gen_ai.operation.name"} {
		c := run(testGenerator(t, unit), from, to, nil)
		if n := has(c, key); n != 0 {
			t.Errorf("%d spans carry %s with unit %s off", n, key, unit)
		}
		if len(c.spans) == 0 || len(c.spans) >= len(full.spans) {
			t.Errorf("with unit %s off there are %d spans, with it on %d", unit, len(c.spans), len(full.spans))
		}
		// What is left is still a set of trees.
		for id, spans := range byTrace(c.spans) {
			ids := map[[8]byte]bool{}
			for _, s := range spans {
				ids[s.SpanID] = true
			}
			for _, s := range spans {
				if s.HasParent && !ids[s.ParentID] {
					t.Fatalf("with unit %s off, span %q of trace %x has lost its parent", unit, s.Name, id)
				}
			}
		}
	}
}

// Requests arrive at about the configured rate.
func TestArrivalRate(t *testing.T) {
	g := testGenerator(t)
	const seconds = 900
	c := run(g, testEnd.Unix()-seconds, testEnd.Unix(), nil)
	rps := float64(len(byTrace(c.spans))) / seconds
	want := g.w.LoadCfg.RPS
	if rps < 0.4*want || rps > 2*want {
		t.Errorf("%.2f requests a second, configured %.2f", rps, want)
	}
	// The shards' own counts are of what they wrote: everything with writers,
	// traces alone without.
	var traces, spans, logs, dry uint64
	counted := &capture{}
	for i := 0; i < g.Shards(); i++ {
		a, b := g.Shard(i), g.Shard(i)
		for ts := testEnd.Unix() - 60; ts < testEnd.Unix(); ts++ {
			a.Step(ts, counted, counted)
			b.Step(ts, nil, nil)
		}
		a.Drain(math.MaxInt64, counted, counted)
		b.Drain(math.MaxInt64, nil, nil)
		tr, sp, lg := a.Counts()
		traces, spans, logs = traces+tr, spans+sp, logs+lg
		tr, sp, lg = b.Counts()
		dry += tr
		if sp != 0 || lg != 0 {
			t.Errorf("shard %d counts %d spans and %d log records it had no writer for", i, sp, lg)
		}
	}
	if int(traces) != len(byTrace(counted.spans)) || int(spans) != len(counted.spans) || int(logs) != len(counted.logs) {
		t.Errorf("the shards count %d traces, %d spans and %d log records; %d, %d and %d were written",
			traces, spans, logs, len(byTrace(counted.spans)), len(counted.spans), len(counted.logs))
	}
	if dry != traces || spans < 3*traces {
		t.Errorf("%d traces with writers and %d without; %d spans", traces, dry, spans)
	}
}
