package plan

import (
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/world"
)

// noOverlays plans with the heuristics alone.
var noOverlays = map[string]string{}

func firstSeries(t *testing.T, p *Plan, metric string) *Series {
	t.Helper()
	all := seriesOf(p, metric)
	if len(all) == 0 {
		t.Fatalf("%s is not planned", metric)
	}
	return all[0]
}

// A ratio an overlay gives is taken as written and scales with `per`; one the
// heuristics guess is kept away from the ends of its range.
func TestRatioRules(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, noOverlays)
	for _, s := range seriesOf(p, "memcached.operation_hit_ratio") {
		if s.Model.Kind != Ratio || s.Model.Max != 100 {
			t.Fatalf("the heuristics' model is %+v, want a ratio of 100", s.Model)
		}
		if s.Model.Base < 2 || s.Model.Base > 90 {
			t.Errorf("a guessed ratio rests at %v, outside 2%% to 90%% of its range", s.Model.Base)
		}
	}

	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.operation_hit_ratio: {base: 94, load: 0}
`})
	for _, s := range seriesOf(p, "memcached.operation_hit_ratio") {
		if s.Model.Base != 94 {
			t.Errorf("an explicit ratio of 94 is planned as %v", s.Model.Base)
		}
	}

	// Outside its range it is held to the range, and to nothing narrower.
	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.operation_hit_ratio: {base: 250, min: 5}
  memcached.bytes: {model: ratio, base: 0.001}
`})
	if s := firstSeries(t, p, "memcached.operation_hit_ratio"); s.Model.Base != 100 || s.Model.Min != 5 {
		t.Errorf("a ratio of 250 in 5 to 100 is planned as %v (min %v)", s.Model.Base, s.Model.Min)
	}
	if s := firstSeries(t, p, "memcached.bytes"); s.Model.Base != 0.001 || s.Model.Max != 1 {
		t.Errorf("a ratio of 0.001 is planned as %v of %v", s.Model.Base, s.Model.Max)
	}

	// per multiplies a ratio as it does every other base.
	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.operation_hit_ratio: {base: 3, per: cpu}
`})
	s := firstSeries(t, p, "memcached.operation_hit_ratio")
	cpus := float64(p.World.Instances()[0].Node.CPUs)
	for _, in := range p.World.Instances() {
		if in.Unit == "memcached" {
			cpus = float64(in.Node.CPUs)
		}
	}
	if cpus < 2 || s.Model.Base != 3*cpus {
		t.Errorf("a ratio of 3 per cpu on a node of %v CPUs is planned as %v", cpus, s.Model.Base)
	}
}

// The ceiling the heuristics give something busy is a multiple of each
// series' own base, and an overlay that gives the base or a limit replaces
// it.
func TestBusyCeiling(t *testing.T) {
	const metric = "mongodb.active.reads"
	p := testPlan(t, []string{"mongodb"}, noOverlays)
	s := firstSeries(t, p, metric)
	if s.Model.Kind != Level || s.Model.Role != RoleSaturation {
		t.Fatalf("the heuristics' model of %s is %+v; the test needs a level that saturates", metric, s.Model)
	}
	for _, s := range seriesOf(p, metric) {
		if want := s.Model.Base * busyCeil; s.Model.Base <= 0 || math.Abs(s.Model.Max-want) > 1e-9*want {
			t.Errorf("base %v has a ceiling of %v, want %v", s.Model.Base, s.Model.Max, want)
		}
	}

	for rule, want := range map[string]float64{
		"{base: 200}":              0,   // the overlay's number has no hidden limit
		"{base: 200, max: 500}":    500, // the overlay's own
		"{max: 0}":                 0,   // removed
		"{max: 40}":                40,
		"{model: rate, base: 2}":   0, // another model has none
		"{load: 0.2, noise: 0.01}": -1,
	} {
		p := testPlan(t, []string{"mongodb"}, map[string]string{"mongodb": "unit: mongodb\nmetrics:\n  " + metric + ": " + rule + "\n"})
		s := firstSeries(t, p, metric)
		if want < 0 {
			want = s.Model.Base * busyCeil
		}
		if math.Abs(s.Model.Max-want) > 1e-9*math.Max(want, 1) {
			t.Errorf("%s: ceiling %v, want %v (base %v)", rule, s.Model.Max, want, s.Model.Base)
		}
	}
}

// Once an overlay turns a split into a model that splits nothing, the
// attribute it was split by is an ordinary one and its weights count. While
// the model still splits by it, weights on it are warned about.
func TestWeightsAfterModelChange(t *testing.T) {
	const metric = "memcached.cpu.usage"
	p := testPlan(t, []string{"memcached"}, noOverlays)
	if s := firstSeries(t, p, metric); s.Model.Kind != ShareRate {
		t.Fatalf("the heuristics' model of %s is %s; the test needs a split", metric, s.Model.Kind)
	}

	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.cpu.usage: {model: rate, base: 0.01, weights: {state: {system: 0.25, user: 0.75}}}
`})
	got := map[string]float64{}
	for _, s := range seriesOf(p, metric) {
		got[s.Attrs.Value("state")] = s.Model.Base
	}
	if want := map[string]float64{"system": 0.0025, "user": 0.0075}; !reflect.DeepEqual(got, want) {
		t.Errorf("rates by state are %v, want %v", got, want)
	}
	if w := warningsWith(p, "weights"); len(w) > 0 {
		t.Errorf("unexpected warnings: %v", w)
	}

	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.cpu.usage: {total: 0.01, weights: {state: {system: 0.25, user: 0.75}}}
`})
	if w := warningsWith(p, `weights on "state" do nothing`); len(w) != 1 {
		t.Errorf("weights on the attribute a split is by: warnings %v, want one", p.Warnings)
	}
}

func boundsOf(t *testing.T, p *Plan, metric string) []float64 {
	t.Helper()
	s := firstSeries(t, p, metric)
	if s.Metric.Kind != Histogram {
		t.Fatalf("%s is not a histogram", metric)
	}
	if s.Model.Bounds == nil {
		t.Fatalf("%s has no bucket boundaries at all", metric)
	}
	return s.Model.Bounds
}

func sameBounds(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Histograms get the boundaries the semantic conventions advise where they
// advise any, boundaries that fit the typical value where they do not, and
// the overlay's own when it gives them.
func TestHistogramBounds(t *testing.T) {
	// Advised: by the heuristics and for the metrics planned from the
	// topology alike.
	p := testPlan(t, []string{"jvm", "http", "db", "rpc", "otel"}, noOverlays)
	for metric, want := range map[string][]float64{
		"jvm.gc.duration":              {0.01, 0.1, 1, 10},
		"http.server.request.duration": secondBounds,
		"db.client.operation.duration": {0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		"rpc.server.call.duration":     {0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		// One bucket: no boundaries, which is not the same as none chosen.
		"otel.sdk.exporter.operation.duration": {},
	} {
		if got := boundsOf(t, p, metric); !sameBounds(got, want) {
			t.Errorf("%s: boundaries %v, want %v", metric, got, want)
		}
	}

	// A duration far below the usual boundaries gets the 1, 2.5, 5
	// progression around it; one far above gets the long ones. A metric with
	// advice keeps the advice whatever its median.
	p = testPlan(t, []string{"go", "jvm"}, map[string]string{
		"go": `
unit: go
metrics:
  go.schedule.duration: {median: 0.000006}
  go.memory.gc.pause.duration: {median: 240}
`,
		"jvm": `
unit: jvm
metrics:
  jvm.gc.duration: {median: 0.0004}
`,
	})
	got := boundsOf(t, p, "go.schedule.duration")
	want := []float64{1e-7, 2.5e-7, 5e-7, 1e-6, 2.5e-6, 5e-6, 1e-5, 2.5e-5, 5e-5, 1e-4, 2.5e-4, 5e-4, 1e-3, 2.5e-3, 5e-3}
	if !sameBounds(got, want) {
		t.Errorf("go.schedule.duration around 6 microseconds: boundaries %v, want %v", got, want)
	}
	if got := boundsOf(t, p, "go.memory.gc.pause.duration"); !sameBounds(got, longBounds) {
		t.Errorf("a duration around four minutes: boundaries %v, want %v", got, longBounds)
	}
	if got := boundsOf(t, p, "jvm.gc.duration"); !sameBounds(got, []float64{0.01, 0.1, 1, 10}) {
		t.Errorf("jvm.gc.duration with another median: boundaries %v, want the advised ones", got)
	}

	// The overlay's own, including a single bucket.
	p = testPlan(t, []string{"go", "jvm"}, map[string]string{
		"go": `
unit: go
metrics:
  go.schedule.duration: {median: 0.000006, bounds: [0.000001, 0.00001, 0.0001, 0.001]}
`,
		"jvm": `
unit: jvm
metrics:
  jvm.gc.duration: {bounds: []}
`,
	})
	if got := boundsOf(t, p, "go.schedule.duration"); !sameBounds(got, []float64{1e-6, 1e-5, 1e-4, 1e-3}) {
		t.Errorf("explicit boundaries are planned as %v", got)
	}
	if got := boundsOf(t, p, "jvm.gc.duration"); len(got) != 0 {
		t.Errorf("`bounds: []` is planned as %v, want a single bucket", got)
	}

	// Mistakes.
	for body, wantErr := range map[string]string{
		"go.schedule.duration: {bounds: [1, 1, 2]}":       "must ascend",
		"go.schedule.duration: {bounds: [2, 1]}":          "must ascend",
		"go.goroutine.count: {bounds: [1, 2]}":            "buckets of a distribution",
		"go.schedule.duration: {bounds: [0.1, inf]}":      "not a boundary",
		"go.schedule.duration: {bounds: [0.1, nonsense]}": "not a number",
	} {
		o, err := ParseOverlay([]byte("unit: go\nmetrics:\n  " + body + "\n"))
		if err == nil {
			_, err = tryPlanWith(t, []string{"go"}, map[string]*Overlay{"go": o})
		}
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: error %v, want one containing %q", body, err, wantErr)
		}
	}
}

// The table of advised boundaries names histograms the catalog has. A name
// that has gone after a spec sync fails here, which is the reminder to bring
// bounds.yaml up to date.
func TestAdvisedBounds(t *testing.T) {
	if _, err := Overlays(); err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	histograms := map[string]bool{}
	for _, u := range cat.Units {
		for _, m := range u.Metrics {
			if m.Instrument == catalog.InstrumentHistogram {
				histograms[m.Name] = true
			}
		}
	}
	if len(advised) < 30 {
		t.Fatalf("only %d metrics have advised boundaries", len(advised))
	}
	for name, b := range advised {
		if !histograms[name] {
			t.Errorf("bounds.yaml names %s, which is not a histogram of the catalog", name)
		}
		if b == nil {
			t.Errorf("%s: a nil list would be taken for no advice", name)
		}
	}
	if b, ok := advisedBounds("http.server.request.duration"); !ok || !sameBounds(b, secondBounds) {
		t.Errorf("http.server.request.duration: %v, %v", b, ok)
	}
	if _, ok := advisedBounds("go.schedule.duration"); ok {
		t.Error("go.schedule.duration has advised boundaries; its buckets come from the runtime")
	}
}

func TestFitBounds(t *testing.T) {
	// Typical values at or above the first boundary leave the list alone.
	for _, median := range []float64{0.005, 0.03, 2} {
		if got := timeBounds("x.duration", median, 1); !sameBounds(got, secondBounds) {
			t.Errorf("median %v s: %v", median, got)
		}
	}
	if got := timeBounds("x.duration", 0.03, 1e3); !sameBounds(got, defaultBounds) {
		t.Errorf("30 ms in milliseconds: %v", got)
	}
	// Below it: five decades from one below the typical value's, in the
	// metric's unit, with nothing left over from the arithmetic.
	got := timeBounds("x.duration", 0.0004, 1)
	if len(got) != 15 || got[0] != 1e-5 || got[1] != 2.5e-5 || got[2] != 5e-5 || got[14] != 0.5 {
		t.Errorf("0.4 ms in seconds: %v", got)
	}
	got = timeBounds("x.duration", 0.0004, 1e3)
	if len(got) != 15 || got[0] != 0.01 || got[14] != 500 {
		t.Errorf("0.4 ms in milliseconds: %v", got)
	}
	for _, v := range timeBounds("x.duration", 3.7e-7, 1) {
		// 2.5e-08, not 2.5000000000000002e-08.
		mantissa, _, _ := strings.Cut(strconv.FormatFloat(v, 'e', -1, 64), "e")
		if len(mantissa) > 3 {
			t.Errorf("boundary %v carries the error of the arithmetic that made it", v)
		}
	}
	if got := timeBounds("gen_ai.x.duration", 2, 1); !sameBounds(got, genAIBounds) {
		t.Errorf("a GenAI duration: %v", got)
	}
	if got := timeBounds("x.duration", 45, 1); !sameBounds(got, longBounds) {
		t.Errorf("45 s: %v", got)
	}
}

// The age model, and the heuristics' use of it: a metric about the latest
// occurrence of something is how long ago it was or how long it took, never
// a point in time.
func TestAgeModel(t *testing.T) {
	p := testPlan(t, []string{"saphana", "redis", "flink"}, noOverlays)
	if s := firstSeries(t, p, "saphana.backup.latest"); s.Model.Kind != Age || s.Model.Period <= 0 {
		t.Errorf("saphana.backup.latest (the age of the latest backup): %s, period %v", s.Model.Kind, s.Model.Period)
	}
	for _, metric := range []string{"redis.latest_fork", "flink.job.last_checkpoint.time"} {
		if s := firstSeries(t, p, metric); s.Model.Kind != Level || s.Model.Base <= 0 {
			t.Errorf("%s (how long the latest one took): %s, base %v", metric, s.Model.Kind, s.Model.Base)
		}
	}
	for _, st := range p.Streams {
		for _, s := range st.Series {
			if s.Model.Kind == Timestamp && s.Model.Period > 0 {
				t.Errorf("%s is planned as the time of a recurring event; the heuristics have no grounds for that", s.Metric.Name)
			}
		}
	}

	p = testPlan(t, []string{"redis"}, map[string]string{"redis": `
unit: redis
metrics:
  redis.rdb.changes_since_last_save: {model: age, period: 300}
  redis.latest_fork: {model: age}
