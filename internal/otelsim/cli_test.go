package otelsim

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/spec"
)

// cli runs a command and returns its exit code and what it printed.
func cli(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = CLI(args, &out, &errb)
	return code, out.String(), errb.String()
}

const cliNow = "2026-12-16T18:00:00Z"

func TestCLIUsage(t *testing.T) {
	if code, out, errb := cli(); code != 2 || out != "" || !strings.Contains(errb, "Usage: clickcannon otelsim <command>") {
		t.Errorf("no command: exit %d, stdout %q, stderr %q", code, out, errb)
	}
	for _, arg := range []string{"help", "-h", "--help"} {
		if code, out, errb := cli(arg); code != 0 || errb != "" || !strings.Contains(out, "validate") || !strings.Contains(out, "upgrade") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", arg, code, out, errb)
		}
	}
	if code, _, errb := cli("explode"); code != 2 || !strings.Contains(errb, `unknown command "explode"`) {
		t.Errorf("an unknown command: exit %d, stderr %q", code, errb)
	}
	// Every command explains itself, and a mistake in its flags is a
	// mistake in usage.
	for _, cmd := range []string{"init", "validate", "describe", "plan", "sample", "upgrade"} {
		if code, out, errb := cli(cmd, "-h"); code != 0 || out != "" || !strings.Contains(errb, "Usage: clickcannon otelsim "+cmd) || !strings.Contains(errb, "Flags:") {
			t.Errorf("%s -h: exit %d, stdout %q, stderr %q", cmd, code, out, errb)
		}
		if code, _, errb := cli(cmd, "--no-such-flag"); code != 2 || !strings.Contains(errb, "no-such-flag") {
			t.Errorf("%s --no-such-flag: exit %d, stderr %q", cmd, code, errb)
		}
		if code, _, errb := cli(cmd, "one", "two", "three"); code != 2 || !strings.Contains(errb, "unexpected argument") {
			t.Errorf("%s with too many arguments: exit %d, stderr %q", cmd, code, errb)
		}
	}
}

