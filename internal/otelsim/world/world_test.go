package world

import (
	"math"
	"testing"
	"time"
)

var testRef = time.Date(2026, 3, 11, 12, 0, 0, 0, time.UTC) // a Wednesday

func buildDefault(t *testing.T, incidents ...Incident) *World {
	t.Helper()
	topo, err := DefaultTopology()
	if err != nil {
		t.Fatal(err)
	}
	w, err := Build("test", DefaultConfig(), DefaultLoad(), incidents, topo, testRef.Add(-24*time.Hour), testRef)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestDefaultTopology(t *testing.T) {
	w := buildDefault(t)
	if len(w.Services) < 10 {
		t.Fatalf("expected at least 10 services, got %d", len(w.Services))
	}
	if len(w.Entries) == 0 {
		t.Fatal("no entry operations")
	}
	seen := map[string]bool{}
	for _, s := range w.Services {
		seen[s.Language] = true
		for _, op := range s.Operations {
			if op.Visits <= 0 {
				t.Errorf("operation %s/%s is never reached", s.Name, op.Name)
			}
		}
		for _, p := range s.Pods {
			if p.Resource().Value("service.name") != s.Name || p.Resource().Value("k8s.pod.name") != p.Name {
				t.Errorf("pod %s has an inconsistent resource", p.Name)
			}
		}
	}
	for _, l := range Langs() {
		if !seen[l] {
			t.Errorf("the default topology has no %s service, so its runtime units would emit nothing", l)
		}
	}
	// Entry weights sum to one visit per user request.
	sum := 0.0
	for _, op := range w.Entries {
		sum += op.Visits
	}
	if math.Abs(sum-1) > 1e-9 {
		t.Errorf("entry visits sum to %v, want 1", sum)
	}
	for _, k := range []string{KindCluster, KindNode, KindHost, KindNamespace, KindDeployment, KindReplicaSet, KindDaemonSet, KindPod, KindContainer, KindService, KindProcess} {
		if len(w.Entities(k)) == 0 {
			t.Errorf("no %s entities", k)
		}
	}
}

func TestDeterministic(t *testing.T) {
	a, b := buildDefault(t), buildDefault(t)
	if len(a.Pods) != len(b.Pods) {
		t.Fatal("pod count differs between builds")
	}
	for i := range a.Pods {
		if a.Pods[i].Name != b.Pods[i].Name || a.Pods[i].UID != b.Pods[i].UID {
			t.Fatalf("pod %d differs between builds: %s vs %s", i, a.Pods[i].Name, b.Pods[i].Name)
		}
	}
	for _, ts := range []int64{testRef.Unix(), testRef.Unix() - 86400*3} {
		if a.Load(ts) != b.Load(ts) {
			t.Fatal("load differs between builds")
		}
	}
}

func TestLoadShape(t *testing.T) {
	w := buildDefault(t)
	// Averaged over four whole weeks the load is close to its nominal mean,
	// reduced by the weekend dip.
	start := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC).Unix() // a Monday
	sum, n, lo, hi := 0.0, 0, math.Inf(1), math.Inf(-1)
	for ts := start; ts < start+28*86400; ts += 300 {
		v := w.Load(ts)
		sum += v
		n++
		lo, hi = math.Min(lo, v), math.Max(hi, v)
	}
	mean := sum / float64(n)
	want := 1 - w.LoadCfg.Weekly*2/7
	if math.Abs(mean-want) > 0.05 {
		t.Errorf("mean load %v, want about %v", mean, want)
	}
	if lo <= 0 || hi > 2 || hi/lo < 1.5 {
		t.Errorf("implausible load range [%v, %v]", lo, hi)
	}
	// The daily peak is near the configured hour.
	day := time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC).Unix()
	if w.Load(day+14*3600) <= w.Load(day+2*3600) {
		t.Error("load at the peak hour should exceed load at night")
	}
}