`})
	if s := firstSeries(t, p, "redis.rdb.changes_since_last_save"); s.Model.Kind != Age || s.Model.Period != 300 {
		t.Errorf("an age every 300 s is planned as %s every %v", s.Model.Kind, s.Model.Period)
	}
	if s := firstSeries(t, p, "redis.latest_fork"); s.Model.Kind != Age || s.Model.Period != 3600 {
		t.Errorf("an age with no period is planned as %s every %v, want hourly", s.Model.Kind, s.Model.Period)
	}
}

// A surge is planned for metrics, log lines and events, scaled as the base
// is, and refused where it could never show.
func TestSurgeRules(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.evictions: {base: 0, surge: 4, role: saturation}
  memcached.connections.current: {base: 20, surge: 0.5, per: cpu, role: saturation}
logs:
  - {rate: 0, surge: 2, role: saturation, severity: warn, body: "Too many open connections"}
  - {rate: 0.5, body: "routine"}
`})
	if s := firstSeries(t, p, "memcached.evictions"); s.Model.Base != 0 || s.Model.Surge != 4 || s.Model.Role != RoleSaturation {
		t.Errorf("memcached.evictions: %+v", s.Model)
	}
	s := firstSeries(t, p, "memcached.connections.current")
	if s.Model.Surge <= 0 || math.Abs(s.Model.Surge/s.Model.Base-0.5/20) > 1e-12 {
		t.Errorf("a surge with per: base %v, surge %v; want them scaled alike", s.Model.Base, s.Model.Surge)
	}
	var surge, routine *LogSource
	for _, src := range p.Logs {
		switch src.Label {
		case "log 1":
			surge = src
		case "log 2":
			routine = src
		}
	}
	if surge == nil || surge.Rate != 0 || surge.Surge != 2 || surge.Role != RoleSaturation {
		t.Errorf("the line only an incident writes: %+v", surge)
	}
	if routine == nil || routine.Surge != 0 {
		t.Errorf("the routine line: %+v", routine)
	}

	for body, wantErr := range map[string]string{
		"metrics:\n  memcached.connections.total: {base: 1, surge: 2, role: none}": "surge needs a role",
		"metrics:\n  memcached.threads: {model: constant, value: 4, surge: 2}":     "surge is for a level, a ratio, a rate or a distribution",
		"metrics:\n  memcached.evictions: {surge: -1, role: errors}":               "a negative surge is for a level or a ratio",
		"logs:\n  - {rate: 0, surge: 2, body: x}":                                  "surge needs a role",
		"logs:\n  - {rate: 0, body: x}":                                            "a rate or a surge",
		"logs:\n  - {rate: 1, surge: -2, role: errors, body: x}":                   "a rate or a surge",
	} {
		o, err := ParseOverlay([]byte("unit: memcached\n" + body + "\n"))
		if err == nil {
			_, err = tryPlanWith(t, []string{"memcached"}, map[string]*Overlay{"memcached": o})
		}
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: error %v, want one containing %q", body, err, wantErr)
		}
	}
}

// A unit that runs as several instances is reached by one name: the services'
// client metrics must not put all the traffic on its first node.
func TestClusterEndpoint(t *testing.T) {
	address := func(p *Plan) []string {
		var redis []*Series
		for _, s := range seriesOf(p, "db.client.operation.duration") {
			if s.Attrs.Value("db.system.name") == "redis" {
				redis = append(redis, s)
			}
		}
		if len(redis) == 0 {
			t.Fatal("no service of the default topology uses redis")
		}
		return values(redis, "server.address")
	}
	p := testPlan(t, []string{"redis", "db"}, noOverlays)
	wantValues(t, "one instance", address(p), "redis-0.production.internal")

	p = testPlan(t, []string{"redis", "db"}, map[string]string{"redis": "unit: redis\ninstances: 3\n"})
	wantValues(t, "three instances by the overlay", address(p), "redis.production.internal")
	if n := len(values(seriesOf(p, "redis.uptime"), "host.name")); n < 1 {
		t.Errorf("redis.uptime is reported by %d hosts", n)
	}

	p = testPlan(t, []string{"redis", "db"}, noOverlays, func(sp *spec.Spec) { sp.Units["redis"].Instances = 2 })
	wantValues(t, "two instances by the spec", address(p), "redis.production.internal")

	// Back to one: the world is built anew for every plan, but the answer
	// must not depend on that.
	p.World.SetInstances("redis", 1)
	if got := p.World.Instance("redis", 0).ClientAddress(); got != "redis-0.production.internal" {
		t.Errorf("after going back to one instance the address is %s", got)
	}
}

// What the services of one language report follows that language: the
// library each metric comes from and the names of its log levels.
func TestServiceScopesAndSeverity(t *testing.T) {
	p := testPlan(t, []string{"aspnetcore", "kestrel", "dotnet"}, map[string]string{"kestrel": `
unit: kestrel
logs:
  - {rate: 1, severity: warn, body: "Heartbeat took longer than 00:00:01"}
  - {rate: 1, severity: fatal, body: "x"}
  - {rate: 1, body: "y"}
`})
	for metric, want := range map[string]string{
		"aspnetcore.routing.match_attempts":    "Microsoft.AspNetCore.Routing",
		"aspnetcore.rate_limiting.requests":    "Microsoft.AspNetCore.RateLimiting",
		"aspnetcore.diagnostics.exceptions":    "Microsoft.AspNetCore.Diagnostics",
		"aspnetcore.authorization.attempts":    "Microsoft.AspNetCore.Authorization",
		"aspnetcore.memory_pool.pooled":        "Microsoft.AspNetCore.MemoryPool",
		"kestrel.active_connections":           "Microsoft.AspNetCore.Server.Kestrel",
		"dotnet.gc.collections":                "System.Runtime",
		"dotnet.process.memory.working_set":    "System.Runtime",
		"aspnetcore.authentication.challenges": "Microsoft.AspNetCore.Authentication",
	} {
		for _, s := range seriesOf(p, metric) {
			if s.Emitter.ScopeName != want || s.Emitter.ScopeVersion != "" {
				t.Errorf("%s is reported by %q %q, want %q with no version", metric, s.Emitter.ScopeName, s.Emitter.ScopeVersion, want)
				break
			}
		}
		if len(seriesOf(p, metric)) == 0 {
			t.Errorf("%s is not planned", metric)
		}
	}
	got := map[string]bool{}
	for _, src := range p.Logs {
		if src.Unit == "kestrel" {
			got[src.Label+" "+src.SeverityText] = true
		}
	}
	for _, want := range []string{"log 1 Warning", "log 2 Critical", "log 3 Information"} {
		if !got[want] {
			t.Errorf("no %q among the kestrel log sources: %v", want, got)
		}
	}
}

// The part of a split that takes the rest: found by its name, named by the
// rule, sized by the rule, or switched off.
func TestShareSlack(t *testing.T) {
	group := func(rule string) (*ShareGroup, map[string]int) {
		t.Helper()
		p := testPlan(t, []string{"host"}, map[string]string{"host": "unit: host\nmetrics:\n  system.cpu.time: " + rule + "\n"})
		index := map[string]int{}
		var grp *ShareGroup
		for _, s := range seriesOf(p, "system.cpu.time") {
			if grp == nil {
				grp = s.Group
			}
			if s.Group == grp {
				state, _ := s.Attrs.Get("state")
				index[state] = s.Index
			}
		}
		if grp == nil {
			t.Fatal("system.cpu.time is not planned as a split")
		}
		return grp, index
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 1e-12 }

	// A state called idle takes the rest; the others are sized as written.
	grp, at := group(`{model: share_rate, by: state, total: 8, shares: {user: 0.2, system: 0.05}}`)
	if grp.Slack != at["idle"] || !near(grp.Shares[at["user"]], 0.2) || !near(grp.Shares[at["system"]], 0.05) || grp.Shares[at["idle"]] != 0 {
		t.Errorf("slack %d (idle is %d), shares %v", grp.Slack, at["idle"], grp.Shares)
	}
	if grp.Steady {
		t.Error("a split is steady without role: none")
	}

	// Parts that leave it nothing are scaled back to leave it a little.
	grp, at = group(`{model: share_rate, by: state, total: 8, shares: {user: 0.5, system: 0.6}}`)
	if !near(grp.Shares[at["user"]], 0.5*0.95/1.1) || !near(grp.Shares[at["system"]], 0.6*0.95/1.1) {
		t.Errorf("parts of 0.5 and 0.6 beside a slack are planned as %v", grp.Shares)
	}

	// Sized by the rule, it rests at its own part of what the rule wrote,
	// whatever the parts add up to.
	grp, at = group(`{model: share_rate, by: state, total: 8, shares: {idle: 89, wait: 93.5, user: 0.1}}`)
	if grp.Slack != at["idle"] || !near(grp.Shares[at["wait"]], 93.5/182.6) || !near(grp.Shares[at["user"]], 0.1/182.6) {
		t.Errorf("slack %d (idle is %d), shares %v, want parts of 182.6", grp.Slack, at["idle"], grp.Shares)
	}
	rest := 1.0
	for i, s := range grp.Shares {
		if i != grp.Slack {
			rest -= s
		}
	}
	if !near(rest, 89/182.6) {
		t.Errorf("the slack is left %v, want 89 parts of 182.6", rest)
	}

	// Another state can be named, and role: none keeps incidents out.
	grp, at = group(`{model: share_rate, by: state, total: 8, shares: {user: 0.2, idle: 0.1}, slack: wait, role: none}`)
	if grp.Slack != at["wait"] || !near(grp.Shares[at["idle"]], 0.1) || !grp.Steady {
		t.Errorf("slack %d (wait is %d), shares %v, steady %v", grp.Slack, at["wait"], grp.Shares, grp.Steady)
	}

	// slack: none: no part takes the rest, and the proportions are kept.
	grp, at = group(`{model: share_rate, by: state, total: 8, shares: {idle: 3, user: 1}, slack: none}`)
	if grp.Slack != -1 || !near(grp.Shares[at["idle"]], 0.75) || !near(grp.Shares[at["user"]], 0.25) {
		t.Errorf("slack: none is planned with slack %d and shares %v", grp.Slack, grp.Shares)
	}

	// A slack has to be one of the parts.
	_, err := tryPlan(t, []string{"host"}, map[string]string{"host": `
unit: host
metrics:
  system.cpu.time: {model: share_rate, by: state, total: 8, shares: {user: 0.2}, slack: idel}
`})
	if err == nil || !strings.Contains(err.Error(), `slack names "idel", which is not a value of state`) {
		t.Errorf("a slack that names no part: %v", err)
	}
}

// A twin is the size of the metric it tracks, whatever the two are called.
func TestTwinSize(t *testing.T) {
	p := testPlan(t, []string{"systemd"}, map[string]string{"systemd": `
unit: systemd
metrics:
  systemd.service.memory.usage: {model: level, base: 96Mi, spread: 0.3}
  systemd.service.memory.usage.max: {model: level, base: 96Mi, spread: 0.3, twin: systemd.service.memory.usage}
`})
	usage, peak := seriesOf(p, "systemd.service.memory.usage"), seriesOf(p, "systemd.service.memory.usage.max")
	if len(usage) == 0 || len(usage) != len(peak) {
		t.Fatalf("%d and %d series", len(usage), len(peak))
	}
	spread := false
	for i := range usage {
		if usage[i].Model.Base != peak[i].Model.Base || usage[i].Seed != peak[i].Seed {
			t.Errorf("series %d: base %v with seed %d, and its twin %v with seed %d",
				i, usage[i].Model.Base, usage[i].Seed, peak[i].Model.Base, peak[i].Seed)
		}
		spread = spread || usage[i].Model.Base != 96<<20
	}
	if !spread {
		t.Error("a spread of 0.3 left every series at the base")
	}
}

// A name to fill is found wherever it stands, the inside of a JSON object
// included, and braces that are not one are left alone.
func TestExpandInsideBraces(t *testing.T) {
	vars := map[string]string{"env": "production", "db.namespace": "orders"}
	for in, want := range map[string]string{
		`{"attr":{"ns":"{db.namespace}.{collection}"}}`: `{"attr":{"ns":"orders.{collection}"}}`,
		`{{env}}`:                              `{production}`,
		`{env`:                                 `{env`,
		`a {pick:x|y} in {env} {`:              `a {pick:x|y} in production {`,
		`{"t":{"$date":"{time}"},"e":"{env}"}`: `{"t":{"$date":"{time}"},"e":"production"}`,
		`{n=int:1:5} {env} {n}`:                `{n=int:1:5} production {n}`,
		`no braces`:                            `no braces`,
	} {
		if got := expand(in, vars, nil); got != want {
			t.Errorf("expand(%q) = %q, want %q", in, got, want)
		}
	}
}

// An instance id the overlay gives is the id of every signal of the
// instance; without one the log names the instance.
func TestLogInstanceID(t *testing.T) {
	ids := func(overlay string) (metric, log string) {
		t.Helper()
		p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": overlay})
		metric, _ = firstSeries(t, p, "memcached.threads").Emitter.Resource.Get("service.instance.id")
		if len(p.Logs) == 0 {
			t.Fatal("no log line is planned")
		}
		log, _ = p.Logs[0].Emitter.Resource.Get("service.instance.id")
		if name, _ := p.Logs[0].Emitter.Resource.Get("service.name"); name != "memcached" {
			t.Errorf("the log's service.name is %q", name)
		}
		return metric, log
	}
	metric, log := ids(`
unit: memcached
resource:
  service.instance.id: "0f8fad5b-d9cb-469f-a165-70867728950{i}"
logs:
  - {rate: 1, body: "routine"}
`)
	if metric != "0f8fad5b-d9cb-469f-a165-708677289500" || log != metric {
		t.Errorf("the metrics carry instance id %q and the log %q", metric, log)
	}
	metric, log = ids(`
unit: memcached
logs:
  - {rate: 1, body: "routine"}
`)
	if metric != "" || log != "memcached-0" {
		t.Errorf("without an id in the overlay the metrics carry %q and the log %q", metric, log)
	}
}

