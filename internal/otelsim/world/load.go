package world

import (
	"math"
	"time"

	"clickcannon/internal/otelsim/rnd"
)

// Sample is the state of one actor at one moment.
type Sample struct {
	// Activity is the load on the actor relative to its long-run mean (about
	// 1): it follows the daily and weekly traffic curve.
	Activity float64
	// Latency multiplies latencies; 1 outside incidents.
	Latency float64
	// Errors is the error ratio added by incidents; 0 outside incidents.
	Errors float64
	// Saturation pushes utilisation-style metrics up; 0 outside incidents.
	Saturation float64
}

// Actor is anything with its own load and its own incidents: a service, a
// pod, a node, an infrastructure instance or an external dependency. Actors
// form a tree; a child follows its parent and adds its own slow wobble.
type Actor struct {
	ID     string
	w      *World
	parent *Actor
	seed   uint64
	amp    float64
	inc    []*incident
	// follow, when set, are requests the actor answers for without doing
	// their work: it is as slow and as failing as they are.
	follow *followed
}

// followed is what an actor in front of the services follows: operations
// users call, and how long they take and how often they fail while nothing
// is wrong.
type followed struct {
	ops        []followedOp
	secs, errs float64 // weighted sums with no incident
	weight     float64
}

type followedOp struct {
	terms  []Term
	weight float64
}

// Following returns a child of a that stands between the users and the
// services: a web server, a load balancer, one route of either. Besides
// what happens to a, it feels what the requests users make of ops feel
// (of every operation users call, when none is given): while an incident on
// a database or a payment provider makes those requests slow or fail, it is
// slow and reports failures in the same measure, as the traces do.
func (w *World) Following(a *Actor, ops ...*Operation) *Actor {
	f := &followed{}
	add := func(op *Operation, weight float64) {
		terms := op.Terms()
		secs, errs := eval(terms, 0, true)
		f.ops = append(f.ops, followedOp{terms: terms, weight: weight})
		f.secs += weight * secs
		f.errs += weight * errs
		f.weight += weight
	}
	id := a.ID + "/front"
	if len(ops) == 0 {
		for _, s := range w.Services {
			for _, op := range s.Operations {
				if op.Weight > 0 && op.Kind == OpHTTP {
					add(op, op.Visits)
				}
			}
		}
	}
	for _, op := range ops {
		add(op, 1)
		id += "/" + op.Service.Name + "/" + op.Name
	}
	return &Actor{ID: id, w: w, parent: a, follow: f}
}

// sample is the state the followed requests are in at t, as a multiple of
// their usual duration and as the failures added to their usual ones.
func (f *followed) sample(w *World, t int64) Sample {
	out := Sample{Latency: 1}
	if f.weight <= 0 || !w.incidentAt(t) {
		return out
	}
	var secs, errs float64
	for i := range f.ops {
		s, e := Eval(f.ops[i].terms, t)
		secs += f.ops[i].weight * s
		errs += f.ops[i].weight * e
	}
	if f.secs > 0 && secs > f.secs {
		out.Latency = secs / f.secs
	}
	if e, usual := errs/f.weight, f.errs/f.weight; e > usual && usual < 1 {
		out.Errors = (e - usual) / (1 - usual)
	}
	return out
}

// incidentAt reports whether any incident is under way at t.
func (w *World) incidentAt(t int64) bool {
	for _, in := range w.incidents {
		if in.severity(t) > 0 {
			return true
		}
	}
	return false
}