func TestIncident(t *testing.T) {
	w := buildDefault(t, Incident{
		Name: "db slow", Start: "-2h", Duration: 30 * time.Minute, Target: "postgresql",
		Latency: 5, Errors: 0.2, Saturation: 0.9,
	})
	if u := w.UnmatchedIncidents(); len(u) != 0 {
		t.Fatalf("incident matched nothing: %v", u)
	}
	pg := w.Instance("postgresql", 0).Actor
	mid := testRef.Add(-2*time.Hour + 15*time.Minute).Unix()
	before := testRef.Add(-3 * time.Hour).Unix()
	if s := pg.Sample(before); s.Latency != 1 || s.Errors != 0 {
		t.Errorf("incident active before it starts: %+v", s)
	}
	if s := pg.Sample(mid); s.Latency < 4.9 || s.Errors < 0.19 || s.Saturation < 0.89 {
		t.Errorf("incident not in full effect at its midpoint: %+v", s)
	}
	// A service that queries PostgreSQL is slower and fails more during the
	// incident; one that does not is unaffected.
	var inventory, user *Operation
	for _, s := range w.Services {
		for _, op := range s.Operations {
			switch s.Name {
			case "inventory-service":
				inventory = op
			case "user-service":
				user = op
			}
		}
	}
	d0, e0 := Eval(inventory.Terms(), before)
	d1, e1 := Eval(inventory.Terms(), mid)
	if d1 < d0*2 || e1 < e0+0.1 {
		t.Errorf("inventory-service unaffected by the PostgreSQL incident: %v/%v -> %v/%v", d0, e0, d1, e1)
	}
	u0, _ := Eval(user.Terms(), before)
	u1, _ := Eval(user.Terms(), mid)
	if math.Abs(u1-u0) > 1e-12 {
		t.Errorf("user-service should be unaffected: %v -> %v", u0, u1)
	}
}

