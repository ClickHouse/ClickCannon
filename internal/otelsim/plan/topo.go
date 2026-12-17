package plan

import (
	"clickcannon/internal/otelsim/world"
	"math"
)

// topoFacts is what the simulated services do with one infrastructure
// instance, read from the topology: which databases and tables they query,
// which topics they publish to, who consumes them. Overlays use it so that a
// database's own telemetry names the things the traces name.
type topoFacts struct {
	namespaces   []topoFact
	collections  []topoFact
	operations   []topoFact
	destinations []topoFact
	groups       []topoFact
	clients      []topoFact
	statements   []topoStmt
	requests     []topoReq
	// calls is how often the services call the unit, per user request, and
	// failed how many of those calls fail while nothing is wrong.
	calls, failed float64
}

// topoFact is one name the topology uses and how often, in calls per user
// request.
type topoFact struct {
	name   string
	ns     string // collections: the namespace they are in
	dest   string // groups: the destination they read
	visits float64
}

// topoStmt is one database statement the services run.
type topoStmt struct {
	text, ns, coll, op, client string
	visits                     float64
	// rows and secs are the rows the statement returns or changes and the
	// time it takes, per user request: its visits times what one call does.
	rows, secs float64
	// addrs are the addresses the client's instances call from.
	addrs []string
}

// topoReq is one kind of request users make: an HTTP operation that takes a
// share of the traffic. It is what a web server or load balancer in front of
// the services would see.
type topoReq struct {
	method, route string
	visits        float64
	op            *world.Operation
}

// leastFailures stands for the failure ratio of something that never fails
// while all is well: small enough to write nothing, and something for an
// incident's failures to be measured against.
const leastFailures = 1e-6

// usualFailures is the share of a route's requests that fail while nothing
// is wrong, as its operation's steps make it in the traces.
func (r *topoReq) usualFailures() float64 {
	if r.op == nil {
		return leastFailures
	}
	_, e := r.op.Usual()
	return math.Min(math.Max(e, leastFailures), 0.5)
}

// usualFailures is the share of what the instance is asked to do that fails
// while nothing is wrong: of the calls the services make of it, as their
// steps have it in the traces. For something the services do not call it is
// what the unit's overlay says (usual_failures); without that, the share of
// the requests users make that fails (a web server in front of the services
// sees those), or a nominal three in a thousand when the topology has none.
func (p *planner) usualFailures(ic *instCtx) float64 {
	f := p.facts(ic)
	if f.calls > 0 {
		return math.Min(math.Max(f.failed/f.calls, leastFailures), 0.5)
	}
	if ic.ov != nil && ic.ov.UsualFailures != nil {
		return math.Min(math.Max(*ic.ov.UsualFailures, leastFailures), 0.5)
	}
	visits, failed := 0.0, 0.0
	for i := range f.requests {
		visits += f.requests[i].visits
		failed += f.requests[i].visits * f.requests[i].usualFailures()
	}
	if visits <= 0 {
		return 0.003
	}
	return math.Min(math.Max(failed/visits, leastFailures), 0.5)
}

// failScale is what per: failures and per: successes make of a number that
// is for each call: the share of the calls that fail (or do not) while
// nothing is wrong, the role that follows an incident's failures, and for
// failures the error base that makes the result the calls times the failure
// ratio of the moment. With a usual ratio u and an added ratio a, the ratio
// of the moment is u + a(1-u); the role multiplies by 1 + a/base, so the
// base is u/(1-u).
func failScale(per string, usual float64) (share float64, role Role, errBase float64) {
	switch per {
	case "failures":
		return usual, RoleErrors, usual / (1 - usual)
	case "successes":
		return 1 - usual, RoleSuccesses, 0
	}
	return 1, RoleNone, 0
}

func addFact(list []topoFact, f topoFact) []topoFact {
	if f.name == "" {
		return list
	}
	for i := range list {
		if list[i].name == f.name && list[i].ns == f.ns && list[i].dest == f.dest {
			list[i].visits += f.visits
			return list
		}
	}
	return append(list, f)
}

