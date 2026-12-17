// Package engine turns a plan into telemetry: it walks time forward and, at
// each step, works out the value of every planned series and the log records
// every source writes.
//
// Everything here is deterministic. A stream's output depends only on the
// plan, the world's seed and the times it is stepped at, never on which
// goroutine runs it or how many there are.
package engine

import (
	"math"
	"strings"

	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// MetricWriter receives data points. Times are Unix nanoseconds; start is
// when the reporter began reporting the series.
type MetricWriter interface {
	Gauge(s *plan.Series, start, ts int64, v float64)
	// Sum writes a cumulative sum point; start is when accumulation began.
	Sum(s *plan.Series, start, ts int64, v float64)
	// Histogram writes a cumulative histogram point. h is only valid during
	// the call.
	Histogram(s *plan.Series, start, ts int64, h *Hist)
}

// Hist is the state of a cumulative explicit-bucket histogram.
type Hist struct {
	Count uint64
	Sum   float64
	Min   float64
	Max   float64
	// Buckets has one more entry than Bounds: bucket i counts the values in
	// (Bounds[i-1], Bounds[i]], the last everything above the last bound.
	Buckets []uint64
	Bounds  []float64
}

// MetricStream is the running state of one planned stream: the series one
// entity reports for one unit.
type MetricStream struct {
	st     *plan.Stream
	series []seriesState
	groups []*groupState
	// Next is the time of the stream's next report, Unix seconds.
	Next int64
	// start is when the stream's cumulative series began accumulating, and
	// nanos the sub-second part of its timestamps, both in nanoseconds.
	start int64
	nanos int64
}

type seriesState struct {
	s   *plan.Series
	rng rnd.Rand
	ar  float64 // slow random drift, for levels and ratios
	cum float64 // running total, for counters
	// events says that a whole-number counter counts things that happen
	// (requests, errors), which arrive at random, and not an amount that is
	// reported in whole units (seconds, bytes), which only gets rounded.
	events bool
	hist   *histState
	grp    *groupState
}

type histState struct {
	h     Hist
	probs []float64
	exp   []float64
}

// groupState is a total split between sibling series, worked out once per
// step and read by each member.
type groupState struct {
	g       *plan.ShareGroup
	t       int64
	rng     rnd.Rand
	ar      []float64
	amounts []float64
	integer bool
	rate    bool
}

// NewMetricStream prepares a stream to report from the first of its report
// times at or after from (Unix seconds). Report times are spread over the
// interval, so that streams do not all report on the same second, and are
// fixed in absolute time: a stream reports at the same instants whenever the
// run starts.
func NewMetricStream(st *plan.Stream, from int64) *MetricStream {
	ms := &MetricStream{st: st, series: make([]seriesState, len(st.Series))}
	phase := int64(rnd.Mix(st.Seed, 1) % uint64(st.Interval))
	ms.nanos = int64(rnd.Mix(st.Seed, 2) % 1e9)
	ms.Next = from - mod(from-phase, st.Interval)
	if ms.Next < from {
		ms.Next += st.Interval
	}
	ms.start = (ms.Next-st.Interval)*1e9 + ms.nanos

	groups := map[*plan.ShareGroup]*groupState{}
	for i, s := range st.Series {
		ss := &ms.series[i]
		ss.s = s
		ss.rng = rnd.New(s.Seed)
		ss.ar = ss.rng.Norm()
		ss.events = eventUnit(s.Metric.UnitStr)
		if s.Model.Kind == plan.Distribution {
			n := len(s.Model.Bounds)
			ss.hist = &histState{
				h:     Hist{Buckets: make([]uint64, n+1), Bounds: s.Model.Bounds, Min: math.Inf(1), Max: math.Inf(-1)},
				probs: make([]float64, n+1),
				exp:   make([]float64, n+1),
			}
		}
		if s.Group != nil {
			gs := groups[s.Group]
			if gs == nil {
				n := len(s.Group.Shares)
				gs = &groupState{g: s.Group, t: -1, rng: rnd.New(rnd.Mix(s.Seed, 77)), ar: make([]float64, n),
					amounts: make([]float64, n), integer: s.Metric.Int, rate: s.Model.Kind == plan.ShareRate}
				for k := range gs.ar {
					gs.ar[k] = gs.rng.Norm()
				}
				groups[s.Group] = gs
				ms.groups = append(ms.groups, gs)
			}
			ss.grp = gs
		}
	}
	return ms
}

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

// Series returns the number of series the stream reports.
func (ms *MetricStream) Series() int { return len(ms.series) }

// Step reports every series of the stream at ms.Next and moves Next on by
// the stream's interval.
func (ms *MetricStream) Step(w MetricWriter) {
	t := ms.Next
	ts := t*1e9 + ms.nanos
	dt := float64(ms.st.Interval)
	own := ms.st.Actor.Sample(t)
	other, otherSample := (*world.Actor)(nil), world.Sample{}

	for i := range ms.series {
		ss := &ms.series[i]
		s := ss.s
		// Every report draws from a stream of its own, made from the
		// series' seed and the time. What one report draws then cannot
		// change what the next one does, so two series that share a seed
		// (twins) stay in step however differently they use their numbers,
		// and a run that starts later draws what an earlier one drew.
		ss.rng = rnd.New(rnd.Mix(s.Seed, uint64(t)))
		a := own
		if s.Actor != ms.st.Actor && s.Actor != nil {
			// The series follows the stream's traffic but another actor's
			// trouble: a client-side view of a struggling database.
			if s.Actor != other {
				other, otherSample = s.Actor, s.Actor.Sample(t)
			}
			a = world.Join(own, otherSample)
		}
		start := ms.start
		var v float64
		switch s.Model.Kind {
		case plan.Constant:
			v = s.Model.Base * growth(&s.Model, t)
		case plan.Level:
			v = ss.level(t, a)
		case plan.Ratio:
			v = ss.ratio(a)
		case plan.Rate:
			v = ss.rate(t, dt, a)
		case plan.Uptime:
			v = math.Max(0, float64(t-s.Start)) * s.Model.Scale
			start = s.Start * 1e9
		case plan.Timestamp:
			v = ss.timestamp(t)
		case plan.Age:
			v = ss.age(t, ms.st.Actor)
		case plan.State:
			if s.Model.On {
				v = 1
			}
		case plan.Share:
			ss.grp.update(t, dt, a)
			v = ss.grp.amounts[s.Index]
		case plan.ShareRate:
			ss.grp.update(t, dt, a)
			ss.cum += ss.grp.amounts[s.Index]
			v = ss.cum
			if s.Metric.Int {
				v = math.Floor(v)
			}
		case plan.Distribution:
			ss.observe(t, dt, a)
			if ss.hist.h.Count > 0 && s.Metric.Kind == plan.Histogram {
				w.Histogram(s, start, ts, &ss.hist.h)
			}
			if s.Metric.Kind == plan.Histogram {
				continue
			}
			// A distribution behind a metric that is not a histogram reports
			// its running total.
			v = ss.hist.h.Sum
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			v = 0
		}
		if s.Metric.Int {
			// An integer instrument reports whole numbers whatever its model
			// worked out: OTLP carries them as integers, and both sinks have
			// to store the same value.
			v = math.Round(v)
		}
		switch s.Metric.Kind {
		case plan.Gauge:
			w.Gauge(s, start, ts, v)
		case plan.Sum:
			w.Sum(s, start, ts, v)
		case plan.Histogram:
			// A histogram metric with a scalar model has nothing to show.
		}
	}
	ms.Next += ms.st.Interval
}

func loadFactor(activity, load float64) float64 {
	switch load {
	case 0:
		return 1
	case 1:
		return activity
	}
	return math.Pow(activity, load)
}

// strength is how far an incident has pushed an actor in the way a role
// responds to, from 0 (no incident) to 1: its saturation, its added error
// ratio, or for latency the share of the time that the slow-down wastes (a
// five-fold slow-down is 0.8).
func strength(a world.Sample, role plan.Role) float64 {
	v := 0.0
	switch role {
	case plan.RoleErrors:
		v = a.Errors
	case plan.RoleSaturation:
		v = a.Saturation
	case plan.RoleLatency:
		if a.Latency > 1 {
			v = 1 - 1/a.Latency
		}
	}
	return math.Min(math.Max(v, 0), 1)
}

// full is how much of something is in use when it is saturated: all but
// about 3%. The little that is left moves with the value's own noise (off is
// how far that has the value from its rest, as a fraction), and more than
// the value does at rest, so that a saturated utilisation is not a ruled
// line; it moves less and less the further off the noise is, and never
// stops: between about 1% and 10% is left.
func full(off float64) float64 {
	return 1 - 0.03*math.Exp(1.2*math.Tanh(-2.5*off))
}

func errBase(m *plan.Model) float64 {
	if m.ErrBase > 0 {
		return m.ErrBase
	}
	return 0.02
}

// drift advances the series' slow random drift and returns the factor it
// applies: around 1, never below a tenth.
func (ss *seriesState) drift(noise float64) float64 {
	if noise <= 0 {
		return 1
	}
	ss.ar = 0.8*ss.ar + 0.6*ss.rng.Norm()
	return math.Max(0.1, 1+noise*ss.ar)
}

// wander advances the series' slow random drift and returns it: a number
// that wanders either side of zero and is about one in size.
func (ss *seriesState) wander() float64 {
	ss.ar = 0.8*ss.ar + 0.6*ss.rng.Norm()
	return ss.ar
}

func clamp(v float64, m *plan.Model) float64 {
	if v < m.Min {
		v = m.Min
	}
	if m.Max > 0 && v > m.Max {
		v = m.Max
	}
	return v
}

// growth is the factor a model's slow growth has reached at t.
func growth(m *plan.Model, t int64) float64 {
	if m.Growth == 0 {
		return 1
	}
	return math.Max(0, 1+m.Growth*float64(t-m.GrowthFrom)/86400)
}

// levelOf is what a level reads at t, before it is made a whole number. m is
// the series' own model, or that of the gauge it adds up; events says the
// level counts things and does not measure an amount.
func (ss *seriesState) levelOf(m *plan.Model, events bool, t int64, a world.Sample) (v float64, little bool) {
	s := ss.s
	v = m.Base*loadFactor(a.Activity, m.Load)*growth(m, t) + m.Plus
	// plus is the part of the value that comes whatever the calls do.
	plus := m.Plus
	little = m == &s.Model && len(s.Terms) > 0
	if little {
		// Little's law: how many are in progress is how often they start
		// times how long each takes.
		sec, _ := world.Eval(s.Terms, t)
		v, plus = s.TermsRate*a.Activity*sec, 0
	}
	if !m.Falls {
		// Something an incident takes away (a negative surge) is not also
		// multiplied up by it.
		switch m.Role {
		case plan.RoleLatency:
			v *= a.Latency
		case plan.RoleErrors:
			v *= 1 + a.Errors/errBase(m)
		case plan.RoleSuccesses:
			// What is for each call that does not fail; what comes
			// whatever the calls do (Plus) is not theirs to fail.
			v -= (v - plus) * math.Min(a.Errors, 1)
		case plan.RoleSaturation:
			// Queues build slowly at first and quickly once something is
			// stuck.
			v *= 1 + 40*a.Saturation*a.Saturation
		}
	}
	d := ss.drift(m.Noise)
	v *= d
	if m.Jitter > 0 {
		v += m.Jitter * ss.wander()
	}
	if m.Surge > 0 {
		// What an incident adds moves as the level itself does: a queue
		// that has built up is no steadier than one that has not. And what
		// it adds for each call follows the calls there are, as a counter
		// of the same thing does.
		v += m.Surge * strength(a, m.Role) * d * loadFactor(a.Activity, m.SurgeLoad)
	} else if m.Surge < 0 {
		v += m.Surge * strength(a, m.Role)
	}
	if m.Max > 0 && v > m.Max {
		v = m.Max
		if !events && m.Noise > 0 {
			// An amount that has reached its limit (memory, power) reads a
			// shade under it and not on a ruled line, by up to its own
			// noise or 2%. A count of things that has (the connections of
			// a full pool) is exactly the limit. The shade comes from the
			// seed and the time, so that twins have the same.
			v *= 1 - math.Min(m.Noise, 0.02)*rnd.Unit(rnd.Mix(rnd.Mix(s.Seed, uint64(t)), 3))
		}
	}
	if v < m.Min {
		v = m.Min
	}
	return v, little
}

func (ss *seriesState) level(t int64, a world.Sample) float64 {
	s := ss.s
	m := &s.Model
	v, little := ss.levelOf(m, ss.events, t, a)
	if !s.Metric.Int {
		return v
	}
	if little && v < 50 {
		// Occupancy is a count of independent requests in flight.
		return clampInt(float64(ss.rng.Poisson(v)), m)
	}
	// Round at random in proportion to the fraction, so that a small level
	// is sometimes one and not always zero. A large one is rounded to the
	// nearest whole number instead: the mean is the same to within half a
	// percent, and a level that holds still (a peak, a limit that grows)
	// does not flicker between two neighbouring values. The random number
	// comes from the series' seed and the time, not from its stream: a whole
	// and a fractional metric that share a stream (twins) then draw the same
	// numbers and move together.
	f := math.Floor(v)
	if v >= 100 {
		f = math.Round(v)
	} else if rnd.Unit(rnd.Mix(s.Seed, uint64(t))) < v-f {
		f++
	}
	return clampInt(f, m)
}

// clampInt is clamp for a whole number: the limits it is held to are the
// whole numbers inside the model's range, so that the result stays whole.
func clampInt(v float64, m *plan.Model) float64 {
	if lo := math.Ceil(m.Min); v < lo {
		v = lo
	}
	if hi := math.Floor(m.Max); m.Max > 0 && v > hi {
		v = hi
	}
	return v
}

// ratioOf is what a ratio reads, before it is made a whole number. m is the
// series' own model, or that of the gauge it adds up.
func (ss *seriesState) ratioOf(m *plan.Model, a world.Sample) float64 {
	max := m.Max
	if max <= 0 {
		max = 1
	}
	d := ss.drift(m.Noise)
	u := m.Base / max * loadFactor(a.Activity, m.Load) * d
	if !m.Falls {
		switch m.Role {
		case plan.RoleSaturation:
			u += (full(d-1) - u) * a.Saturation
		case plan.RoleErrors:
			u *= 1 + a.Errors/errBase(m)
		}
	}
	if m.Surge != 0 {
		u += m.Surge / max * strength(a, m.Role)
	}
	lo := m.Min / max
	if u < lo {
		u = lo
	}
	// Little is ever full to the brim: a ratio stops just short of the end
	// of its range, unless its own base is nearer the end than that.
	top := 0.995
	if m.Base/max > top {
		top = 1
	}
	if u > top {
		u = top
	}
	return u * max
}

func (ss *seriesState) ratio(a world.Sample) float64 {
	v := ss.ratioOf(&ss.s.Model, a)
	if ss.s.Metric.Int {
		v = math.Round(v)
	}
	return v
}

// reading is what the gauge a counter adds up reads at t. The counter has
// the gauge's seed and reports when the gauge does, so it draws the numbers
// the gauge draws.
func (ss *seriesState) reading(of *plan.Series, t int64, a world.Sample) float64 {
	m := &of.Model
	switch m.Kind {
	case plan.Constant:
		return m.Base * growth(m, t)
	case plan.Level:
		v, _ := ss.levelOf(m, eventUnit(of.Metric.UnitStr), t, a)
		return v
	case plan.Ratio:
		return ss.ratioOf(m, a)
	}
	return 0
}

// rate advances a counter by one interval and returns its running total.
func (ss *seriesState) rate(t int64, dt float64, a world.Sample) float64 {
	s := ss.s
	m := &s.Model
	if s.Of != nil {
		// What a gauge reads, added up: so much a second for each unit of
		// it. The rate of the counter is then the gauge, in an incident as
		// at rest.
		each := m.Each
		if each == 0 {
			each = 1
		}
		ss.cum += math.Max(0, ss.reading(s.Of, t, a)) * each * dt
		if s.Metric.Int {
			return math.Floor(ss.cum)
		}
		return ss.cum
	}
	r := m.Base*loadFactor(a.Activity, m.Load) + m.Plus
	// larger is how many times as much each event adds in an incident, and
	// added what the incident's surge adds to the rate.
	larger, added := 1.0, 0.0
	if len(s.Terms) > 0 {
		_, failing := world.Eval(s.Terms, t)
		if m.ErrSide {
			r *= failing
		} else {
			r *= 1 - failing
		}
	} else {
		switch m.Role {
		case plan.RoleErrors:
			r *= 1 + a.Errors/errBase(m)
		case plan.RoleSuccesses:
			// So many for each call that does not fail; what comes
			// whatever the calls do (Plus) is not theirs to fail.
			r -= (r - m.Plus) * math.Min(a.Errors, 1)
		case plan.RoleLatency:
			switch {
			case m.EachRole:
				larger = a.Latency
			case !m.Counts:
				r *= a.Latency
			}
		case plan.RoleSaturation:
			switch {
			case m.EachRole && m.Counts:
				// As a distribution's observations lengthen.
				larger = 1 + 2*a.Saturation
			case m.EachRole:
				larger = 1 + 4*a.Saturation
			case !m.Counts:
				r *= 1 + 4*a.Saturation
			}
		}
		if m.Surge > 0 {
			added = m.Surge * strength(a, m.Role) * loadFactor(a.Activity, m.SurgeLoad)
			r += added
		}
	}
	// A rate with a ceiling: a container cannot use more CPU time a second
	// than its quota. The ceiling holds for what is counted, whatever the
	// noise and the scatter of arrivals make of the rate; and something
	// that is at its ceiling reads a shade under it and not on a ruled
	// line, by up to its own noise or 2%. (The shade comes from the seed
	// and the time, not from the series' stream, which twins share.)
	most := math.Inf(1)
	if m.Max > 0 {
		most = m.Max * dt * (1 - math.Min(m.Noise, 0.02)*rnd.Unit(rnd.Mix(s.Seed, uint64(t))))
	}
	if m.Each > 0 {
		// An amount that comes with events: whole events arrive, as they
		// do for the counter of the events themselves (which draws the
		// same number when it shares this series' seed and rate), and each
		// adds so much.
		n := math.Min(ss.increment(r*dt, m.Noise, true), most)
		amount := n * m.Each
		if larger != 1 && r > 0 {
			// The usual events each add so many times as much. What the
			// surge adds is the incident's already, and comes as written.
			amount *= (larger*(r-added) + added) / r
		}
		if m.Sigma > 0 && n > 0 {
			// The events are not all of one size: Sigma is how much one
			// differs from the next, as a proportion of Each, and the sum
			// of n of them differs by the square root of n less.
			//
			// The sum is skewed as the sizes are (log-normal, with the
			// same mean): it is never nothing, however much they differ.
			v := math.Log(1 + m.Sigma*m.Sigma/n)
			amount *= math.Exp(math.Sqrt(v)*ss.rng.Norm() - v/2)
		}
		ss.cum += amount
		if s.Metric.Int {
			return math.Floor(ss.cum)
		}
		return ss.cum
	}
	if s.Metric.Int && !ss.events {
		// An amount reported in whole units: the fraction is carried, not
		// drawn.
		ss.cum += math.Min(ss.increment(r*dt, m.Noise, false), most)
		return math.Floor(ss.cum)
	}
	ss.cum += math.Min(ss.increment(r*dt, m.Noise, s.Metric.Int), most)
	if s.Metric.Int {
		// Whole events, but for what a ceiling cut short.
		return math.Floor(ss.cum)
	}
	return ss.cum
}

// eventUnit reports whether a unit of measure counts things ({request}, 1)
// and does not measure an amount (s, By).
func eventUnit(unit string) bool {
	return unit == "" || unit == "1" || strings.HasPrefix(unit, "{")
}

// increment is how much a counter grows in one interval, given its expected
// growth.
func (ss *seriesState) increment(mean, noise float64, integer bool) float64 {
	if mean <= 0 {
		return 0
	}
	if noise > 0 {
		mean *= math.Max(0, 1+noise*ss.rng.Norm())
	}
	if !integer {
		return mean
	}
	if mean < 200 {
		return float64(ss.rng.Poisson(mean))
	}
	return math.Max(0, math.Round(mean+math.Sqrt(mean)*ss.rng.Norm()))
}

func (ss *seriesState) timestamp(t int64) float64 {
	s := ss.s
	m := &s.Model
	if m.Period <= 0 {
		return float64(s.Start) * m.Scale
	}
	return float64(ss.lastOccurrence(t)) * m.Scale
}

// age is the time since the most recent occurrence: a sawtooth that climbs
// to Period and falls back to zero. With a Base it is what has piled up
// since, at so many a second: the changes since the last save.
func (ss *seriesState) age(t int64, actor *world.Actor) float64 {
	m := &ss.s.Model
	last := ss.lastOccurrence(t)
	if m.Base <= 0 {
		return clamp(float64(t-last)*m.Scale, m)
	}
	if actor == nil || m.Load == 0 && m.Role == plan.RoleNone {
		return clamp(float64(t-last)*m.Base, m)
	}
	// What piles up as fast as the instance is busy, or faster in an
	// incident, is added up from when it last happened, stretch by stretch,
	// at the pace of each stretch's beginning: it never shrinks before it
	// happens again, however the load falls meanwhile. The stretches are
	// counted from the occurrence, so a run that starts later adds up the
	// same.
	p := int64(m.Period)
	if p < 1 {
		p = 1
	}
	step := (p + 47) / 48
	sum := 0.0
	for g := last; g < t; g += step {
		a := actor.Sample(g)
		pace := loadFactor(a.Activity, m.Load)
		switch m.Role {
		case plan.RoleLatency:
			pace *= a.Latency
		case plan.RoleErrors:
			pace *= 1 + a.Errors/errBase(m)
		case plan.RoleSaturation:
			pace *= 1 + 4*a.Saturation
		}
		sum += float64(min(step, t-g)) * pace
	}
	return clamp(sum*m.Base, m)
}

// lastOccurrence is when something that happens every Period seconds last
// happened before t: at an offset of the series' own, and not before the
// entity started.
func (ss *seriesState) lastOccurrence(t int64) int64 {
	s := ss.s
	p := int64(s.Model.Period)
	if p < 1 {
		p = 1
	}
	off := int64(s.Seed % uint64(p))
	last := t - mod(t-off, p)
	if last < s.Start {
		last = s.Start
	}
	return last
}

// update works out the group's amounts for the step at t: each member's part
// of the total, or (for a rate) how much each member's counter grows.
func (gs *groupState) update(t int64, dt float64, a world.Sample) {
	if gs.t == t {
		return
	}
	gs.t = t
	g := gs.g
	lf := loadFactor(a.Activity, g.Load)
	sum, busy := 0.0, 0.0
	for i, share := range g.Shares {
		if i == g.Slack {
			continue
		}
		v := share
		if g.Busy[i] {
			v *= lf
		}
		if g.Noise > 0 {
			gs.ar[i] = 0.8*gs.ar[i] + 0.6*gs.rng.Norm()
			v *= math.Max(0.2, 1+g.Noise*gs.ar[i])
		}
		gs.amounts[i] = v
		sum += v
		if g.Busy[i] {
			busy += v
		}
	}
	// How much can be in use: all but a little, which moves with the first
	// member's noise as a saturated ratio's does.
	limit := 0.97
	if g.Noise > 0 && len(gs.ar) > 0 {
		first := 0
		if g.Slack == 0 && len(gs.ar) > 1 {
			first = 1
		}
		limit = full(g.Noise * gs.ar[first])
	}
	if g.Slack >= 0 && !g.Steady && a.Saturation > 0 && busy > 0 && sum < limit {
		// Saturation fills the group as it fills a ratio: what is in use
		// moves towards the limit, and the busy members take the increase.
		// A utilisation metric of the same thing then agrees with the
		// split.
		grown := busy + (limit-sum)*math.Min(a.Saturation, 1)
		for i := range g.Shares {
			if i != g.Slack && g.Busy[i] {
				gs.amounts[i] *= grown / busy
			}
		}
		sum += grown - busy
	}
	scale := 1.0
	switch {
	case g.Slack >= 0 && sum > limit:
		scale, sum = limit/sum, limit
	case g.Slack < 0 && sum > 0:
		scale, sum = 1/sum, 1
	}
	total := g.Total
	if gs.rate {
		total *= dt
	} else if gs.integer {
		total = math.Round(total)
	}
	used := 0.0
	for i := range g.Shares {
		if i == g.Slack {
			continue
		}
		v := gs.amounts[i] * scale * total
		if gs.integer && !gs.rate {
			v = math.Round(v)
		}
		gs.amounts[i] = v
		used += v
	}
	if g.Slack >= 0 {
		gs.amounts[g.Slack] = math.Max(0, total-used)
	}
}

// observe adds one interval's observations to a histogram.
func (ss *seriesState) observe(t int64, dt float64, a world.Sample) {
	s := ss.s
	m := &s.Model
	r := m.Base*loadFactor(a.Activity, m.Load) + m.Plus
	median := m.Median
	if len(s.Terms) > 0 {
		sec, failing := world.Eval(s.Terms, t)
		if median == 0 {
			median = sec * m.Scale
		}
		if m.ErrSide {
			r *= failing
		} else {
			r *= 1 - failing
		}
	} else {
		switch m.Role {
		case plan.RoleLatency:
			median *= a.Latency
		case plan.RoleErrors:
			r *= 1 + a.Errors/errBase(m)
		case plan.RoleSuccesses:
			r -= (r - m.Plus) * math.Min(a.Errors, 1)
		case plan.RoleSaturation:
			median *= 1 + 2*a.Saturation
		}
		if m.Surge > 0 {
			r += m.Surge * strength(a, m.Role) * loadFactor(a.Activity, m.SurgeLoad)
		}
	}
	if r <= 0 || median <= 0 {
		return
	}
	// How many: drawn as a counter of events draws its growth, so that a
	// counter with this series' seed and rate (a twin) counts exactly what
	// is observed here.
	n := int64(ss.increment(r*dt, m.Noise, true))
	if n <= 0 {
		return
	}
	hs := ss.hist
	h := &hs.h
	integer := s.Metric.Int
	sigma := m.Sigma
	if sigma <= 0 {
		sigma = 0.5
	}

	if n <= 24 {
		// Few enough to draw one by one.
		for i := int64(0); i < n; i++ {
			v := ss.rng.LogNorm(median, sigma)
			if integer {
				v = math.Round(v)
			}
			k := bucketOf(h.Bounds, v)
			h.Buckets[k]++
			h.Count++
			h.Sum += v
			if v < h.Min {
				h.Min = v
			}
			if v > h.Max {
				h.Max = v
			}
		}
		return
	}

	// Many: spread them over the buckets by the distribution's shape, with
	// the sampling noise a real histogram would show.
	mu := math.Log(median)
	prev := 0.0
	for i, b := range h.Bounds {
		c := 0.0
		if b > 0 {
			c = normCDF((math.Log(b) - mu) / sigma)
		}
		hs.probs[i] = c - prev
		prev = c
	}
	hs.probs[len(h.Bounds)] = 1 - prev
	mode := 0
	for i, p := range hs.probs {
		if p > hs.probs[mode] {
			mode = i
		}
	}
	// Bucket by bucket, each takes its share of the observations not yet
	// placed, with the scatter of that many draws. The fullest bucket takes
	// what is left, so that the buckets add up to the count exactly and a
	// stray observation never lands in the overflow bucket, where it would
	// look like an outlier.
	left, mass := float64(n), 1.0
	for i, p := range hs.probs {
		if i == mode {
			continue
		}
		c := 0.0
		if p > 0 && left > 0 {
			q := p / mass
			if q >= 1 {
				c = left
			} else {
				e := left * q
				c = math.Min(left, math.Max(0, math.Round(e+math.Sqrt(e*(1-q))*ss.rng.Norm())))
			}
		}
		hs.exp[i] = c
		left -= c
		mass -= p
	}
	hs.exp[mode] = left
	lowest, highest := -1, -1
	var added uint64
	for i, c := range hs.exp {
		if c > 0 {
			h.Buckets[i] += uint64(c)
			added += uint64(c)
			if lowest < 0 {
				lowest = i
			}
			highest = i
		}
	}
	if added == 0 {
		return
	}
	h.Count += added
	mean := median * math.Exp(sigma*sigma/2)
	rel := math.Sqrt(math.Exp(sigma*sigma)-1) / math.Sqrt(float64(added))
	sum := float64(added) * mean * math.Max(0.2, 1+rel*ss.rng.Norm())
	// The extremes of that many draws, kept inside the buckets that hold them.
	z := math.Sqrt(2*math.Log(float64(added))) * (1 + 0.04*ss.rng.Norm())
	lo, hi := median*math.Exp(-sigma*z), median*math.Exp(sigma*z)
	lo, hi = within(h.Bounds, lowest, lo), within(h.Bounds, highest, hi)
	if integer {
		sum, lo, hi = math.Round(sum), math.Round(lo), math.Round(hi)
		lo, hi = within(h.Bounds, lowest, lo), within(h.Bounds, highest, hi)
	}
	h.Sum += sum
	if lo < h.Min {
		h.Min = lo
	}
	if hi > h.Max {
		h.Max = hi
	}
}

// bucketOf returns the index of the bucket v falls in.
func bucketOf(bounds []float64, v float64) int {
	lo, hi := 0, len(bounds)
	for lo < hi {
		mid := (lo + hi) / 2
		if v <= bounds[mid] {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// within moves v inside bucket i if it is outside it.
func within(bounds []float64, i int, v float64) float64 {
	if i < 0 {
		return v
	}
	if i < len(bounds) && v > bounds[i] {
		v = bounds[i]
	}
	if i > 0 && v <= bounds[i-1] {
		lower := bounds[i-1]
		if i < len(bounds) {
			v = lower + (bounds[i]-lower)*0.5
		} else {
			v = lower * 1.2
			if v <= lower {
				v = lower + 1
			}
		}
	}
	return v
}

func normCDF(x float64) float64 { return 0.5 * math.Erfc(-x/math.Sqrt2) }
