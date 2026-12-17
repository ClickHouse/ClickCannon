package engine

import (
	"math"
	"sort"

	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/rnd"
)

// LogRecord is one log record or event.
type LogRecord struct {
	// Time is Unix nanoseconds.
	Time           int64
	Emitter        *plan.Emitter
	SeverityText   string
	SeverityNumber uint8
	EventName      string
	Body           string
	Attrs          kv.Set
	// TraceID and SpanID name the span the record was written in, when
	// HasSpan is set.
	TraceID    [16]byte
	SpanID     [8]byte
	HasSpan    bool
	TraceFlags uint8
}

// LogWriter receives log records. A record is only valid during the call.
type LogWriter interface {
	Log(r *LogRecord)
}

// LogStream is the running state of one planned log source.
type LogStream struct {
	src   *plan.LogSource
	rng   rnd.Rand
	body  []*Template
	sets  [][][]attrTemplate
	attrs []attrChoices
	// keep are the values a record keeps without writing them.
	keep []*Template
	// rows and picks are which row of each set and which choice of each
	// attribute the record being written has.
	rows  []int
	picks []int
	seq   uint64
	rec   LogRecord
	buf   []byte
	times []int64
	ctx   Context
}

type attrTemplate struct {
	key string
	t   *Template
}

type attrChoices struct {
	key     string
	choices []*Template
}

// NewLogStream prepares a log source.
func NewLogStream(src *plan.LogSource) *LogStream {
	ls := &LogStream{src: src, rng: rnd.New(src.Seed)}
	for _, b := range src.Body {
		ls.body = append(ls.body, Parse(b))
	}
	for _, set := range src.RowSets {
		rows := make([][]attrTemplate, len(set))
		for n, row := range set {
			rows[n] = make([]attrTemplate, len(row))
			for i, e := range row {
				rows[n][i] = attrTemplate{key: e.Key, t: ParseValue(e.Value)}
			}
		}
		ls.sets = append(ls.sets, rows)
	}
	for _, a := range src.Attrs {
		c := attrChoices{key: a.Key}
		for _, v := range a.Values {
			c.choices = append(c.choices, ParseValue(v))
		}
		if len(c.choices) > 0 {
			ls.attrs = append(ls.attrs, c)
		}
	}
	// And the values it keeps without writing them.
	for _, k := range src.Keep {
		ls.keep = append(ls.keep, Parse(k))
	}
	ls.rec.Emitter = src.Emitter
	ls.rec.SeverityText = src.SeverityText
	ls.rec.SeverityNumber = src.SeverityNumber
	ls.rec.EventName = src.EventName
	ls.ctx.Rand = &ls.rng
	return ls
}

// Step writes the records the source produces in [from, to), given in Unix
// seconds, in time order.
func (ls *LogStream) Step(from, to int64, w LogWriter) int {
	src := ls.src
	if src.Every > 0 {
		return ls.stepTimer(from, to, w)
	}
	a := src.Actor.Sample(from)
	r := src.Rate * loadFactor(a.Activity, src.Load)
	switch src.Role {
	case plan.RoleErrors:
		base := src.ErrBase
		if base <= 0 {
			base = 0.02
		}
		r *= 1 + a.Errors/base
	case plan.RoleSuccesses:
		r *= 1 - math.Min(a.Errors, 1)
	case plan.RoleSaturation:
		// As a counter of the same thing grows (see rate).
		r *= 1 + 4*a.Saturation
	case plan.RoleLatency:
		r *= a.Latency
	}
	if src.Surge > 0 {
		r += src.Surge * strength(a, src.Role) * loadFactor(a.Activity, src.SurgeLoad)
	}
	n := int(ls.rng.Poisson(r * float64(to-from)))
	if n <= 0 {
		return 0
	}
	ls.times = ls.times[:0]
	span := float64(to-from) * 1e9
	for i := 0; i < n; i++ {
		ls.times = append(ls.times, from*1e9+int64(ls.rng.Float64()*span))
	}
	if n > 1 {
		sort.Slice(ls.times, func(i, j int) bool { return ls.times[i] < ls.times[j] })
	}
	ls.ctx.Slow, ls.ctx.Busy = a.Latency, a.Activity
	for _, ts := range ls.times {
		ls.ctx.Reset()
		ls.write(ts, -1, w)
	}
	return n
}

// timerJitter is how far past its moment a timer may fire, at most: a
// timer is not exact, and a collection takes a moment to begin.
const timerJitter = int64(400e6)

