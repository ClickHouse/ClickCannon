package plan

import (
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

var testStart = time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

// testPlan plans a run of the default spec with only the named units on (all
// of them when units is nil). overlays, when not nil, replace the built-in
// overlays: unit id to YAML.
func testPlan(t *testing.T, units []string, overlays map[string]string, edit ...func(*spec.Spec)) *Plan {
	t.Helper()
	p, err := tryPlan(t, units, overlays, edit...)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return p
}

func tryPlan(t *testing.T, units []string, overlays map[string]string, edit ...func(*spec.Spec)) (*Plan, error) {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	sp := spec.Default(cat)
	sp.Incidents = nil
	if units != nil {
		on := map[string]bool{}
		for _, u := range units {
			if cat.Unit(u) == nil {
				t.Fatalf("no unit %q in the catalog", u)
			}
			on[u] = true
		}
		for id, u := range sp.Units {
			v := on[id]
			u.Enabled = &v
		}
	}
	for _, f := range edit {
		f(sp)
	}
	topo, err := world.DefaultTopology()
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	w, err := world.Build("plan-test", sp.World, sp.Load, sp.Incidents, topo, testStart, testStart.Add(time.Hour))
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	var ovs map[string]*Overlay
	if overlays != nil {
		ovs = map[string]*Overlay{}
		for unit, y := range overlays {
			o, err := ParseOverlay([]byte(y))
			if err != nil {
				t.Fatalf("overlay %s: %v", unit, err)
			}
			ovs[unit] = o
		}
	}
	return Build(Options{Catalog: cat, Spec: sp, World: w, Overlays: ovs})
}

// tryPlanWith is tryPlan for overlays that are already parsed.
func tryPlanWith(t *testing.T, units []string, ovs map[string]*Overlay) (*Plan, error) {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	sp := spec.Default(cat)
	sp.Incidents = nil
	on := map[string]bool{}
	for _, u := range units {
		on[u] = true
	}
	for id, u := range sp.Units {
		v := on[id]
		u.Enabled = &v
	}
	topo, err := world.DefaultTopology()
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	w, err := world.Build("plan-test", sp.World, sp.Load, sp.Incidents, topo, testStart, testStart.Add(time.Hour))
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	return Build(Options{Catalog: cat, Spec: sp, World: w, Overlays: ovs})
}

// seriesOf returns the planned series of a metric, in plan order.
func seriesOf(p *Plan, metric string) []*Series {
	var out []*Series
	for _, st := range p.Streams {
		for _, s := range st.Series {
			if s.Metric.Name == metric {
				out = append(out, s)
			}
		}
	}
	return out
}

// values returns the distinct values of an attribute over some series, looked
// for on the data point first and then on the resource, sorted.
func values(series []*Series, attr string) []string {
	seen := map[string]bool{}
	for _, s := range series {
		if v, ok := s.Attrs.Get(attr); ok {
			seen[v] = true
		} else if v, ok := s.Emitter.Resource.Get(attr); ok {
			seen[v] = true
		}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// unfilled reports whether a planned value still holds a placeholder the
// planner should have filled: an instance variable or an attribute of the
// reporting entity. Braces of other kinds are legitimate values ("/orders/{id}"
// is a route).
func unfilled(v string) bool {
	for {
		i := strings.IndexByte(v, '{')
		if i < 0 {
			return false
		}
		j := strings.IndexByte(v[i:], '}')
		if j < 0 {
			return false
		}
		switch name := v[i+1 : i+j]; {
		case strings.Contains(name, "."):
			return true
		case name == "instance", name == "address", name == "port", name == "i", name == "node",
			name == "cluster", name == "env", name == "region", name == "version":
			return true
		}
		v = v[i+j+1:]
	}
}

func warningsWith(p *Plan, sub string) []string {
	var out []string
	for _, w := range p.Warnings {
		if strings.Contains(w, sub) {
			out = append(out, w)
		}
	}
	return out
}

func wantValues(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	got = append([]string(nil), got...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

// The default spec with the built-in overlays plans cleanly: nothing to warn
// about, every enabled metric reported by something, and no time series
// planned twice.
func TestDefaultPlan(t *testing.T) {
	p := testPlan(t, nil, nil)
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	for _, u := range p.Units {
		for _, s := range u.Silent {
			t.Errorf("unit %s: %s", u.Unit, s)
		}
		if u.Enabled > 0 && u.Series == 0 {
			t.Errorf("unit %s has %d metrics enabled and no series", u.Unit, u.Enabled)
		}
	}
	if p.Series < 10000 {
		t.Errorf("suspiciously few series: %d", p.Series)
	}

	type id struct {
		name  string
		em    *Emitter
		attrs string
	}
	seen := map[id]string{}
	for _, st := range p.Streams {
		if st.Interval <= 0 {
			t.Fatalf("a stream of unit %s has interval %d", st.Unit, st.Interval)
		}
		for _, s := range st.Series {
			k := id{s.Metric.Name, s.Emitter, s.Attrs.Fingerprint()}
			if other, dup := seen[k]; dup {
				t.Errorf("series %s %v of unit %s is planned twice (also by unit %s) under resource %v",
					s.Metric.Name, s.Attrs, st.Unit, other, s.Emitter.Resource)
			}
			seen[k] = st.Unit
			if strings.Contains(s.Metric.Name, "@") {
				t.Errorf("metric name %q carries a form suffix", s.Metric.Name)
			}
			for _, a := range s.Attrs {
				if unfilled(a.Value) {
					t.Errorf("%s: attribute %s=%q has an unfilled placeholder", s.Metric.Name, a.Key, a.Value)
				}
			}
			for _, a := range s.Emitter.Resource {
				if unfilled(a.Value) {
					t.Errorf("%s: resource attribute %s=%q has an unfilled placeholder", s.Metric.Name, a.Key, a.Value)
				}
			}
			m := &s.Model
			for name, v := range map[string]float64{"base": m.Base, "min": m.Min, "max": m.Max, "load": m.Load, "noise": m.Noise, "median": m.Median} {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					t.Errorf("%s: model %s is %v", s.Metric.Name, name, v)
				}
			}
			if m.Base < 0 && m.Kind != Level && m.Kind != Constant {
				t.Errorf("%s: %s model with negative base %v", s.Metric.Name, m.Kind, m.Base)
			}
			if (m.Kind == Share || m.Kind == ShareRate) && s.Group == nil {
				t.Errorf("%s: %s model without a group", s.Metric.Name, m.Kind)
			}
		}
	}
	for _, l := range p.Logs {
		// A line is written at rest, or an incident brings it on.
		if l.Rate < 0 || l.Surge < 0 || (l.Rate == 0 && l.Surge == 0) ||
			math.IsNaN(l.Rate+l.Surge) || math.IsInf(l.Rate+l.Surge, 0) {
			t.Errorf("log source %s of unit %s has rate %v and surge %v", l.Label, l.Unit, l.Rate, l.Surge)
		}
		if l.EventName == "" && len(l.Body) == 0 {
			t.Errorf("log source %s of unit %s has no body", l.Label, l.Unit)
		}
	}
}

// Planning is a pure function of its inputs.
func TestPlanIsDeterministic(t *testing.T) {
	units := []string{"postgresql", "nginx", "kafka", "host", "jvm", "otel", "http", "db"}
	a, b := testPlan(t, units, nil), testPlan(t, units, nil)
	if a.Series != b.Series || len(a.Streams) != len(b.Streams) || len(a.Logs) != len(b.Logs) {
		t.Fatalf("two plans differ in size: %d/%d/%d and %d/%d/%d", a.Series, len(a.Streams), len(a.Logs), b.Series, len(b.Streams), len(b.Logs))
	}
	for i, st := range a.Streams {
		ot := b.Streams[i]
		if st.Unit != ot.Unit || st.Seed != ot.Seed || len(st.Series) != len(ot.Series) {
			t.Fatalf("stream %d differs: %s/%d and %s/%d", i, st.Unit, len(st.Series), ot.Unit, len(ot.Series))
		}
		for j, s := range st.Series {
			o := ot.Series[j]
			if s.Metric.Name != o.Metric.Name || s.Seed != o.Seed || s.Model.Base != o.Model.Base ||
				s.Attrs.Fingerprint() != o.Attrs.Fingerprint() ||
				s.Emitter.Resource.Fingerprint() != o.Emitter.Resource.Fingerprint() {
				t.Fatalf("series %d of stream %d differs: %s %v and %s %v", j, i, s.Metric.Name, s.Attrs, o.Metric.Name, o.Attrs)
			}
		}
	}
	for i, l := range a.Logs {
		o := b.Logs[i]
		if l.Label != o.Label || l.Seed != o.Seed || l.Rate != o.Rate || strings.Join(l.Body, "\n") != strings.Join(o.Body, "\n") {
			t.Fatalf("log source %d differs: %s and %s", i, l.Label, o.Label)
		}
	}
}

const pgOverlay = `
unit: postgresql
entities:
  database:
    attrs:
      postgresql.database.name: {topology: namespaces, default: [shop]}
  table:
    in: database
    attrs:
      postgresql.table.name: {topology: collections, default: [orders], also: [audit_log]}
  standby:
    point: true
    attrs:
      replication_client: [10.0.21.14, 10.0.22.9]
scopes:
  - {prefix: postgresql.table., entity: table}
  - {prefix: postgresql.replication., entity: standby}
dimensions:
  db.namespace: ["{postgresql.database.name}"]
  db.collection.name: ["{postgresql.table.name}"]
defaults:
  entity: database
metrics:
  postgresql.connection.max: {entity: instance, value: 200}
  postgresql.table.count: {entity: database, model: constant, value: 23}
  postgresql.commits: {base: 1, per: calls}
  postgresql.rollbacks: {base: 1, per: calls, twin: postgresql.commits}
  postgresql.table.size: {model: level, base: 1G, spread: 1}
  postgresql.blocks_read: {entity: table}
  postgresql.operations: {entity: table}
  postgresql.rows: {entity: table}
  postgresql.sequential_scans: {entity: table}
  postgresql.index.*: {entity: table}
`

// Which entity reports a metric: its own entry, then the scope rules, then
// the overlay's default.
func TestEntityPrecedence(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": pgOverlay})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	// A scope rule beats the default.
	size := seriesOf(p, "postgresql.table.size")
	wantValues(t, "tables of postgresql.table.size", values(size, "postgresql.table.name"), "products", "stock_levels", "reservations", "audit_log")
	// The metric's own entry beats a scope rule that also matches its name.
	count := seriesOf(p, "postgresql.table.count")
	wantValues(t, "databases of postgresql.table.count", values(count, "postgresql.database.name"), "catalog", "inventory")
	if got := values(count, "postgresql.table.name"); len(got) != 0 {
		t.Errorf("postgresql.table.count is reported per table: %v", got)
	}
	// The default applies to the rest.
	wantValues(t, "databases of postgresql.commits", values(seriesOf(p, "postgresql.commits"), "postgresql.database.name"), "catalog", "inventory")
	// "instance" is the instance itself.
	max := seriesOf(p, "postgresql.connection.max")
	if len(max) != 1 {
		t.Fatalf("postgresql.connection.max: %d series, want 1", len(max))
	}
	if _, ok := max[0].Emitter.Resource.Get("postgresql.database.name"); ok {
		t.Errorf("postgresql.connection.max is reported per database")
	}
	if max[0].Model.Base != 200 {
		t.Errorf("postgresql.connection.max is %v, want exactly 200", max[0].Model.Base)
	}
}

// Entities named after the topology: the databases and tables the services
// use, nested correctly, plus what the overlay adds.
func TestTopologyValues(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": pgOverlay})
	byDB := map[string][]string{}
	for _, s := range seriesOf(p, "postgresql.table.size") {
		db := s.Emitter.Resource.Value("postgresql.database.name")
		byDB[db] = append(byDB[db], s.Emitter.Resource.Value("postgresql.table.name"))
	}
	for db := range byDB {
		sort.Strings(byDB[db])
	}
	wantValues(t, "tables of catalog", byDB["catalog"], "audit_log", "products")
	wantValues(t, "tables of inventory", byDB["inventory"], "audit_log", "reservations", "stock_levels")
	if len(byDB) != 2 {
		t.Errorf("databases: %v", byDB)
	}

	// A unit nothing in the topology uses falls back to the defaults.
	p = testPlan(t, []string{"couchdb"}, map[string]string{"couchdb": `
unit: couchdb
entities:
  db:
    attrs:
      couchdb.database.name: {topology: namespaces, default: [catalogue, sessions], also: [_users]}
defaults:
  entity: db
`})
	var all []*Series
	for _, st := range p.Streams {
		all = append(all, st.Series...)
	}
	if len(all) == 0 {
		t.Fatal("couchdb planned no series")
	}
	wantValues(t, "couchdb databases", values(all, "couchdb.database.name"), "catalogue", "sessions", "_users")
}

// `per: calls` hands the traffic the services send an instance to its parts
// in proportion to how much each is used.
func TestCallShares(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": pgOverlay})
	commits := seriesOf(p, "postgresql.commits")
	if len(commits) != 2 {
		t.Fatalf("postgresql.commits: %d series, want 2", len(commits))
	}
	total := 0.0
	rate := map[string]float64{}
	for _, s := range commits {
		total += s.Model.Base
		rate[s.Emitter.Resource.Value("postgresql.database.name")] = s.Model.Base
	}
	want := p.World.CallsPerSecond(p.World.Instance("postgresql", 0))
	if want <= 0 {
		t.Fatal("the default topology makes no postgresql calls")
	}
	if math.Abs(total-want)/want > 1e-9 {
		t.Errorf("commits across databases add up to %v a second, want the %v calls the services make", total, want)
	}
	if rate["catalog"] <= 0 || rate["inventory"] <= 0 || rate["catalog"] == rate["inventory"] {
		t.Errorf("databases do not get their own share of the calls: %v", rate)
	}

	// Three instances are one cluster and share the same traffic.
	p3 := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": pgOverlay}, func(s *spec.Spec) {
		s.Units["postgresql"].Instances = 3
	})
	total3 := 0.0
	for _, s := range seriesOf(p3, "postgresql.commits") {
		total3 += s.Model.Base
	}
	if n := len(seriesOf(p3, "postgresql.commits")); n != 6 {
		t.Errorf("three instances report %d commit series, want 6", n)
	}
	if math.Abs(total3-want)/want > 1e-9 {
		t.Errorf("three instances commit %v a second between them, want %v", total3, want)
	}
}

// A point entity puts its attributes on the data points, under its parent's
// resource.
func TestPointEntity(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": pgOverlay})
	delay := seriesOf(p, "postgresql.replication.data_delay")
	if len(delay) != 2 {
		t.Fatalf("postgresql.replication.data_delay: %d series, want one per standby", len(delay))
	}
	for _, s := range delay {
		if _, ok := s.Attrs.Get("replication_client"); !ok {
			t.Errorf("replication_client is not on the data point: %v", s.Attrs)
		}
		if _, ok := s.Emitter.Resource.Get("replication_client"); ok {
			t.Errorf("replication_client is on the resource: %v", s.Emitter.Resource)
		}
	}
	if delay[0].Emitter != delay[1].Emitter {
		t.Errorf("the two standbys are reported under different resources")
	}
}

// An explicit number is exact; a spread makes siblings differ; twins share a
// random stream.
func TestExplicitNumbers(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": pgOverlay})
	for _, s := range seriesOf(p, "postgresql.table.count") {
		if s.Model.Base != 23 {
			t.Errorf("postgresql.table.count is %v, want exactly 23", s.Model.Base)
		}
	}
	sizes := map[float64]bool{}
	for _, s := range seriesOf(p, "postgresql.table.size") {
		sizes[s.Model.Base] = true
	}
	if len(sizes) < 3 {
		t.Errorf("table sizes with spread 1 take only %d distinct values", len(sizes))
	}
	commits, rollbacks := seriesOf(p, "postgresql.commits"), seriesOf(p, "postgresql.rollbacks")
	if len(commits) == 0 || len(commits) != len(rollbacks) {
		t.Fatalf("commits %d series, rollbacks %d", len(commits), len(rollbacks))
	}
	for i := range commits {
		if commits[i].Seed != rollbacks[i].Seed {
			t.Errorf("twin series %d have different random streams", i)
		}
		if commits[i].Model.Base != rollbacks[i].Model.Base {
			t.Errorf("twin series %d have different rates: %v and %v", i, commits[i].Model.Base, rollbacks[i].Model.Base)
		}
	}
	if a, b := seriesOf(p, "postgresql.commits")[0], seriesOf(p, "postgresql.blks_hit")[0]; a.Seed == b.Seed {
		t.Error("unrelated metrics share a random stream")
	}
}

// Rows tie attribute values together; a metric with only some of the tied
// attributes uses that part of each row.
func TestRuleRows(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
dimensions:
  db.namespace: [shop]
defaults:
  entity: instance
metrics:
  postgresql.database.locks:
    rows:
      - {lock_type: relation, mode: AccessShareLock, relation: "16402"}
      - {lock_type: relation, mode: RowExclusiveLock, relation: "16402"}
      - {lock_type: transactionid, mode: ExclusiveLock, relation: "0"}
  postgresql.bgwriter.buffers.writes:
    attrs: {source: []}
`})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	locks := seriesOf(p, "postgresql.database.locks")
	var got []string
	for _, s := range locks {
		got = append(got, s.Attrs.Value("lock_type")+"/"+s.Attrs.Value("mode")+"/"+s.Attrs.Value("relation"))
	}
	sort.Strings(got)
	wantValues(t, "lock combinations", got, "relation/AccessShareLock/16402", "relation/RowExclusiveLock/16402", "transactionid/ExclusiveLock/0")
	// An empty list leaves the attribute off.
	writes := seriesOf(p, "postgresql.bgwriter.buffers.writes")
	if len(writes) != 1 {
		t.Fatalf("postgresql.bgwriter.buffers.writes: %d series, want 1", len(writes))
	}
	if _, ok := writes[0].Attrs.Get("source"); ok {
		t.Errorf("source is still reported: %v", writes[0].Attrs)
	}
}

// Entity rows list entities one by one.
func TestEntityRows(t *testing.T) {
	p := testPlan(t, []string{"kubernetes"}, map[string]string{"kubernetes": `
unit: kubernetes
entities:
  cronjob:
    rows:
      - {k8s.cronjob.name: nightly-report, k8s.cronjob.uid: 6f0c2a54-91f1-4f0e-9a0b-0d6f6c3c9a11, k8s.namespace.name: shop}
      - {k8s.cronjob.name: cart-cleanup, k8s.cronjob.uid: 0b1f7c1e-52a4-4b0e-8f65-3c0f1f1f7a22, k8s.namespace.name: shop}
scopes:
  - {prefix: k8s.cronjob., entity: cronjob}
`})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	jobs := seriesOf(p, "k8s.cronjob.active_jobs")
	if len(jobs) != 2 {
		t.Fatalf("k8s.cronjob.active_jobs: %d series, want one per cron job", len(jobs))
	}
	pairs := map[string]string{}
	for _, s := range jobs {
		pairs[s.Emitter.Resource.Value("k8s.cronjob.name")] = s.Emitter.Resource.Value("k8s.cronjob.uid")
	}
	if pairs["nightly-report"] != "6f0c2a54-91f1-4f0e-9a0b-0d6f6c3c9a11" || pairs["cart-cleanup"] != "0b1f7c1e-52a4-4b0e-8f65-3c0f1f1f7a22" {
		t.Errorf("cron job names and uids are not kept together: %v", pairs)
	}
}

// A second form of a metric is off unless asked for, and is reported under
// the metric's own name.
func TestMetricForms(t *testing.T) {
	const form = "process.cpu.time@v1"
	p := testPlan(t, []string{"host"}, nil)
	withMode := 0
	for _, s := range seriesOf(p, "process.cpu.time") {
		if _, ok := s.Attrs.Get("cpu.mode"); ok {
			withMode++
		}
	}
	if withMode != 0 {
		t.Errorf("%s is reported by default (%d series)", form, withMode)
	}
	if len(seriesOf(p, form)) != 0 {
		t.Errorf("series are named %s", form)
	}
	p = testPlan(t, []string{"host"}, nil, func(s *spec.Spec) { s.Units["host"].Metrics[form] = true })
	for _, s := range seriesOf(p, "process.cpu.time") {
		if _, ok := s.Attrs.Get("cpu.mode"); ok {
			withMode++
		}
	}
	if withMode == 0 {
		t.Errorf("%s switched on produced no series named process.cpu.time", form)
	}
	if len(seriesOf(p, form)) != 0 {
		t.Errorf("series are named %s", form)
	}
}

// Log lines can be written about the statements and requests of the
// topology.
func TestLogsFromTopology(t *testing.T) {
	p := testPlan(t, []string{"postgresql", "nginx", "couchdb"}, map[string]string{
		"postgresql": `
unit: postgresql
entities:
  database:
    attrs:
      postgresql.database.name: {topology: namespaces, default: [shop]}
defaults:
  entity: database
logs:
  - rate: 0.01
    per: calls
    entity: database
    from_topology: {stmt: statement, who: client}
    body: "{postgresql.database.name} {who}: {stmt}"
    attrs: {db.namespace: "{postgresql.database.name}", client: "{who}"}
`,
		"nginx": `
unit: nginx
logs:
  - rate: 1
    per: calls
    from_topology: {m: method, p: path, r: route}
    body: '"{m} {p}" route={r}'
    attrs: {http.request.method: "{m}", http.route: "{r}"}
`,
		"couchdb": `
unit: couchdb
logs:
  - rate: 0.5
    from_topology: {stmt: statement}
    rows: [{stmt: "GET /catalogue/_all_docs"}]
    body: "slow: {stmt}"
  - rate: 0.5
    from_topology: {stmt: statement}
    body: "never written: {stmt}"
`})
	// The line that finds nothing and has no rows is said to be so.
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "unit couchdb: log 2 is never written") {
		t.Errorf("warnings: %q", p.Warnings)
	}
	bodies := map[string][]string{}
	for _, l := range p.Logs {
		if l.EventName != "" {
			continue
		}
		key := l.Unit + "/" + l.Emitter.Resource.Value("service.instance.id") + "/" + l.Label
		bodies[key] = append(bodies[key], l.Body...)
		if l.Unit != "couchdb" {
			if !l.BodyRows || len(l.RowSets) != 1 || len(l.RowSets[0]) != len(l.Body) {
				t.Errorf("%s: bodies and attribute rows are not parallel", key)
			}
		}
	}
	// One source per database, each with its own database's statements.
	var pg []string
	for _, l := range p.Logs {
		if l.Unit == "postgresql" && l.EventName == "" {
			for i, b := range l.Body {
				pg = append(pg, b)
				db, _, _ := strings.Cut(b, " ")
				if got := l.RowSets[0][i].Value("db.namespace"); got != db {
					t.Errorf("line %q carries db.namespace=%q", b, got)
				}
				if strings.Contains(b, "{") && !strings.Contains(b, "$") {
					t.Errorf("unfilled placeholder in %q", b)
				}
			}
		}
	}
	joined := strings.Join(pg, "\n")
	for _, want := range []string{
		"catalog catalog-service: SELECT id, name, description, price_cents, currency, stock FROM products WHERE id = $1",
		"inventory inventory-service: UPDATE stock_levels SET reserved = reserved + $1 WHERE sku = $2",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("no postgresql line %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "catalog inventory-service") || strings.Contains(joined, "inventory catalog-service") {
		t.Errorf("a database reports another database's statements:\n%s", joined)
	}
	// Requests: the routes users ask for, with a path a client could send.
	var ng []string
	for k, b := range bodies {
		if strings.HasPrefix(k, "nginx/") {
			ng = append(ng, b...)
		}
	}
	joined = strings.Join(ng, "\n")
	for _, want := range []string{`"GET /" route=/`, `"POST /checkout" route=/checkout`, `"GET /products/{path.1=int:1000:99999}" route=/products/{id}`} {
		if !strings.Contains(joined, want) {
			t.Errorf("no nginx line %q in:\n%s", want, joined)
		}
	}
	// The busiest request is listed most often.
	if strings.Count(joined, `"GET /products/`) <= strings.Count(joined, `"POST /checkout"`) {
		t.Errorf("requests are not weighted by how often they happen:\n%s", joined)
	}
	// Nothing in the topology uses couchdb: the rows stand in, and a line
	// without rows is not written.
	var couch []string
	for k, b := range bodies {
		if strings.HasPrefix(k, "couchdb/") {
			couch = append(couch, b...)
		}
	}
	wantValues(t, "couchdb lines", couch, "slow: GET /catalogue/_all_docs")
}

// Event rules: rows from the topology, sets, and attributes left out.
func TestEventRules(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
events:
  db.server.query_sample:
    rate: 0.5
    from_topology:
      db.query.text: statement
      db.namespace: namespace
      postgresql.query_id: id_number
    rows:
      - {db.query.text: "SELECT 1", db.namespace: shop, postgresql.query_id: "1"}
    sets:
      wait:
        - {postgresql.state: active, postgresql.wait_event: ""}
        - {postgresql.state: idle in transaction, postgresql.wait_event: ClientRead}
      blocking:
        - {}
        - {postgresql.blocking.pids: "{int:1000:65000}"}
    attrs:
      user.name: [app]
      postgresql.client_hostname: []
`})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	var src *LogSource
	for _, l := range p.Logs {
		if l.EventName == "db.server.query_sample" {
			src = l
		}
	}
	if src == nil {
		t.Fatal("db.server.query_sample is not planned")
	}
	if src.Rate != 0.5 {
		t.Errorf("rate is %v, want 0.5", src.Rate)
	}
	if len(src.RowSets) != 3 {
		t.Fatalf("%d row sets, want the statements and the two named sets", len(src.RowSets))
	}
	ids := map[string]string{}
	for _, row := range src.RowSets[0] {
		text, id := row.Value("db.query.text"), row.Value("postgresql.query_id")
		if text == "" || id == "" || text == "SELECT 1" {
			t.Errorf("a statement row is not from the topology: %v", row)
		}
		if prev, ok := ids[text]; ok && prev != id {
			t.Errorf("statement %q has two ids", text)
		}
		ids[text] = id
	}
	if len(ids) < 3 {
		t.Errorf("only %d distinct statements", len(ids))
	}
	empty := 0
	for _, row := range src.RowSets[1] {
		if len(row) == 0 {
			empty++
		}
	}
	if len(src.RowSets[1]) != 2 || empty != 1 {
		t.Errorf("the blocking set should have one empty row of two: %v", src.RowSets[1])
	}
	for _, a := range src.Attrs {
		switch a.Key {
		case "postgresql.client_hostname":
			t.Errorf("an attribute with an empty list is still emitted: %v", a.Values)
		case "db.query.text", "postgresql.state", "postgresql.blocking.pids":
			t.Errorf("%s is filled independently as well as by a row", a.Key)
		case "user.name":
			wantValues(t, "user.name", a.Values, "app")
		}
	}
}

// The lint catches overlay entries that match nothing.
func TestLint(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
entities:
  database:
    attrs: {postgresql.database.name: [shop]}
  orphan:
    attrs: {postgresql.schema.name: [public]}
scopes:
  - {prefix: postgresql.nothing., entity: database}
dimensions:
  no.such.attribute: [a]
defaults:
  entity: database
metrics:
  postgresql.comits: {base: 1}
  postgresql.commits: {attrs: {nope: [x]}, weights: {state: {idle: 2}}, twin: postgresql.no_such_metric}
  postgresql.database.locks:
    rows: [{lock_type: relation, colour: red}]
events:
  db.server.no_such_event: {rate: 1}
logs:
  - rate: 1
    from_topology: {stmt: statement}
    rows: [{stmt: x}]
    body: "no placeholder here"
`})
	for _, want := range []string{
		`"postgresql.comits" matches no metric`,
		`attrs names "nope"`,
		`weights names "state"`,
		`rows names "colour"`,
		`twin names "postgresql.no_such_metric"`,
		`"no.such.attribute" is not an attribute`,
		`no event "db.server.no_such_event"`,
		`no metric of the unit starts with "postgresql.nothing."`,
		`nothing is reported about "orphan"`,
		`from_topology defines "stmt"`,
	} {
		if len(warningsWith(p, want)) == 0 {
			t.Errorf("no warning containing %q in:\n  %s", want, strings.Join(p.Warnings, "\n  "))
		}
	}
	// A placeholder that names nothing the entity has.
	p = testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