// Weights can go by a resource attribute of the entity that reports the
// metric (its own or its parent's) as well as by the metric's own attributes.
func TestWeightsByEntity(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
entities:
  pool:
    attrs:
      pool.name: [hot, cold, other]
  slab:
    in: pool
    point: true
    attrs:
      slab.class: ["1", "2"]
metrics:
  memcached.bytes: {entity: pool, model: level, base: 100, weights: {pool.name: {hot: 4, cold: 0.5}}}
  memcached.current_items: {entity: slab, model: level, base: 10, weights: {pool.name: {hot: 4}}}
  memcached.commands: {entity: pool, base: 2, weights: {pool.name: {cold: 0.25}, command: {get: 10}}}
  memcached.threads: {model: level, base: 4, weights: {pool.name: {hot: 2}}}
`})
	base := map[string]float64{}
	for _, name := range []string{"memcached.bytes", "memcached.current_items", "memcached.commands", "memcached.threads"} {
		for _, s := range seriesOf(p, name) {
			key := name
			for _, attr := range []string{"pool.name", "slab.class", "command"} {
				if v, ok := s.Emitter.Resource.Get(attr); ok {
					key += " " + v
				} else if v, ok := s.Attrs.Get(attr); ok {
					key += " " + v
				}
			}
			base[key] = s.Model.Base
		}
	}
	for key, want := range map[string]float64{
		"memcached.bytes hot":           400,
		"memcached.bytes cold":          50,
		"memcached.bytes other":         100,
		"memcached.current_items hot":   40,
		"memcached.current_items other": 10,
		"memcached.commands cold get":   5,
		"memcached.commands cold set":   0.5,
		"memcached.commands hot get":    20,
		"memcached.threads":             4,
	} {
		if got, ok := base[key]; !ok || math.Abs(got-want) > 1e-9 {
			t.Errorf("%s is planned at %v (planned: %v), want %v", key, got, ok, want)
		}
	}
	// The instance has no pool.name: the rule on memcached.threads is told so.
	found := false
	for _, w := range p.Warnings {
		found = found || strings.Contains(w, `metric memcached.threads: weights names "pool.name", which is not an attribute of the metric or of what reports it`)
	}
	if !found {
		t.Errorf("no warning about weights that name nothing; warnings: %q", p.Warnings)
	}
	for _, w := range p.Warnings {
		if strings.Contains(w, "memcached.bytes") || strings.Contains(w, "memcached.current_items") || strings.Contains(w, "memcached.commands") {
			t.Errorf("a warning about weights that do apply: %s", w)
		}
	}
}

// What a surge and a jitter can be given to.
func TestSurgeAndJitterRules(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.current: {model: level, base: 128, surge: -120, role: saturation, jitter: 3}
  memcached.operation_hit_ratio: {base: 94, surge: -30, role: saturation}
  memcached.bytes: {model: level, base: 2, per: cpu, surge: -1, jitter: 0.5, role: saturation}
`})
	if s := firstSeries(t, p, "memcached.connections.current"); s.Model.Surge != -120 || s.Model.Jitter != 3 {
		t.Errorf("a level is planned with surge %v and jitter %v", s.Model.Surge, s.Model.Jitter)
	}
	if s := firstSeries(t, p, "memcached.operation_hit_ratio"); s.Model.Kind != Ratio || s.Model.Surge != -30 {
		t.Errorf("a ratio is planned as %s with surge %v", s.Model.Kind, s.Model.Surge)
	}
	// Both are amounts of the thing itself, so `per` scales them as it
	// scales the base.
	s := firstSeries(t, p, "memcached.bytes")
	if cpus := s.Model.Base / 2; cpus < 2 || s.Model.Surge != -cpus || s.Model.Jitter != 0.5*cpus {
		t.Errorf("per cpu on %v CPUs: surge %v and jitter %v", cpus, s.Model.Surge, s.Model.Jitter)
	}
	for rule, want := range map[string]string{
		`{model: rate, base: 1, surge: -1, role: errors}`:      "a negative surge is for a level or a ratio; a rate only counts up",
		`{model: constant, value: 1, surge: -1, role: errors}`: "surge is for a level, a ratio, a rate or a distribution; the model is constant",
		`{model: level, base: 1, surge: -1}`:                   "surge needs a role",
		`{model: rate, base: 1, jitter: 1}`:                    "jitter is for a level; the model is rate",
		`{model: level, base: 1, jitter: -1}`:                  "jitter cannot be negative",
	} {
		ov, err := ParseOverlay([]byte("unit: memcached\nmetrics:\n  memcached.bytes: " + rule + "\n"))
		if err == nil {
			_, err = tryPlanWith(t, []string{"memcached"}, map[string]*Overlay{"memcached": ov})
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", rule, err, want)
		}
	}
}

// planTopology is testPlan with a topology of the test's own.
func planTopology(t *testing.T, units []string, overlays map[string]string, topology []byte) *Plan {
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
	topo, err := world.ParseTopology(topology)
	if err != nil {
		t.Fatalf("topology: %v", err)
	}
	w, err := world.Build("plan-test", sp.World, sp.Load, sp.Incidents, topo, testStart, testStart.Add(time.Hour))
	if err != nil {
		t.Fatalf("world: %v", err)
	}
	// Without overlays of the test's own, the built-in ones.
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
	p, err := Build(Options{Catalog: cat, Spec: sp, World: w, Overlays: ovs})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	return p
}

// twoGroupsOnOrders is the default topology with a second consumer group on
// the orders topic.
func twoGroupsOnOrders(t *testing.T) []byte {
	t.Helper()
	const marker = "      - name: order.notifications process\n"
	topology := string(world.DefaultTopologyYAML())
	if strings.Count(topology, marker) != 1 {
		t.Fatal("the default topology no longer has the operation this test adds a consumer beside")
	}
	return []byte(strings.Replace(topology, marker, `      - name: orders audit
        consume: {system: kafka, destination: orders, group: audit}
        latency: 1ms
`+marker, 1))
}

// Two consumer groups that read one topic follow the same log end. The
// partition's offset has no group, so it is reported once, under the first
// group's partitions; the second group's offsets follow that series and not
// the one of their own that was never reported.
func TestTwoGroupsFollowOneLogEnd(t *testing.T) {
	p := planTopology(t, []string{"kafka"}, nil, twoGroupsOnOrders(t))
	if got := warningsWith(p, "is a twin of"); len(got) != 0 {
		t.Errorf("warnings: %q", got)
	}
	type part struct{ topic, partition string }
	ends := map[part]*Series{}
	for _, s := range seriesOf(p, "kafka.partition.current_offset") {
		k := part{s.Attrs.Value("topic"), s.Attrs.Value("partition")}
		if ends[k] != nil {
			t.Errorf("the log end of %v is reported twice", k)
		}
		ends[k] = s
	}
	read := map[string]int{}
	for _, s := range seriesOf(p, "kafka.consumer_group.offset") {
		k := part{s.Attrs.Value("topic"), s.Attrs.Value("partition")}
		group := s.Attrs.Value("group")
		end := ends[k]
		if end == nil {
			t.Errorf("group %s reads %v, whose log end is not reported", group, k)
			continue
		}
		if s.Seed != end.Seed {
			t.Errorf("group %s: its offset in %v does not follow the partition's log end", group, k)
		}
		if k.topic == "orders" {
			read[group]++
		}
	}
	if len(read) != 2 || read["order-service"] != 6 || read["audit"] != 6 {
		t.Errorf("the partitions of orders that each group reads: %v, want six for order-service and six for audit", read)
	}
}

// Every consumer group of a topic reads every message of it: two groups on
// one topic each see the topic's whole traffic, not half of it.
func TestConsumerGroupsReadEverything(t *testing.T) {
	topology := twoGroupsOnOrders(t)
	overlay := map[string]string{"kafka": `
unit: kafka
entities:
  topic:
    point: true
    attrs:
      topic: {topology: destinations, default: [events]}
  consumer:
    in: topic
    point: true
    attrs:
      group: {topology: groups, default: [workers]}
  member:
    point: true
    attrs:
      group: {topology: groups, default: [workers]}
dimensions:
  partition: ["0"]
metrics:
  kafka.partition.current_offset: {entity: topic, model: rate, base: 1, per: calls}
  kafka.consumer_group.offset: {entity: consumer, model: rate, base: 1, per: calls}
  kafka.consumer_group.members: {entity: member, model: level, base: 1, per: calls}
`}
	for name, topo := range map[string][]byte{"one group": world.DefaultTopologyYAML(), "two groups": topology} {
		p := planTopology(t, []string{"kafka"}, overlay, topo)
		published := 0.0
		for _, s := range seriesOf(p, "kafka.partition.current_offset") {
			if v, _ := s.Attrs.Get("topic"); v == "orders" {
				published = s.Model.Base
			}
		}
		if published <= 0 {
			t.Fatalf("%s: nothing is published to the orders topic", name)
		}
		groups := map[string]float64{}
		for _, s := range seriesOf(p, "kafka.consumer_group.offset") {
			if v, _ := s.Attrs.Get("topic"); v == "orders" {
				g, _ := s.Attrs.Get("group")
				groups[g] = s.Model.Base
			}
		}
		want := 1
		if name == "two groups" {
			want = 2
		}
		if len(groups) != want {
			t.Fatalf("%s: the orders topic has groups %v", name, groups)
		}
		for g, read := range groups {
			if math.Abs(read-published) > 1e-9*published {
				t.Errorf("%s: group %s reads %v a second of the %v published", name, g, read, published)
			}
		}
		// A group that is not under a topic reads the topics it consumes:
		// here every group reads the one topic there is.
		for _, s := range seriesOf(p, "kafka.consumer_group.members") {
			if math.Abs(s.Model.Base-published) > 1e-9*published {
				g, _ := s.Attrs.Get("group")
				t.Errorf("%s: group %s on its own is given %v of the %v published", name, g, s.Model.Base, published)
			}
		}
	}
}

// Rows say which combinations exist, the attribute a model splits by
// included: a one-hot status whose code is only known for the class that is
// current.
func TestRowsNameTheSplit(t *testing.T) {
	p := testPlan(t, []string{"httpcheck"}, map[string]string{"httpcheck": `
unit: httpcheck
dimensions:
  http.url: ["https://shop.example.com/healthz"]
  http.method: [GET]
metrics:
  httpcheck.status:
    model: state
    by: http.status_class
    current: 2xx
    rows:
      - {http.status_class: 2xx, http.status_code: "200"}
      - {http.status_class: 4xx, http.status_code: "0"}
      - {http.status_class: 5xx, http.status_code: "0"}
  httpcheck.tls.cert_remaining:
    model: constant
    value: 11318400
    rows:
      - {http.tls.issuer: "CN=Amazon RSA 2048 M03,O=Amazon,C=US", http.tls.cn: shop.example.com, http.tls.san: '["shop.example.com","www.shop.example.com"]'}
  httpcheck.duration: {value: 42}
`})
	got := map[string]bool{}
	for _, s := range seriesOf(p, "httpcheck.status") {
		class, _ := s.Attrs.Get("http.status_class")
		code, _ := s.Attrs.Get("http.status_code")
		got[class+" "+code] = s.Model.On
	}
	want := map[string]bool{"2xx 200": true, "4xx 0": false, "5xx 0": false}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the status series and whether each is on: %v, want %v", got, want)
	}
	// A list attribute is carried when the overlay says what it holds.
	s := firstSeries(t, p, "httpcheck.tls.cert_remaining")
	if san, _ := s.Attrs.Get("http.tls.san"); san != `["shop.example.com","www.shop.example.com"]` {
		t.Errorf("http.tls.san is %q on the data point (attributes %v)", san, s.Attrs)
	}
	// ...and left off when it does not.
	p = testPlan(t, []string{"httpcheck"}, noOverlays)
	for _, s := range seriesOf(p, "httpcheck.tls.cert_remaining") {
		if san, ok := s.Attrs.Get("http.tls.san"); ok {
			t.Errorf("the heuristics put http.tls.san=%q on a data point", san)
		}
	}
}

// A value is what something that does not change is: given without a model
// it makes the metric a constant, where a base keeps the guessed model.
func TestValueIsConstant(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.connections.current: {value: 149}
  memcached.current_items: {base: 149}
  memcached.threads: {model: level, value: 4}
`})
	if s := firstSeries(t, p, "memcached.connections.current"); s.Model.Kind != Constant || s.Model.Base != 149 || s.Model.Noise != 0 {
		t.Errorf("value: 149 is planned as %+v", s.Model)
	}
	if s := firstSeries(t, p, "memcached.current_items"); s.Model.Kind != Level || s.Model.Base != 149 {
		t.Errorf("base: 149 is planned as %s at %v, want the guessed level", s.Model.Kind, s.Model.Base)
	}
	if s := firstSeries(t, p, "memcached.threads"); s.Model.Kind != Level || s.Model.Base != 4 {
		t.Errorf("model: level with value: 4 is planned as %s at %v", s.Model.Kind, s.Model.Base)
	}
}

// An age with a base is what piles up between two occurrences.
func TestAgeWithBase(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.current_items: {model: age, period: 300, base: 0.2, per: calls}
  memcached.bytes: {model: age}
`})
	s := firstSeries(t, p, "memcached.current_items")
	if s.Model.Kind != Age || s.Model.Period != 300 || s.Model.Base <= 0 || s.Model.Load != 1 {
		t.Errorf("planned as %+v", s.Model)
	}
	if s := firstSeries(t, p, "memcached.bytes"); s.Model.Kind != Age || s.Model.Base != 0 || s.Model.Period != 3600 {
		t.Errorf("a plain age is planned as %+v, want no base and a period of an hour", s.Model)
	}
}

// byState returns the series of nginx.connections_current of the n-th
// instance, by state.
func byState(p *Plan, n int) map[string]*Series {
	out := map[string]*Series{}
	hosts := map[string]int{}
	for _, s := range seriesOf(p, "nginx.connections_current") {
		host := s.Emitter.Resource.Value("host.name")
		if _, ok := hosts[host]; !ok {
			hosts[host] = len(hosts)
		}
		if hosts[host] == n {
			out[s.Attrs.Value("state")] = s
		}
	}
	return out
}