func TestCLIInit(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := spec.Render(spec.Default(cat), cat)

	code, out, errb := cli("init", "-o", "-")
	if code != 0 || out != string(want) {
		t.Fatalf("init -o -: exit %d, stderr %q, and %d bytes that are not the default spec (%d bytes)", code, errb, len(out), len(want))
	}
	// The spec lists everything, switched on, but for the second forms of a
	// few metrics.
	sp, err := spec.Parse([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	rep := sp.Check(cat)
	if rep.EnabledUnits != rep.TotalUnits || rep.EnabledEvents != rep.TotalEvents || len(rep.Unlisted) != 0 || len(rep.Unknown) != 0 || rep.TotalUnits < 70 {
		t.Errorf("the default spec: %d of %d units and %d of %d events on, %d unlisted, %d unknown",
			rep.EnabledUnits, rep.TotalUnits, rep.EnabledEvents, rep.TotalEvents, len(rep.Unlisted), len(rep.Unknown))
	}
	off := 0
	for _, u := range cat.Units {
		for _, m := range u.Metrics {
			if !sp.MetricEnabled(u.ID, m.Name) {
				off++
				if _, form := catalog.Variant(m.Name); form == "" {
					t.Errorf("%s %s is off in the default spec", u.ID, m.Name)
				}
			}
		}
	}
	if off != rep.TotalMetrics-rep.EnabledMetrics {
		t.Errorf("%d metrics are off; the report says %d", off, rep.TotalMetrics-rep.EnabledMetrics)
	}

	// To a file, with the topology beside it. The spec names the topology
	// relative to itself, so the two can be moved together.
	dir := t.TempDir()
	t.Chdir(dir)
	path, topo := filepath.Join("run", "otelsim.yaml"), filepath.Join("run", "topo", "services.yaml")
	if code, _, errb := cli("init", "-o", path, "--topology", topo); code != 0 || !strings.Contains(errb, "wrote "+path) || !strings.Contains(errb, "wrote "+topo) {
		t.Fatalf("init to files: exit %d, stderr %q", code, errb)
	}
	written, err := spec.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if written.Topology != "topo/services.yaml" {
		t.Errorf("the spec names its topology %q; want it relative to the spec", written.Topology)
	}
	// A topology given by its full path is named by it.
	abs := filepath.Join(dir, "elsewhere", "services.yaml")
	if code, _, errb := cli("init", "-o", filepath.Join("other", "otelsim.yaml"), "--topology", abs); code != 0 {
		t.Fatalf("init with a full topology path: exit %d, stderr %q", code, errb)
	}
	if other, err := spec.Load(filepath.Join("other", "otelsim.yaml")); err != nil || other.Topology != abs {
		t.Errorf("the spec names its topology %q, %v; want %q", other.Topology, err, abs)
	}
	if code, out, errb := cli("validate", path, "--now", cliNow); code != 0 || !strings.HasPrefix(out, "ok: ") {
		t.Errorf("validate of the written spec: exit %d, stdout %q, stderr %q", code, out, errb)
	}
	// A file is not replaced unless asked.
	if code, _, errb := cli("init", "-o", path); code != 1 || !strings.Contains(errb, "exists (use --force") {
		t.Errorf("init over a file: exit %d, stderr %q", code, errb)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errb := cli("init", "-o", path, "--force"); code != 0 {
		t.Errorf("init --force: exit %d, stderr %q", code, errb)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, want) {
		t.Error("init --force did not write the default spec")
	}
}

var okLine = regexp.MustCompile(`(?m)^ok: (\d+) of (\d+) units, (\d+) of (\d+) metrics and (\d+) of (\d+) events enabled; (\d+) time series planned$`)

func TestCLIValidate(t *testing.T) {
	code, out, errb := cli("validate", "--now", cliNow)
	m := okLine.FindStringSubmatch(out)
	if code != 0 || m == nil || m[1] != m[2] || m[5] != m[6] || errb != "" {
		t.Fatalf("validate: exit %d, stdout %q, stderr %q", code, out, errb)
	}
	if strings.Contains(out, "warning:") {
		t.Errorf("the default spec has warnings:\n%s", out)
	}

	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// A spec need only say what it changes.
	small := write("small.yaml", "version: 1\ntime: {backfill: 10m}\nunits:\n  kafka: {enabled: false}\n  redis:\n    metrics:\n      redis.uptime: false\n")
	code, out, errb = cli("validate", small, "--now", cliNow)
	sm := okLine.FindStringSubmatch(out)
	if code != 0 || sm == nil || sm[1] == sm[2] || sm[3] == sm[4] {
		t.Fatalf("validate of a small spec: exit %d, stdout %q, stderr %q", code, out, errb)
	}
	if !strings.Contains(out, "the spec does not list") {
		t.Errorf("validate does not say that the small spec leaves things to its defaults:\n%s", out)
	}

	// A name the catalog does not have is a warning, and a failure when
	// strict; the flags may come after the spec.
	typo := write("typo.yaml", "version: 1\nunits:\n  kafak: {enabled: false}\n")
	code, out, _ = cli("validate", typo, "--now", cliNow)
	if code != 0 || !strings.Contains(out, "warning: the spec names") || !strings.Contains(out, "kafak") {
		t.Errorf("validate of a spec with a typo: exit %d, stdout %q", code, out)
	}
	if code, _, errb := cli("validate", typo, "--strict", "--now", cliNow); code != 1 || !strings.Contains(errb, "1 warnings") {
		t.Errorf("validate --strict of a spec with a typo: exit %d, stderr %q", code, errb)
	}

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"not yaml":      {[]string{write("bad.yaml", "version: [1\n")}, "bad.yaml"},
		"unknown field": {[]string{write("field.yaml", "version: 1\nsignal: {}\n")}, "signal"},
		"bad window":    {[]string{write("window.yaml", "version: 1\ntime: {backfill: soon}\n")}, "backfill"},
		"missing file":  {[]string{filepath.Join(dir, "nope.yaml")}, "nope.yaml"},
		"bad time":      {[]string{"--now", "yesterday"}, "--now"},
		"bad catalog":   {[]string{"--catalog", filepath.Join(dir, "nocatalog")}, "catalog"},
		"bad overlays":  {[]string{"--overlays", filepath.Join(dir, "nooverlays")}, "overlays"},
	} {
		if code, out, errb := cli(append([]string{"validate"}, tc.args...)...); code != 1 || !strings.Contains(errb, tc.want) || strings.Contains(out, "ok:") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want a failure saying %q", name, code, out, errb, tc.want)
		}
	}
}

func TestCLIDescribe(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	code, out, _ := cli("describe")
	if code != 0 || strings.Count(out, "\n") != len(cat.Units)+1 {
		t.Fatalf("describe: exit %d and %d lines for %d units", code, strings.Count(out, "\n"), len(cat.Units))
	}
	for _, u := range cat.Units {
		if !regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(u.ID) + `\s`).MatchString(out) {
			t.Errorf("describe does not list unit %s", u.ID)
		}
	}

	// A unit is described whole: every metric and event, and the values of
	// its attributes.
	for _, id := range []string{"kafka", "postgresql", "http", "gen_ai", "kubernetes"} {
		u := cat.Unit(id)
		code, out, errb := cli("describe", id)
		if code != 0 || !strings.HasPrefix(out, "unit "+id+": ") || !strings.Contains(out, "\nsources\n") {
			t.Fatalf("describe %s: exit %d, stderr %q, stdout begins %q", id, code, errb, clip(out, 80))
		}
		for _, m := range u.Metrics {
			if !strings.Contains(out, "  "+m.Name+"  [") {
				t.Errorf("describe %s leaves out metric %s", id, m.Name)
			}
		}
		for _, ev := range u.Events {
			if !strings.Contains(out, "\n  "+ev.Name+"\n") {
				t.Errorf("describe %s leaves out event %s", id, ev.Name)
			}
		}
	}
	_, out, _ = cli("describe", "http")
	if !strings.Contains(out, "http.request.method") || !strings.Contains(out, "one of: ") || !strings.Contains(out, "span definitions (") {
		t.Errorf("describe http does not show attributes, their values or the span definitions:\n%s", clip(out, 600))
	}
	if code, _, errb := cli("describe", "nosuchunit"); code != 1 || !strings.Contains(errb, `no unit "nosuchunit"`) {
		t.Errorf("describe of an unknown unit: exit %d, stderr %q", code, errb)
	}
}