dimensions:
  db.namespace: ["{postgresql.no_such.name}"]
`})
	if len(warningsWith(p, "the placeholder names nothing its entity has")) == 0 {
		t.Errorf("no warning about an unresolved placeholder in:\n  %s", strings.Join(p.Warnings, "\n  "))
	}
}

func TestParseOverlayErrors(t *testing.T) {
	cases := map[string]string{
		"unit is not set":                                `emitter: instance`,
		"emitter must be":                                "unit: x\nemitter: cloud",
		"uses and languages only apply":                  "unit: x\nuses: db",
		"unknown language":                               "unit: x\nemitter: service\nlanguages: [cobol]",
		"needs attrs, rows or world":                     "unit: x\nentities: {e: {in: instance}}",
		"world cannot be combined":                       "unit: x\nentities: {e: {world: node, point: true}}",
		"which is not defined":                           "unit: x\nentities: {e: {in: nope, attrs: {a: [b]}}}",
		"does not name the same attributes":              "unit: x\nentities: {e: {rows: [{a: \"1\"}, {b: \"2\"}]}}",
		"is given by both rows and attrs":                "unit: x\nentities: {e: {rows: [{a: \"1\"}], attrs: {a: [x]}}}",
		`names entity "nope"`:                            "unit: x\nscopes: [{prefix: a., entity: nope}]",
		"unknown model":                                  "unit: x\nmetrics: {m: {model: wobble}}",
		"unknown role":                                   "unit: x\nmetrics: {m: {role: sadness}}",
		"per must be":                                    "unit: x\nmetrics: {m: {per: fortnight}}",
		"row 2 does not name the same":                   "unit: x\nmetrics: {m: {rows: [{a: \"1\"}, {b: \"2\"}]}}",
		"needs a body, and a rate or a surge above zero": "unit: x\nlogs: [{rate: 0, body: hi}]",
		"unknown severity":                               "unit: x\nlogs: [{rate: 1, body: hi, severity: loud}]",
		"mixes fields of a statement":                    "unit: x\nlogs: [{rate: 1, body: hi, from_topology: {a: statement, b: path}}]",
		"row 2 does not name the same values as row 1":   "unit: x\nlogs: [{rate: 1, body: \"{a}\", rows: [{a: b}, {c: d}]}]",
		`does not give "a" a value`:                      "unit: x\nlogs: [{rate: 1, body: \"{a}\", from_topology: {a: statement}, rows: [{b: c}]}]",
		"from_topology maps":                             "unit: x\nevents: {e: {from_topology: {a: colour}}}",
		"rate cannot be negative":                        "unit: x\nevents: {e: {rate: -1}}",
		"expected a list of values":                      "unit: x\ndimensions: {a: {from: 1}}",
		"is not one of namespaces":                       "unit: x\ndimensions: {a: {topology: planets}}",
		"is too large":                                   "unit: x\ndimensions: {a: {range: [0, 100000]}}",
		"is not a number":                                "unit: x\nmetrics: {m: {base: lots}}",
		"unknown field":                                  "unit: x\nmetricz: {}",
	}
	for want, y := range cases {
		_, err := ParseOverlay([]byte(y))
		if err == nil {
			t.Errorf("%q: no error, want one containing %q", y, want)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %q does not contain %q", y, err, want)
		}
	}
	// Forms that must parse.
	o, err := ParseOverlay([]byte(`