// The cases of a rule change it for the series they match: by an attribute of
// the series, a resource attribute of what reports it, or a variable of the
// instance. Every matching case applies, in order.
func TestCases(t *testing.T) {
	p := testPlan(t, []string{"nginx"}, map[string]string{"nginx": `
unit: nginx
instances: 3
metrics:
  nginx.requests:
    base: 10
    cases:
      - when: {i: 0}
        base: 20
      - when: {i: [1, 2]}
        plus: 5
      - when: {host.name: "ip-*"}
        noise: 0.3
  nginx.connections_accepted:
    base: 1
    per: calls
    cases:
      - when: {i: 1}
        per: none
        base: 3
  nginx.connections_current:
    model: level
    base: 36
    weights: {state: {active: 1, reading: 0.02, writing: 0.1, waiting: 0.88}}
    cases:
      - when: {state: waiting}
        model: constant
        value: 7
      - when: {state: reading, i: 2}
        role: saturation
        surge: 500
`})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	req := seriesOf(p, "nginx.requests")
	if len(req) != 3 {
		t.Fatalf("%d series of nginx.requests, want one per instance", len(req))
	}
	for i, s := range req {
		wantBase, wantPlus, wantCase := 20.0, 0.0, "1+3"
		if i > 0 {
			wantBase, wantPlus, wantCase = 10, 5, "2+3"
		}
		if s.Model.Base != wantBase || s.Model.Plus != wantPlus || s.Model.Noise != 0.3 || s.Case != wantCase {
			t.Errorf("instance %d: base %v, plus %v, noise %v under case %q; want %v, %v, 0.3 under %q",
				i, s.Model.Base, s.Model.Plus, s.Model.Noise, s.Case, wantBase, wantPlus, wantCase)
		}
	}

	// per: none in a case takes the scaling off for that series alone.
	acc := seriesOf(p, "nginx.connections_accepted")
	if acc[1].Model.Base != 3 {
		t.Errorf("a base of 3 with per: none is planned as %v", acc[1].Model.Base)
	}
	if acc[0].Model.Base == 1 || acc[0].Model.Base != acc[2].Model.Base {
		t.Errorf("the other instances are planned at %v and %v, want the calls they get", acc[0].Model.Base, acc[2].Model.Base)
	}

	// A number a case gives is for the series the case picks out: the
	// weights of the attributes it goes by do not scale it. What the case
	// leaves to the rule is weighted as ever.
	for i := 0; i < 3; i++ {
		st := byState(p, i)
		if s := st["waiting"]; s.Model.Kind != Constant || s.Model.Base != 7 || s.Case != "1" {
			t.Errorf("instance %d waiting: %s at %v under case %q, want a constant 7 under case 1", i, s.Model.Kind, s.Model.Base, s.Case)
		}
		if s := st["active"]; s.Model.Kind != Level || s.Model.Base != 36 || s.Case != "" {
			t.Errorf("instance %d active: %s at %v under case %q", i, s.Model.Kind, s.Model.Base, s.Case)
		}
		s := st["reading"]
		if math.Abs(s.Model.Base-0.72) > 1e-9 {
			t.Errorf("instance %d reading: base %v, want the rule's 36 by its weight of 0.02", i, s.Model.Base)
		}
		wantSurge, wantRole := 0.0, RoleNone
		if i == 2 {
			wantSurge, wantRole = 500, RoleSaturation
		}
		if s.Model.Surge != wantSurge || s.Model.Role != wantRole {
			t.Errorf("instance %d reading: surge %v, role %v; want %v, %v", i, s.Model.Surge, s.Model.Role, wantSurge, wantRole)
		}
	}
}

// A case of a model that splits is for a whole split: its total, its shares,
// the state that is on.
func TestCasesOfSplits(t *testing.T) {
	p := testPlan(t, []string{"nginx"}, map[string]string{"nginx": `
unit: nginx
instances: 2
metrics:
  nginx.connections_current:
    model: share
    by: state
    total: 100
    shares: {active: 0.1, reading: 0.1, writing: 0.1}
    slack: waiting
    cases:
      - when: {i: 1}
        total: 500
        shares: {active: 0.5, reading: 0.1, writing: 0.1}
`})
	for i, total := range []float64{100, 500} {
		st := byState(p, i)
		g := st["active"].Group
		if g == nil || g.Total != total {
			t.Fatalf("instance %d: the split is %+v, want a total of %v", i, g, total)
		}
		want := 0.1
		if i == 1 {
			want = 0.5
		}
		if got := g.Shares[st["active"].Index]; math.Abs(got-want) > 1e-9 {
			t.Errorf("instance %d: the active share is %v, want %v", i, got, want)
		}
		for _, s := range st {
			if s.Group != g {
				t.Errorf("instance %d: the parts are not one split", i)
			}
		}
	}

	p = testPlan(t, []string{"nginx"}, map[string]string{"nginx": `
unit: nginx
instances: 2
metrics:
  nginx.connections_current:
    model: state
    by: state
    current: active
    cases:
      - when: {i: 1}
        current: waiting
`})
	for i, on := range []string{"active", "waiting"} {
		for state, s := range byState(p, i) {
			if s.Model.On != (state == on) {
				t.Errorf("instance %d: state %s is on=%v, want %s on", i, state, s.Model.On, on)
			}
		}
	}

	// A case cannot pick one part out of a split, or turn a split into
	// something that is not one.
	for rule, want := range map[string]string{
		`{model: share, by: state, total: 10, cases: [{when: {state: active}, total: 5}]}`: "case 1: when names state, which the share model splits by",
		`{model: share, by: state, total: 10, cases: [{when: {i: 0}, model: level}]}`:      "case 1: the level model cannot stand in for the share model",
		`{model: level, base: 10, cases: [{when: {i: 0}, model: share, by: state}]}`:       "by is decided for the metric as a whole",
		`{model: share, by: state, total: 10, cases: [{when: {i: 0}, slack: nosuch}]}`:     `case 1: slack names "nosuch"`,
		`{model: level, base: 10, cases: [{when: {i: 0}, surge: 4}]}`:                      "case 1: surge needs a role",
	} {
		ov, err := ParseOverlay([]byte("unit: nginx\nmetrics:\n  nginx.connections_current: " + rule + "\n"))
		if err == nil {
			_, err = tryPlanWith(t, []string{"nginx"}, map[string]*Overlay{"nginx": ov})
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", rule, err, want)
		}
	}
}

// What a case may not say, and what the lint says of a case that changes
// nothing.
func TestCaseChecks(t *testing.T) {
	for rule, want := range map[string]string{
		`{base: 1, cases: [{base: 2}]}`:                                    "case 1: needs a when",
		`{base: 1, when: {i: 0}}`:                                          "when belongs to a case",
		`{base: 1, cases: [{when: {i: []}, base: 2}]}`:                     "case 1: when gives i no value",
		`{base: 1, cases: [{when: {i: 0}, weights: {state: {a: 1}}}]}`:     "case 1: weights is decided for the metric as a whole",
		`{base: 1, cases: [{when: {i: 0}, twin: nginx.requests}]}`:         "case 1: twin is decided for the metric as a whole",
		`{base: 1, cases: [{when: {i: 0}, entity: instance}]}`:             "case 1: entity is decided for the metric as a whole",
		`{base: 1, cases: [{when: {i: 0}, cases: [{when: {i: 0}}]}]}`:      "case 1: cases is decided for the metric as a whole",
		`{base: 1, cases: [{when: {i: 0}, model: nosuch}]}`:                `case 1: unknown model "nosuch"`,
		`{base: 1, cases: [{when: {i: 0}, base: 2}, {when: {i: {a: 1}}}]}`: "expected a value or a list of values",
	} {
		_, err := ParseOverlay([]byte("unit: nginx\nmetrics:\n  nginx.requests: " + rule + "\n"))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", rule, err, want)
		}
	}
	if _, err := ParseOverlay([]byte("unit: nginx\ndefaults: {cases: [{when: {i: 0}, base: 2}]}\n")); err == nil ||
		!strings.Contains(err.Error(), "defaults: cases belong to a metric's own rule") {
		t.Errorf("cases in defaults: %v", err)
	}

	const overlay = `
unit: nginx
metrics:
  nginx.requests:
    base: 1
    cases:
      - when: {i: 0}
        base: 2
      - when: {i: 7}
        base: 3
      - when: {nosuch.attribute: x}
        base: 4
      - when: {host.name: nosuch-host}
        base: 5
  nginx.connections_*:
    cases:
      - when: {state: waiting}
        noise: 0
`
	ov, err := ParseOverlay([]byte(overlay))
	if err != nil {
		t.Fatal(err)
	}
	p, err := tryPlanWith(t, []string{"nginx"}, map[string]*Overlay{"nginx": ov})
	if err != nil {
		t.Fatal(err)
	}
	wantValues(t, "warnings", p.Warnings,
		"overlay nginx: metric nginx.requests: case 2 matches no series",
		"overlay nginx: metric nginx.requests: case 4 matches no series",
		`overlay nginx: metric nginx.requests: case 3: when names "nosuch.attribute", which is not an attribute of the metric, a resource attribute of what reports it or a variable of the instance`)

	// A case of a built-in overlay that matches nothing in this world is
	// not worth a warning: it was written for the default one. A name that
	// nothing has still is.
	ov, _ = ParseOverlay([]byte(overlay))
	ov.builtIn = true
	if p, err = tryPlanWith(t, []string{"nginx"}, map[string]*Overlay{"nginx": ov}); err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "nosuch.attribute") {
		t.Errorf("warnings for a built-in overlay: %q", p.Warnings)
	}
}

// Weights and cases can go by any resource attribute of what reports the
// metric, such as the service a runtime belongs to.
func TestCasesByService(t *testing.T) {
	p := testPlan(t, []string{"v8js"}, noOverlays)
	all := seriesOf(p, "v8js.memory.heap.used")
	if len(all) == 0 {
		t.Fatal("v8js.memory.heap.used is not planned")
	}
	svc := all[0].Emitter.Resource.Value("service.name")
	if svc == "" {
		t.Fatalf("no service.name on %v", all[0].Emitter.Resource)
	}
	p = testPlan(t, []string{"v8js"}, map[string]string{"v8js": `
unit: v8js
metrics:
  v8js.memory.heap.used:
    model: constant
    value: 1000
    weights: {service.name: {` + svc + `: 3}}
  v8js.gc.duration:
    model: distribution
    median: 0.004
    cases:
      - when: {service.name: ` + svc + `}
        median: 0.5
        base: 2
`})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	n := 0
	for _, s := range seriesOf(p, "v8js.memory.heap.used") {
		want := 1000.0
		if s.Emitter.Resource.Value("service.name") == svc {
			want, n = 3000, n+1
		}
		if s.Model.Base != want {
			t.Errorf("%s: heap used %v, want %v", s.Emitter.Resource.Value("service.name"), s.Model.Base, want)
		}
	}
	if n == 0 {
		t.Errorf("no series of service %s", svc)
	}
	for _, s := range seriesOf(p, "v8js.gc.duration") {
		want, wantCase := 0.004, ""
		if s.Emitter.Resource.Value("service.name") == svc {
			want, wantCase = 0.5, "1"
		}
		// A median an overlay wrote is taken as written.
		if s.Model.Median != want || s.Case != wantCase {
			t.Errorf("%s: median %v under case %q, want %v under %q", s.Emitter.Resource.Value("service.name"), s.Model.Median, s.Case, want, wantCase)
		}
	}
	// A histogram stays a histogram.
	_, err := tryPlan(t, []string{"v8js"}, map[string]string{"v8js": `
unit: v8js
metrics:
  v8js.gc.duration:
    model: distribution
    median: 0.004
    cases:
      - when: {service.name: ` + svc + `}
        model: level
`})
	if err == nil || !strings.Contains(err.Error(), "case 1: the metric is a histogram, which the level model cannot fill") {
		t.Errorf("a case that makes a histogram a level: %v", err)
	}
}

// base and value are two names for one number: the one written nearer the
// metric is the number, whichever name the defaults used.
func TestBaseAndValueAreOneNumber(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
defaults: {base: 5}
metrics:
  memcached.threads: {value: 3}
  memcached.connections.current: {model: level, base: 9, cases: [{when: {i: 0}, value: 2}]}
`})
	if s := firstSeries(t, p, "memcached.threads"); s.Model.Kind != Constant || s.Model.Base != 3 {
		t.Errorf("value: 3 over a default base of 5 is planned as %s at %v", s.Model.Kind, s.Model.Base)
	}
	// A case that gives a value to a rule with a model keeps the model.
	if s := firstSeries(t, p, "memcached.connections.current"); s.Model.Kind != Level || s.Model.Base != 2 {
		t.Errorf("a case's value over a level's base is planned as %s at %v", s.Model.Kind, s.Model.Base)
	}
	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
defaults: {value: 5}
metrics:
  memcached.threads: {model: level, base: 3}
`})
	if s := firstSeries(t, p, "memcached.threads"); s.Model.Kind != Level || s.Model.Base != 3 {
		t.Errorf("base: 3 over a default value of 5 is planned as %s at %v", s.Model.Kind, s.Model.Base)
	}
}

// plus is scaled by weights, as the base is, but not by per: it is the part
// that does not depend on how much the instance is used.
func TestPlusRules(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.commands: {base: 1, per: calls, plus: 4, weights: {command: {get: 10}}}
`})
	for _, s := range seriesOf(p, "memcached.commands") {
		want := 4.0
		if s.Attrs.Value("command") == "get" {
			want = 40
		}
		if s.Model.Plus != want || s.Model.Base == want/4 {
			t.Errorf("command %s: plus %v beside a base of %v, want a plus of %v", s.Attrs.Value("command"), s.Model.Plus, s.Model.Base, want)
		}
	}
	for rule, want := range map[string]string{
		`{model: ratio, base: 0.5, plus: 1}`: "plus is for a level, a rate or a distribution; the model is ratio",
		`{model: level, base: 1, plus: -1}`:  "plus cannot be negative",
		`{base: 1, per: sideways}`:           "per must be cpu, memory, disk, calls, failures, successes or none",
	} {
		ov, err := ParseOverlay([]byte("unit: memcached\nmetrics:\n  memcached.bytes: " + rule + "\n"))
		if err == nil {
			_, err = tryPlanWith(t, []string{"memcached"}, map[string]*Overlay{"memcached": ov})
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", rule, err, want)
		}
	}
}

// Weights written for several metrics at once are not complained of where
// one of the metrics has the attribute and another does not.
func TestWildcardWeights(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.*: {weights: {command: {get: 10}}}
`})
	for _, w := range p.Warnings {
		t.Errorf("warning: %s", w)
	}
	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.*: {weights: {nosuch.attribute: {get: 10}}}