func TestCLIPlan(t *testing.T) {
	code, out, errb := cli("plan", "--now", cliNow)
	if code != 0 || errb != "" {
		t.Fatalf("plan: exit %d, stderr %q", code, errb)
	}
	for _, want := range []string{
		"seed      otelsim\n", "window    2026-12-15T18:00:00Z to 2026-12-16T18:00:00Z, then live\n", "UNIT ", "\npostgresql ", "\nkafka ",
		" time series in ", "rows per second of simulated time", "  metrics_gauge ", "  traces ", "  logs ", "  total ", "the backfill of 24h0m0s is about ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan does not print %q", want)
		}
	}
	if strings.Contains(out, "warning:") {
		t.Errorf("the default plan has warnings:\n%s", out)
	}
	// A seed given on the command line is used when the spec has none, and
	// --silent names what produces nothing.
	spec1 := filepath.Join(t.TempDir(), "s.yaml")
	if err := os.WriteFile(spec1, []byte("version: 1\ntime: {backfill: 1h, live: false}\nsignals: {traces: false, logs: false}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errb = cli("plan", spec1, "--seed", "abc", "--silent", "--now", cliNow)
	if code != 0 || !strings.Contains(out, "seed      abc\n") || !strings.Contains(out, "window    2026-12-16T17:00:00Z to 2026-12-16T18:00:00Z\n") {
		t.Errorf("plan of a spec: exit %d, stderr %q, stdout begins %q", code, errb, clip(out, 300))
	}
	if strings.Contains(out, "  traces ") || strings.Contains(out, "  logs ") {
		t.Errorf("with traces and logs off, plan still counts them:\n%s", out[strings.Index(out, "rows per second"):])
	}
}

func TestCLISample(t *testing.T) {
	code, out, errb := cli("sample", "--unit", "postgresql", "--seconds", "300", "--now", cliNow)
	if code != 0 || errb != "" || !strings.Contains(out, "postgresql.") {
		t.Fatalf("sample --unit postgresql: exit %d, stderr %q, stdout begins %q", code, errb, clip(out, 200))
	}
	_, one, _ := cli("sample", "--unit", "postgresql", "--metric", "postgresql.backends", "--seconds", "300", "--now", cliNow)
	if !strings.Contains(one, "postgresql.backends") || strings.Contains(one, "postgresql.commits") || len(one) >= len(out) {
		t.Errorf("sample --metric does not narrow the output:\n%s", clip(one, 400))
	}
	// The same spec, seed and time print the same thing.
	if _, again, _ := cli("sample", "--unit", "postgresql", "--seconds", "300", "--now", cliNow); again != out {
		t.Error("sample printed something else the second time")
	}
	if code, _, errb := cli("sample", "--unit", "nosuchunit", "--now", cliNow); code != 1 || !strings.Contains(errb, "nosuchunit") {
		t.Errorf("sample of an unknown unit: exit %d, stderr %q", code, errb)
	}
	if code, _, errb := cli("sample", "--seconds", "0"); code != 1 || !strings.Contains(errb, "--seconds") {
		t.Errorf("sample --seconds 0: exit %d, stderr %q", code, errb)
	}

	code, out, errb = cli("sample", "--trace", "any", "--now", cliNow)
	if code != 0 || errb != "" || !strings.Contains(out, "frontend") || strings.Count(out, "\n") < 5 {
		t.Fatalf("sample --trace any: exit %d, stderr %q, stdout %q", code, errb, clip(out, 300))
	}
	code, out, errb = cli("sample", "--trace", "any", "--failed", "--seconds", "1800", "--now", cliNow)
	if code != 0 || !strings.Contains(out, "Error") {
		t.Errorf("sample --failed: exit %d, stderr %q, stdout %q", code, errb, clip(out, 300))
	}
	if code, _, errb := cli("sample", "--trace", "no such operation", "--seconds", "60", "--now", cliNow); code != 1 || errb == "" {
		t.Errorf("sample of a trace that does not exist: exit %d, stderr %q", code, errb)
	}

	// With neither, a count of everything.
	code, out, errb = cli("sample", "--seconds", "120", "--now", cliNow)
	if code != 0 || errb != "" || !strings.Contains(out, "traces") || !strings.Contains(out, "metric") {
		t.Errorf("sample: exit %d, stderr %q, stdout %q", code, errb, clip(out, 300))
	}
}

func TestCLIUpgrade(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	full := spec.Render(spec.Default(cat), cat)
	dir := t.TempDir()
	current := filepath.Join(dir, "current.yaml")
	if err := os.WriteFile(current, full, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errb := cli("upgrade", "--check", current); code != 0 || !strings.Contains(errb, "is up to date") {
		t.Errorf("upgrade --check of the default spec: exit %d, stderr %q", code, errb)
	}
	if code, _, errb := cli("upgrade", current); code != 0 || !strings.Contains(errb, "is up to date") {
		t.Errorf("upgrade of the default spec: exit %d, stderr %q", code, errb)
	}
	if got, _ := os.ReadFile(current); !bytes.Equal(got, full) {
		t.Error("upgrade changed a spec that was up to date")
	}

	// A spec that takes values from the environment is not rewritten: the
	// references would be lost.
	templated := filepath.Join(dir, "templated.yaml")
	if err := os.WriteFile(templated, []byte("version: 1\nload:\n  rps: ${OTELSIM_RPS:-5}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errb := cli("upgrade", templated); code != 1 || !strings.Contains(errb, "takes values from the environment") {
		t.Errorf("upgrade of a spec with references: exit %d, stderr %q", code, errb)
	}
	if got, _ := os.ReadFile(templated); !strings.Contains(string(got), "${OTELSIM_RPS:-5}") {
		t.Error("upgrade rewrote a spec with references")
	}

	// A spec that says only what it changes, as one written against an
	// older catalog would: units, a metric and an event are missing.
	var evUnit, evOff, evAdded string
	for _, u := range cat.Units {
		var names []string
		seen := map[string]bool{}
		for _, ev := range u.Events {
			if !seen[ev.Name] {
				seen[ev.Name] = true
				names = append(names, ev.Name)
			}
		}
		if len(names) >= 2 && u.ID != "mysql" && u.ID != "redis" {
			evUnit, evOff, evAdded = u.ID, names[0], names[1]
			break
		}
	}
	if evUnit == "" {
		t.Fatal("no unit of the catalog has two events")
	}
	stale := filepath.Join(dir, "stale.yaml")
	text := "version: 1\nseed: mine\nunits:\n" +
		"  mysql:\n    enabled: false\n" +
		"  redis:\n    metrics:\n      redis.clients.connected: false\n" +
		"  " + evUnit + ":\n    events:\n      " + evOff + ": false\n" +
		"  nosuchunit:\n    enabled: false\n"
	if err := os.WriteFile(stale, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(stale)
	if err := os.WriteFile(filepath.Join(dir, "before.yaml"), before, 0o644); err != nil {
		t.Fatal(err)
	}

	if code, _, errb := cli("upgrade", "--check", stale); code != 1 || !strings.Contains(errb, "is not up to date") {
		t.Errorf("upgrade --check of a stale spec: exit %d, stderr %q", code, errb)
	}
	if got, _ := os.ReadFile(stale); !bytes.Equal(got, before) {
		t.Error("upgrade --check wrote to the spec")
	}
	// To standard output, the file is left alone.
	code, out, errb := cli("upgrade", stale, "-o", "-")
	if code != 0 || !strings.Contains(out, "kafka:") {
		t.Errorf("upgrade -o -: exit %d, stderr %q", code, errb)
	}
	if got, _ := os.ReadFile(stale); !bytes.Equal(got, before) {
		t.Error("upgrade -o - wrote to the spec")
	}

	code, _, errb = cli("upgrade", stale)
	if code != 0 {
		t.Fatalf("upgrade: exit %d, stderr %q", code, errb)
	}
	for _, want := range []string{"added: unit kafka\n", "added: metric redis/redis.uptime\n", "added: event " + evUnit + "/" + evAdded + "\n",
		"not in the catalog (kept): unit nosuchunit", "wrote " + stale} {
		if !strings.Contains(errb, want) {
			t.Errorf("upgrade does not report %q:\n%s", want, clip(errb, 600))
		}
	}
	got, err := spec.Load(stale)
	if err != nil {
		t.Fatal(err)
	}
	rep := got.Check(cat)
	if len(rep.Unlisted) != 0 {
		t.Errorf("after the upgrade the spec still lacks %v", rep.Unlisted)
	}
	// What the spec said is kept; what was added is on.
	if got.Seed != "mine" || got.UnitEnabled("mysql") || got.MetricEnabled("redis", "redis.clients.connected") || got.Units["nosuchunit"] == nil {
		t.Errorf("the upgrade changed the spec's own choices: seed %q, mysql %v, redis.clients.connected %v", got.Seed, got.UnitEnabled("mysql"), got.MetricEnabled("redis", "redis.clients.connected"))
	}
	if got.EventEnabled(evUnit, evOff) {
		t.Errorf("the upgrade switched event %s back on", evOff)
	}
	if !got.UnitEnabled("kafka") || !got.MetricEnabled("redis", "redis.uptime") || !got.EventEnabled(evUnit, evAdded) {
		t.Error("what the upgrade added is not switched on")
	}
	// The upgraded spec plans to the same thing as the one it came from.
	_, was, _ := cli("validate", "--now", cliNow, filepath.Join(dir, "before.yaml"))
	_, is, _ := cli("validate", "--now", cliNow, stale)
	if okLine.FindString(was) == "" || okLine.FindString(was) != okLine.FindString(is) {
		t.Errorf("the spec planned to %q before the upgrade and to %q after", okLine.FindString(was), okLine.FindString(is))
	}
	if code, _, errb := cli("upgrade", "--check", stale); code != 0 {
		t.Errorf("upgrade --check after the upgrade: exit %d, stderr %q", code, errb)
	}

	if code, _, errb := cli("upgrade"); code != 2 || !strings.Contains(errb, "Usage: clickcannon otelsim upgrade") {
		t.Errorf("upgrade with no spec: exit %d, stderr %q", code, errb)
	}
	if code, _, errb := cli("upgrade", filepath.Join(dir, "nope.yaml")); code != 1 || !strings.Contains(errb, "nope.yaml") {
		t.Errorf("upgrade of a missing file: exit %d, stderr %q", code, errb)
	}
}
