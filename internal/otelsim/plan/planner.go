package plan

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

// Options are the inputs of a plan.
type Options struct {
	Catalog *catalog.Catalog
	Spec    *spec.Spec
	World   *world.World
	// Overlays replaces the built-in overlays (for tests). Nil uses them.
	Overlays map[string]*Overlay
}

// Build plans a run.
func Build(o Options) (*Plan, error) {
	ovs := o.Overlays
	if ovs == nil {
		var err error
		if ovs, err = Overlays(); err != nil {
			return nil, fmt.Errorf("overlays: %w", err)
		}
	} else {
		overlayOnce.Do(loadOverlays) // the pools are still needed
		if overlayErr != nil {
			return nil, overlayErr
		}
	}
	p := &planner{
		cat:      o.Catalog,
		spec:     o.Spec,
		w:        o.World,
		ovs:      ovs,
		plan:     &Plan{World: o.World, AppEvents: map[string]bool{}, PrunedCalls: map[string]bool{}},
		emitters: map[string]*Emitter{},
		streams:  map[string]*Stream{},
		contrib:  strings.TrimPrefix(o.Catalog.Lock.Version("collector-contrib"), "v"),
		types:    o.Catalog.AttrTypes(),
	}
	for id := range ovs {
		if o.Catalog.Unit(id) == nil {
			p.plan.Warnings = append(p.plan.Warnings, fmt.Sprintf("overlay %q matches no unit in the catalog", id))
		}
	}
	for _, kind := range []string{"db", "messaging", "gen_ai"} {
		if !o.Spec.UnitEnabled(kind) {
			p.plan.PrunedCalls[kind] = true
		}
	}
	// How many instances each unit runs as decides the address its clients
	// use, so it is settled before anything that names that address is
	// planned.
	for _, cu := range o.Catalog.Units {
		n := 1
		if o.Spec.UnitEnabled(cu.ID) {
			if ov := ovs[cu.ID]; ov != nil && ov.Instances > 0 {
				n = ov.Instances
			}
			n = o.Spec.Instances(cu.ID, n)
		}
		o.World.SetInstances(cu.ID, n)
	}
	for _, cu := range o.Catalog.Units {
		if !o.Spec.UnitEnabled(cu.ID) {
			continue
		}
		if err := p.planUnit(cu); err != nil {
			return nil, fmt.Errorf("unit %s: %w", cu.ID, err)
		}
	}
	for _, s := range p.plan.Streams {
		p.plan.Series += len(s.Series)
	}
	if p.plan.Series > o.Spec.Limits.MaxSeries {
		return nil, fmt.Errorf("the plan has %d time series, more than limits.max_series (%d): disable units, lower the scale, or raise the limit", p.plan.Series, o.Spec.Limits.MaxSeries)
	}
	p.lintTypes()
	for _, in := range o.World.UnmatchedIncidents() {
		p.plan.Warnings = append(p.plan.Warnings, "incident "+in+" matches nothing in this run")
	}
	sort.Strings(p.plan.Warnings)
	return p.plan, nil
}

type planner struct {
	cat      *catalog.Catalog
	spec     *spec.Spec
	w        *world.World
	ovs      map[string]*Overlay
	plan     *Plan
	emitters map[string]*Emitter
	streams  map[string]*Stream
	contrib  string
	// types is the type of every attribute that is not a string, by name.
	types map[string]string
	// said holds the warnings already given, so that one about a metric is
	// given once and not once per instance that reports it.
	said map[string]bool
	// used records what the rules of an overlay found to go by while the
	// unit was planned, for the lint (see usedKey).
	used map[usedKey]bool
	// whens is the same for the `when` of log lines and events.
	whens map[whenKey]bool
}

// usedKey names one thing a rule or a case looked for: "tried:<name>" when
// it looked for an attribute of that name on something, "name:<name>" when
// it found one, and "matched" for a case that matched a series.
type usedKey struct {
	rule *MetricRule
	what string
}

func (p *planner) use(r *MetricRule, what string) {
	if p.used == nil {
		p.used = map[usedKey]bool{}
	}
	p.used[usedKey{r, what}] = true
}

// whenKey names one thing the `when` of a log line or an event looked for,
// as usedKey does for a metric's case. rule is the *LogRule or *EventRule.
type whenKey struct {
	rule any
	what string
}

// writes reports whether an instance, and for a log line one of its
// entities, is among those the `when` of a rule picks out: it must have one
// of the values listed for every name. A name is an attribute of the entity,
// else a resource attribute of what the record is written under (res), else
// a variable of the instance, as in a metric's case.
func (p *planner) writes(rule any, when map[string]Match, ic *instCtx, e *entity, res kv.Set) bool {
	if len(when) == 0 {
		return true
	}
	if p.whens == nil {
		p.whens = map[whenKey]bool{}
	}
	ok := true
	for name, want := range when {
		p.whens[whenKey{rule, "tried:" + name}] = true
		v, has := "", false
		if e != nil {
			if v, has = e.attrs.Get(name); !has {
				v, has = e.point.Get(name)
			}
		}
		if !has {
			v, has = res.Get(name)
		}
		if !has {
			v, has = ic.vars[name]
		}
		if !has {
			ok = false
			continue
		}
		p.whens[whenKey{rule, "name:" + name}] = true
		if !want.accepts(v) {
			ok = false
		}
	}
	if ok {
		p.whens[whenKey{rule, "matched"}] = true
	}
	return ok
}

// warnOnce adds a warning to the plan unless it is already there.
func (p *planner) warnOnce(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if p.said[msg] {
		return
	}
	if p.said == nil {
		p.said = map[string]bool{}
	}
	p.said[msg] = true
	p.plan.Warnings = append(p.plan.Warnings, msg)
}

// instCtx is one emitter of a unit: an infrastructure instance, a service
// instance, or (for units reported about the cluster itself) the cluster.
type instCtx struct {
	unit  *catalog.Unit
	ov    *Overlay
	inst  *world.Instance // instance emitters
	svc   *world.Entity   // service emitters
	actor *world.Actor
	node  *world.Node
	start int64
	key   string
	vars  map[string]string
	// dims are attribute values this emitter is known to use (read from the
	// topology), ahead of the built-in pools.
	dims map[string][]string
	ents map[string][]*entity
	// calls is how many calls a second the emitter serves at mean load, for
	// rules that scale `per: calls`.
	calls float64
	// perVisit is how many times a second the instance sees something the
	// services do once per user request, at mean load.
	perVisit float64
	// identity caches the resource attributes that identify the instance, by
	// the receiver that reports them.
	identity map[*catalog.Group]kv.Set
	// topo is what the topology says the services do with the instance.
	topo *topoFacts
	// series are the series planned for the emitter so far, and twins the
	// ones among them that follow another metric's.
	series, twins []*Series
}

// entity is one thing a metric is reported about.
type entity struct {
	key string
	// attrs are the resource attributes that identify the entity; point are
	// the attributes it puts on each data point instead.
	attrs kv.Set
	point kv.Set
	actor *world.Actor
	node  *world.Node
	start int64
	world bool // attributes come from the simulated cluster
	// share is the part of its instance's calls that reach the entity.
	share float64
	// ns and dest are the topology namespace or destination the entity
	// stands for, which the entities nested under it are filtered by.
	ns, dest string
}

// dim is one attribute of a metric and the values it takes.
type dim struct {
	name    string
	values  []string
	weights map[string]float64
}

func (p *planner) planUnit(cu *catalog.Unit) error {
	ov := p.ovs[cu.ID]
	sum := &UnitSummary{Unit: cu.ID, Category: cu.Category, Overlay: ov != nil}
	p.plan.Units = append(p.plan.Units, sum)

	// The emitters are only built when something needs them, so that a unit
	// planned entirely from the topology leaves no stray instance behind.
	var ctxs []*instCtx
	built := false
	contexts := func() []*instCtx {
		if !built {
			ctxs, built = p.contexts(cu, ov), true
		}
		return ctxs
	}

	if p.spec.Signals.Metrics {
		var metrics []*catalog.UnitMetric
		for _, m := range cu.Metrics {
			if p.spec.MetricEnabled(cu.ID, m.Name) {
				metrics = append(metrics, m)
			}
		}
		sum.Enabled = len(metrics)
		counts := map[string]int{}
		reasons := map[string]string{}
		if isAppUnit(cu.ID) {
			before := len(p.plan.Streams)
			metrics = p.planApp(cu, metrics, counts, reasons)
			sum.Instances = len(p.plan.Streams) - before
		}
		for _, m := range metrics {
			if len(contexts()) == 0 {
				reasons[m.Name] = "nothing in this world emits the unit"
			}
			for _, ic := range contexts() {
				n, err := p.planMetric(ic, m)
				if err != nil {
					return fmt.Errorf("metric %s: %w", m.Name, err)
				}
				counts[m.Name] += n
			}
		}
		if built {
			for _, ic := range ctxs {
				p.tieTwins(ic)
			}
		}
		for _, m := range cu.Metrics {
			if !p.spec.MetricEnabled(cu.ID, m.Name) {
				continue
			}
			if n := counts[m.Name]; n > 0 {
				sum.Metrics++
				sum.Series += n
				continue
			}
			why := reasons[m.Name]
			if why == "" {
				why = "no entity reports it"
			}
			sum.Silent = append(sum.Silent, m.Name+": "+why)
		}
	}
	if p.spec.Signals.Logs {
		n, err := p.planLogs(cu, ov, contexts)
		if err != nil {
			return err
		}
		sum.Events = n
	}
	if built && len(ctxs) > sum.Instances {
		sum.Instances = len(ctxs)
	}
	if ov != nil {
		p.lint(cu, ov)
	}
	return nil
}