`})
	wantValues(t, "warnings", p.Warnings,
		`overlay memcached: metric memcached.*: weights names "nosuch.attribute", which is not an attribute of any metric it applies to or of what reports it`)
}

// each is an amount per event of a rate, and of nothing else.
func TestEachRules(t *testing.T) {
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
metrics:
  memcached.network: {model: rate, base: 2, per: calls, each: 1500, weights: {direction: {sent: 3}}}
`})
	for _, s := range seriesOf(p, "memcached.network") {
		// The events are scaled by per and by weights; what each adds is not.
		if s.Model.Each != 1500 || s.Model.Base == 2 {
			t.Errorf("%v: %v events a second at %v each", s.Attrs, s.Model.Base, s.Model.Each)
		}
	}
	for rule, want := range map[string]string{
		`{model: level, base: 1, each: 2}`: "each is for a rate: so much for every event it counts; the model is level",
		`{model: rate, base: 1, each: -2}`: "each cannot be negative",
	} {
		ov, err := ParseOverlay([]byte("unit: memcached\nmetrics:\n  memcached.bytes: " + rule + "\n"))
		if err == nil {
			_, err = tryPlanWith(t, []string{"memcached"}, map[string]*Overlay{"memcached": ov})
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", rule, err, want)
		}
	}
}

// client_address is where one of the client's instances calls from: a line
// that asks for it has a variant for each of them, and names no address the
// client does not have.
func TestClientAddress(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
logs:
  - rate: 1
    severity: info
    body: "connection authorized: user=app application_name={who} host={from}"
    from_topology: {who: client, from: client_address}
`})
	ips := map[string]map[string]bool{} // service -> its pods' addresses
	for _, svc := range p.World.Services {
		ips[svc.Name] = map[string]bool{}
		for _, pod := range svc.Pods {
			ips[svc.Name][pod.IP] = true
		}
	}
	seen := map[string]map[string]bool{}
	for _, l := range p.Logs {
		for _, body := range l.Body {
			f := strings.Fields(body)
			who, from := strings.TrimPrefix(f[3], "application_name="), strings.TrimPrefix(f[4], "host=")
			if !ips[who][from] {
				t.Fatalf("%q: %s is not an address of %s (%v)", body, from, who, ips[who])
			}
			if seen[who] == nil {
				seen[who] = map[string]bool{}
			}
			seen[who][from] = true
		}
	}
	if len(seen) == 0 {
		t.Fatal("no line was planned")
	}
	for who, from := range seen {
		if len(from) != len(ips[who]) {
			t.Errorf("%s calls from %d addresses in the log and has %d instances", who, len(from), len(ips[who]))
		}
	}
}

// An attribute the definitions call conditional is on a metric when the
// rule says which values it has, and a null among them is a series without
// it.
func TestConditionalAttributes(t *testing.T) {
	p := testPlan(t, []string{"container"}, noOverlays)
	for _, s := range seriesOf(p, "container.cpu.time") {
		if _, ok := s.Attrs.Get("cpu.mode"); ok {
			t.Fatalf("a conditional attribute nobody asked for: %v", s.Attrs)
		}
	}
	p = testPlan(t, []string{"container"}, map[string]string{"container": `
unit: container
metrics:
  container.cpu.time: {attrs: {cpu.mode: [user, system]}}
  container.cpu.usage: {rows: [{cpu.mode: user}, {cpu.mode: ~}]}
  container.uptime: {attrs: {cpu.mode: [~, user]}}
`})
	wantValues(t, "container.cpu.time cpu.mode", values(seriesOf(p, "container.cpu.time"), "cpu.mode"), "system", "user")
	with, without := 0, 0
	for _, s := range seriesOf(p, "container.cpu.usage") {
		switch v, ok := s.Attrs.Get("cpu.mode"); {
		case !ok:
			without++
		case v == "user":
			with++
		default:
			t.Fatalf("cpu.mode=%q", v)
		}
	}
	if with == 0 || with != without {
		t.Errorf("%d series with cpu.mode and %d without, want as many of each", with, without)
	}
	for _, st := range p.Streams {
		for _, s := range st.Series {
			for _, a := range s.Attrs {
				if strings.Contains(a.Value, "absent") {
					t.Fatalf("%s carries %s=%q", s.Metric.Name, a.Key, a.Value)
				}
			}
		}
	}
	// container.uptime has no such attribute, conditional or otherwise.
	if w := warningsWith(p, "container.uptime"); len(w) != 1 || !strings.Contains(w[0], `attrs names "cpu.mode", which is not an attribute of the metric`) {
		t.Errorf("warnings about container.uptime: %q", w)
	}
	for text, want := range map[string]string{
		"unit: container\ndimensions: {cpu.mode: [user, ~]}":                                 "dimensions: cpu.mode: a null value leaves an attribute off some series of a metric",
		"unit: container\nentities: {e: {attrs: {a.b: [x, ~]}}}":                             `entity "e": a.b: a null value`,
		"unit: container\nevents: {e: {attrs: {a.b: [x, ~]}}}":                               `event "e": a.b: a null value`,
		"unit: container\nmetrics: {container.uptime: {cases: [{when: {i: [~]}, base: 2}]}}": "when gives i a null",
		"unit: container\nmetrics: {container.uptime: {rows: [{cpu.mode: [a, b]}]}}":         "is not a plain value",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error saying %q", text, err, want)
		}
	}
}

// A median an overlay gives a histogram that is not a duration moves its
// buckets to hold it. They are the metric's buckets: a case with another
// median keeps them, and a median they do not hold is reported.
func TestMedianMovesBuckets(t *testing.T) {
	guessed := firstSeries(t, testPlan(t, []string{"faas"}, noOverlays), "faas.mem_usage").Model.Bounds
	p := testPlan(t, []string{"faas"}, map[string]string{"faas": `
unit: faas
metrics:
  faas.mem_usage:
    median: 137M
    sigma: 0.4
    cases:
      - {when: {faas.trigger: http}, median: 70M}
  faas.net_io:
    median: 3
    cases:
      - {when: {faas.trigger: timer}, median: 900G}
  faas.cpu_usage:
    median: 0.04
    cases:
      - {when: {faas.trigger: timer}, median: 900}
`})
	all := seriesOf(p, "faas.mem_usage")
	if len(all) < 2 {
		t.Fatalf("%d series of faas.mem_usage", len(all))
	}
	medians := map[float64]bool{}
	for _, s := range all {
		b := s.Model.Bounds
		if fmt.Sprint(b) != fmt.Sprint(all[0].Model.Bounds) {
			t.Fatalf("two sets of buckets for one metric:\n%v\n%v", all[0].Model.Bounds, b)
		}
		if fmt.Sprint(b) == fmt.Sprint(guessed) {
			t.Fatalf("the buckets did not move: %v", b)
		}
		lo, hi := boundsSpan(b)
		if lo > 70e6 || hi < 137e6*math.Exp(1.645*0.4) {
			t.Errorf("buckets from %v to %v for medians of 70M and 137M", lo, hi)
		}
		for _, v := range b {
			if frac, _ := math.Frexp(v); frac != 0.5 {
				t.Errorf("%v is not a power of two; the boundaries it comes from are", v)
			}
		}
		medians[s.Model.Median] = true
	}
	if !medians[137e6] || !medians[70e6] || len(medians) != 2 {
		t.Errorf("medians %v, want 137M and, for http, 70M", medians)
	}
	// Sizes are whole numbers: the buckets of a tiny one do not go below 1.
	if lo, _ := boundsSpan(firstSeries(t, p, "faas.net_io").Model.Bounds); lo != 1 {
		t.Errorf("the first boundary of a size is %v, want 1", lo)
	}
	if len(warningsWith(p, "faas.mem_usage")) != 0 {
		t.Errorf("unexpected: %v", warningsWith(p, "faas.mem_usage"))
	}
	// The buckets the conventions advise are what they are, whatever is
	// observed; the others are expected to hold what an overlay says.
	if w := warningsWith(p, "outside its buckets"); len(w) != 1 || !strings.Contains(w[0], "faas.net_io: a median of 9e+11 is outside its buckets") {
		t.Errorf("want one warning, about the median of faas.net_io's timer case, got %v", w)
	}
}

// A unit the semantic conventions describe reports through an SDK, and its
// log lines carry the identity its metrics do. An entity that is a process
// of its own can have its lines under its own resource.
func TestLogResource(t *testing.T) {
	p := testPlan(t, []string{"faas"}, map[string]string{"faas": `
unit: faas
entities:
  function:
    attrs:
      faas.name: [resize, export]
defaults:
  entity: function
logs:
  - {rate: 1, body: "platform line"}
  - {rate: 1, entity: function, body: "about {faas.name}"}
  - {rate: 1, entity: function, resource: entity, body: "REPORT {faas.name}"}
`})
	metric := firstSeries(t, p, "faas.invocations").Emitter.Resource
	for _, name := range []string{"service.name", "service.instance.id", "deployment.environment.name"} {
		if metric.Value(name) == "" {
			t.Fatalf("the metrics carry no %s: %v", name, metric)
		}
	}
	own := map[string]bool{}
	for _, l := range p.Logs {
		res := l.Emitter.Resource
		for _, name := range []string{"service.name", "service.instance.id", "deployment.environment.name"} {
			if res.Value(name) != metric.Value(name) {
				t.Errorf("%s: %s is %q in the log and %q on the metrics", l.Label, name, res.Value(name), metric.Value(name))
			}
		}
		fn, has := res.Get("faas.name")
		switch l.Label {
		case "log 3":
			if !has || !strings.Contains(l.Body[0], fn) {
				t.Errorf("log 3: resource %v, body %q", res, l.Body)
			}
			own[fn] = true
		default:
			if has {
				t.Errorf("%s is in the instance's log and carries faas.name: %v", l.Label, res)
			}
		}
	}
	if !own["resize"] || !own["export"] {
		t.Errorf("functions with a log of their own: %v", own)
	}
	for _, text := range []string{
		"unit: faas\nlogs:\n  - {rate: 1, resource: entity, body: x}\n",
		"unit: faas\nlogs:\n  - {rate: 1, resource: pod, body: x}\n",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), "resource") {
			t.Errorf("%q: %v", text, err)
		}
	}
	// A receiver's unit keeps the name whoever shipped its log gave it.
	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": `
unit: memcached
logs:
  - {rate: 1, body: "a line"}
`})
	if len(p.Logs) == 0 || p.Logs[0].Emitter.Resource.Value("service.name") != "memcached" {
		t.Errorf("memcached's log: %v", p.Logs)
	}
}

// Weights by an attribute the metric only has when asked for do nothing
// until the rule asks for it.
func TestWeightsByConditionalAttribute(t *testing.T) {
	p := testPlan(t, []string{"container"}, map[string]string{"container": `
unit: container
metrics:
  container.cpu.time:
    weights: {cpu.mode: {user: 3}}
`})
	if w := warningsWith(p, `weights names "cpu.mode", which the metric has only when attrs or rows give it values`); len(w) != 1 || len(p.Warnings) != 1 {
		t.Errorf("warnings: %v", p.Warnings)
	}
	p = testPlan(t, []string{"container"}, map[string]string{"container": `
unit: container
metrics:
  container.cpu.time:
    model: rate
    attrs: {cpu.mode: [user, system]}
    weights: {cpu.mode: {user: 3}}
`})
	if len(p.Warnings) != 0 {
		t.Errorf("warnings: %v", p.Warnings)
	}
}

// A rule for a metric that is planned from the topology does nothing, and
// the overlay's author is told.
func TestRuleOnTopologyMetric(t *testing.T) {
	p := testPlan(t, []string{"db"}, map[string]string{"db": `
unit: db
metrics:
  db.client.connection.limit: {value: 50}
  db.client.connection.*: {noise: 0}
`})
	if w := warningsWith(p, "planned from the topology"); len(w) != 2 {
		t.Errorf("want a warning for each rule, got %v", p.Warnings)
	}
	if len(p.Warnings) != 2 {
		t.Errorf("warnings: %v", p.Warnings)
	}
}

// A keep section holds names with one placeholder each, and a name nothing
// uses is pointed out.
func TestKeepChecks(t *testing.T) {
	for text, want := range map[string]string{
		"unit: memcached\nlogs:\n  - {rate: 1, body: x, keep: {\"a b\": \"{int:1:2}\"}}\n":               "is not a name",
		"unit: memcached\nlogs:\n  - {rate: 1, body: \"{n}\", keep: {n: \"int:1:2\"}}\n":                 "needs one placeholder",
		"unit: memcached\nlogs:\n  - {rate: 1, body: \"{n}\", keep: {n: \"{int:1:2} and {int:3:4}\"}}\n": "needs one placeholder",
		"unit: postgresql\nevents:\n  db.server.query_sample: {keep: {n: \"about {int:1:2}\"}}\n":        "needs one placeholder",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", text, err, want)
		}
	}
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
logs:
  - {rate: 1, body: "since {time:-held}", keep: {held: "{int:25:90}", spare: "{int:1:2}"}}
events:
  db.server.query_sample:
    keep: {held: "{int:25:90}", idle: "{int:1:2}"}
    attrs:
      postgresql.query_start: ["{time:-held}"]
`})
	if w := warningsWith(p, "keep gives"); len(w) != 2 || len(p.Warnings) != 2 ||
		!strings.Contains(strings.Join(w, "\n"), `log 1: keep gives "spare" a value`) ||
		!strings.Contains(strings.Join(w, "\n"), `event db.server.query_sample: keep gives "idle" a value`) {
		t.Errorf("warnings: %v", p.Warnings)
	}
}