unit: x
dimensions:
  a: [1, 2.5, true, text]
  b: {range: [0, 3]}
  c: {values: [x, y], weights: {x: 2}}
  d: {topology: collections, default: [t], also: [u]}
metrics:
  m: {base: 1.5k, max: 2Gi, value: 512Mi}
`))
	if err != nil {
		t.Fatalf("valid overlay: %v", err)
	}
	wantValues(t, "a", append([]string(nil), o.Dimensions["a"].Values.List...), "1", "2.5", "true", "text")
	wantValues(t, "b", append([]string(nil), o.Dimensions["b"].Values.List...), "0", "1", "2", "3")
	if o.Dimensions["c"].Weights["x"] != 2 || len(o.Dimensions["c"].Values.List) != 2 {
		t.Errorf("c: %+v", o.Dimensions["c"])
	}
	if d := o.Dimensions["d"].Values; d.Topology != "collections" || len(d.Default) != 1 || len(d.Also) != 1 {
		t.Errorf("d: %+v", d)
	}
	m := o.Metrics["m"]
	if float64(*m.Base) != 1500 || float64(*m.Max) != 2*(1<<30) || float64(*m.Value) != 512*(1<<20) {
		t.Errorf("numbers: base %v max %v value %v", *m.Base, *m.Max, *m.Value)
	}
}

// The built-in overlays are named after their units and name real units.
func TestBuiltInOverlays(t *testing.T) {
	ovs, err := Overlays()
	if err != nil {
		t.Fatalf("overlays: %v", err)
	}
	cat, err := catalog.Load()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	for id := range ovs {
		if cat.Unit(id) == nil {
			t.Errorf("overlay %s names no unit of the catalog", id)
		}
	}
	for _, id := range []string{"postgresql", "nginx", "otel"} {
		if ovs[id] == nil {
			t.Errorf("no built-in overlay for %s", id)
		}
	}

	// In the default world the built-in overlays are held to what an
	// overlay somebody is writing is held to: every case they have matches
	// something. (Elsewhere a case of theirs that matches nothing is passed
	// over: it was written for this world.)
	strict := map[string]*Overlay{}
	for id, o := range ovs {
		c := *o
		c.builtIn = false
		strict[id] = &c
	}
	sp := spec.Default(cat)
	sp.Incidents = nil
	topo, err := world.DefaultTopology()
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	w, err := world.Build("plan-test", sp.World, sp.Load, sp.Incidents, topo, testStart, testStart.Add(time.Hour))
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	p, err := Build(Options{Catalog: cat, Spec: sp, World: w, Overlays: strict})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	for _, warning := range p.Warnings {
		t.Errorf("warning: %s", warning)
	}
}

// A model that cannot fill the metric's instrument stops the plan, rather
// than leaving a metric that silently reports nothing.
func TestHistogramNeedsDistribution(t *testing.T) {
	_, err := tryPlan(t, []string{"kestrel"}, map[string]string{"kestrel": `