// contexts lists the emitters of a unit.
func (p *planner) contexts(cu *catalog.Unit, ov *Overlay) []*instCtx {
	emitter, langs, uses, n := "instance", []string(nil), "", 1
	if ov != nil {
		if ov.Emitter != "" {
			emitter = ov.Emitter
		}
		langs, uses = ov.Languages, ov.Uses
		if ov.Instances > 0 {
			n = ov.Instances
		}
	}
	if ov == nil || ov.Emitter == "" {
		if isAppUnit(cu.ID) {
			// What the topology planner does not cover is still reported by
			// the services that make that kind of call.
			emitter, uses = "service", cu.ID
		}
		// A language runtime is emitted by the services written in it.
		for _, id := range world.Langs() {
			for _, u := range world.LangByID(id).Units {
				if u == cu.ID {
					emitter = "service"
					langs = append(langs, id)
				}
			}
		}
	}
	base := map[string]string{
		"cluster": p.w.Cfg.Cluster, "env": p.w.Cfg.Environment, "region": p.w.Cfg.Cloud.Region,
		"version": unitVersion(cu.ID),
	}
	var out []*instCtx
	switch emitter {
	case "service":
		usage := map[*world.Service]*world.Usage{}
		for _, e := range p.w.Entities(world.KindService) {
			if len(langs) > 0 && !contains(langs, e.Svc.Language) {
				continue
			}
			u := usage[e.Svc]
			if u == nil {
				u = e.Svc.Usage()
				usage[e.Svc] = u
			}
			if uses != "" && !u.Uses(uses) {
				continue
			}
			vars := cloneVars(base)
			vars["instance"], vars["node"], vars["i"] = e.Svc.Name, e.Node.Name, "0"
			vars["node_ip"] = e.Node.IP
			vars["address"], vars["port"] = e.Svc.Address(), strconv.Itoa(e.Svc.Port())
			ic := &instCtx{unit: cu, ov: ov, svc: e, actor: e.Actor, node: e.Node, start: e.Start,
				key: "svc/" + e.Key, vars: vars, ents: map[string][]*entity{}}
			ic.calls = e.Svc.Visits * p.w.LoadCfg.RPS / float64(max(len(e.Svc.Pods), 1))
			if uses != "" {
				ic.dims = topologyDims(p.w, uses, u)
			}
			out = append(out, ic)
		}
	case "world":
		vars := cloneVars(base)
		vars["instance"], vars["node"], vars["i"] = p.w.Cfg.Cluster, p.w.Nodes[0].Name, "0"
		vars["node_ip"] = p.w.Nodes[0].IP
		vars["address"], vars["port"] = "kubernetes.default.svc", "443"
		out = append(out, &instCtx{unit: cu, ov: ov, actor: p.w.Root(), node: p.w.Nodes[0],
			start: p.w.Origin.Unix() - 90*86400, key: "world", vars: vars, ents: map[string][]*entity{},
			calls: p.w.LoadCfg.RPS})
	default:
		for i := 0; i < p.spec.Instances(cu.ID, n); i++ {
			in := p.w.Instance(cu.ID, i)
			vars := cloneVars(base)
			vars["instance"], vars["node"], vars["i"] = in.Name, in.Node.Name, strconv.Itoa(i)
			vars["node_ip"] = in.Node.IP
			vars["address"], vars["port"] = in.Address, strconv.Itoa(in.Port)
			// The instances of a unit are one cluster (the brokers of a
			// Kafka cluster, the nodes of a search cluster): they share
			// what the services send it.
			count := float64(max(p.spec.Instances(cu.ID, n), 1))
			calls := p.w.CallsPerSecond(in) / count
			if calls == 0 {
				// Nothing in the topology uses it: stand in a client that
				// makes a couple of calls per request, so that the instance
				// does not sit idle beside the busy ones. Web servers and
				// proxies see every request once, shared between them.
				calls = 2 * p.w.LoadCfg.RPS
				if cu.Category == "web" {
					calls = p.w.LoadCfg.RPS / count
				}
			}
			actor := in.Actor
			if cu.Category == "web" {
				// It answers for requests it passes on: when they are slow
				// or fail behind it, they are slow and fail here.
				actor = p.w.Following(in.Actor)
			}
			out = append(out, &instCtx{unit: cu, ov: ov, inst: in, actor: actor, node: in.Node, start: in.Start,
				key: "inst/" + in.Name, vars: vars, ents: map[string][]*entity{}, calls: calls,
				perVisit: p.w.LoadCfg.RPS / count})
		}
	}
	return out
}

// unitVersion is a plausible software version for a unit's instances.
func unitVersion(unit string) string {
	known := map[string]string{
		"postgresql": "16.9", "mysql": "8.4.5", "redis": "7.4.3", "mongodb": "8.0.10", "kafka": "3.9.1",
		"elasticsearch": "8.18.2", "rabbitmq": "4.1.1", "nginx": "1.28.0", "sqlserver": "16.0.4195.2",
		"oracledb": "19.27.0.0.0", "memcached": "1.6.38", "apache": "2.4.63", "haproxy": "3.2.1",
	}
	if v, ok := known[unit]; ok {
		return v
	}
	h := rnd.Hash("version", unit)
	return fmt.Sprintf("%d.%d.%d", 1+h%9, (h>>8)%20, (h>>16)%10)
}

func cloneVars(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+6)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// expand fills {placeholders} from vars and, after them, from attrs. Unknown
// placeholders are left as they are, for the engine's own template syntax.
func expand(s string, vars map[string]string, attrs kv.Set) string {
	if !strings.Contains(s, "{") {
		return s
	}
	var b strings.Builder
	for {
		i := strings.IndexByte(s, '{')
		if i < 0 {
			break
		}
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			break
		}
		name := s[i+1 : i+j]
		b.WriteString(s[:i])
		if v, ok := vars[name]; ok {
			b.WriteString(v)
		} else if v, ok := attrs.Get(name); ok {
			b.WriteString(v)
		} else {
			// Not a name to fill: keep the brace and carry on after it, so
			// that a name inside it (JSON with values to fill) is still
			// found.
			b.WriteByte('{')
			s = s[i+1:]
			continue
		}
		s = s[i+j+1:]
	}
	b.WriteString(s)
	return b.String()
}

// worldKinds maps the entity types of the semantic conventions, and the
// attributes that identify them, to the kinds of entity the world provides.
var worldKinds = map[string]string{
	"k8s.pod": world.KindPod, "k8s.node": world.KindNode, "k8s.container": world.KindContainer,
	"container": world.KindContainer, "host": world.KindHost, "process": world.KindProcess,
	"service": world.KindService, "k8s.deployment": world.KindDeployment,
	"k8s.namespace": world.KindNamespace, "k8s.cluster": world.KindCluster,
	"k8s.replicaset": world.KindReplicaSet, "k8s.daemonset": world.KindDaemonSet,
}

// entities returns the entities of a type for an emitter, building them on
// first use.
func (p *planner) entities(ic *instCtx, typ string) ([]*entity, error) {
	if e, ok := ic.ents[typ]; ok {
		return e, nil
	}
	var out []*entity
	switch {
	case typ == "instance":
		out = []*entity{{key: ic.key, actor: ic.actor, node: ic.node, start: ic.start, share: 1}}
	case strings.HasPrefix(typ, "world:"):
		for _, e := range p.w.Entities(strings.TrimPrefix(typ, "world:")) {
			out = append(out, &entity{key: typ + "/" + e.Key, attrs: e.Attrs, actor: e.Actor, node: e.Node, start: e.Start, world: true, share: 1})
		}
	case strings.HasPrefix(typ, "auto:"):
		// One entity per combination of the named resource attributes.
		names := strings.Split(strings.TrimPrefix(typ, "auto:"), ",")
		sets := []kv.Set{nil}
		for _, name := range names {
			vals := p.attrValues(ic, name, resourceAttr(ic.unit, name), nil, nil)
			if len(vals) > 3 {
				vals = vals[:3]
			}
			var next []kv.Set
			for _, s := range sets {
				for _, v := range vals {
					next = append(next, append(append(kv.Set(nil), s...), kv.KV{Key: name, Value: v}))
				}
			}
			sets = next
			if len(sets) > 12 {
				sets = sets[:12]
			}
		}
		for _, s := range sets {
			out = append(out, &entity{key: ic.key + "/" + typ + "/" + s.Fingerprint(), attrs: s, actor: ic.actor, node: ic.node, start: ic.start,
				share: 1 / float64(len(sets))})
		}
	default:
		def := ic.ov.Entities[typ]
		if def == nil {
			return nil, fmt.Errorf("entity %q is not defined", typ)
		}
		if def.World != "" {
			es := p.w.Entities(def.World)
			if es == nil {
				return nil, fmt.Errorf("entity %q: the world has no %q entities (it has %s)", typ, def.World, strings.Join(p.w.EntityKinds(), ", "))
			}
			for _, e := range es {
				out = append(out, &entity{key: typ + "/" + e.Key, attrs: e.Attrs, actor: e.Actor, node: e.Node, start: e.Start, world: true, share: 1})
			}
			break
		}
		parents := []*entity{{key: ic.key, actor: ic.actor, node: ic.node, start: ic.start, share: 1}}
		if def.In != "" {
			var err error
			if parents, err = p.entities(ic, def.In); err != nil {
				return nil, err
			}
		}
		names := make([]string, 0, len(def.Attrs))
		for name := range def.Attrs {
			names = append(names, name)
		}
		sort.Strings(names)
		// cand is an entity in the making: the attribute values chosen so
		// far and how often the services use that combination.
		type cand struct {
			set      kv.Set
			visits   float64
			known    bool
			ns, dest string
			// group is the consumer group the entity stands for, and reads
			// how much of what reaches its parent the group reads.
			group string
			reads float64
		}
		for _, par := range parents {
			cands := []cand{{visits: 1, ns: par.ns, dest: par.dest}}
			if len(def.Rows) > 0 {
				cands = cands[:0]
				ctx := kv.Merge(par.attrs, par.point)
				for _, row := range def.Rows {
					set := make(kv.Set, 0, len(row))
					for k, v := range row {
						set = append(set, kv.KV{Key: k, Value: expand(v, ic.vars, ctx)})
					}
					set.Sort()
					cands = append(cands, cand{set: set, visits: 1, ns: par.ns, dest: par.dest})
				}
			}
			for _, name := range names {
				var next []cand
				for _, c := range cands {
					ctx := kv.Merge(par.attrs, par.point, c.set)
					for _, v := range p.values(ic, def.Attrs[name], c.ns, c.dest) {
						n := cand{set: append(append(kv.Set(nil), c.set...), kv.KV{Key: name, Value: expand(v.s, ic.vars, ctx)}),
							visits: c.visits, known: c.known, ns: c.ns, dest: c.dest}
						if v.visits > 0 {
							n.visits, n.known = n.visits*v.visits, true
						}
						if v.ns != "" {
							n.ns = v.ns
						}
						if v.dest != "" {
							n.dest = v.dest
						}
						if def.Attrs[name].Topology == "groups" {
							n.group, n.reads = v.s, p.groupReads(ic, v.s, par.dest, def.In != "")
						}
						next = append(next, n)
					}
				}
				cands = next
			}
			// Split the parent's calls between its parts: in proportion to
			// how often the services use each, where the topology says; a
			// part it does not mention gets a twentieth of a typical one.
			// Consumer groups are not parts of a topic in that sense: each
			// group reads every message, so each has the whole of what
			// reaches the topic, and only its own parts split that.
			known, sum := 0, 0.0
			for _, c := range cands {
				if c.known {
					known++
					sum += c.visits
				}
			}
			totals := map[string]float64{}
			weights := make([]float64, len(cands))
			for i, c := range cands {
				switch {
				case c.known:
					weights[i] = c.visits
				case known > 0:
					weights[i] = 0.05 * sum / float64(known)
				default:
					weights[i] = 1
				}
				totals[c.group] += weights[i]
			}
			for i, c := range cands {
				share := par.share * weights[i] / totals[c.group]
				if c.group != "" {
					share *= c.reads
				}
				e := &entity{key: par.key + "/" + typ + "/" + c.set.Fingerprint(), attrs: par.attrs, point: par.point,
					actor: par.actor, node: par.node, start: par.start, world: par.world,
					share: share, ns: c.ns, dest: c.dest}
				if def.Point {
					e.point = kv.Merge(par.point, c.set)
				} else {
					e.attrs = kv.Merge(par.attrs, c.set)
				}
				out = append(out, e)
			}
		}
	}
	ic.ents[typ] = out
	return out, nil
}