// Cases give the rows made from the topology more values, by what their
// statement is: a plan that names the statement's own table.
func TestRowCases(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
logs:
  - rate: 1
    severity: info
    from_topology: {q: statement}
    cases:
      - values: {how: "scan of {collection}"}
      - when: {operation: [INSERT, UPDATE, DELETE]}
        values: {how: "write to {collection} in {namespace}"}
    body: "{how}: {q}"
events:
  db.server.query_plan:
    from_topology:
      postgresql.queryid: id_number
      db.namespace: namespace
    cases:
      - values: {postgresql.query_plan: '{"Plan":{"Node Type":"Index Scan","Relation Name":"{collection}","Rows":{int:1:9}}}'}
      - when: {operation: UPDATE}
        values: {postgresql.query_plan: '{"Plan":{"Node Type":"ModifyTable","Operation":"Update","Relation Name":"{collection}"}}'}
`})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	lines, plans, updates := 0, 0, 0
	for _, l := range p.Logs {
		switch l.Label {
		case "log 1":
			for _, body := range l.Body {
				lines++
				how, q, _ := strings.Cut(body, ": ")
				write := strings.HasPrefix(q, "INSERT") || strings.HasPrefix(q, "UPDATE") || strings.HasPrefix(q, "DELETE")
				if write != strings.HasPrefix(how, "write to ") || (!write && !strings.HasPrefix(how, "scan of ")) {
					t.Errorf("%q", body)
				}
				// The table the case names is the one in the statement.
				table := strings.Fields(strings.TrimPrefix(strings.TrimPrefix(how, "write to "), "scan of "))[0]
				if !strings.Contains(q, table) {
					t.Errorf("%q names %s, which is not in the statement", body, table)
				}
			}
		case "event db.server.query_plan":
			for _, row := range l.RowSets[0] {
				plans++
				plan := row.Value("postgresql.query_plan")
				if !strings.Contains(plan, `"Relation Name":"`) || strings.Contains(plan, "{collection}") || !strings.Contains(plan+" ", `{int:1:9}`) && !strings.Contains(plan, "ModifyTable") {
					t.Errorf("plan %q", plan)
				}
				if strings.Contains(plan, "ModifyTable") {
					updates++
				}
			}
		}
	}
	if lines == 0 || plans == 0 || updates == 0 || updates == plans {
		t.Errorf("%d lines, %d plans, %d of them of updates", lines, plans, updates)
	}
	for text, want := range map[string]string{
		"unit: postgresql\nlogs:\n  - {rate: 1, body: \"{a}\", cases: [{values: {a: x}}]}\n":                                                     "there is no from_topology",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: \"{q}\", from_topology: {q: statement}, cases: [{when: {operation: SELECT}}]}\n":           "needs values",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: \"{q}{a}\", from_topology: {q: statement}, cases: [{when: {table: x}, values: {a: x}}]}\n": "is not something the topology knows",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: \"{q}{a}\", from_topology: {q: statement}, cases: [{when: {route: /}, values: {a: x}}]}\n": "from_topology reads statements",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: \"{q}\", from_topology: {q: statement}, cases: [{values: {q: x}}]}\n":                      "which from_topology already maps",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", text, err, want)
		}
	}
	// A name the cases give and the line never uses.
	p = testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
logs:
  - {rate: 1, body: "{q}", from_topology: {q: statement}, cases: [{values: {spare: x}}]}
`})
	if w := warningsWith(p, `cases give "spare" a value`); len(w) != 1 || len(p.Warnings) != 1 {
		t.Errorf("warnings: %v", p.Warnings)
	}
}

// TestStatementFields checks what from_topology and cases can read of a
// statement beyond its text: the text as a receiver reports it, and how
// often it runs, how many rows it touches and how long it takes in a minute.
func TestStatementFields(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
events:
  db.server.top_query:
    rate: 0.5
    per: row
    from_topology:
      db.query.text: obfuscated
      postgresql.queryid: id_number
      x.sql_id: id_base32
      x.plan_hash: id_short
      x.id: id
      x.caps: id_caps
      x.hexed: id_hexed
    cases:
      - values:
          postgresql.calls: "{calls_per_minute}"
          postgresql.rows: "{rows_per_minute}"
          postgresql.total_exec_time: "{seconds_per_minute}"
          postgresql.shared_blks_hit: "{lognorm:{calls_per_minute*4}:0.2:0}"
`})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	var src *LogSource
	for _, l := range p.Logs {
		if l.Label == "event db.server.top_query" {
			src = l
		}
	}
	if src == nil {
		t.Fatal("no top_query source")
	}
	rows := src.RowSets[0]
	// per: row: the rate is each row's, and no statement has more rows
	// than another.
	seen, ids := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		text := row.Value("db.query.text")
		if seen[text] {
			t.Errorf("%q has more than one row", text)
		}
		seen[text] = true
		if strings.Contains(text, "$") || !strings.Contains(text, "?") {
			t.Errorf("statement %q is not as a receiver reports it", text)
		}
		calls, err1 := strconv.ParseFloat(row.Value("postgresql.calls"), 64)
		n, err2 := strconv.ParseFloat(row.Value("postgresql.rows"), 64)
		secs, err3 := strconv.ParseFloat(row.Value("postgresql.total_exec_time"), 64)
		if err1 != nil || err2 != nil || err3 != nil || calls <= 0 || n <= 0 || secs <= 0 {
			t.Fatalf("%q: calls %q, rows %q, time %q", text, row.Value("postgresql.calls"), row.Value("postgresql.rows"), row.Value("postgresql.total_exec_time"))
		}
		// A call takes milliseconds and touches at least a row.
		if per := secs / calls; per < 0.0005 || per > 0.05 {
			t.Errorf("%q: %g s a call", text, per)
		}
		if n < calls*0.99 {
			t.Errorf("%q: %g rows in %g calls", text, n, calls)
		}
		// The shapes an Oracle instance gives a statement's ids: thirteen
		// characters without e, i, l and o, the first of them one of
		// sixteen, and a number of 32 bits.
		id, hash := row.Value("x.sql_id"), row.Value("x.plan_hash")
		if len(id) != 13 || strings.Trim(id, "0123456789abcdfghjkmnpqrstuvwxyz") != "" || !strings.ContainsRune("0123456789abcdfg", rune(id[0])) {
			t.Errorf("%q: SQL_ID %q", text, id)
		}
		if n, err := strconv.ParseUint(hash, 10, 32); err != nil || n == 0 {
			t.Errorf("%q: plan hash %q", text, hash)
		}
		if ids[id] || ids[hash] {
			t.Errorf("%q: its ids %s and %s are another statement's too", text, id, hash)
		}
		ids[id], ids[hash] = true, true
		// And the two ways SQL Server's hash is written: in capitals, and
		// as the receiver reports it, the text 0x... hex-encoded again.
		caps, hexed := row.Value("x.caps"), row.Value("x.hexed")
		if caps != strings.ToUpper(row.Value("x.id")) || len(caps) != 16 {
			t.Errorf("%q: id %q in capitals is %q", text, row.Value("x.id"), caps)
		}
		if b, err := hex.DecodeString(hexed); err != nil || string(b) != "0x"+caps {
			t.Errorf("%q: %q does not hex-encode 0x%s", text, hexed, caps)
		}
		// {field*4} is the field, multiplied.
		hit := row.Value("postgresql.shared_blks_hit")
		var m float64
		if _, err := fmt.Sscanf(hit, "{lognorm:%g:0.2:0}", &m); err != nil || math.Abs(m/(4*calls)-1) > 0.01 {
			t.Errorf("%q: blocks hit %q with %g calls", text, hit, calls)
		}
	}
	if len(rows) < 3 {
		t.Fatalf("%d statements", len(rows))
	}
	if want := 0.5 * float64(len(rows)); math.Abs(src.Rate-want) > 1e-9 {
		t.Errorf("rate %g, want %g: 0.5 for each of %d rows", src.Rate, want, len(rows))
	}
	for text, want := range map[string]string{
		"unit: postgresql\nevents:\n  db.server.top_query: {per: row}\n":                                   "per: row needs rows or from_topology",
		"unit: postgresql\nevents:\n  db.server.top_query: {per: each}\n":                                  "per must be calls or row",
		"unit: postgresql\nevents:\n  db.server.top_query: {from_topology: {db.query.text: normalized}}\n": "it must be statement, obfuscated,",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", text, err, want)
		}
	}
}