// stepTimer is Step for a source on a timer: its records come once each
// period, at the source's moment in it, and say what the writer's state at
// that moment makes them say. What a tick writes depends on the tick alone,
// not on what the source wrote before it.
func (ls *LogStream) stepTimer(from, to int64, w LogWriter) int {
	src := ls.src
	period, lo, hi := src.Every*1e9, from*1e9, to*1e9
	jitter := timerJitter
	if period/4 < jitter {
		jitter = period / 4
	}
	n := 0
	for k := (lo - src.Phase - jitter) / period; k*period+src.Phase < hi; k++ {
		if k < 0 {
			continue
		}
		ls.rng = rnd.New(rnd.Mix(src.Seed, uint64(k)))
		ts := k*period + src.Phase + int64(ls.rng.Float64()*float64(jitter))
		if ts < lo || ts >= hi {
			continue
		}
		a := src.Actor.Sample(ts / 1e9)
		ls.ctx.Slow, ls.ctx.Busy = a.Latency, a.Activity
		if !src.EachRow || len(ls.sets) == 0 {
			ls.ctx.Reset()
			ls.write(ts, -1, w)
			n++
			continue
		}
		// One record for every row, a millisecond or two apart and all
		// within the second the first is in (so within the step, however
		// the time is cut into steps). They are one collection's: the
		// period had more or less than usual of all of them at once, so
		// their counts share their scatter.
		rows := int64(len(ls.sets[0]))
		gap := int64(1.5e6)
		if room := ((ts/1e9+1)*1e9 - 1 - ts) / rows; room < gap {
			gap = room
		}
		tide := ls.rng.Norm()
		for i := int64(0); i < rows; i++ {
			ls.ctx.Reset()
			ls.ctx.tide, ls.ctx.tided = tide, true
			ls.write(ts+i*gap, int(i), w)
			n++
		}
	}
	return n
}

// write makes the record of one moment and hands it to w. first is the row
// of the first set it has (with a body that goes by rows, the body's too),
// or -1 for one picked at random. The caller has reset the context.
func (ls *LogStream) write(ts int64, first int, w LogWriter) {
	src := ls.src
	ls.seq++
	ls.ctx.Time, ls.ctx.Seq = ts, ls.seq
	rec := &ls.rec
	rec.Time = ts
	rec.Attrs = rec.Attrs[:0]
	rec.Body = ""
	// What the record is made of is picked before any of it is written: a
	// value one part keeps under a name can then be used in any other,
	// whichever is written first, and is the value of the parts this
	// record has and not of another's.
	variant := -1
	ls.ctx.From = ls.ctx.From[:0]
	if len(ls.body) > 0 {
		if first >= 0 && src.BodyRows && first < len(ls.body) {
			variant = first
		} else {
			variant = ls.rng.Intn(len(ls.body))
		}
		ls.ctx.From = append(ls.ctx.From, ls.body[variant])
	}
	ls.rows = ls.rows[:0]
	for i, rows := range ls.sets {
		row := variant
		switch {
		case i == 0 && first >= 0 && first < len(rows):
			row = first
		case i > 0 || !src.BodyRows || variant < 0 || variant >= len(rows):
			row = ls.rng.Intn(len(rows))
		}
		ls.rows = append(ls.rows, row)
		for _, e := range rows[row] {
			ls.ctx.From = append(ls.ctx.From, e.t)
		}
	}
	ls.picks = ls.picks[:0]
	for i := range ls.attrs {
		c := &ls.attrs[i]
		pick := ls.rng.Intn(len(c.choices))
		ls.picks = append(ls.picks, pick)
		ls.ctx.From = append(ls.ctx.From, c.choices[pick])
	}
	ls.ctx.From = append(ls.ctx.From, ls.keep...)

	if variant >= 0 {
		rec.Body = ls.render(ls.body[variant])
	}
	for i, rows := range ls.sets {
	next:
		for _, e := range rows[ls.rows[i]] {
			v := ls.render(e.t)
			if i > 0 {
				// A later set may give an attribute an earlier one gave:
				// the record has it once, as the later one says.
				for k := range rec.Attrs {
					if rec.Attrs[k].Key == e.key {
						rec.Attrs[k].Value = v
						continue next
					}
				}
			}
			rec.Attrs = append(rec.Attrs, kv.KV{Key: e.key, Value: v})
		}
	}
	for i := range ls.attrs {
		c := &ls.attrs[i]
		rec.Attrs = append(rec.Attrs, kv.KV{Key: c.key, Value: ls.render(c.choices[ls.picks[i]])})
	}
	w.Log(rec)
}

func (ls *LogStream) render(t *Template) string {
	if t.Plain {
		return t.raw
	}
	ls.buf = t.Render(ls.buf[:0], &ls.ctx)
	return string(ls.buf)
}
