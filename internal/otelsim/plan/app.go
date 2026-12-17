package plan

import (
	"math"
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// This file plans the metrics of the application conventions: HTTP, RPC,
// database clients, messaging and generative AI. Unlike everything else they
// describe the simulated services' own traffic, so their series come from the
// topology: one per operation, per call, per connection pool, each following
// the same rates, durations and failure ratios the trace generator works from.
// A request counted by http.server.request.duration is the kind of request a
// trace shows, on the same route, at the same speed, failing just as often.
//
// The two are consistent statistically, not exactly: the metrics are not
// computed from the generated spans, so the counts match in expectation.

// appMetrics are the metrics planned from the topology. Any other metric of
// these units (one a spec sync has just added, say) falls back to the generic
// path, reported by the services that make that kind of call.
var appMetrics = map[string]map[string]bool{
	"http": set(
		"http.server.request.duration", "http.server.active_requests",
		"http.server.request.body.size", "http.server.response.body.size",
		"http.client.request.duration", "http.client.active_requests",
		"http.client.request.body.size", "http.client.response.body.size",
		"http.client.open_connections", "http.client.connection.duration"),
	"rpc": set("rpc.server.call.duration", "rpc.client.call.duration"),
	"db": set(
		"db.client.operation.duration", "db.client.response.returned_rows",
		"db.client.connection.count", "db.client.connection.idle.max", "db.client.connection.idle.min",
		"db.client.connection.limit", "db.client.connection.pending_requests",
		"db.client.connection.timeouts", "db.client.connection.create_time",
		"db.client.connection.use_time", "db.client.connection.wait_time"),
	"messaging": set(
		"messaging.client.sent.messages", "messaging.client.consumed.messages",
		"messaging.client.operation.duration", "messaging.process.duration"),
	"gen_ai": set(
		"gen_ai.client.operation.duration", "gen_ai.client.inference.duration",
		"gen_ai.client.embeddings.duration",
		"gen_ai.client.inference.operation.input_tokens", "gen_ai.client.inference.operation.output_tokens",
		"gen_ai.client.embeddings.operation.input_tokens",
		"gen_ai.client.inference.time_to_first_chunk", "gen_ai.client.inference.time_per_output_chunk",
		"gen_ai.client.inference.usage.input_tokens", "gen_ai.client.inference.usage.output_tokens",
		"gen_ai.client.inference.usage.cache_read.input_tokens",
		"gen_ai.client.inference.usage.cache_write.input_tokens",
		"gen_ai.client.inference.usage.reasoning.output_tokens",
		"gen_ai.invoke_agent.duration", "gen_ai.invoke_agent.inference_calls",
		"gen_ai.invoke_agent.tool_calls", "gen_ai.execute_tool.duration"),
}

func set(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// isAppUnit reports whether a unit's metrics are planned from the topology.
func isAppUnit(id string) bool { return appMetrics[id] != nil }

// FromTopology reports whether a metric of a unit is planned from the
// topology: what the simulated services do decides it, and overlay rules do
// not apply to it.
func FromTopology(unit, metric string) bool { return appMetrics[unit][metric] }

// Bucket boundaries for histograms that count things.
var (
	rowBounds  = []float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000}
	callBounds = []float64{1, 2, 3, 4, 6, 8, 12, 16, 24, 32}
)

type appPlanner struct {
	p       *planner
	unit    string
	enabled map[string]*catalog.UnitMetric
	allowed map[string]map[string]bool
	defs    map[string]*Metric
	counts  map[string]int

	pod     *world.Pod
	perPod  float64 // user requests per second this pod's share of traffic stands for
	pending map[string]*appSeries
	order   []*appSeries
}

// appSeries is a series being assembled: several calls can feed one series
// (two routes on the same server are one http.client series).
type appSeries struct {
	s     *Series
	parts []appPart
}

type appPart struct {
	terms  []world.Term
	weight float64
	median float64
}

// appSpec describes one series of the current pod.
type appSpec struct {
	// family picks the instrumentation scope ("http.server", "db.postgresql").
	family string
	name   string
	attrs  kv.Set
	model  Model
	terms  []world.Term
	// rate is how often the underlying call happens on this pod, per second.
	// For a Rate or Distribution the series' rate is rate times model.Base
	// (per-call amount, default 1); for a Level with terms it is the arrival
	// rate of Little's law.
	rate float64
	// actor is whose incidents drive a series that has no terms. Defaults to
	// the pod.
	actor *world.Actor
}

// planApp plans the topology-driven metrics of an application unit and
// returns the metrics it does not cover.
func (p *planner) planApp(cu *catalog.Unit, metrics []*catalog.UnitMetric, counts map[string]int, reasons map[string]string) []*catalog.UnitMetric {
	known := appMetrics[cu.ID]
	a := &appPlanner{p: p, unit: cu.ID, enabled: map[string]*catalog.UnitMetric{},
		allowed: map[string]map[string]bool{}, defs: map[string]*Metric{}, counts: counts}
	var rest []*catalog.UnitMetric
	for _, m := range metrics {
		if known[m.Name] {
			a.enabled[m.Name] = m
			reasons[m.Name] = "nothing in the topology does this"
		} else {
			rest = append(rest, m)
		}
	}
	if len(a.enabled) == 0 {
		return rest
	}
	for _, svc := range p.w.Services {
		if len(svc.Pods) == 0 {
			continue
		}
		u := svc.Usage()
		for _, pod := range svc.Pods {
			a.pod, a.perPod = pod, p.w.LoadCfg.RPS/float64(len(svc.Pods))
			a.pending, a.order = map[string]*appSeries{}, nil
			switch cu.ID {
			case "http":
				a.http(u)
			case "rpc":
				a.rpc(u)
			case "db":
				a.db(u)
			case "messaging":
				a.messaging(u)
			case "gen_ai":
				a.genAI(u)
			}
			a.flush()
		}
	}
	return rest
}

// add plans one series for the current pod. Series that end up with the same
// name and attributes are merged: their rates add up and their terms are
// averaged by rate.
func (a *appPlanner) add(sp appSpec) {
	um := a.enabled[sp.name]
	if um == nil || sp.rate <= 0 {
		return
	}
	allowed := a.allowed[sp.name]
	if allowed == nil {
		allowed = map[string]bool{}
		for _, list := range [][]string{um.Attributes, um.Conditional} {
			for _, ref := range list {
				if at := um.Group.Attr(ref); at != nil {
					allowed[at.Name] = true
				} else {
					allowed[ref] = true
				}
			}
		}
		a.allowed[sp.name] = allowed
		a.defs[sp.name] = a.p.metricDef(a.unit, um)
	}
	attrs := make(kv.Set, 0, len(sp.attrs))
	for _, e := range sp.attrs {
		if allowed[e.Key] && e.Value != "" {
			attrs = append(attrs, e)
		}
	}
	attrs.Sort()

	m := sp.model
	if m.Kind == Distribution {
		// The boundaries the conventions advise for this histogram, when
		// they advise any.
		if b, ok := advisedBounds(sp.name); ok {
			m.Bounds = b
		}
	}
	amount := m.Base
	if amount == 0 {
		amount = 1
	}
	switch m.Kind {
	case Rate, Distribution:
		m.Base = sp.rate * amount
	}
	if m.Scale == 0 {
		m.Scale = 1
	}
	part := appPart{terms: sp.terms, weight: sp.rate, median: m.Median}

	key := sp.family + "\x1d" + sp.name + "\x1d" + attrs.Fingerprint()
	if prev, ok := a.pending[key]; ok {
		switch m.Kind {
		case Rate, Distribution:
			prev.s.Model.Base += m.Base
		case Level:
			if len(sp.terms) > 0 {
				prev.s.TermsRate += sp.rate
			}
		}
		prev.parts = append(prev.parts, part)
		return
	}
	sc := a.pod.Service.Lang.Scope(sp.family)
	actor := sp.actor
	if actor == nil {
		actor = a.pod.Actor
	}
	s := &Series{
		Metric:  a.defs[sp.name],
		Emitter: a.p.emitter(a.pod.Resource(), sc.Name, sc.Version),
		Attrs:   attrs,
		Actor:   actor,
		Model:   m,
		Start:   a.pod.Start + 4,
		Seed:    rnd.Mix(a.p.w.Seed(), rnd.Hash("series", a.unit, sp.name, a.pod.Name, attrs.Fingerprint())),
	}
	if m.Kind == Level && len(sp.terms) > 0 {
		s.TermsRate = sp.rate
	}
	as := &appSeries{s: s, parts: []appPart{part}}
	a.pending[key] = as
	a.order = append(a.order, as)
}

// flush finishes the current pod's series and hands them to its stream.
func (a *appPlanner) flush() {
	if len(a.order) == 0 {
		return
	}
	st := a.p.stream(a.unit, "pod/"+a.pod.Name, sdkScrape(a.pod), a.pod.Actor)
	for _, as := range a.order {
		total := 0.0
		for _, pt := range as.parts {
			total += pt.weight
		}
		if len(as.parts) == 1 {
			as.s.Terms = as.parts[0].terms
		} else {
			median := 0.0
			for _, pt := range as.parts {
				share := pt.weight / total
				median += share * pt.median
				for _, t := range pt.terms {
					t.Weight *= share
					as.s.Terms = append(as.s.Terms, t)
				}
			}
			as.s.Model.Median = median
		}
		st.Series = append(st.Series, as.s)
		a.counts[as.s.Metric.Name]++
	}
}

// both plans the two sides of something that can fail: the series that
// counts successes and the one that counts failures.
func (a *appPlanner) both(sp appSpec, ok, failed kv.Set) {
	sp.attrs = ok
	a.add(sp)
	sp.attrs = failed
	sp.model.ErrSide = true
	a.add(sp)
}

// duration is the model of a duration histogram in seconds that follows
// terms.
func duration(sigma float64, bounds []float64) Model {
	return Model{Kind: Distribution, Load: 1, Sigma: sigma, Bounds: bounds, Scale: 1}
}

// observed is the model of a histogram of a per-call quantity.
func observed(median, sigma float64, bounds []float64) Model {
	return Model{Kind: Distribution, Load: 1, Median: median, Sigma: sigma, Bounds: bounds, Scale: 1}
}

func withFailure(base kv.Set, codeKey string, f world.Failure) kv.Set {
	out := base.With("error.type", f.Type)
	if f.Code != "" && codeKey != "" {
		out = out.With(codeKey, f.Code)
	}
	return out
}

func hasBody(method string) bool {
	return method == "POST" || method == "PUT" || method == "PATCH"
}

func okStatus(method string) string { return world.HTTPOKStatus(method) }

// stable returns a per-name factor around 1, so that routes and calls differ
// from each other in a way that does not change between runs.
func stable(sigma float64, parts ...string) float64 {
	return rnd.Spread(rnd.Hash(parts...), sigma)
}

func (a *appPlanner) http(u *world.Usage) {
	scheme := kv.KV{Key: "url.scheme", Value: "http"}
	version := kv.KV{Key: "network.protocol.version", Value: "1.1"}
	svc := a.pod.Service.Name

	for _, op := range u.HTTPServer {
		rate := a.perPod * op.Visits
		terms := op.Terms()
		base := kv.Set{{Key: "http.request.method", Value: op.Method}, {Key: "http.route", Value: op.Route}, scheme, version}
		ok := base.With("http.response.status_code", okStatus(op.Method))
		failed := withFailure(base, "http.response.status_code", world.HTTPServerFailure)

		a.both(appSpec{family: "http.server", name: "http.server.request.duration", model: duration(0.5, secondBounds), terms: terms, rate: rate}, ok, failed)
		if hasBody(op.Method) {
			size := 420 * stable(0.5, "reqsize", svc, op.Name)
			a.both(appSpec{family: "http.server", name: "http.server.request.body.size", model: observed(size, 0.6, sizeBounds), terms: terms, rate: rate}, ok, failed)
		}
		size := 2600 * stable(0.7, "respsize", svc, op.Name)
		if op.Method != "GET" {
			size = 240 * stable(0.4, "respsize", svc, op.Name)
		}
		a.add(appSpec{family: "http.server", name: "http.server.response.body.size", attrs: ok, model: observed(size, 0.7, sizeBounds), terms: terms, rate: rate})
		errBody := observed(140, 0.3, sizeBounds)
		errBody.ErrSide = true
		a.add(appSpec{family: "http.server", name: "http.server.response.body.size", attrs: failed, model: errBody, terms: terms, rate: rate})

		a.add(appSpec{family: "http.server", name: "http.server.active_requests",
			attrs: kv.Set{{Key: "http.request.method", Value: op.Method}, scheme},
			model: Model{Kind: Level, Noise: 0.1}, terms: terms, rate: rate})
	}

	type server struct {
		addr, port string
		actor      *world.Actor
		rate       float64
	}
	var servers []*server
	seen := map[string]*server{}
	for _, st := range u.HTTPClient {
		var method, addr, port, reqKey string
		var f world.Failure
		var dep *world.Actor
		if st.Kind == world.StepCall {
			method, addr, port = st.Target.Method, st.Target.Service.Address(), strconv.Itoa(world.HTTPPort)
			f, dep, reqKey = world.HTTPClientFailure(false), st.Target.Service.Actor, st.Target.Service.Name+st.Target.Name
		} else {
			method, addr, port = st.HTTP.Method, world.HostOf(st.HTTP.URL), "443"
			if strings.HasPrefix(st.HTTP.URL, "http://") {
				port = "80"
			}
			f, dep, reqKey = world.HTTPClientFailure(true), st.Dep, st.HTTP.URL
		}
		rate := a.perPod * st.Visits
		terms := st.Terms()
		base := kv.Set{{Key: "http.request.method", Value: method}, {Key: "server.address", Value: addr},
			{Key: "server.port", Value: port}, version}
		ok := base.With("http.response.status_code", okStatus(method))
		failed := withFailure(base, "http.response.status_code", f)

		a.both(appSpec{family: "http.client", name: "http.client.request.duration", model: duration(0.55, secondBounds), terms: terms, rate: rate}, ok, failed)
		if hasBody(method) {
			size := 420 * stable(0.5, "reqsize", reqKey)
			a.both(appSpec{family: "http.client", name: "http.client.request.body.size", model: observed(size, 0.6, sizeBounds), terms: terms, rate: rate}, ok, failed)
		}
		size := 2600 * stable(0.7, "respsize", reqKey)
		if method != "GET" {
			size = 240 * stable(0.4, "respsize", reqKey)
		}
		a.add(appSpec{family: "http.client", name: "http.client.response.body.size", attrs: ok, model: observed(size, 0.7, sizeBounds), terms: terms, rate: rate})

		a.add(appSpec{family: "http.client", name: "http.client.active_requests",
			attrs: kv.Set{{Key: "http.request.method", Value: method}, {Key: "server.address", Value: addr}, {Key: "server.port", Value: port}},
			model: Model{Kind: Level, Noise: 0.1}, terms: terms, rate: rate})
		conn := kv.Set{{Key: "server.address", Value: addr}, {Key: "server.port", Value: port}, version}
		a.add(appSpec{family: "http.connection", name: "http.client.open_connections",
			attrs: conn.With("http.connection.state", "active"),
			model: Model{Kind: Level, Noise: 0.1}, terms: terms, rate: rate})

		sv := seen[addr+":"+port]
		if sv == nil {
			sv = &server{addr: addr, port: port, actor: dep}
			seen[addr+":"+port] = sv
			servers = append(servers, sv)
		}
		sv.rate += rate
	}
	for _, sv := range servers {
		conn := kv.Set{{Key: "server.address", Value: sv.addr}, {Key: "server.port", Value: sv.port}, version}
		// Idle connections kept open for reuse, and how long connections live.
		a.add(appSpec{family: "http.connection", name: "http.client.open_connections",
			attrs: conn.With("http.connection.state", "idle"),
			model: Model{Kind: Level, Base: 1.5 + math.Min(6, 4*sv.rate), Load: 0.3, Noise: 0.25, Max: 32}, rate: sv.rate, actor: sv.actor})
		m := observed(55*stable(0.4, "conn", sv.addr), 0.9, longBounds)
		m.Base = 1 / (sv.rate * 240) // a connection is replaced every few minutes, whatever the traffic
		m.Load = 0.2
		a.add(appSpec{family: "http.connection", name: "http.client.connection.duration", attrs: conn, model: m, rate: sv.rate, actor: sv.actor})
	}
}

func (a *appPlanner) rpc(u *world.Usage) {
	system := kv.KV{Key: "rpc.system.name", Value: "grpc"}
	for _, op := range u.RPCServer {
		base := kv.Set{system, {Key: "rpc.method", Value: op.Name}}
		a.both(appSpec{family: "rpc.server", name: "rpc.server.call.duration", model: duration(0.5, secondBounds),
			terms: op.Terms(), rate: a.perPod * op.Visits},
			base.With("rpc.status_code", world.GRPCOK), withFailure(base, "rpc.status_code", world.GRPCFailure))
	}
	for _, st := range u.RPCClient {
		base := kv.Set{system, {Key: "rpc.method", Value: st.Target.Name},
			{Key: "server.address", Value: st.Target.Service.Address()}, {Key: "server.port", Value: strconv.Itoa(world.GRPCPort)}}
		a.both(appSpec{family: "rpc.client", name: "rpc.client.call.duration", model: duration(0.55, secondBounds),
			terms: st.Terms(), rate: a.perPod * st.Visits},
			base.With("rpc.status_code", world.GRPCOK), withFailure(base, "rpc.status_code", world.GRPCFailure))
	}
}

func (a *appPlanner) db(u *world.Usage) {
	type pool struct {
		name  string
		attrs kv.Set
		actor *world.Actor
		rate  float64
		steps []*world.Step
	}
	var pools []*pool
	seen := map[string]*pool{}
	lang := a.pod.Service.Lang

	for _, st := range u.DB {
		d := st.DB
		rate := a.perPod * st.Visits
		terms := st.Terms()
		summary := d.Operation
		if d.Collection != "" {
			summary += " " + d.Collection
		}
		base := kv.Set{
			{Key: "db.system.name", Value: d.System}, {Key: "db.namespace", Value: d.Namespace},
			{Key: "db.collection.name", Value: d.Collection}, {Key: "db.operation.name", Value: d.Operation},
			{Key: "db.query.summary", Value: summary},
			{Key: "server.address", Value: st.Inst.ClientAddress()}, {Key: "server.port", Value: strconv.Itoa(st.Inst.Port)},
		}
		failed := withFailure(base, "db.response.status_code", world.DBFailure(d.System))
		a.both(appSpec{family: "db." + d.System, name: "db.client.operation.duration", model: duration(0.6, secondBounds), terms: terms, rate: rate}, base, failed)
		if d.Rows > 0 {
			a.add(appSpec{family: "db." + d.System, name: "db.client.response.returned_rows", attrs: base,
				model: observed(float64(d.Rows), 0.7, rowBounds), terms: terms, rate: rate})
		}

		key := d.System + "\x1d" + st.Inst.Name + "\x1d" + d.Namespace
		pl := seen[key]
		if pl == nil {
			pl = &pool{actor: st.Dep}
			pl.name = world.PoolName(lang, len(pools), st.Inst.ClientAddress(), st.Inst.Port, d.Namespace)
			pl.attrs = kv.Set{
				{Key: "db.client.connection.pool.name", Value: pl.name},
				{Key: "db.system.name", Value: d.System}, {Key: "db.namespace", Value: d.Namespace},
				{Key: "server.address", Value: st.Inst.ClientAddress()}, {Key: "server.port", Value: strconv.Itoa(st.Inst.Port)},
			}
			seen[key] = pl
			pools = append(pools, pl)
		}
		pl.rate += rate
		pl.steps = append(pl.steps, st)
	}

	// Connection pools: one per database a service talks to.
	limit, idleMin := 10.0, 2.0
	if lang.ID == "dotnet" {
		limit, idleMin = 100, 0
	}
	for _, pl := range pools {
		const fam = "db.pool"
		for _, st := range pl.steps {
			rate, terms := a.perPod*st.Visits, st.Terms()
			// Connections in use follow Little's law: arrivals times how long each is held.
			a.add(appSpec{family: fam, name: "db.client.connection.count",
				attrs: pl.attrs.With("db.client.connection.state", "used"),
				model: Model{Kind: Level, Noise: 0.1, Max: limit}, terms: terms, rate: rate})
			a.add(appSpec{family: fam, name: "db.client.connection.use_time", attrs: pl.attrs,
				model: duration(0.6, secondBounds), terms: terms, rate: rate})
			// A sliver of the failures are pool timeouts: nothing normally, some when the database struggles.
			a.add(appSpec{family: fam, name: "db.client.connection.timeouts", attrs: pl.attrs,
				model: Model{Kind: Rate, Base: 0.05, Load: 1, ErrSide: true}, terms: terms, rate: rate})
		}
		a.add(appSpec{family: fam, name: "db.client.connection.count",
			attrs: pl.attrs.With("db.client.connection.state", "idle"),
			model: Model{Kind: Level, Base: idleMin + 1.6, Load: -0.2, Noise: 0.15, Min: idleMin, Max: limit}, rate: pl.rate, actor: pl.actor})
		a.add(appSpec{family: fam, name: "db.client.connection.limit", attrs: pl.attrs, model: Model{Kind: Constant, Base: limit}, rate: pl.rate})
		a.add(appSpec{family: fam, name: "db.client.connection.idle.max", attrs: pl.attrs, model: Model{Kind: Constant, Base: limit}, rate: pl.rate})
		a.add(appSpec{family: fam, name: "db.client.connection.idle.min", attrs: pl.attrs, model: Model{Kind: Constant, Base: idleMin}, rate: pl.rate})
		a.add(appSpec{family: fam, name: "db.client.connection.pending_requests", attrs: pl.attrs,
			model: Model{Kind: Level, Base: 0.04, Load: 1, Noise: 0.3, Role: RoleSaturation, Max: 4 * limit}, rate: pl.rate, actor: pl.actor})
		wait := observed(0.0003, 1.1, secondBounds)
		wait.Role = RoleLatency
		a.add(appSpec{family: fam, name: "db.client.connection.wait_time", attrs: pl.attrs, model: wait, rate: pl.rate, actor: pl.actor})
		create := observed(0.006*stable(0.3, "create", pl.name), 0.5, secondBounds)
		create.Base = 1 / (pl.rate * 600) // pools replace a connection every ten minutes or so
		create.Load = 0.2
		create.Role = RoleLatency
		a.add(appSpec{family: fam, name: "db.client.connection.create_time", attrs: pl.attrs, model: create, rate: pl.rate, actor: pl.actor})
	}
}

// partitions returns the partition ids a destination is spread over: Kafka
// topics have several, other systems none.
func partitions(system string) []string {
	if system != "kafka" {
		return []string{""}
	}
	out := make([]string, world.KafkaPartitions)
	for i := range out {
		out[i] = strconv.Itoa(i)
	}
	return out
}

func (a *appPlanner) messaging(u *world.Usage) {
	for _, st := range u.Publish {
		m := st.Publish
		send, _, _ := world.MessagingOps(m.System)
		parts := partitions(m.System)
		rate := a.perPod * st.Visits / float64(len(parts))
		terms := st.Terms()
		f := world.MessagingFailure(m.System)
		for _, part := range parts {
			base := kv.Set{
				{Key: "messaging.system.name", Value: m.System}, {Key: "messaging.destination.name", Value: m.Destination},
				{Key: "messaging.operation.name", Value: send}, {Key: "messaging.destination.partition.id", Value: part},
				{Key: "server.address", Value: st.Inst.ClientAddress()}, {Key: "server.port", Value: strconv.Itoa(st.Inst.Port)},
			}
			fam := "messaging." + m.System
			a.both(appSpec{family: fam, name: "messaging.client.sent.messages", model: Model{Kind: Rate, Load: 1}, terms: terms, rate: rate},
				base, withFailure(base, "", f))
			typed := base.With("messaging.operation.type", "send")
			a.both(appSpec{family: fam, name: "messaging.client.operation.duration", model: duration(0.6, secondBounds), terms: terms, rate: rate},
				typed, withFailure(typed, "", f))
		}
	}
	for _, op := range u.Consumers {
		c := op.Consume
		_, receive, process := world.MessagingOps(c.System)
		inst := a.p.w.Instance(world.SystemUnit(c.System), 0)
		parts := partitions(c.System)
		rate := a.perPod * op.Visits / float64(len(parts))
		for _, part := range parts {
			base := kv.Set{
				{Key: "messaging.system.name", Value: c.System}, {Key: "messaging.destination.name", Value: c.Destination},
				{Key: "messaging.consumer.group.name", Value: c.Group}, {Key: "messaging.destination.partition.id", Value: part},
				{Key: "server.address", Value: inst.ClientAddress()}, {Key: "server.port", Value: strconv.Itoa(inst.Port)},
			}
			fam := "messaging." + c.System
			recv := base.With("messaging.operation.name", receive)
			a.add(appSpec{family: fam, name: "messaging.client.consumed.messages", attrs: recv, model: Model{Kind: Rate, Load: 1}, rate: rate, actor: inst.Actor})
			// Messages arrive in batches: fewer receive calls than messages.
			fetch := observed(0.004, 0.9, secondBounds)
			fetch.Base, fetch.Role = 0.4, RoleLatency
			a.add(appSpec{family: fam, name: "messaging.client.operation.duration", attrs: recv.With("messaging.operation.type", "receive"),
				model: fetch, rate: rate, actor: inst.Actor})
			proc := base.With("messaging.operation.name", process)
			a.both(appSpec{family: fam, name: "messaging.process.duration", model: duration(0.5, secondBounds), terms: op.Terms(), rate: rate},
				proc, withFailure(proc, "", world.Failure{Type: a.pod.Service.Lang.ExceptionType()}))
		}
	}
}

func (a *appPlanner) genAI(u *world.Usage) {
	for _, gs := range u.GenAI {
		st, g := gs.Step, gs.Step.GenAI
		rate := a.perPod * st.Visits
		terms := st.Terms()
		// The instrumentation of the provider's own SDK, where the language
		// has one: the scope the spans of the same calls carry.
		fam := "gen_ai"
		if p := gs.Provider; p != "" {
			fam += "." + p
		}
		switch g.Operation {
		case "chat", "embeddings":
			base := kv.Set{
				{Key: "gen_ai.operation.name", Value: g.Operation}, {Key: "gen_ai.provider.name", Value: g.Provider},
				{Key: "gen_ai.request.model", Value: g.Model}, {Key: "gen_ai.response.model", Value: world.ResponseModel(g.Model)},
				{Key: "server.address", Value: a.p.w.GenAIAddress(g.Provider)}, {Key: "server.port", Value: "443"},
			}
			failed := withFailure(base, "", world.GenAIFailure(g.Provider))
			a.both(appSpec{family: fam, name: "gen_ai.client.operation.duration", model: duration(0.5, genAIBounds), terms: terms, rate: rate}, base, failed)
			in := math.Max(1, float64(g.InputTokens))
			if g.Operation == "embeddings" {
				a.both(appSpec{family: fam, name: "gen_ai.client.embeddings.duration", model: duration(0.5, genAIBounds), terms: terms, rate: rate}, base, failed)
				a.add(appSpec{family: fam, name: "gen_ai.client.embeddings.operation.input_tokens", attrs: base,
					model: observed(in, 0.6, tokenBounds), terms: terms, rate: rate})
				continue
			}
			out := math.Max(1, float64(g.OutputTokens))
			a.both(appSpec{family: fam, name: "gen_ai.client.inference.duration", model: duration(0.5, genAIBounds), terms: terms, rate: rate}, base, failed)
			a.add(appSpec{family: fam, name: "gen_ai.client.inference.operation.input_tokens", attrs: base,
				model: observed(in, 0.5, tokenBounds), terms: terms, rate: rate})
			a.add(appSpec{family: fam, name: "gen_ai.client.inference.operation.output_tokens", attrs: base,
				model: observed(out, 0.6, tokenBounds), terms: terms, rate: rate})

			// Streaming: the first chunk arrives after a fraction of the whole
			// call, the rest follow every few tokens.
			lat := g.Latency.Seconds()
			first := observed(0.18*lat, 0.5, genAIBounds)
			first.Role = RoleLatency
			a.add(appSpec{family: fam, name: "gen_ai.client.inference.time_to_first_chunk", attrs: base, model: first, rate: rate, actor: st.Dep})
			chunks := math.Max(1, out/4)
			chunk := observed(0.8*lat/chunks, 0.6, genAIBounds)
			chunk.Base, chunk.Role = chunks, RoleLatency
			a.add(appSpec{family: fam, name: "gen_ai.client.inference.time_per_output_chunk", attrs: base, model: chunk, rate: rate, actor: st.Dep})

			text := base.With("gen_ai.token.modality", "text")
			usage := func(name string, perCall float64, attrs kv.Set) {
				a.add(appSpec{family: fam, name: name, attrs: attrs, model: Model{Kind: Rate, Base: perCall, Load: 1}, terms: terms, rate: rate})
			}
			usage("gen_ai.client.inference.usage.input_tokens", in, text)
			usage("gen_ai.client.inference.usage.output_tokens", out, text)
			usage("gen_ai.client.inference.usage.cache_read.input_tokens", 0.4*in, text)
			usage("gen_ai.client.inference.usage.cache_write.input_tokens", 0.06*in, text)
			usage("gen_ai.client.inference.usage.reasoning.output_tokens", 0.25*out, base)

		case "invoke_agent":
			provider, model := world.AgentModel(st)
			base := kv.Set{
				{Key: "gen_ai.operation.name", Value: "invoke_agent"}, {Key: "gen_ai.agent.name", Value: g.Agent},
				{Key: "gen_ai.provider.name", Value: provider}, {Key: "gen_ai.request.model", Value: model},
			}
			failed := withFailure(base, "", world.Failure{Type: a.pod.Service.Lang.ExceptionType()})
			a.both(appSpec{family: fam, name: "gen_ai.invoke_agent.duration", model: duration(0.45, genAIBounds), terms: terms, rate: rate}, base, failed)
			inference, tools := world.NestedGenAI(st)
			if inference > 0 {
				a.add(appSpec{family: fam, name: "gen_ai.invoke_agent.inference_calls", attrs: base,
					model: observed(inference, 0.3, callBounds), terms: terms, rate: rate})
			}
			if tools > 0 {
				a.add(appSpec{family: fam, name: "gen_ai.invoke_agent.tool_calls", attrs: base,
					model: observed(tools, 0.35, callBounds), terms: terms, rate: rate})
			}

		case "execute_tool":
			base := kv.Set{
				{Key: "gen_ai.operation.name", Value: "execute_tool"}, {Key: "gen_ai.tool.name", Value: g.Tool},
				{Key: "gen_ai.tool.type", Value: "function"}, {Key: "gen_ai.agent.name", Value: gs.Agent},
			}
			failed := withFailure(base, "", world.Failure{Type: a.pod.Service.Lang.ExceptionType()})
			a.both(appSpec{family: fam, name: "gen_ai.execute_tool.duration", model: duration(0.5, genAIBounds), terms: terms, rate: rate}, base, failed)
		}
	}
}

// topologyDims gives the values the attributes of an application unit take
// for one service, read from its topology, so that a metric the topology
// planner does not know still talks about the same routes, databases and
// models as the ones it does.
func topologyDims(w *world.World, kind string, u *world.Usage) map[string][]string {
	d := map[string][]string{}
	add := func(key string, values ...string) {
		for _, v := range values {
			if v != "" && !contains(d[key], v) {
				d[key] = append(d[key], v)
			}
		}
	}
	switch kind {
	case "http":
		add("url.scheme", "http")
		add("network.protocol.version", "1.1")
		for _, op := range u.HTTPServer {
			add("http.request.method", op.Method)
			add("http.route", op.Route)
		}
		for _, st := range u.HTTPClient {
			if st.Kind == world.StepCall {
				add("http.request.method", st.Target.Method)
				add("server.address", st.Target.Service.Address())
				add("server.port", strconv.Itoa(world.HTTPPort))
			} else {
				add("http.request.method", st.HTTP.Method)
				add("server.address", world.HostOf(st.HTTP.URL))
				add("server.port", "443")
			}
		}
	case "rpc":
		add("rpc.system.name", "grpc")
		for _, op := range u.RPCServer {
			add("rpc.method", op.Name)
		}
		for _, st := range u.RPCClient {
			add("rpc.method", st.Target.Name)
			add("server.address", st.Target.Service.Address())
			add("server.port", strconv.Itoa(world.GRPCPort))
		}
	case "db":
		for _, st := range u.DB {
			add("db.system.name", st.DB.System)
			add("db.namespace", st.DB.Namespace)
			add("db.collection.name", st.DB.Collection)
			add("db.operation.name", st.DB.Operation)
			add("server.address", st.Inst.ClientAddress())
			add("server.port", strconv.Itoa(st.Inst.Port))
		}
	case "messaging":
		for _, st := range u.Publish {
			send, _, _ := world.MessagingOps(st.Publish.System)
			add("messaging.system.name", st.Publish.System)
			add("messaging.destination.name", st.Publish.Destination)
			add("messaging.operation.name", send)
			add("server.address", st.Inst.ClientAddress())
			add("server.port", strconv.Itoa(st.Inst.Port))
		}
		for _, op := range u.Consumers {
			_, _, process := world.MessagingOps(op.Consume.System)
			inst := w.Instance(world.SystemUnit(op.Consume.System), 0)
			add("messaging.system.name", op.Consume.System)
			add("messaging.destination.name", op.Consume.Destination)
			add("messaging.consumer.group.name", op.Consume.Group)
			add("messaging.operation.name", process)
			add("server.address", inst.ClientAddress())
			add("server.port", strconv.Itoa(inst.Port))
		}
	case "gen_ai":
		for _, gs := range u.GenAI {
			g := gs.Step.GenAI
			add("gen_ai.operation.name", g.Operation)
			add("gen_ai.agent.name", g.Agent, gs.Agent)
			add("gen_ai.tool.name", g.Tool)
			if g.Provider != "" {
				add("gen_ai.provider.name", g.Provider)
				add("gen_ai.request.model", g.Model)
				add("gen_ai.response.model", world.ResponseModel(g.Model))
				add("server.address", w.GenAIAddress(g.Provider))
				add("server.port", "443")
			}
		}
	}
	return d
}