// TestWhere checks that where keeps only the statements that fit, that a
// rule drops out where the services do nothing that fits, and that an event
// can have a second rule under a label.
func TestWhere(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
entities:
  database:
    attrs:
      postgresql.database.name: {topology: namespaces, default: [shop]}
logs:
  - rate: 1
    entity: database
    where: {statement: ["UPDATE*", "DELETE*", "*FOR UPDATE"]}
    body: "waiting in {postgresql.database.name}"
  - rate: 1
    from_topology: {q: statement}
    where: {operation: SELECT, statement: "*LIMIT*"}
    rows: [{q: "never used"}]
    body: "{q}"
  - rate: 1
    from_topology: {q: statement}
    where: {operation: TRUNCATE}
    rows: [{q: "never used"}]
    body: "{q}"
events:
  db.server.query_sample:
    rate: 1
    from_topology: {db.query.text: statement}
  db.server.query_sample#blocked:
    rate: 0
    surge: 2
    role: saturation
    from_topology: {db.query.text: statement}
    where: {statement: ["UPDATE*", "DELETE*", "*FOR UPDATE"]}
  db.server.query_sample#never:
    rate: 1
    where: {operation: TRUNCATE}
`})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	got := map[string][]*LogSource{}
	for _, l := range p.Logs {
		got[l.Label] = append(got[l.Label], l)
	}
	// Only the database the services write to has the line.
	if n := len(got["log 1"]); n != 1 || !strings.Contains(got["log 1"][0].Body[0], "inventory") {
		t.Errorf("log 1: %d sources: %v", n, got["log 1"])
	}
	if l := got["log 2"]; len(l) != 1 || len(l[0].Body) == 0 {
		t.Fatalf("log 2: %v", l)
	}
	for _, body := range got["log 2"][0].Body {
		if !strings.HasPrefix(body, "SELECT") || !strings.Contains(body, "LIMIT") {
			t.Errorf("log 2 has %q", body)
		}
	}
	// Nothing fits: no line, not the rows that stand in for a topology.
	if len(got["log 3"]) != 0 {
		t.Errorf("log 3 is planned: %v", got["log 3"][0].Body)
	}
	plain, blocked := got["event db.server.query_sample"], got["event db.server.query_sample #blocked"]
	if len(plain) != 1 || len(blocked) != 1 || len(got["event db.server.query_sample #never"]) != 0 {
		t.Fatalf("sources: %d plain, %d blocked, %d never", len(plain), len(blocked), len(got["event db.server.query_sample #never"]))
	}
	if blocked[0].EventName != "db.server.query_sample" || blocked[0].Surge != 2 || blocked[0].Seed == plain[0].Seed {
		t.Errorf("blocked: %+v", blocked[0])
	}
	selects := 0
	for _, row := range plain[0].RowSets[0] {
		if strings.HasPrefix(row.Value("db.query.text"), "SELECT") && !strings.Contains(row.Value("db.query.text"), "FOR UPDATE") {
			selects++
		}
	}
	if selects == 0 {
		t.Error("the plain rule has no SELECT")
	}
	for _, row := range blocked[0].RowSets[0] {
		q := row.Value("db.query.text")
		if !strings.HasPrefix(q, "UPDATE") && !strings.HasSuffix(q, "FOR UPDATE") {
			t.Errorf("a blocked session runs %q", q)
		}
	}
	for text, want := range map[string]string{
		"unit: postgresql\nlogs:\n  - {rate: 1, body: x, where: {table: x}}\n":                                      "is not something the topology knows",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: x, where: {operation: SELECT, route: /}}\n":                   "one is of a statement, the other of a request",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: \"{q}\", from_topology: {q: statement}, where: {route: /}}\n": "from_topology reads statements",
		"unit: postgresql\nlogs:\n  - {rate: 1, body: x, where: {operation: []}}\n":                                 "gives operation no value",
		"unit: postgresql\nevents:\n  db.server.nosuch#a: {rate: 1}\n":                                              "",
	} {
		_, err := ParseOverlay([]byte(text))
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", text, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", text, err, want)
		}
	}
	// A label does not hide an event the unit does not have.
	p = testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": "unit: postgresql\nevents:\n  db.server.nosuch#a: {rate: 1}\n"})
	if w := warningsWith(p, `the unit has no event "db.server.nosuch"`); len(w) != 1 {
		t.Errorf("warnings: %v", p.Warnings)
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		pattern, v string
		want       bool
	}{
		{"kube-*", "kube-proxy", true}, {"kube-*", "kube-", true}, {"kube-*", "akube-x", false},
		{"*FOR UPDATE", "SELECT 1 FOR UPDATE", true}, {"*FOR UPDATE", "SELECT 1 FOR UPDATE NOWAIT", false},
		{"*LIMIT*", "SELECT 1 LIMIT $1", true}, {"*LIMIT*", "SELECT 1", false},
		{"a*b*c", "a-b-c", true}, {"a*b*c", "a-c-b", false}, {"ab*ba", "aba", false},
		{"*", "", true}, {"*", "anything", true},
		{"plain", "plain", true}, {"plain", "plainer", false},
	} {
		if got := (Match{c.pattern}).accepts(c.v); got != c.want {
			t.Errorf("%q accepts %q: %v", c.pattern, c.v, got)
		}
	}
}

// TestRequestLinesFollowTheirRoute checks that a line about the requests
// users make, written more often in an incident, has a source per route
// that follows that route's operation, and that a web server's own actor
// follows all of them.
func TestRequestLinesFollowTheirRoute(t *testing.T) {
	p := testPlan(t, []string{"nginx"}, map[string]string{"nginx": `
unit: nginx
metrics:
  nginx.requests: {base: 1, per: calls}
logs:
  - rate: 0.9
    per: calls
    from_topology: {method: method, path: path}
    body: "{method} {path} 200"
  - rate: 0.004
    surge: 1
    per: calls
    role: errors
    from_topology: {method: method, path: path}
    body: "{method} {path} 502"
  - rate: 0.004
    surge: 1
    per: calls
    role: errors
    from_topology: {method: method, path: path}
    where: {method: POST}
    body: "{method} {path} 503"
`})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	by := map[string][]*LogSource{}
	for _, l := range p.Logs {
		by[l.Label] = append(by[l.Label], l)
	}
	// The line no incident changes is one source for every route.
	if len(by["log 1"]) != 1 {
		t.Fatalf("log 1 has %d sources", len(by["log 1"]))
	}
	routes := map[string]bool{}
	for _, body := range by["log 1"][0].Body {
		routes[strings.TrimSuffix(body, " 200")] = true
	}
	// The failing line has one per route, each with its share of the rate
	// and an actor of its own.
	failing := by["log 2"]
	if len(failing) < 5 {
		t.Fatalf("log 2 has %d sources", len(failing))
	}
	rate, surge := 0.0, 0.0
	actors, seeds := map[string]bool{}, map[uint64]bool{}
	for _, l := range failing {
		rate += l.Rate
		surge += l.Surge
		actors[l.Actor.ID] = true
		seeds[l.Seed] = true
		methods := map[string]bool{}
		for _, body := range l.Body {
			methods[strings.Fields(body)[0]] = true
		}
		if len(methods) != 1 {
			t.Errorf("a source of log 2 writes about %v", l.Body)
		}
		if !strings.Contains(l.Actor.ID, "/front/") {
			t.Errorf("a source of log 2 has actor %s", l.Actor.ID)
		}
	}
	whole := by["log 1"][0].Rate / 0.9 // calls a second
	if math.Abs(rate-0.004*whole) > 1e-9 || math.Abs(surge-whole) > 1e-9 {
		t.Errorf("log 2: rate %g and surge %g in all, want %g and %g", rate, surge, 0.004*whole, whole)
	}
	if len(actors) != len(failing) || len(seeds) != len(failing) {
		t.Errorf("log 2: %d sources, %d actors, %d seeds", len(failing), len(actors), len(seeds))
	}
	// where still picks the routes.
	if n := len(by["log 3"]); n == 0 || n >= len(failing) {
		t.Errorf("log 3 has %d sources, log 2 %d", n, len(failing))
	}
	for _, l := range by["log 3"] {
		for _, body := range l.Body {
			if !strings.HasPrefix(body, "POST ") {
				t.Errorf("log 3 writes %q", body)
			}
		}
	}
	// The server's metrics follow every request.
	for _, st := range p.Streams {
		if st.Unit == "nginx" && !strings.HasSuffix(st.Actor.ID, "/front") {
			t.Errorf("an nginx stream has actor %s", st.Actor.ID)
		}
	}
}

// per: failures and per: successes share the calls out by how often they
// fail while nothing is wrong: route by route for a line about requests,
// and for a counter by what the instance is asked to do. Between them they
// are the calls, and the error base is the one that keeps them so.
func TestPerFailuresAndSuccesses(t *testing.T) {
	p := testPlan(t, []string{"nginx", "postgresql"}, map[string]string{"nginx": `
unit: nginx
metrics:
  nginx.requests: {base: 1, per: calls, spread: 0}
  nginx.connections_accepted: {base: 1, per: failures, spread: 0}
  nginx.connections_handled: {base: 1, per: successes, spread: 0}
logs:
  - rate: 1
    per: successes
    from_topology: {method: method, path: path, status: status, secs: seconds}
    body: "{method} {path} {status} {took:{secs}:0.4:3}"
  - rate: 1
    per: failures
    from_topology: {method: method, path: path, status: error_status}
    body: "{method} {path} {status}"
  - rate: 0.5
    per: failures
    surge: 0.1
    body: "upstream failed"
`, "postgresql": `
unit: postgresql
metrics:
  postgresql.commits: {base: 1, per: successes, spread: 0}
  postgresql.rollbacks: {base: 1, per: failures, spread: 0}
logs:
  - rate: 1
    per: failures
    severity: error
    body: "ERROR:  deadlock detected"
`})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	series := func(name string) []*Series {
		var out []*Series
		for _, st := range p.Streams {
			for _, s := range st.Series {
				if s.Metric.Name == name {
					out = append(out, s)
				}
			}
		}
		if len(out) == 0 {
			t.Fatalf("no series of %s", name)
		}
		return out
	}
	near := func(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(math.Abs(a), math.Abs(b)) }

	// The web server: the requests users make.
	calls := series("nginx.requests")[0].Model.Base
	failed, ok := series("nginx.connections_accepted")[0], series("nginx.connections_handled")[0]
	if !near(failed.Model.Base+ok.Model.Base, calls) {
		t.Errorf("nginx: %g failures and %g successes a second of %g calls", failed.Model.Base, ok.Model.Base, calls)
	}
	usual := failed.Model.Base / calls
	if usual <= 0 || usual > 0.05 {
		t.Errorf("nginx: %g of its requests fail as usual", usual)
	}
	if failed.Model.Role != RoleErrors || !near(failed.Model.ErrBase, usual/(1-usual)) {
		t.Errorf("nginx failures: role %s, error base %g, want errors and %g", failed.Model.Role, failed.Model.ErrBase, usual/(1-usual))
	}
	if ok.Model.Role != RoleSuccesses {
		t.Errorf("nginx successes: role %s", ok.Model.Role)
	}

	by := map[string][]*LogSource{}
	for _, l := range p.Logs {
		by[l.Unit+" "+l.Label] = append(by[l.Unit+" "+l.Label], l)
	}
	good, bad := by["nginx log 1"], by["nginx log 2"]
	if len(good) < 5 || len(good) != len(bad) {
		t.Fatalf("nginx: %d sources of successes, %d of failures", len(good), len(bad))
	}
	sum, differ := 0.0, false
	for i := range good {
		g, b := good[i], bad[i]
		if len(g.Body) != 1 || len(b.Body) != 1 {
			t.Fatalf("a route's source writes %q and %q", g.Body, b.Body)
		}
		gf, bf := strings.Fields(g.Body[0]), strings.Fields(b.Body[0])
		if gf[0] != bf[0] || gf[1] != bf[1] {
			t.Fatalf("sources %d are about %q and %q", i, g.Body[0], b.Body[0])
		}
		wantStatus := "200"
		if gf[0] == "POST" {
			wantStatus = "201"
		}
		if gf[2] != wantStatus || bf[2] != "500" {
			t.Errorf("%s %s: statuses %s and %s", gf[0], gf[1], gf[2], bf[2])
		}
		if !strings.HasPrefix(gf[3], "{took:") || strings.Contains(gf[3], "secs") {
			t.Errorf("%s %s: the time is %q", gf[0], gf[1], gf[3])
		}
		route := g.Rate + b.Rate
		sum += route
		u := b.Rate / route
		if g.Role != RoleSuccesses || b.Role != RoleErrors || !near(b.ErrBase, u/(1-u)) {
			t.Errorf("%s %s: roles %s and %s, error base %g for a usual %g", gf[0], gf[1], g.Role, b.Role, b.ErrBase, u)
		}
		if g.Actor != b.Actor && g.Actor.ID != b.Actor.ID {
			t.Errorf("%s %s: actors %s and %s", gf[0], gf[1], g.Actor.ID, b.Actor.ID)
		}
		if !near(u, usual) {
			differ = true
		}
	}
	if !near(sum, calls) {
		t.Errorf("nginx: the routes' lines come to %g a second, the calls to %g", sum, calls)
	}
	if !differ {
		t.Errorf("every route fails as often as the next: %g", usual)
	}
	// A line that is not about a request goes by all of them, and a surge
	// is for each call.
	if l := by["nginx log 3"]; len(l) != 1 || !near(l[0].Rate, 0.5*calls*usual) || !near(l[0].Surge, 0.1*calls) ||
		l[0].Role != RoleErrors || !near(l[0].ErrBase, usual/(1-usual)) {
		t.Errorf("nginx log 3: %+v", l)
	}

	// The database: the statements the services run on it.
	commits, rollbacks := series("postgresql.commits"), series("postgresql.rollbacks")
	if len(commits) != len(rollbacks) {
		t.Fatalf("%d series of commits, %d of rollbacks", len(commits), len(rollbacks))
	}
	// (This overlay has no entities, so each series is the whole
	// instance's: one of them is what the instance's log line goes by.)
	whole, lost := commits[0].Model.Base+rollbacks[0].Model.Base, rollbacks[0].Model.Base
	for i := range commits {
		if commits[i].Model.Role != RoleSuccesses || rollbacks[i].Model.Role != RoleErrors {
			t.Errorf("postgresql: roles %s and %s", commits[i].Model.Role, rollbacks[i].Model.Role)
		}
		if !near(commits[i].Model.Base+rollbacks[i].Model.Base, whole) || !near(rollbacks[i].Model.Base, lost) {
			t.Errorf("postgresql: series %d has %g commits and %g rollbacks a second", i, commits[i].Model.Base, rollbacks[i].Model.Base)
		}
	}
	dbUsual := lost / whole
	if dbUsual <= 0 || dbUsual > 0.05 || near(dbUsual, usual) {
		t.Errorf("postgresql: %g of its statements fail as usual (nginx's requests: %g)", dbUsual, usual)
	}
	if l := by["postgresql log 1"]; len(l) != 1 || !near(l[0].Rate, lost) {
		t.Errorf("postgresql log 1: %d sources at %g a second, want one at %g", len(l), l[0].Rate, lost)
	}

	// What cannot be said.
	for text, want := range map[string]string{
		"unit: nginx\nmetrics:\n  nginx.requests: {base: 1, per: failures, role: latency}\n":           "per: failures counts the calls that fail",
		"unit: nginx\nmetrics:\n  nginx.requests: {base: 1, per: successes, role: errors}\n":           "per: successes counts the calls that do not fail",
		"unit: nginx\nmetrics:\n  nginx.requests: {base: 1, per: successes, surge: 2}\n":               "an incident adds no successes",
		"unit: nginx\nlogs:\n  - {rate: 1, per: failures, role: saturation, body: x}\n":                "per: failures is a line for each call that fails",
		"unit: nginx\nlogs:\n  - {rate: 1, per: successes, surge: 1, body: x}\n":                       "an incident adds no successes",
		"unit: nginx\nlogs:\n  - {rate: 1, per: sometimes, body: x}\n":                                 "per must be calls, failures or successes",
		"unit: nginx\nlogs:\n  - {rate: 1, body: \"{s}\", from_topology: {s: status, q: statement}}\n": "mixes fields of a statement",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error saying %q", text, err, want)
		}
	}
}

// A twin that has none of its metric's series to follow says so, unless the
// metric it follows has been switched off; and it takes how it follows the
// load and how much it wanders from the series it follows.
func TestTwinsAndWhatTheyFollow(t *testing.T) {
	const ov = `
unit: memcached
metrics:
  memcached.commands: {model: rate, base: 2, load: 0.4, noise: 0.3}
  memcached.evictions: {model: rate, base: 2, twin: memcached.commands}
  memcached.network: {model: rate, base: 2, each: 100, twin: memcached.connections.total}
  memcached.connections.total: {model: rate, base: 2, load: 0.4, noise: 0.3}
`
	p := testPlan(t, []string{"memcached"}, map[string]string{"memcached": ov})
	got := warningsWith(p, "is a twin of")
	if len(got) != 1 || !strings.Contains(got[0], "metric memcached.evictions is a twin of memcached.commands, but none of its series has one of that metric's to follow (the first has no attributes)") {
		t.Errorf("warnings: %q, want one about the evictions, whose twin has a command they do not", got)
	}
	for _, s := range seriesOf(p, "memcached.network") {
		if s.Model.Load != 0.4 || s.Model.Noise != 0.3 {
			t.Errorf("network %s: load %v and noise %v, where the connections it follows have 0.4 and 0.3",
				s.Attrs.Value("direction"), s.Model.Load, s.Model.Noise)
		}
	}
	// A metric the spec has switched off is no mistake of the overlay's.
	p = testPlan(t, []string{"memcached"}, map[string]string{"memcached": ov}, func(sp *spec.Spec) {
		sp.Units["memcached"].Metrics = map[string]bool{"memcached.commands": false}
	})
	if got := warningsWith(p, "is a twin of"); len(got) != 0 {
		t.Errorf("warnings about a twin of a metric that is off: %q", got)
	}
}

// A unit no service calls says itself how often it fails while nothing is
// wrong; without that it fails as often as the users' requests do.
func TestUsualFailuresOfAnUncalledUnit(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(math.Abs(a), math.Abs(b)) }
	// shares plans the unit three times, with one counter for each call,
	// for each that fails and for each that does not, and returns the
	// shares of the calls the last two count; and the same of three lines.
	shares := func(usual string) (failed, ok float64, s *Series) {
		t.Helper()
		series := map[string]*Series{}
		for _, per := range []string{"calls", "failures", "successes"} {
			p := testPlan(t, []string{"riak"}, map[string]string{"riak": "unit: riak\n" + usual + "\nmetrics:\n  riak.node.read_repair.count: {base: 1, per: " + per + `, spread: 0}
logs:
  - {rate: 1, per: calls, body: "a request"}
  - {rate: 1, per: failures, body: "request timed out"}
  - {rate: 1, per: successes, body: "request served"}