unit: kestrel
metrics:
  kestrel.connection.duration: {model: level, base: 2}
`})
	if err == nil || !strings.Contains(err.Error(), "is a histogram") {
		t.Errorf("a level model on a histogram: error %v, want one saying the metric is a histogram", err)
	}
	p := testPlan(t, []string{"kestrel"}, map[string]string{"kestrel": `
unit: kestrel
metrics:
  kestrel.connection.duration: {model: distribution, base: 0.5, median: 12, sigma: 1.1}
`})
	d := seriesOf(p, "kestrel.connection.duration")
	if len(d) == 0 {
		t.Fatal("kestrel.connection.duration is not planned")
	}
	for _, s := range d {
		if s.Model.Kind != Distribution || len(s.Model.Bounds) == 0 || s.Model.Sigma != 1.1 {
			t.Errorf("model %+v", s.Model)
		}
	}
}

// Values the planner chooses for itself are of the attribute's type, written
// the way an OTLP round trip writes them; values an overlay gives that are
// not are warned about.
func TestTypedValues(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	types := cat.AttrTypes()

	// With no overlays at all, every unit is planned by the heuristics.
	p := testPlan(t, nil, map[string]string{})
	if w := warningsWith(p, "is of type"); len(w) > 0 {
		t.Errorf("the heuristics chose values that are not of their attribute's type:\n  %s", strings.Join(w, "\n  "))
	}
	typed := map[string]int{}
	for _, st := range p.Streams {
		for _, s := range st.Series {
			for _, set := range []kv.Set{s.Attrs, s.Emitter.Resource} {
				for _, a := range set {
					typ := types[a.Key]
					if typ == "" {
						continue
					}
					typed[typ]++
					if c, ok := catalog.Canonical(typ, a.Value); !ok || c != a.Value {
						t.Fatalf("unit %s, metric %s: %s is of type %s and has the value %q", st.Unit, s.Metric.Name, a.Key, typ, a.Value)
					}
				}
			}
		}
	}
	for _, typ := range []string{catalog.TypeInt, catalog.TypeBool} {
		if typed[typ] == 0 {
			t.Errorf("the plan has no attribute of type %s: %v", typ, typed)
		}
	}

	// Booleans take both values; identifiers that are integers are numbers.
	status := seriesOf(p, "spark.stage.status")
	if len(status) == 0 {
		t.Fatal("spark.stage.status is not planned")
	}
	for _, attr := range []string{"active", "complete", "pending", "failed"} {
		wantValues(t, attr, values(status, attr), "false", "true")
	}
	for attr, metric := range map[string]string{"spark.stage.id": "spark.stage.status", "spark.job.id": "spark.job.task.active"} {
		ids := values(seriesOf(p, metric), attr)
		if len(ids) == 0 {
			t.Errorf("no %s on %s", attr, metric)
		}
		for _, v := range ids {
			if _, err := strconv.ParseInt(v, 10, 64); err != nil {
				t.Errorf("%s has the value %q", attr, v)
			}
		}
	}

	// typedValues keeps what is of the type, in its canonical form.
	vars := map[string]string{"port": "5432"}
	names := []string{"orders", "007", "{port}", "5", "1.5", "true"}
	if got := typedValues("", names, vars); !reflect.DeepEqual(got, names) {
		t.Errorf("strings: %v", got)
	}
	for typ, want := range map[string][]string{
		catalog.TypeInt:         {"7", "5432", "5"},
		catalog.TypeDouble:      {"7", "5432", "5", "1.5"},
		catalog.TypeBool:        {"true"},
		catalog.TypeStringArray: nil,
	} {
		if got := typedValues(typ, names, vars); !reflect.DeepEqual(got, want) {
			t.Errorf("typedValues(%s) = %v; want %v", typ, got, want)
		}
	}
	// What is made up for an attribute nothing has values for is of its type
	// too.
	for _, typ := range []string{"", catalog.TypeInt, catalog.TypeDouble, catalog.TypeBool, catalog.TypeStringArray,
		catalog.TypeIntArray, catalog.TypeDoubleArray, catalog.TypeBoolArray} {
		vals := madeUp("widget.part.id", typ)
		if len(vals) != 2 || vals[0] == vals[1] {
			t.Errorf("made up for %q: %v", typ, vals)
		}
		for _, v := range vals {
			if c, ok := catalog.Canonical(typ, v); !ok || c != v {
				t.Errorf("made up for %q: %q is not a canonical value", typ, v)
			}
		}
	}
	if got := madeUp("widget.part.id", ""); !reflect.DeepEqual(got, []string{"id-1", "id-2"}) {
		t.Errorf("made up for a string: %v", got)
	}

	// An overlay's own values are used as they are, and warned about once
	// per unit and attribute.
	p = testPlan(t, []string{"spark", "kafka"}, map[string]string{
		"spark": `
unit: spark
dimensions:
  active: ["yes", "no"]
`,
		"kafka": `
unit: kafka
dimensions:
  partition: ["007", "8"]
`})
	wantValues(t, "active", values(seriesOf(p, "spark.stage.status"), "active"), "no", "yes")
	got := warningsWith(p, "is of type")
	want := []string{
		`unit kafka: attribute partition is of type int; write "007" as "7"`,
		`unit spark: attribute active is of type bool; the value "yes" is not one`,
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the type warnings are\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