// entityType decides which entity reports a metric: the one its own overlay
// entry names, else the first scope rule its name matches, else the overlay's
// default, else what the definitions imply.
func (p *planner) entityType(ic *instCtx, m *catalog.UnitMetric, rule *MetricRule) string {
	if ic.ov != nil {
		if own := ic.ov.own(m.Name); own != nil && own.Entity != "" {
			return own.Entity
		}
		for _, r := range ic.ov.Scopes {
			if strings.HasPrefix(m.Name, r.Prefix) {
				return r.Entity
			}
		}
	}
	if rule != nil && rule.Entity != "" {
		return rule.Entity
	}
	if ic.svc != nil {
		return "instance"
	}
	// The semantic conventions say which entity a metric describes.
	for _, et := range m.Entities {
		if k, ok := worldKinds[et]; ok {
			return "world:" + k
		}
	}
	if len(m.Entities) > 0 {
		for i := range m.Group.Entities {
			if e := &m.Group.Entities[i]; e.Type == m.Entities[0] && len(e.Identity) > 0 {
				return "auto:" + strings.Join(e.Identity, ",")
			}
		}
	}
	// A receiver: pick the resource attributes whose scope the metric name
	// mentions ("postgresql.table.name" for "postgresql.table.size").
	var scoped []string
	for i := range m.Group.ResourceAttributes {
		ra := &m.Group.ResourceAttributes[i]
		if ra.Enabled != nil && !*ra.Enabled {
			continue
		}
		if k, ok := attrWorldKind(ra.Name); ok {
			if tok := worldToken[k]; tok != "" && hasSegment(m.Name, tok) {
				return "world:" + k
			}
			continue
		}
		if tok := scopeToken(ra.Name); tok != "" && hasSegment(m.Name, tok) {
			scoped = append(scoped, ra.Name)
		}
	}
	if len(scoped) > 0 {
		sort.Strings(scoped)
		return "auto:" + strings.Join(scoped, ",")
	}
	return "instance"
}

// worldToken is the name segment that marks a metric as being about a kind of
// world entity.
var worldToken = map[string]string{
	world.KindPod: "pod", world.KindNode: "node", world.KindContainer: "container",
	world.KindNamespace: "namespace", world.KindDeployment: "deployment",
	world.KindReplicaSet: "replicaset", world.KindDaemonSet: "daemonset",
}

// attrWorldKind maps an identifying resource attribute to a world entity kind.
func attrWorldKind(name string) (string, bool) {
	switch name {
	case "k8s.pod.name", "k8s.pod.uid":
		return world.KindPod, true
	case "k8s.node.name", "k8s.node.uid":
		return world.KindNode, true
	case "k8s.container.name", "container.id":
		return world.KindContainer, true
	case "k8s.namespace.name", "k8s.namespace.uid":
		return world.KindNamespace, true
	case "k8s.deployment.name", "k8s.deployment.uid":
		return world.KindDeployment, true
	case "k8s.replicaset.name", "k8s.replicaset.uid":
		return world.KindReplicaSet, true
	case "k8s.daemonset.name", "k8s.daemonset.uid":
		return world.KindDaemonSet, true
	}
	return "", false
}

// scopeToken is the part of a resource attribute name that says what it
// identifies: "table" for "postgresql.table.name".
func scopeToken(attr string) string {
	parts := strings.Split(attr, ".")
	if len(parts) < 3 {
		return ""
	}
	return parts[len(parts)-2]
}

// hasSegment reports whether a dotted name has tok as one of its segments.
func hasSegment(name, tok string) bool {
	for _, s := range strings.Split(name, ".") {
		if s == tok || singular(s) == tok {
			return true
		}
	}
	return false
}