`})
			if len(p.Warnings) != 0 {
				t.Fatalf("%q: warnings: %v", usual, p.Warnings)
			}
			series[per] = firstSeries(t, p, "riak.node.read_repair.count")
			if per != "failures" {
				continue
			}
			lines := map[string]*LogSource{}
			for _, l := range p.Logs {
				if l.Unit == "riak" && lines[l.Label] == nil {
					lines[l.Label] = l
				}
			}
			all, bad, good := lines["log 1"], lines["log 2"], lines["log 3"]
			if all == nil || bad == nil || good == nil {
				t.Fatalf("%q: lines %v", usual, lines)
			}
			s := series[per]
			if !near(bad.Rate+good.Rate, all.Rate) || !near(bad.ErrBase, s.Model.ErrBase) || bad.Role != RoleErrors || good.Role != RoleSuccesses {
				t.Errorf("%q: of %g lines a second %g are of failures (role %s, error base %g; the counter's is %g) and %g of successes (role %s)",
					usual, all.Rate, bad.Rate, bad.Role, bad.ErrBase, s.Model.ErrBase, good.Rate, good.Role)
			}
			failed = bad.Rate / all.Rate
		}
		calls := series["calls"].Model.Base
		if got := series["failures"].Model.Base / calls; !near(got, failed) {
			t.Errorf("%q: %g of the calls fail by the counter and %g by the line", usual, got, failed)
		}
		return failed, series["successes"].Model.Base / calls, series["failures"]
	}

	// Unset: the share of the users' requests that fails.
	failed, ok, _ := shares("")
	if failed <= leastFailures || failed > 0.05 || !near(failed+ok, 1) {
		t.Errorf("without usual_failures %g of the calls fail and %g do not", failed, ok)
	}
	// Its own share.
	failed, ok, s := shares("usual_failures: 0.0001")
	if !near(failed, 0.0001) || !near(ok, 0.9999) || !near(s.Model.ErrBase, 0.0001/0.9999) || s.Model.Role != RoleErrors {
		t.Errorf("usual_failures 0.0001: %g fail, %g do not, error base %g, role %s", failed, ok, s.Model.ErrBase, s.Model.Role)
	}
	// Never is next to never, so that an incident's failures have something
	// to be measured against.
	failed, ok, s = shares("usual_failures: 0")
	if !near(failed, leastFailures) || !near(ok, 1-leastFailures) || s.Model.ErrBase <= 0 {
		t.Errorf("usual_failures 0: %g fail, %g do not, error base %g", failed, ok, s.Model.ErrBase)
	}

	// A unit the services do call fails as their calls of it do, whatever
	// its overlay says.
	base := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": "unit: postgresql\nmetrics:\n  postgresql.rollbacks: {base: 1, per: failures, spread: 0}\n"})
	said := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": "unit: postgresql\nusual_failures: 0.4\nmetrics:\n  postgresql.rollbacks: {base: 1, per: failures, spread: 0}\n"})
	if a, b := firstSeries(t, base, "postgresql.rollbacks").Model.Base, firstSeries(t, said, "postgresql.rollbacks").Model.Base; !near(a, b) {
		t.Errorf("postgresql: %g rollbacks a second, and %g with usual_failures", a, b)
	}

	for _, bad := range []string{"-0.1", "0.6", ".nan"} {
		if _, err := ParseOverlay([]byte("unit: riak\nusual_failures: " + bad + "\n")); err == nil || !strings.Contains(err.Error(), "usual_failures is the share") {
			t.Errorf("usual_failures %s: %v", bad, err)
		}
	}
}

// A sum its receiver declares to only go up can report a reading all the
// same, when the overlay says the receiver does.
func TestNotMonotonic(t *testing.T) {
	plan := func(rule string) *Plan {
		return testPlan(t, []string{"haproxy"}, map[string]string{"haproxy": "unit: haproxy\nmetrics:\n" + rule})
	}
	warned := func(p *Plan, text string) bool {
		for _, w := range p.Warnings {
			if strings.Contains(w, text) {
				return true
			}
		}
		return false
	}
	// A level on a counter is a mistake...
	p := plan("  haproxy.requests.queued: {model: level, base: 3}\n")
	if !warned(p, "haproxy.requests.queued is a monotonic sum") || !warned(p, "not_monotonic: true") {
		t.Errorf("a level on a counter: warnings %v", p.Warnings)
	}
	if firstSeries(t, p, "haproxy.requests.queued").NotMonotonic {
		t.Errorf("the series is marked without the rule saying so")
	}
	// ...unless the overlay knows better.
	p = plan("  haproxy.requests.queued: {model: level, base: 3, not_monotonic: true}\n")
	if len(p.Warnings) != 0 {
		t.Errorf("not_monotonic: warnings %v", p.Warnings)
	}
	s := firstSeries(t, p, "haproxy.requests.queued")
	if !s.NotMonotonic || s.Model.Kind != Level || !s.Metric.Monotonic {
		t.Errorf("not_monotonic: marked %v, model %s, declared monotonic %v", s.NotMonotonic, s.Model.Kind, s.Metric.Monotonic)
	}
	// A case keeps what the metric says.
	p = plan("  haproxy.requests.queued: {value: 0, not_monotonic: true, cases: [{when: {haproxy.service_name: BACKEND}, model: level, base: 2}]}\n")
	for _, st := range p.Streams {
		for _, s := range st.Series {
			if s.Metric.Name == "haproxy.requests.queued" && !s.NotMonotonic {
				t.Errorf("a series of the metric (case %q) is not marked", s.Case)
			}
		}
	}
	// It is for a sum that is declared monotonic, and for the whole metric.
	p = plan("  haproxy.sessions.rate: {model: level, base: 3, not_monotonic: true}\n")
	if !warned(p, "haproxy.sessions.rate has not_monotonic") {
		t.Errorf("not_monotonic on a gauge: warnings %v", p.Warnings)
	}
	if _, err := ParseOverlay([]byte("unit: haproxy\nmetrics:\n  haproxy.requests.queued: {value: 0, cases: [{when: {haproxy.service_name: BACKEND}, not_monotonic: true}]}\n")); err == nil ||
		!strings.Contains(err.Error(), "not_monotonic is decided for the metric as a whole") {
		t.Errorf("not_monotonic in a case: %v", err)
	}
}

// A log line or an event can be for some of a unit's instances, or for some
// of the entities it is about: the primary's lines are not the
// secondaries'.
func TestWhenOfALogLineAndAnEvent(t *testing.T) {
	const overlay = `unit: mongodb
instances: 3
entities:
  database:
    attrs:
      database: [shop, admin, local]
logs:
  - {rate: 1, body: "everybody writes this"}
  - {rate: 1, when: {i: 0}, body: "the primary writes this"}
  - {rate: 1, when: {i: [1, 2]}, body: "the secondaries write this"}
  - {rate: 1, entity: database, when: {database: shop}, body: "about {database}"}
  - {rate: 1, entity: database, when: {database: "*o*", i: 2}, body: "on the last member, about {database}"}
  - {rate: 1, when: {service.instance.id: "mongodb-1*"}, body: "by what it is written under"}
`
	p := testPlan(t, []string{"mongodb"}, map[string]string{"mongodb": overlay})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	count := map[string]int{}
	for _, l := range p.Logs {
		if l.EventName == "" {
			count[l.Label]++
		}
	}
	// Three instances, each with three databases.
	want := map[string]int{"log 1": 3, "log 2": 1, "log 3": 2, "log 4": 3, "log 5": 2, "log 6": 1}
	for label, n := range want {
		if count[label] != n {
			t.Errorf("%s is written by %d, want %d (all: %v)", label, count[label], n, count)
		}
	}
	for _, l := range p.Logs {
		id, _ := l.Emitter.Resource.Get("service.instance.id")
		switch l.Label {
		case "log 2":
			if !strings.HasPrefix(id, "mongodb-0") {
				t.Errorf("the primary's line is written by %s", id)
			}
		case "log 3":
			if strings.HasPrefix(id, "mongodb-0") {
				t.Errorf("a secondary's line is written by %s", id)
			}
		case "log 4":
			if len(l.Body) != 1 || l.Body[0] != "about shop" {
				t.Errorf("the line about one database says %q", l.Body)
			}
		case "log 5":
			if !strings.HasPrefix(id, "mongodb-2") || len(l.Body) != 1 || l.Body[0] == "on the last member, about admin" {
				t.Errorf("the last member's line is written by %s and says %q", id, l.Body)
			}
		case "log 6":
			if !strings.HasPrefix(id, "mongodb-1") {
				t.Errorf("the line that goes by its resource is written by %s", id)
			}
		}
	}

	// An event's rule can be for some instances too, and another rule of
	// the same event for the others.
	const events = `unit: sqlserver
instances: 2
events:
  db.server.query_sample: {rate: 1, when: {i: 0}}
  db.server.query_sample#standby: {rate: 0.25, when: {i: 1}}
`
	p = testPlan(t, []string{"sqlserver"}, map[string]string{"sqlserver": events})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	rates := map[string][]float64{}
	for _, l := range p.Logs {
		if l.EventName == "db.server.query_sample" {
			rates[l.Label] = append(rates[l.Label], l.Rate)
		}
	}
	if a, b := rates["event db.server.query_sample"], rates["event db.server.query_sample #standby"]; len(a) != 1 || len(b) != 1 || a[0] != 1 || b[0] != 0.25 {
		t.Errorf("the event's rules are planned as %v", rates)
	}

	// What names nothing, and what fits nobody, is said.
	for body, want := range map[string]string{
		`logs: [{rate: 1, when: {nosuch: x}, body: "a"}]`:                "log 1: when names \"nosuch\"",
		`logs: [{rate: 1, when: {i: 7}, body: "a"}]`:                     "log 1: when fits no instance or entity, so the line is never written",
		`events: {db.server.query_sample: {rate: 1, when: {i: 7}}}`:      "event db.server.query_sample: when fits no instance, so the event is never written",
		`events: {db.server.query_sample: {rate: 1, when: {colour: x}}}`: "event db.server.query_sample: when names \"colour\"",
	} {
		p := testPlan(t, []string{"sqlserver"}, map[string]string{"sqlserver": "unit: sqlserver\n" + body + "\n"})
		found := false
		for _, w := range p.Warnings {
			found = found || strings.Contains(w, want)
		}
		if !found {
			t.Errorf("%s: no warning says %q: %v", body, want, p.Warnings)
		}
	}
	for _, body := range []string{
		`logs: [{rate: 1, when: {i: []}, body: "a"}]`,
		`logs: [{rate: 1, when: {i: ~}, body: "a"}]`,
		`events: {db.server.query_sample: {rate: 1, when: {i: []}}}`,
	} {
		if _, err := ParseOverlay([]byte("unit: sqlserver\n" + body + "\n")); err == nil || !strings.Contains(err.Error(), "when gives i") {
			t.Errorf("%s: err = %v, want a complaint about the when", body, err)
		}
	}
}

// TestTimers checks what every and at make of a log line and an event: a
// source on a timer, with a moment in the period that is its own unless at
// names it, and a rate that only says how many records that makes.
func TestTimers(t *testing.T) {
	p := testPlan(t, []string{"postgresql"}, map[string]string{"postgresql": `
unit: postgresql
logs:
  - every: 5m
    at: 2m
    body: "checkpoint starting: time"
  - every: 1h
    body: "hourly"
  - rate: 1
    body: "busy"
events:
  db.server.top_query:
    every: 1m
    per: row
    from_topology:
      db.query.text: obfuscated
  db.server.query_sample:
    every: 10s
  db.server.query_sample#writes:
    every: 30s
    from_topology: {db.query.text: obfuscated}
    where: {statement: "NO SUCH STATEMENT*"}
`}, func(sp *spec.Spec) {
		sp.Units["postgresql"].Instances = 2
	})
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings: %v", p.Warnings)
	}
	phases := map[string][]int64{}
	for _, l := range p.Logs {
		phases[l.Label] = append(phases[l.Label], l.Phase)
		switch l.Label {
		case "log 1":
			if l.Every != 300 || l.Phase != 120e9 || l.EachRow || math.Abs(l.Rate-1.0/300) > 1e-12 || l.Load != 0 {
				t.Errorf("log 1: every %d s, %d ns in, rate %g, load %g", l.Every, l.Phase, l.Rate, l.Load)
			}
		case "log 2":
			if l.Every != 3600 || l.Phase < 0 || l.Phase >= 3600e9 {
				t.Errorf("log 2: every %d s, %d ns in", l.Every, l.Phase)
			}
		case "log 3":
			if l.Every != 0 || l.EachRow {
				t.Errorf("log 3 has a rate and is on a timer of %d s", l.Every)
			}
		case "event db.server.top_query":
			rows := len(l.RowSets[0])
			if l.Every != 60 || !l.EachRow || rows < 3 || math.Abs(l.Rate-float64(rows)/60) > 1e-12 {
				t.Errorf("top_query: every %d s, each row %v, %d rows, rate %g", l.Every, l.EachRow, rows, l.Rate)
			}
		case "event db.server.query_sample":
			if l.Every != 10 || l.EachRow || math.Abs(l.Rate-0.1) > 1e-12 {
				t.Errorf("query_sample: every %d s, each row %v, rate %g", l.Every, l.EachRow, l.Rate)
			}
		case "event db.server.query_sample #writes":
			// Nothing the services do fits that rule: a timer does not
			// bring it back.
			t.Errorf("unexpected source %s", l.Label)
		}
	}
	// Two instances: the same moment where at names it, and each its own
	// where it does not.
	if ph := phases["log 1"]; len(ph) != 2 || ph[0] != ph[1] {
		t.Errorf("log 1 with at: 2m: %v", ph)
	}
	if ph := phases["log 2"]; len(ph) != 2 || ph[0] == ph[1] {
		t.Errorf("log 2 without at: %v", ph)
	}

	for text, want := range map[string]string{
		"unit: postgresql\nlogs:\n  - {every: 5m, rate: 1, body: x}\n":                            "it has no rate, per, load, role or surge",
		"unit: postgresql\nlogs:\n  - {every: 5m, role: errors, body: x}\n":                       "it has no rate, per, load, role or surge",
		"unit: postgresql\nlogs:\n  - {every: 5m, per: calls, body: x}\n":                         "it has no rate, per, load, role or surge",
		"unit: postgresql\nlogs:\n  - {every: 500ms, body: x}\n":                                  "every must be a whole number of seconds",
		"unit: postgresql\nlogs:\n  - {every: often, body: x}\n":                                  "every must be a whole number of seconds",
		"unit: postgresql\nlogs:\n  - {every: 5m, at: 5m, body: x}\n":                             "at must be a time from 0 up to the period of 5m",
		"unit: postgresql\nlogs:\n  - {rate: 1, at: 2m, body: x}\n":                               "at needs every",
		"unit: postgresql\nlogs:\n  - {body: x}\n":                                                "or every",
		"unit: postgresql\nevents:\n  db.server.top_query: {every: 1m, rate: 0.5}\n":              "it has no rate, load, role or surge, and no per but row",
		"unit: postgresql\nevents:\n  db.server.top_query: {every: 1m, per: calls}\n":             "it has no rate, load, role or surge, and no per but row",
		"unit: postgresql\nevents:\n  db.server.top_query: {every: 1m, surge: 2, role: errors}\n": "it has no rate, load, role or surge, and no per but row",
		"unit: postgresql\nevents:\n  db.server.top_query: {every: 0s}\n":                         "every must be a whole number of seconds",
	} {
		if _, err := ParseOverlay([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", text, err, want)
		}
	}
	// A load of 0 says what a timer does anyway.
	if _, err := ParseOverlay([]byte("unit: postgresql\nevents:\n  db.server.top_query: {every: 1m, load: 0, per: row, rows: [{a: b}]}\n")); err != nil {
		t.Errorf("every with load: 0: %v", err)
	}
}