func TestTopologyErrors(t *testing.T) {
	cases := map[string]string{
		"unknown call": `services:
  - name: a
    language: go
    operations:
      - name: GET /x
        weight: 1
        steps: [{call: b/GET /y}]`,
		"cycle": `services:
  - name: a
    language: go
    operations:
      - name: GET /x
        weight: 1
        steps: [{call: a/GET /x}]`,
		"no entry": `services:
  - name: a
    language: go
    operations:
      - name: GET /x`,
		"bad language": `services:
  - name: a
    language: cobol
    operations:
      - name: GET /x
        weight: 1`,
	}
	for name, y := range cases {
		topo, err := ParseTopology([]byte(y))
		if err == nil {
			_, err = Build("s", DefaultConfig(), DefaultLoad(), nil, topo, testRef, testRef)
		}
		if err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// A service is reached on the port of the protocol it serves: the gRPC port
// only when it serves nothing over HTTP.
func TestServicePort(t *testing.T) {
	w := buildDefault(t)
	ports := map[int]int{}
	for _, s := range w.Services {
		http, grpc := false, false
		for _, op := range s.Operations {
			http = http || op.Kind == OpHTTP
			grpc = grpc || op.Kind == OpGRPC
		}
		want := HTTPPort
		if grpc && !http {
			want = GRPCPort
		}
		if got := s.Port(); got != want {
			t.Errorf("%s (http %v, grpc %v) is on port %d, want %d", s.Name, http, grpc, got, want)
		}
		ports[s.Port()]++
	}
	if ports[HTTPPort] == 0 || ports[GRPCPort] == 0 {
		t.Errorf("the default topology should have services on both ports: %v", ports)
	}
}

// Each language's logging library has its own names for the levels.
func TestSeverityText(t *testing.T) {
	want := map[string][6]string{ // trace, debug, info, warn, error, fatal
		"dotnet": {"Trace", "Debug", "Information", "Warning", "Error", "Critical"},
		"go":     {"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"},
		"java":   {"TRACE", "DEBUG", "INFO", "WARN", "ERROR", "FATAL"},
		"nodejs": {"trace", "debug", "info", "warn", "error", "fatal"},
		"python": {"DEBUG", "DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL"},
	}
	for _, id := range Langs() {
		names, ok := want[id]
		if !ok {
			t.Errorf("no expectation for language %s", id)
			continue
		}
		for i, level := range []string{"trace", "debug", "info", "warn", "error", "fatal"} {
			if got := langs[id].SeverityText(level); got != names[i] {
				t.Errorf("%s writes %s as %q, want %q", id, level, got, names[i])
			}
		}
	}
}

// A language can name a scope per metric prefix; the longest prefix it knows
// wins, and a name it does not know falls back to the application's scope.
func TestScopeByPrefix(t *testing.T) {
	dotnet := langs["dotnet"]
	for name, want := range map[string]string{
		"aspnetcore.routing.match_attempts":               "Microsoft.AspNetCore.Routing",
		"aspnetcore.rate_limiting.request.lease.duration": "Microsoft.AspNetCore.RateLimiting",
		"aspnetcore.diagnostics.exceptions":               "Microsoft.AspNetCore.Diagnostics",
	} {
		if got := dotnet.Scope(name).Name; got != want {
			t.Errorf("%s is reported under scope %q, want %q", name, got, want)
		}
	}
	if app, got := dotnet.Scope("app"), dotnet.Scope("no.such.family"); got != app {
		t.Errorf("an unknown family gets scope %+v, want the application's %+v", got, app)
	}
}

// Clients reach a unit of several instances by one name, and a unit of one
// by its instance.
func TestClientAddress(t *testing.T) {
	w := buildDefault(t)
	var in *Instance
	for _, x := range w.Instances() {
		if x.Index == 0 {
			in = x
			break
		}
	}
	if in == nil {
		t.Fatal("the default world has no instance")
	}
	own := in.Address
	if own == "" || in.ClientAddress() != own {
		t.Fatalf("an instance of a unit of one is reached at %q, its address is %q", in.ClientAddress(), own)
	}
	w.SetInstances(in.Unit, 3)
	if want := in.Unit + "." + w.Cfg.Environment + ".internal"; in.ClientAddress() != want || in.Address != own {
		t.Errorf("a unit of three is reached at %q (want %q) and its first instance is %q (want %q)",
			in.ClientAddress(), want, in.Address, own)
	}
	w.SetInstances(in.Unit, 1)
	if in.ClientAddress() != own {
		t.Errorf("back to one instance, it is reached at %q", in.ClientAddress())
	}
	w.SetInstances("no-such-unit", 3) // nothing to do, and nothing to break
}

// TestFollowing checks an actor that stands in front of the services: it
// feels what the requests it passes on feel, in the measure the traces show.
func TestFollowing(t *testing.T) {
	w := buildDefault(t, Incident{
		Name: "payments down", Start: "-2h", Duration: 30 * time.Minute, Target: "api.paylane.example",
		Latency: 3, Errors: 0.45,
	})
	var checkout, product *Operation
	for _, s := range w.Services {
		for _, op := range s.Operations {
			switch op.Name {
			case "POST /checkout":
				checkout = op
			case "GET /products/{id}":
				product = op
			}
		}
	}
	if checkout == nil || product == nil {
		t.Fatal("the default topology has no checkout or product operation")
	}
	nginx := w.Instance("nginx", 0).Actor
	all := w.Following(nginx)
	paying := w.Following(nginx, checkout)
	browsing := w.Following(nginx, product)
	mid := testRef.Add(-2*time.Hour + 15*time.Minute).Unix()
	before := testRef.Add(-3 * time.Hour).Unix()

	// With nothing wrong, it is the actor it stands on.
	for _, a := range []*Actor{all, paying, browsing} {
		if got, want := a.Sample(before), nginx.Sample(before); got != want {
			t.Errorf("%s before the incident: %+v, want %+v", a.ID, got, want)
		}
	}
	// The route that pays fails as often as its operation does in the
	// traces, on top of what it usually fails.
	_, e0 := Eval(checkout.Terms(), before)
	d0, _ := Eval(checkout.Terms(), before)
	d1, e1 := Eval(checkout.Terms(), mid)
	s := paying.Sample(mid)
	if want := (e1 - e0) / (1 - e0); want < 0.2 || math.Abs(s.Errors-want) > 1e-9 {
		t.Errorf("checkout: errors %v, want %v", s.Errors, want)
	}
	if want := d1 / d0; want < 1.2 || math.Abs(s.Latency-want) > 1e-9 {
		t.Errorf("checkout: latency %v, want %v", s.Latency, want)
	}
	// A route that does not is as it was.
	if got, want := browsing.Sample(mid), nginx.Sample(mid); got != want {
		t.Errorf("product page during the incident: %+v, want %+v", got, want)
	}
	// All requests together fail a little: checkout is a few of them.
	if s := all.Sample(mid); s.Errors <= 0 || s.Errors >= paying.Sample(mid).Errors/2 || s.Latency <= 1 {
		t.Errorf("all requests during the incident: %+v", s)
	}
	// An incident on the actor itself still counts.
	w2 := buildDefault(t, Incident{Name: "nginx", Start: "-2h", Duration: 30 * time.Minute, Target: "nginx", Errors: 0.3})
	if s := w2.Following(w2.Instance("nginx", 0).Actor).Sample(mid); s.Errors < 0.29 {
		t.Errorf("an incident on nginx itself: %+v", s)
	}
}