// attrValues returns the values an attribute takes for an emitter: from the
// metric's rule, the overlay, the attribute's enum, the built-in pools, the
// upstream examples, or as a last resort a made-up name.
func (p *planner) attrValues(ic *instCtx, name string, def *catalog.Attribute, rule *MetricRule, keepAll map[string]bool) []string {
	var vals []string
	ruleVals, inRule := Values{}, false
	if rule != nil {
		ruleVals, inRule = rule.Attrs[name]
	}
	switch {
	case inRule:
		vals = p.list(ic, ruleVals)
	case ic.ov != nil && ic.ov.Dimensions[name] != nil:
		vals = p.list(ic, ic.ov.Dimensions[name].Values)
	case len(ic.dims[name]) > 0:
		vals = ic.dims[name]
	case def != nil && len(def.Enum) > 0:
		vals = def.Enum
		if len(vals) > 8 && !keepAll[name] {
			vals = vals[:4]
		}
		if len(vals) > 16 {
			vals = vals[:16]
		}
		return vals
	default:
		// A value has to be one of the attribute's type: a pool of names is
		// no use to an integer, nor an example that is not a number.
		typ := p.types[name]
		if vals = typedValues(typ, pool(name), ic.vars); len(vals) > 0 {
			break
		}
		if typ == catalog.TypeBool {
			vals = []string{"true", "false"}
			break
		}
		if def != nil && usable(def.Examples) {
			if vals = typedValues(typ, def.Examples, ic.vars); len(vals) > 3 {
				vals = vals[:3]
			}
		}
		if len(vals) == 0 {
			vals = madeUp(name, typ)
		}
	}
	out := make([]string, 0, len(vals))
	seen := map[string]bool{}
	for _, v := range vals {
		v = expand(v, ic.vars, nil)
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// typedValues returns the values that are of the given type (see
// catalog.AttrTypes; "" is a string), each written the way a value of that
// type is.
func typedValues(typ string, vals []string, vars map[string]string) []string {
	if typ == "" {
		return vals
	}
	var out []string
	for _, v := range vals {
		if c, ok := catalog.Canonical(typ, expand(v, vars, nil)); ok {
			out = append(out, c)
		}
	}
	return out
}

// madeUp invents two values for an attribute nothing else has values for.
func madeUp(name, typ string) []string {
	last := name[strings.LastIndex(name, ".")+1:]
	switch typ {
	case catalog.TypeInt, catalog.TypeDouble:
		return []string{"1", "2"}
	case catalog.TypeBool:
		return []string{"true", "false"}
	case catalog.TypeStringArray:
		return []string{`["` + last + `-1"]`, `["` + last + `-1","` + last + `-2"]`}
	case catalog.TypeIntArray, catalog.TypeDoubleArray:
		return []string{"[1]", "[1,2]"}
	case catalog.TypeBoolArray:
		return []string{"[true]", "[true,false]"}
	}
	return []string{last + "-1", last + "-2"}
}

// resourceAttr returns the definition of a resource attribute of a unit, or
// nil.
func resourceAttr(u *catalog.Unit, name string) *catalog.Attribute {
	for _, g := range u.Groups {
		for i := range g.ResourceAttributes {
			if g.ResourceAttributes[i].Name == name {
				return &g.ResourceAttributes[i]
			}
		}
	}
	return nil
}

// usable reports whether upstream examples can stand in as values: they
// exist and are not placeholders or free text.
func usable(examples []string) bool {
	if len(examples) == 0 {
		return false
	}
	for _, e := range examples {
		if e == "" || len(e) > 48 || strings.ContainsAny(e, "<>{}\n") {
			return false
		}
	}
	return true
}

func (p *planner) metricDef(unit string, m *catalog.UnitMetric) *Metric {
	d := &Metric{Unit: unit, Name: catalog.BaseName(m.Name), Description: m.Brief, UnitStr: m.Unit, Int: m.ValueType == "int"}
	switch m.Instrument {
	case catalog.InstrumentHistogram:
		d.Kind = Histogram
	case catalog.InstrumentCounter:
		d.Kind, d.Monotonic = Sum, true
	case catalog.InstrumentUpDownCounter:
		d.Kind = Sum
	default:
		d.Kind = Gauge
	}
	return d
}

// emitter returns the shared Emitter for a resource and scope.
func (p *planner) emitter(res kv.Set, scopeName, scopeVersion string) *Emitter {
	key := scopeName + "\x1d" + scopeVersion + "\x1d" + res.Fingerprint()
	if e, ok := p.emitters[key]; ok {
		return e
	}
	e := &Emitter{Resource: res, Service: res.Value("service.name"), ScopeName: scopeName, ScopeVersion: scopeVersion}
	p.emitters[key] = e
	return e
}

// emitterFor builds the Emitter of an entity for a source group.
func (p *planner) emitterFor(ic *instCtx, e *entity, g *catalog.Group, metric string) *Emitter {
	switch {
	case ic.svc != nil:
		// The unit's own instrumentation scope if the language has one,
		// otherwise its runtime instrumentation.
		lang := ic.svc.Svc.Lang
		fam := "runtime"
		if ic.ov != nil && ic.ov.ScopeFamily != "" {
			fam = ic.ov.ScopeFamily
		} else if lang.Scope(ic.unit.ID) != lang.Scope("app") {
			fam = ic.unit.ID
			if strings.HasPrefix(metric, fam+".") {
				// A unit's metrics can come from several libraries, which
				// the language then lists by metric prefix: ASP.NET Core
				// reports its routing metrics on one meter and its rate
				// limiter's on another.
				fam = metric
			}
		}
		sc := lang.Scope(fam)
		return p.emitter(kv.Merge(ic.svc.Attrs, e.attrs), sc.Name, sc.Version)
	case e.world:
		res := e.attrs
		if _, ok := res.Get("host.name"); !ok && e.node != nil {
			res = kv.Merge(res, kv.Set{{Key: "host.name", Value: e.node.Name}})
		}
		name, version := p.scope(ic, g)
		return p.emitter(res, name, version)
	}
	name, version := p.scope(ic, g)
	return p.emitter(kv.Merge(p.baseResource(ic, g), e.attrs), name, version)
}

func (p *planner) scope(ic *instCtx, g *catalog.Group) (name, version string) {
	if g.Kind == catalog.KindReceiver && g.Scope != "" {
		return g.Scope, p.contrib
	}
	return "otelsim/" + ic.unit.ID, ""
}

// overlayResource is where an instance's collector runs plus the resource
// attributes its overlay adds.
func (p *planner) overlayResource(ic *instCtx) kv.Set {
	res := kv.Set{{Key: "host.name", Value: ic.node.Name}}
	if ic.ov != nil {
		names := make([]string, 0, len(ic.ov.Resource))
		for k := range ic.ov.Resource {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			res = append(res, kv.KV{Key: k, Value: expand(ic.ov.Resource[k], ic.vars, nil)})
		}
	}
	return kv.Merge(res)
}

// baseResource is what every metric of an instance carries: the overlay
// resource and, for definitions that come from the semantic conventions
// rather than a receiver, a service identity (an SDK always reports one; a
// receiver does not).
func (p *planner) baseResource(ic *instCtx, g *catalog.Group) kv.Set {
	res := p.overlayResource(ic)
	if g.Kind == catalog.KindReceiver && ic.inst != nil {
		res = kv.Merge(p.identity(ic, g), res)
	}
	if g.Kind != catalog.KindReceiver && ic.inst != nil {
		res = kv.Merge(p.sdkIdentity(ic), res)
	}
	return res
}

// sdkIdentity is the service identity of an instance that reports through
// an SDK. An overlay's resource section overrides it.
func (p *planner) sdkIdentity(ic *instCtx) kv.Set {
	return kv.Set{
		{Key: "service.name", Value: ic.inst.Name},
		{Key: "service.instance.id", Value: rnd.UUID("unit-instance", ic.inst.Name)},
		{Key: "deployment.environment.name", Value: p.w.Cfg.Environment},
	}
}

// identity is the resource attributes a receiver puts on everything it
// reports about an instance: the ones it enables by default that say which
// instance this is (its address, its endpoint, its version) and not which
// part of it (a table, a queue). Only attributes with a known value are
// included; an overlay's resource section overrides and adds to them.
func (p *planner) identity(ic *instCtx, g *catalog.Group) kv.Set {
	if res, ok := ic.identity[g]; ok {
		return res
	}
	var res kv.Set
	for i := range g.ResourceAttributes {
		ra := &g.ResourceAttributes[i]
		if ra.Enabled != nil && !*ra.Enabled {
			continue
		}
		if ra.Name == "host.name" || p.identifiesPart(ic, ra.Name) {
			continue
		}
		v := pool(ra.Name)
		if len(v) == 0 {
			continue
		}
		res = append(res, kv.KV{Key: ra.Name, Value: expand(v[0], ic.vars, nil)})
	}
	if ic.identity == nil {
		ic.identity = map[*catalog.Group]kv.Set{}
	}
	ic.identity[g] = res
	return res
}

// identifiesPart reports whether a resource attribute names something
// inside an instance (or an entity of the cluster) rather than the instance.
func (p *planner) identifiesPart(ic *instCtx, name string) bool {
	if _, ok := attrWorldKind(name); ok {
		return true
	}
	if ic.ov != nil {
		for _, def := range ic.ov.Entities {
			if _, ok := def.Attrs[name]; ok {
				return true
			}
		}
	}
	tok := scopeToken(name)
	if tok == "" {
		return false
	}
	for _, m := range ic.unit.Metrics {
		if hasSegment(m.Name, tok) {
			return true
		}
	}
	return false
}

// stream returns the stream of one entity's series for a unit. scrape names
// what collects them: streams with the same scrape report at the same
// instants, as the resources of one receiver's scrape do.
func (p *planner) stream(unit, key, scrape string, actor *world.Actor) *Stream {
	k := unit + "\x1d" + key
	if s, ok := p.streams[k]; ok {
		return s
	}
	interval := int64(p.spec.IntervalFor(unit).Seconds())
	if interval < 1 {
		interval = 1
	}
	seed := rnd.Hash("stream", unit, scrape)
	if strings.HasPrefix(scrape, "sdk/") {
		// One SDK exports all its instruments together, whichever unit
		// describes them.
		seed = rnd.Hash("stream", scrape)
	}
	s := &Stream{Unit: unit, Actor: actor, Interval: interval, Seed: rnd.Mix(p.w.Seed(), seed)}
	p.streams[k] = s
	p.plan.Streams = append(p.plan.Streams, s)
	return s
}

// scrapeKey names the scrape an entity's series belong to: the receiver
// instance that reads an infrastructure instance, the collector on a node for
// what it reads from that node, the SDK of a service instance.
func scrapeKey(ic *instCtx, e *entity) string {
	if ic.svc != nil {
		return sdkScrape(ic.svc.Pod)
	}
	if e.world {
		if e.node != nil {
			return "node/" + e.node.Name
		}
		return "cluster"
	}
	return ic.key
}

// sdkScrape names the export of the SDK in a service instance.
func sdkScrape(pod *world.Pod) string { return "sdk/" + pod.Name }

// planMetric plans one metric for one emitter and returns the number of
// series it produced.
func (p *planner) planMetric(ic *instCtx, m *catalog.UnitMetric) (int, error) {
	rule := ic.ov.rule(m.Name)
	typ := p.entityType(ic, m, rule)
	ents, err := p.entities(ic, typ)
	if err != nil {
		return 0, err
	}
	if len(ents) == 0 {
		return 0, nil
	}

	// The metric's attributes and their values.
	var views []attrView
	defs := map[string]*catalog.Attribute{}
	addAttr := func(ref string, optional bool) {
		a := m.Group.Attr(ref)
		if a == nil || defs[a.Name] != nil {
			return
		}
		if optional && !namesAttr(nil, rule, a.Name) {
			// An attribute that is only there under some condition, or
			// only when asked for, is on the metric when the rule says
			// which values it has (and, with a null, where it is not).
			return
		}
		if strings.HasSuffix(a.Type, "[]") && !namesAttr(ic.ov, rule, a.Name) {
			// A list is no use as one of several values to multiply a
			// metric out by; it is carried when the overlay says which
			// lists there are.
			return
		}
		defs[a.Name] = a
		views = append(views, attrView{name: a.Name, enum: a.Enum})
	}
	for _, ref := range m.Attributes {
		addAttr(ref, false)
	}
	for _, list := range [][]string{m.Conditional, m.OptIn} {
		for _, ref := range list {
			addAttr(ref, true)
		}
	}
	g0 := guessModel(m.Metric, views)
	g := g0
	if err := applyRule(&g, rule); err != nil {
		return 0, err
	}
	if g.By != "" && rule != nil && rule.Weights[g.By] != nil {
		// The parts of a split are sized by its shares (or, for a state, by
		// which one is current), so weights on the attribute it splits by
		// would be dropped without a word.
		p.warnOnce("overlay %s: metric %s: weights on %q do nothing, because the %s model splits by it; size the parts with shares",
			ic.unit.ID, m.Name, g.By, g.Kind)
	}
	keepAll := map[string]bool{g.By: true}
	// Attributes the reporting entity carries itself (a topic's name on a
	// metric reported per topic) are pinned to its value, not multiplied out.
	onEntity := map[string]bool{}
	for _, a := range ents[0].point {
		if a.Key != g.By {
			onEntity[a.Key] = true
		}
	}
	var dims, pinned []dim
	for _, v := range views {
		d := dim{name: v.name}
		if ic.ov != nil && ic.ov.Dimensions[v.name] != nil {
			d.weights = ic.ov.Dimensions[v.name].Weights
		}
		if rule != nil && rule.Weights[v.name] != nil {
			d.weights = rule.Weights[v.name]
		}
		if onEntity[v.name] {
			pinned = append(pinned, d)
			continue
		}
		if d.values = p.attrValues(ic, v.name, defs[v.name], rule, keepAll); len(d.values) == 0 {
			continue
		}
		if v.name == g.By && rule != nil {
			if _, given := rule.Attrs[v.name]; !given {
				// Rows that name the attribute a model splits by say which
				// parts there are.
				if vals := rowValues(rule.Rows, v.name, ic.vars); len(vals) > 0 {
					d.values = vals
				}
			}
		}
		dims = append(dims, d)
	}
	if g.By != "" && !hasDim(dims, g.By) {
		// The model splits on an attribute the metric does not have.
		return 0, fmt.Errorf("model %s splits by %q, which is not an attribute of the metric", g.Kind, g.By)
	}
	combos := p.combos(ic, dims, rule, g.By)
	def := p.metricDef(ic.unit.ID, m)
	if def.Kind == Histogram && g.Kind != Distribution {
		// Only a distribution has observations to put in buckets.
		return 0, fmt.Errorf("the metric is a histogram, which the %s model cannot fill; use model: distribution", g.Kind)
	}
	if def.Kind == Sum && def.Monotonic && rule != nil && !rule.NotMonotonic {
		switch g.Kind {
		case Level, Ratio, Age, State, Share:
			// What is declared to only go up would go down: whoever reads
			// it takes every fall for a restart.
			p.warnOnce("unit %s: metric %s is a monotonic sum, which only goes up, and the %s model goes down as well; count it up with model: rate, or say not_monotonic: true if the receiver really reports a reading under that declaration",
				ic.unit.ID, m.Name, g.Kind)
		}
	}
	if rule != nil && rule.NotMonotonic && !(def.Kind == Sum && def.Monotonic) {
		p.warnOnce("unit %s: metric %s has not_monotonic, which is for a sum declared to only go up; this one is not", ic.unit.ID, m.Name)
	}
	// The name the random stream is drawn under: the metric's own, or its
	// twin's. The family, under which the sizes of an entity's series are
	// drawn, follows it: a twin is as large as the metric it tracks.
	streamName := m.Name
	// twinAttrs are the attributes of the metric this one is a twin of. A
	// series follows the twin's series that has the same values for the
	// attributes the two metrics share: bytes by direction both follow the
	// one count of requests.
	var twinAttrs map[string]bool
	// twinOf is the metric this one is a twin of.
	var twinOf *catalog.UnitMetric
	if rule != nil && rule.Twin != "" {
		// A twin of a twin follows what that one follows.
		streamName = rule.Twin
		for seen := map[string]bool{m.Name: true}; ; {
			next := ic.ov.rule(streamName)
			if next == nil || next.Twin == "" || seen[streamName] {
				break
			}
			seen[streamName] = true
			streamName = next.Twin
		}
		for _, um := range ic.unit.Metrics {
			if um.Name != streamName {
				continue
			}
			twinOf = um
			twinAttrs = map[string]bool{}
			for _, ref := range um.Attributes {
				if a := um.Group.Attr(ref); a != nil {
					twinAttrs[a.Name] = true
				}
			}
			// And the ones the twin has because its rule asks for them.
			twinRule := ic.ov.rule(um.Name)
			for _, list := range [][]string{um.Conditional, um.OptIn} {
				for _, ref := range list {
					if a := um.Group.Attr(ref); a != nil && namesAttr(nil, twinRule, a.Name) {
						twinAttrs[a.Name] = true
					}
				}
			}
		}
	}
	family := streamName[:strings.LastIndex(streamName, ".")+1]
	if err := checkSlack(rule, &g, dimValues(dims, g.By)); err != nil {
		return 0, err
	}
	// What the cases of the rule make of it, for the series they match.
	var cases *caseRules
	if rule != nil && len(rule.Cases) > 0 {
		cases = &caseRules{p: p, ic: ic, rule: rule, g0: g0, g: &g, hist: def.Kind == Histogram,
			parts: dimValues(dims, g.By), done: map[string]*caseRule{}}
	}

	// A value may name an attribute of the reporting entity, as in
	// db.namespace: "{postgresql.database.name}"; it is filled per entity.
	templated := false
	for _, c := range combos {
		for _, a := range c.set {
			if strings.Contains(a.Value, "{") {
				templated = true
			}
		}
	}
	unresolved := map[string]bool{}

	// Two entities that differ only in attributes this metric does not have
	// would report the same series; the first one does.
	type seriesKey struct {
		em    *Emitter
		attrs string
	}
	reported := map[seriesKey]bool{}

	// The weights that name no attribute of the metric go by a resource
	// attribute of what reports it. The lint is told which of them found
	// one, under the rule the weights were written in.
	var byResource []string
	var weightsOf *MetricRule
	if rule != nil {
		for name := range rule.Weights {
			if _, ok := defs[name]; !ok {
				byResource = append(byResource, name)
			}
		}
		sort.Strings(byResource)
		if weightsOf = ic.ov.own(m.Name); weightsOf == nil || weightsOf.Weights == nil {
			weightsOf = ic.ov.Defaults
		}
	}

	// Two entities that differ only in what the twin does not have share
	// one series of the twin, reported by the first of them: the series
	// that follow it are named by that entity too. (Two consumer groups
	// that read one topic both follow the topic's one log end.)
	var twinEntity map[string]string
	twinKey := func(e *entity) string {
		var has kv.Set
		for _, a := range e.point {
			if twinAttrs[a.Key] {
				has = append(has, a)
			}
		}
		return fmt.Sprintf("%p %s", p.emitterFor(ic, e, twinOf.Group, twinOf.Name), has.Fingerprint())
	}
	// twinEnts are the entities that report the twin, when they are of
	// another type than this metric's: a series then follows the series of
	// the entity that has the same values for what the two types have in
	// common (a frontend's connections follow the sessions of the proxy's
	// row of the same name).
	var twinEnts []*entity
	if twinOf != nil {
		of := ents
		if ttyp := p.entityType(ic, twinOf, ic.ov.rule(twinOf.Name)); ttyp != typ {
			if es, err := p.entities(ic, ttyp); err == nil && len(es) > 0 {
				of, twinEnts = es, es
			}
		}
		twinEntity = map[string]string{}
		for _, e := range of {
			if k := twinKey(e); twinEntity[k] == "" {
				twinEntity[k] = e.key
			}
		}
	}

	count := 0
	for _, e := range ents {
		em := p.emitterFor(ic, e, m.Group, m.Name)
		st := p.stream(ic.unit.ID, e.key, scrapeKey(ic, e), e.actor)
		// The name the entity's random streams are drawn under.
		ek := e.key
		if twinEntity != nil {
			te := e
			if twinEnts != nil {
				te = likeEntity(twinEnts, e)
			}
			if te != nil {
				ek = twinEntity[twinKey(te)]
			}
		}
		groups := map[string]*ShareGroup{}
		combos := combos
		var own kv.Set
		// What the weights make of the entity itself, attribute by
		// attribute.
		var entityWeights []attrWeight
		for _, d := range pinned {
			v := e.point.Value(d.name)
			own = append(own, kv.KV{Key: d.name, Value: v})
			if w, ok := d.weights[v]; ok {
				entityWeights = append(entityWeights, attrWeight{d.name, w})
			}
		}
		// Weights can also go by a resource attribute of what reports the
		// metric, which its data points do not carry: a daemon's name, a
		// table's, the service a runtime belongs to.
		for _, name := range byResource {
			p.use(weightsOf, "tried:"+name)
			v, ok := em.Resource.Get(name)
			if !ok {
				continue
			}
			p.use(weightsOf, "name:"+name)
			if w, ok := rule.Weights[name][v]; ok {
				entityWeights = append(entityWeights, attrWeight{name, w})
			}
		}
		if templated {
			filled := make([]combo, len(combos))
			for i, c := range combos {
				set := make(kv.Set, len(c.set))
				for j, a := range c.set {
					a.Value = expand(a.Value, nil, kv.Merge(e.attrs, e.point))
					if strings.Contains(a.Value, "{") && strings.Contains(a.Value, "}") && !unresolved[a.Key] {
						unresolved[a.Key] = true
						p.warnOnce("unit %s: metric %s reports %s=%q: the placeholder names nothing its entity has", ic.unit.ID, m.Name, a.Key, a.Value)
					}
					set[j] = a
				}
				filled[i] = combo{set: set}
			}
			combos = filled
		}
		for _, c := range combos {
			attrs := present(c.set)
			if len(own) > 0 {
				attrs = kv.Merge(attrs, own)
			}
			key := seriesKey{em: em, attrs: attrs.Fingerprint()}
			if reported[key] {
				continue
			}
			reported[key] = true
			// The rule and the model of this series: the metric's, or what
			// the cases that match the series make of them.
			g, rule, caseIDs := &g, rule, ""
			var own caseOwn
			if cases != nil {
				cr, err := cases.of(attrs, em)
				if err != nil {
					return 0, err
				}
				g, rule, caseIDs, own = &cr.g, cr.rule, cr.ids, cr.own
			}
			per := perFactor(rule, e, ic)
			surgePer := per
			byOutcome := rule != nil && (rule.Per == "failures" || rule.Per == "successes")
			var outcomeRole Role
			var errBase float64
			if byOutcome {
				// So many for each call that fails, or that does not: the
				// usual share of them is the base, and an incident's
				// failures move it. A surge is still for each call.
				var share float64
				share, outcomeRole, errBase = failScale(rule.Per, p.usualFailures(ic))
				per *= share
			}
			other := c.without(g.By)
			// A twin with an attribute the metric it follows lacks is
			// still as large as that metric's series.
			seedKey := rnd.Hash(ek, family, seedSet(other, twinAttrs).Fingerprint())
			// The series' size beside its siblings: a random spread, and
			// the weights of its attribute values and of its entity. A
			// number a case gives is for the series the case picks out, so
			// the weights of the attributes the case goes by leave it be.
			spread := rnd.Spread(seedKey, g.Spread)
			weigh := func(not map[string]bool) float64 {
				w := spread
				for _, aw := range entityWeights {
					if !not[aw.name] {
						w *= aw.w
					}
				}
				for _, d := range dims {
					if dw, ok := d.weights[c.value(d.name)]; ok && d.name != g.By && !not[d.name] {
						w *= dw
					}
				}
				return w
			}
			weight := weigh(own.base)
			s := &Series{
				Metric:  def,
				Emitter: em,
				Attrs:   attrs,
				Actor:   e.actor,
				Model:   g.Model,
				Start:   e.start,
				Seed:    rnd.Mix(p.w.Seed(), rnd.Hash("series", ic.unit.ID, streamName, ek, seedSet(c.set, twinAttrs).Fingerprint())),
				Case:    caseIDs,
			}
			if byOutcome {
				s.Model.Role, s.Model.ErrBase = outcomeRole, errBase
			}
			if rule != nil && (rule.Per == "calls" || rule.Per == "failures") {
				// What an incident adds for each call follows the calls
				// there are.
				s.Model.SurgeLoad, s.perCall = g.Load, true
			}
			// Something an incident takes from is not also multiplied up by
			// it, whatever its weights make of how much is taken.
			s.Model.Falls = g.Surge < 0
			if twinOf != nil {
				s.twin = twinOf.Name
				s.ownLoad, s.ownNoise = rule.Load != nil, rule.Noise != nil
				s.addsUp = rule.AddsUp
				ic.twins = append(ic.twins, s)
			}
			ic.series = append(ic.series, s)
			s.NotMonotonic = rule != nil && rule.NotMonotonic
			if rule != nil && rule.Growth != nil && (g.Kind == Constant || g.Kind == Level) {
				s.Model.Growth, s.Model.GrowthFrom = *rule.Growth, p.w.Origin.Unix()
			}
			switch g.Kind {
			case Constant:
				s.Model.Base = g.Base * weight * per
				if def.Int && s.Model.Growth == 0 {
					s.Model.Base = math.Round(s.Model.Base)
				}
			case Level, Rate, Distribution:
				s.Model.Base = g.Base * weight * per
				s.Model.Surge = g.Surge * weigh(own.surge) * surgePer
				s.Model.Jitter = g.Jitter * weigh(own.jitter) * per
				s.Model.Plus = g.Plus * weigh(own.plus)
				if g.Kind == Distribution {
					s.Model.Median = g.Median
					if !g.exactMedian {
						// A guessed duration differs a little from one
						// reporter to the next; one an overlay wrote is
						// taken as written.
						s.Model.Median *= rnd.Spread(rnd.Mix(seedKey, 7), 0.25)
					} else if lo, hi := boundsSpan(g.Bounds); !g.advised && (g.Median < lo || g.Median > hi) {
						// One set of buckets for the metric, and a number
						// an overlay wrote that they do not hold. (Buckets
						// the conventions advise are what they are: a
						// garbage collection of a millisecond really is in
						// the first of them.)
						p.warnOnce("unit %s: metric %s: a median of %s is outside its buckets, which go from %s to %s: most of what it observes is in one bucket; give bounds that hold it",
							ic.unit.ID, m.Name, fmtNum(g.Median), fmtNum(lo), fmtNum(hi))
					}
				}
				if g.Kind == Level && g.Ceil > 0 && g.Max == 0 {
					// The ceiling of something busy follows this series'
					// own size.
					s.Model.Max = s.Model.Base * g.Ceil
				}
			case Age:
				s.Model.Base = g.Base * weight * per
			case Ratio:
				base := g.Base * weight * per
				s.Model.Surge = g.Surge * weigh(own.surge) * surgePer
				if base == 0 && g.Base != 0 {
					// Weighted to nothing: the series is of something that
					// is not in use, and an incident does not fill it.
					s.Model.Role, s.Model.Surge = RoleNone, 0
				}
				if g.explicit {
					// A number an overlay wrote is taken as written, inside
					// the ratio's range.
					s.Model.Base = math.Min(math.Max(base, g.Min), g.Max)
				} else {
					// A guess is kept away from the ends, where a ratio
					// would sit pinned.
					s.Model.Base = math.Min(math.Max(base, 0.02*g.Max), 0.9*g.Max)
				}
			case State:
				s.Model.On = c.value(g.By) == currentState(rule, dimValues(dims, g.By))
			case Share, ShareRate:
				gk := other.Fingerprint()
				grp := groups[gk]
				if grp == nil {
					grp = shareGroup(rule, dimValues(dims, g.By), *g)
					grp.Total *= weight * per
					groups[gk] = grp
				}
				s.Group = grp
				s.Index = indexOf(dimValues(dims, g.By), c.value(g.By))
			}
			st.Series = append(st.Series, s)
			count++
		}
	}
	return count, nil
}

// likeEntity returns the first of the entities that agrees with e on every
// attribute the two have in common, or nil.
func likeEntity(ents []*entity, e *entity) *entity {
	has := func(key string) (string, bool) {
		if v, ok := e.attrs.Get(key); ok {
			return v, true
		}
		return e.point.Get(key)
	}
	for _, te := range ents {
		ok := true
		for _, set := range []kv.Set{te.attrs, te.point} {
			for _, a := range set {
				if v, both := has(a.Key); both && v != a.Value {
					ok = false
				}
			}
		}
		if ok {
			return te
		}
	}
	return nil
}

// tieTwins finishes the series that follow another metric's, once every
// metric of the emitter is planned: a twin has the seed of the series it
// follows, which is how the two are found.
//
// A twin moves as what it follows does: it takes that series' load and
// noise where its own rule gives none, so that a counter beside a histogram
// counts what the histogram observes without the rule repeating either. A
// counter of what a distribution observes is not multiplied by a slow or a
// saturated incident, which the distribution answers with longer
// observations and not with more. And a counter with an `each` that follows
// a gauge adds up what the gauge reads.
func (p *planner) tieTwins(ic *instCtx) {
	if len(ic.twins) == 0 {
		return
	}
	roots := map[uint64]*Series{}
	planned := map[string]bool{}
	// gauges are the series a counter may be asked to add up, by metric.
	gauges := map[string]map[uint64]*Series{}
	for _, s := range ic.twins {
		if s.addsUp != "" && gauges[s.addsUp] == nil {
			gauges[s.addsUp] = map[uint64]*Series{}
		}
	}
	for _, s := range ic.series {
		if of := gauges[s.Metric.Name]; of != nil && of[s.Seed] == nil {
			of[s.Seed] = s
		}
		if s.twin == "" {
			planned[s.Metric.Name] = true
			if roots[s.Seed] == nil {
				roots[s.Seed] = s
			}
		}
	}
	type loose struct {
		n       int
		example string
	}
	var names []string
	alone := map[string]*loose{}
	tied := map[string]bool{}
	for _, s := range ic.twins {
		root := roots[s.Seed]
		if root != nil && root.Metric.Name == s.twin {
			tied[s.Metric.Name+" "+s.twin] = true
		}
		if root == nil || root.Metric.Name != s.twin {
			if planned[s.twin] {
				k := s.Metric.Name + " " + s.twin
				l := alone[k]
				if l == nil {
					l = &loose{example: setText(s.Attrs)}
					alone[k] = l
					names = append(names, k)
				}
				l.n++
			}
			continue
		}
		rm := &root.Model
		counts := func(k ModelKind) bool { return k == Rate || k == Distribution }
		levels := func(k ModelKind) bool { return k == Level || k == Ratio }
		k := s.Model.Kind
		if counts(k) && counts(rm.Kind) || levels(k) && levels(rm.Kind) {
			if !s.ownLoad {
				s.Model.Load = rm.Load
				if s.perCall {
					s.Model.SurgeLoad = rm.Load
				}
			}
			if !s.ownNoise {
				s.Model.Noise = rm.Noise
			}
		}
		if k == Rate && rm.Kind == Distribution {
			s.Model.Counts = true
		}
		if r := s.Model.Role; k == Rate && s.Model.Each > 0 && counts(rm.Kind) && !countsThings(s.Metric.UnitStr) &&
			(r == RoleLatency || r == RoleSaturation) && (rm.Kind == Distribution || rm.Role != r) {
			// An amount (time, bytes) for each event of a count that a
			// slow or a saturated incident does not add to: the incident
			// makes each event's amount larger (the time a statement
			// takes), and the amount still only moves when the count does.
			// A number of things for each event (a cycle for every two
			// pauses) stays what it is.
			s.Model.EachRole = true
		}
		if s.addsUp != "" {
			// The gauge named, which has the seed too when it is itself a
			// twin of what this series follows.
			if of := gauges[s.addsUp][s.Seed]; of != nil {
				switch of.Model.Kind {
				case Constant, Level, Ratio:
					s.Of = of
				default:
					p.warnOnce("unit %s: metric %s: adds_up names %s, whose model is %s; only what a gauge reads (a constant, a level or a ratio) can be added up",
						ic.unit.ID, s.Metric.Name, s.addsUp, of.Model.Kind)
				}
			}
		}
	}
	for _, k := range names {
		if tied[k] {
			// Some of the metric's series follow and some have nothing to:
			// a histogram of all runs beside a count of the failed ones.
			continue
		}
		l := alone[k]
		metric, twin, _ := strings.Cut(k, " ")
		p.warnOnce("unit %s: metric %s is a twin of %s, but none of its series has one of that metric's to follow (the first has %s): a series follows the one that has the same values for the attributes the two metrics share, reported by the same entity",
			ic.unit.ID, metric, twin, l.example)
	}
}

// countsThings reports whether a unit of measure counts things ({request},
// 1) and does not measure an amount (s, By).
func countsThings(unit string) bool {
	return unit == "" || unit == "1" || strings.HasPrefix(unit, "{")
}

// setText writes an attribute set for a message.
func setText(set kv.Set) string {
	if len(set) == 0 {
		return "no attributes"
	}
	parts := make([]string, len(set))
	for i, a := range set {
		parts[i] = a.Key + "=" + a.Value
	}
	return strings.Join(parts, ", ")
}

// present is an attribute set without the attributes a rule left off these
// series (see absent).
func present(set kv.Set) kv.Set {
	for i := range set {
		if set[i].Value != absent {
			continue
		}
		out := make(kv.Set, 0, len(set)-1)
		for _, a := range set {
			if a.Value != absent {
				out = append(out, a)
			}
		}
		return out
	}
	return set
}

// seedSet is the part of a series' attributes its random stream is named
// by: the ones it carries (not the ones its rule left off), and of those,
// for a twin, the ones its twin has too.
func seedSet(set kv.Set, twinAttrs map[string]bool) kv.Set {
	set = present(set)
	if twinAttrs == nil {
		return set
	}
	var out kv.Set
	for _, a := range set {
		if twinAttrs[a.Key] {
			out = append(out, a)
		}
	}
	return out
}

// checkSlack rejects a split whose slack names none of its parts.
func checkSlack(rule *MetricRule, g *guess, parts []string) error {
	if (g.Kind == Share || g.Kind == ShareRate) && rule != nil && rule.Slack != "" && rule.Slack != noSlack &&
		!contains(parts, rule.Slack) {
		return fmt.Errorf("slack names %q, which is not a value of %s; write slack: %s for a split in which no part takes the rest",
			rule.Slack, g.By, noSlack)
	}
	return nil
}

// splits reports whether a model shares something out between the values of
// an attribute.
func splits(k ModelKind) bool { return k == Share || k == ShareRate || k == State }

// caseRules works out what the cases of a metric's rule make of the rule
// for each of the metric's series.
type caseRules struct {
	p    *planner
	ic   *instCtx
	rule *MetricRule
	// g0 is what the heuristics guessed and g what the rule alone made of
	// it: the model of a series no case matches.
	g0 guess
	g  *guess
	// hist says the metric is a histogram, and parts are the values of the
	// attribute its model splits by.
	hist  bool
	parts []string
	// done holds the outcomes so far, by which cases matched, and none the
	// outcome when none did.
	done map[string]*caseRule
	none *caseRule
}

// caseRule is a rule with some of its cases applied, and the model that
// makes.
type caseRule struct {
	rule *MetricRule
	g    guess
	ids  string
	own  caseOwn
}

// caseOwn says which numbers of a series a case gave, by listing for each
// the attributes that case goes by: weights on those attributes do not
// scale the number, which was written for exactly the series it is on.
type caseOwn struct {
	base, surge, jitter, plus map[string]bool
}

// attrWeight is the weight an attribute's value gives a series.
type attrWeight struct {
	name string
	w    float64
}

// of returns the rule and model of the series with these attributes that
// this emitter reports.
func (cr *caseRules) of(attrs kv.Set, em *Emitter) (*caseRule, error) {
	var matched []int
	for n, c := range cr.rule.Cases {
		ok := true
		for name, want := range c.When {
			cr.p.use(c, "tried:"+name)
			v, has := attrs.Get(name)
			if has && name == cr.g.By {
				return nil, fmt.Errorf("case %d: when names %s, which the %s model splits by; a case is for a whole split, not one part of it",
					n+1, name, cr.g.Kind)
			}
			if !has {
				v, has = em.Resource.Get(name)
			}
			if !has {
				v, has = cr.ic.vars[name]
			}
			if !has {
				ok = false
				continue
			}
			cr.p.use(c, "name:"+name)
			if !want.accepts(v) {
				ok = false
			}
		}
		if ok {
			cr.p.use(c, "matched")
			matched = append(matched, n)
		}
	}
	if len(matched) == 0 {
		if cr.none == nil {
			cr.none = &caseRule{rule: cr.rule, g: *cr.g}
		}
		return cr.none, nil
	}
	ids := ""
	for i, n := range matched {
		if i > 0 {
			ids += "+"
		}
		ids += strconv.Itoa(n + 1)
	}
	if r := cr.done[ids]; r != nil {
		return r, nil
	}
	rule := cr.rule
	out := &caseRule{g: cr.g0, ids: ids}
	for _, n := range matched {
		c := cr.rule.Cases[n]
		rule = withCase(rule, c)
		names := make(map[string]bool, len(c.When))
		for name := range c.When {
			names[name] = true
		}
		if c.Base != nil || c.Value != nil || c.Total != nil {
			out.own.base = names
		}
		if c.Surge != nil {
			out.own.surge = names
		}
		if c.Jitter != nil {
			out.own.jitter = names
		}
		if c.Plus != nil {
			out.own.plus = names
		}
	}
	out.rule = rule
	if err := applyRule(&out.g, rule); err != nil {
		return nil, fmt.Errorf("case %s: %w", ids, err)
	}
	// What is decided for the metric as a whole stays as it is. An
	// instrument has one set of buckets, whatever its series observe.
	out.g.Bounds = cr.g.Bounds
	if out.g.Kind != cr.g.Kind && (splits(out.g.Kind) || splits(cr.g.Kind)) || out.g.By != cr.g.By {
		return nil, fmt.Errorf("case %s: the %s model cannot stand in for the %s model of the rule: whether a metric is a split, and of what kind, is decided for the metric as a whole",
			ids, out.g.Kind, cr.g.Kind)
	}
	if cr.hist && out.g.Kind != Distribution {
		return nil, fmt.Errorf("case %s: the metric is a histogram, which the %s model cannot fill", ids, out.g.Kind)
	}
	if err := checkSlack(rule, &out.g, cr.parts); err != nil {
		return nil, fmt.Errorf("case %s: %w", ids, err)
	}
	cr.done[ids] = out
	return out, nil
}

// namesAttr reports whether an overlay gives values to an attribute of a
// metric: in the rule's attrs or rows, or in the overlay's dimensions.
func namesAttr(ov *Overlay, rule *MetricRule, name string) bool {
	if rule != nil {
		if _, ok := rule.Attrs[name]; ok {
			return true
		}
		for _, row := range rule.Rows {
			if _, ok := row[name]; ok {
				return true
			}
		}
	}
	return ov != nil && ov.Dimensions[name] != nil
}

// rowValues lists the values a rule's rows give an attribute, each once, in
// the order of the rows.
func rowValues(rows []Row, name string, vars map[string]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, row := range rows {
		v, ok := row[name]
		if !ok {
			continue
		}
		if v = expand(v, vars, nil); !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// combos lists the attribute combinations a metric is reported with: the
// cross product of its attributes' values, except that attributes a rule's
// rows tie together only appear in the combinations the rows give.
func (p *planner) combos(ic *instCtx, dims []dim, rule *MetricRule, by string) []combo {
	limit := p.spec.Limits.SeriesPerMetric
	if rule == nil || len(rule.Rows) == 0 {
		return product(dims, by, limit)
	}
	// The attributes of this metric that the rows speak for.
	var tied []string
	var free []dim
	for _, d := range dims {
		named := false
		for _, row := range rule.Rows {
			if _, ok := row[d.name]; ok {
				named = true
				break
			}
		}
		if named {
			tied = append(tied, d.name)
		} else {
			free = append(free, d)
		}
	}
	if len(tied) == 0 {
		return product(dims, by, limit)
	}
	var rows []kv.Set
	seen := map[string]bool{}
	for _, row := range rule.Rows {
		set := make(kv.Set, 0, len(tied))
		for _, name := range tied {
			v, ok := row[name]
			if !ok {
				set = nil
				break
			}
			set = append(set, kv.KV{Key: name, Value: expand(v, ic.vars, nil)})
		}
		if set == nil {
			continue // the row does not cover this metric
		}
		if fp := set.Fingerprint(); !seen[fp] {
			seen[fp] = true
			rows = append(rows, set)
		}
	}
	if len(rows) == 0 {
		return product(dims, by, limit)
	}
	if len(rows) > limit {
		rows = rows[:limit]
	}
	rest := product(free, by, max(limit/len(rows), 1))
	out := make([]combo, 0, len(rows)*len(rest))
	for _, row := range rows {
		for _, c := range rest {
			set := make(kv.Set, 0, len(row)+len(c.set))
			set = append(append(set, row...), c.set...)
			set.Sort()
			out = append(out, combo{set: set})
		}
	}
	return out
}

// perFactor is the property of the reporting entity a rule scales by.
func perFactor(rule *MetricRule, e *entity, ic *instCtx) float64 {
	if rule == nil || rule.Per == "" || rule.Per == "none" {
		return 1
	}
	if rule.Per == "calls" || rule.Per == "failures" || rule.Per == "successes" {
		return ic.calls * e.share
	}
	n := e.node
	if n == nil {
		n = ic.node
	}
	if n == nil {
		return 1
	}
	switch rule.Per {
	case "cpu":
		return float64(n.CPUs)
	case "memory":
		return float64(n.MemBytes)
	case "disk":
		return float64(n.DiskBytes)
	}
	return 1
}

// applyRule overlays a metric rule on the heuristics' guess.
func applyRule(g *guess, r *MetricRule) error {
	if r == nil {
		return nil
	}
	model := r.Model
	if model == "" && r.Value != nil {
		// A value is what something that does not change is.
		model = "constant"
	}
	if model != "" {
		k := modelKinds[model]
		if k != g.Kind {
			// A different model starts from that model's own defaults.
			scale, base, by := g.Scale, g.Base, g.By
			g.Model = Model{Kind: k, Scale: scale, Base: base}
			g.By, g.Ceil = by, 0
			switch k {
			case Constant, State, Uptime, Timestamp:
				g.Spread = 0
			case Age:
				// With a base, so many a second pile up, as busy as it is.
				g.Spread, g.Base, g.Load = 0, 0, 1
			case Level:
				g.Load, g.Noise, g.Spread = 0.6, 0.06, 0.5
			case Ratio:
				g.Load, g.Noise, g.Spread, g.Max = 0.7, 0.05, 0.3, 1
			case Rate:
				g.Load, g.Noise, g.Spread = 0.9, 0.05, 0.7
			case Share, ShareRate:
				g.Load, g.Noise, g.Spread = 0.5, 0.04, 0
			case Distribution:
				g.Load, g.Spread, g.Sigma, g.Bounds = 0.9, 0.6, 0.85, defaultBounds
			}
			switch k {
			case Share, ShareRate, State:
			default:
				// The attribute the heuristics split by is an ordinary
				// attribute of a model that splits nothing: every value
				// of it is a series of its own, sized by its weight.
				g.By = ""
			}
		}
	}
	if r.Value != nil {
		g.Base, g.explicit = float64(*r.Value), true
	}
	if r.Base != nil {
		g.Base, g.explicit = float64(*r.Base), true
	}
	if g.explicit {
		// The heuristics' ceiling belongs to the heuristics' size. A number
		// an overlay wrote has the limits the overlay gives it and no others.
		g.Ceil = 0
	}
	if r.Total != nil {
		g.Base = float64(*r.Total)
	}
	if r.Spread != nil {
		g.Spread = *r.Spread
	} else if r.Value != nil || r.Base != nil || r.Total != nil {
		// A number written in an overlay means what it says: sibling series
		// only differ from it when the overlay asks for a spread.
		g.Spread = 0
	}
	if r.Load != nil {
		g.Load = *r.Load
	}
	if r.Noise != nil {
		g.Noise = *r.Noise
	}
	if r.Min != nil {
		g.Min = float64(*r.Min)
	}
	if r.Max != nil {
		// A limit the overlay gives replaces the heuristics' ceiling, and
		// `max: 0` removes it.
		g.Max, g.Ceil = float64(*r.Max), 0
	}
	if r.Role != "" {
		g.Role = roles[r.Role]
		if g.Role == RoleErrors && g.ErrBase == 0 {
			g.ErrBase = 0.02
		}
	}
	// Counting the calls that fail, or the ones that do not, is a role of
	// its own; what it is measured against is worked out per series.
	if _, role, _ := failScale(r.Per, 0); role != RoleNone {
		g.Role = role
	}
	if r.Surge != nil {
		g.Surge = float64(*r.Surge)
	}
	if r.Jitter != nil {
		g.Jitter = float64(*r.Jitter)
	}
	if r.Plus != nil {
		g.Plus = float64(*r.Plus)
	}
	if r.Each != nil {
		g.Each = float64(*r.Each)
	}
	if r.By != "" {
		g.By = r.By
	}
	if r.Median != nil {
		g.Median, g.exactMedian = float64(*r.Median), true
	}
	bounds := r.bounds()
	if bounds != nil {
		if g.Kind != Distribution {
			return fmt.Errorf("bounds are the buckets of a distribution; the model is %s", g.Kind)
		}
		g.Bounds = bounds
	}
	if r.Sigma != nil {
		g.Sigma = *r.Sigma
	}
	if r.Period != nil {
		g.Period = float64(*r.Period)
	}
	switch g.Kind {
	case Share, ShareRate, State:
		if g.By == "" {
			return fmt.Errorf("model %s needs `by`: the attribute that names the parts", g.Kind)
		}
	case Distribution:
		if g.Median <= 0 {
			return fmt.Errorf("model distribution needs a positive median")
		}
		if r.Sigma != nil && g.Sigma <= 0 {
			// No scatter at all: every observation is the median. (A
			// sigma nobody gave is the usual scatter instead.)
			g.Sigma = 1e-9
		}
		if g.Bounds == nil {
			g.Bounds = defaultBounds
		}
		if r.Median != nil && bounds == nil && !g.advised {
			// Boundaries that suit the typical value the overlay gave.
			if g.timeUnit {
				g.Bounds = timeBounds(g.name, g.Median/g.Scale, g.Scale)
			} else {
				g.Bounds = fitScale(g.Bounds, g.Median, g.Sigma)
			}
		}
	case Ratio:
		if g.Max <= 0 {
			g.Max = 1
		}
	case Age:
		if g.Period <= 0 {
			// Hourly, when the overlay does not say how often it happens.
			g.Period = 3600
		}
	}
	if g.Surge != 0 {
		switch g.Kind {
		case Level, Ratio:
		case Rate, Distribution:
			if g.Surge < 0 {
				return fmt.Errorf("a negative surge is for a level or a ratio; a %s only counts up", g.Kind)
			}
		default:
			return fmt.Errorf("surge is for a level, a ratio, a rate or a distribution; the model is %s", g.Kind)
		}
		if g.Role == RoleNone {
			return fmt.Errorf("surge needs a role, which says what kind of incident brings it on")
		}
	}
	if g.Jitter != 0 && g.Kind != Level {
		return fmt.Errorf("jitter is for a level; the model is %s", g.Kind)
	}
	if r.Noise != nil && *r.Noise != 0 && g.Kind == Age {
		return fmt.Errorf("noise is not for an age, which is the time since something last happened, or what has piled up since: it climbs steadily until it happens again")
	}
	if g.Each != 0 && g.Kind != Rate {
		return fmt.Errorf("each is for a rate: so much for every event it counts; the model is %s", g.Kind)
	}
	if g.Plus != 0 && g.Kind != Level && g.Kind != Rate && g.Kind != Distribution {
		return fmt.Errorf("plus is for a level, a rate or a distribution; the model is %s", g.Kind)
	}
	return nil
}

// currentState picks which state of a one-hot indicator is on.
func currentState(rule *MetricRule, values []string) string {
	if rule != nil && rule.Current != "" {
		return rule.Current
	}
	for _, h := range healthyStates {
		for _, v := range values {
			if strings.EqualFold(v, h) {
				return v
			}
		}
	}
	if len(values) > 0 {
		return values[0]
	}
	return ""
}

// shareGroup builds the split of a total between the values of a state
// attribute.
func shareGroup(rule *MetricRule, values []string, g guess) *ShareGroup {
	grp := &ShareGroup{Total: g.Base, Shares: make([]float64, len(values)), Busy: make([]bool, len(values)),
		Slack: -1, Load: g.Load, Noise: g.Noise}
	slack := ""
	if rule != nil {
		slack = rule.Slack
		grp.Steady = rule.Role == "none"
	}
	unknown := 0
	sum := 0.0
	// slackShare is the part the overlay gave the slack member itself, when
	// it named it among the shares.
	slackShare := 0.0
	for i, v := range values {
		key := strings.ToLower(v)
		switch {
		case rule != nil && rule.Shares != nil:
			if s, ok := rule.Shares[v]; ok {
				grp.Shares[i], grp.Busy[i] = s, true
			}
		default:
			if s, ok := stateShare[key]; ok {
				grp.Shares[i], grp.Busy[i] = s.share, s.busy
			} else if !contains(slackStates, key) {
				grp.Shares[i] = -1 // decided below
				unknown++
			}
		}
		if (slack != "" && v == slack) || (slack == "" && grp.Slack < 0 && contains(slackStates, key)) {
			grp.Slack = i
			if rule != nil && rule.Shares != nil && grp.Shares[i] > 0 {
				slackShare = grp.Shares[i]
			}
			grp.Shares[i], grp.Busy[i] = 0, false
		}
		if grp.Shares[i] > 0 {
			sum += grp.Shares[i]
		}
	}
	// States the table does not know share what is left, or half of it when
	// a slack state is there to take the rest.
	if unknown > 0 {
		left := math.Max(0.1, 1-sum)
		if grp.Slack >= 0 {
			left /= 2
		}
		for i := range grp.Shares {
			if grp.Shares[i] < 0 {
				grp.Shares[i] = left / float64(unknown)
				grp.Busy[i] = grp.Slack >= 0
			}
		}
		sum += left
	}
	switch {
	case grp.Slack < 0 && sum > 0:
		// No slack: the parts always add up to the total.
		for i := range grp.Shares {
			grp.Shares[i] /= sum
			grp.Busy[i] = false
		}
	case slackShare > 0:
		// The overlay sized every part, the slack member's too: the parts
		// are in the proportions it wrote, whatever they add up to, and the
		// slack member rests at its own.
		for i := range grp.Shares {
			grp.Shares[i] /= sum + slackShare
		}
	case sum > 0.95:
		for i := range grp.Shares {
			grp.Shares[i] *= 0.95 / sum
		}
	}
	return grp
}

// combo is one combination of attribute values.
type combo struct {
	set kv.Set
}

func (c combo) value(name string) string { return c.set.Value(name) }

func (c combo) without(name string) kv.Set {
	if name == "" {
		return c.set
	}
	out := make(kv.Set, 0, len(c.set))
	for _, e := range c.set {
		if e.Key != name {
			out = append(out, e)
		}
	}
	return out
}

// product returns the combinations of the dimensions' values, at most limit
// of them. When there are too many, values are dropped from the end of the
// largest dimension first; the dimension named keep is trimmed last, because
// a split by state is only meaningful with all its states.
func product(dims []dim, keep string, limit int) []combo {
	sizes := make([]int, len(dims))
	total := 1
	for i, d := range dims {
		sizes[i] = len(d.values)
		total *= sizes[i]
	}
	for total > limit {
		big := -1
		for i := range dims {
			if sizes[i] > 1 && dims[i].name != keep && (big < 0 || sizes[i] > sizes[big]) {
				big = i
			}
		}
		if big < 0 {
			for i := range dims {
				if sizes[i] > 1 {
					big = i
				}
			}
			if big < 0 {
				break
			}
		}
		total = total / sizes[big] * (sizes[big] - 1)
		sizes[big]--
	}
	out := []combo{{}}
	for i, d := range dims {
		next := make([]combo, 0, len(out)*sizes[i])
		for _, c := range out {
			for _, v := range d.values[:sizes[i]] {
				set := make(kv.Set, len(c.set), len(c.set)+1)
				copy(set, c.set)
				next = append(next, combo{set: append(set, kv.KV{Key: d.name, Value: v})})
			}
		}
		out = next
	}
	for i := range out {
		out[i].set.Sort()
	}
	return out
}

func hasDim(dims []dim, name string) bool {
	for _, d := range dims {
		if d.name == name {
			return true
		}
	}
	return false
}

func dimValues(dims []dim, name string) []string {
	for _, d := range dims {
		if d.name == name {
			return d.values
		}
	}
	return nil
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return 0
}