// Sample returns the actor's state at t (Unix seconds). It is a pure function
// of t, safe to call from any goroutine.
func (a *Actor) Sample(t int64) Sample {
	var s Sample
	if a.parent != nil {
		s = a.parent.Sample(t)
	} else {
		s = Sample{Activity: a.w.Load(t), Latency: 1}
	}
	if a.amp > 0 {
		s.Activity *= 1 + a.amp*rnd.Smooth(a.seed, float64(t)/1500)
	}
	for _, in := range a.inc {
		sev := in.severity(t)
		if sev <= 0 {
			continue
		}
		if in.load > 0 {
			s.Activity *= 1 + (in.load-1)*sev
		}
		if in.lat > 1 {
			s.Latency *= 1 + (in.lat-1)*sev
		}
		if in.err > 0 {
			s.Errors = 1 - (1-s.Errors)*(1-in.err*sev)
		}
		if v := in.sat * sev; v > s.Saturation {
			s.Saturation = v
		}
	}
	if a.follow != nil {
		// What passes requests on fails one when it fails itself or when
		// what is behind it does, and is as slow as the slower of the two:
		// the time a request takes is spent behind it, not in it twice.
		f := a.follow.sample(a.w, t)
		s.Errors = 1 - (1-s.Errors)*(1-f.Errors)
		if f.Latency > s.Latency {
			s.Latency = f.Latency
		}
	}
	if s.Activity < 0.01 {
		s.Activity = 0.01
	}
	return s
}

// Join combines the state of a caller with that of the dependency it calls:
// the call is as slow and as error-prone as both together.
func Join(a, b Sample) Sample {
	out := a
	out.Latency = a.Latency * b.Latency
	out.Errors = 1 - (1-a.Errors)*(1-b.Errors)
	if b.Saturation > out.Saturation {
		out.Saturation = b.Saturation
	}
	return out
}

// incident is a resolved Incident.
type incident struct {
	name   string
	target string
	start  int64 // Unix seconds
	dur    int64
	every  int64
	ramp   float64
	lat    float64
	err    float64
	load   float64
	sat    float64
}

// severity is 0 outside the incident and rises smoothly to 1 inside it.
func (i *incident) severity(t int64) float64 {
	d := t - i.start
	if i.every > 0 {
		d = ((d % i.every) + i.every) % i.every
	} else if d < 0 {
		return 0
	}
	if d >= i.dur {
		return 0
	}
	x := float64(d)
	s := math.Min(1, math.Min((x+1)/i.ramp, (float64(i.dur)-x)/i.ramp))
	return s * s * (3 - 2*s)
}

func resolveIncident(in Incident, ref time.Time) (*incident, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}
	off, abs, _ := parseStart(in.Start)
	start := ref.Add(off)
	if !abs.IsZero() {
		start = abs
	}
	dur := int64(in.Duration / time.Second)
	if dur < 1 {
		dur = 1
	}
	ramp := math.Max(30, float64(dur)*0.12)
	if ramp > float64(dur)/2 {
		ramp = math.Max(1, float64(dur)/2)
	}
	return &incident{
		name:   in.Name,
		target: in.Target,
		start:  start.Unix(),
		dur:    dur,
		every:  int64(in.Every / time.Second),
		ramp:   ramp,
		lat:    in.Latency,
		err:    in.Errors,
		load:   in.Load,
		sat:    in.Saturation,
	}, nil
}

// Load is the user traffic at t (Unix seconds) relative to its long-run mean:
// a daily cycle, quieter weekends and slow random drift. It is never zero.
func (w *World) Load(t int64) float64 {
	c := &w.LoadCfg
	hour := float64(((t%86400)+86400)%86400) / 3600
	v := 1 + c.Diurnal*math.Cos(2*math.Pi*(hour-c.PeakHour)/24)
	if c.Weekly > 0 {
		v *= 1 - c.Weekly*weekend(t)
	}
	if c.Noise > 0 {
		x := float64(t)
		v *= 1 + c.Noise*(0.6*rnd.Smooth(w.seed^0x51, x/900)+0.4*rnd.Smooth(w.seed^0x52, x/7200))
	}
	if v < 0.02 {
		v = 0.02
	}
	return v
}

// weekend is 1 on Saturday and Sunday (UTC), 0 on weekdays, with a few hours
// of smooth transition either side.
func weekend(t int64) float64 {
	const week = 7 * 86400
	// 1970-01-05 was a Monday.
	h := float64((((t-4*86400)%week)+week)%week) / 3600
	return smoothstep(118, 122, h) * (1 - smoothstep(164, 168, h))
}

func smoothstep(lo, hi, x float64) float64 {
	if x <= lo {
		return 0
	}
	if x >= hi {
		return 1
	}
	s := (x - lo) / (hi - lo)
	return s * s * (3 - 2*s)
}