// facts gathers what the topology says about an emitter's instance: what the
// services do with its unit, since the instances of a unit are one cluster.
// It is empty for emitters that are not an infrastructure instance.
func (p *planner) facts(ic *instCtx) *topoFacts {
	if ic.topo != nil {
		return ic.topo
	}
	f := &topoFacts{}
	ic.topo = f
	if ic.inst == nil {
		return f
	}
	var walk func(svc *world.Service, steps []*world.Step)
	walk = func(svc *world.Service, steps []*world.Step) {
		for _, st := range steps {
			if st.Inst != nil && st.Inst.Unit == ic.inst.Unit {
				switch st.Kind {
				case world.StepDB:
					db := st.DB
					f.calls += st.Visits
					f.failed += st.Visits * db.Errors
					f.namespaces = addFact(f.namespaces, topoFact{name: db.Namespace, visits: st.Visits})
					f.collections = addFact(f.collections, topoFact{name: db.Collection, ns: db.Namespace, visits: st.Visits})
					f.operations = addFact(f.operations, topoFact{name: db.Operation, visits: st.Visits})
					f.clients = addFact(f.clients, topoFact{name: svc.Name, visits: st.Visits})
					if db.Statement != "" {
						found := false
						for i := range f.statements {
							if s := &f.statements[i]; s.text == db.Statement && s.ns == db.Namespace && s.client == svc.Name {
								s.visits += st.Visits
								s.rows += st.Visits * float64(db.Rows)
								s.secs += st.Visits * db.Latency.Seconds()
								found = true
								break
							}
						}
						if !found {
							stmt := topoStmt{text: db.Statement, ns: db.Namespace,
								coll: db.Collection, op: db.Operation, client: svc.Name, visits: st.Visits,
								rows: st.Visits * float64(db.Rows), secs: st.Visits * db.Latency.Seconds()}
							for _, pod := range svc.Pods {
								stmt.addrs = append(stmt.addrs, pod.IP)
							}
							f.statements = append(f.statements, stmt)
						}
					}
				case world.StepPublish:
					f.calls += st.Visits
					f.failed += st.Visits * st.Publish.Errors
					f.destinations = addFact(f.destinations, topoFact{name: st.Publish.Destination, visits: st.Visits})
					f.clients = addFact(f.clients, topoFact{name: svc.Name, visits: st.Visits})
				}
			}
			walk(svc, st.Steps)
		}
	}
	for _, svc := range p.w.Services {
		for _, op := range svc.Operations {
			if op.Weight > 0 && op.Kind == world.OpHTTP && op.Route != "" {
				f.requests = append(f.requests, topoReq{method: op.Method, route: op.Route, visits: op.Visits, op: op})
			}
			walk(svc, op.Steps)
			if c := op.Consume; c != nil && world.SystemUnit(c.System) == ic.inst.Unit {
				f.destinations = addFact(f.destinations, topoFact{name: c.Destination})
				f.groups = addFact(f.groups, topoFact{name: c.Group, dest: c.Destination, visits: op.Visits})
				f.clients = addFact(f.clients, topoFact{name: svc.Name, visits: op.Visits})
			}
		}
	}
	return f
}

// val is one value of an attribute, with what is known about where it came
// from.
type val struct {
	s string
	// visits is how often the simulated services use it, in calls per user
	// request; zero when that is not known.
	visits float64
	// ns and dest are the namespace or destination the value stands for or
	// belongs to, which entities nested under it inherit.
	ns, dest string
}

// values resolves where an attribute's values come from, for an emitter and
// (when the attribute belongs to a nested entity) the namespace or
// destination its parent stands for.
func (p *planner) values(ic *instCtx, v Values, ns, dest string) []val {
	if v.Topology == "" {
		out := make([]val, len(v.List))
		for i, s := range v.List {
			out[i] = val{s: s}
		}
		return out
	}
	f := p.facts(ic)
	var out []val
	add := func(name string, visits float64, vns, vdest string) {
		if name == "" {
			return
		}
		for i := range out {
			if out[i].s == name {
				out[i].visits += visits
				return
			}
		}
		out = append(out, val{s: name, visits: visits, ns: vns, dest: vdest})
	}
	switch v.Topology {
	case "namespaces":
		for _, x := range f.namespaces {
			add(x.name, x.visits, x.name, "")
		}
	case "collections":
		for _, x := range f.collections {
			if ns == "" || x.ns == ns {
				add(x.name, x.visits, x.ns, "")
			}
		}
	case "operations":
		for _, x := range f.operations {
			add(x.name, x.visits, "", "")
		}
	case "destinations":
		for _, x := range f.destinations {
			add(x.name, x.visits, "", x.name)
		}
	case "groups":
		for _, x := range f.groups {
			if dest == "" || x.dest == dest {
				add(x.name, x.visits, "", x.dest)
			}
		}
	case "clients":
		for _, x := range f.clients {
			add(x.name, x.visits, "", "")
		}
	}
	if len(out) == 0 {
		for _, s := range v.Default {
			add(s, 0, "", "")
		}
	}
	for _, s := range v.Also {
		add(s, 0, "", "")
	}
	return out
}

// groupReads is how much of what reaches its parent a consumer group reads.
// Under a topic that is all of it: every group reads every message. A group
// that stands on its own reads the topics the topology has it consume, as a
// part of everything published to the instance; one the topology does not
// know reads everything when it is nested under something, and otherwise an
// equal part.
func (p *planner) groupReads(ic *instCtx, group, dest string, nested bool) float64 {
	if dest != "" {
		return 1
	}
	f := p.facts(ic)
	all, own, groups := 0.0, 0.0, map[string]bool{}
	for _, d := range f.destinations {
		all += d.visits
	}
	for _, g := range f.groups {
		groups[g.name] = true
		if g.name != group {
			continue
		}
		for _, d := range f.destinations {
			if d.name == g.dest {
				own += d.visits
			}
		}
	}
	switch {
	case all > 0 && own > 0:
		return own / all
	case nested || len(groups) == 0:
		return 1
	}
	return 1 / float64(len(groups))
}

// list is values without what is known about them.
func (p *planner) list(ic *instCtx, v Values) []string {
	vals := p.values(ic, v, "", "")
	out := make([]string, len(vals))
	for i, x := range vals {
		out[i] = x.s
	}
	return out
}
