package otelsim_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/app"
	"clickcannon/internal/envsubst"
	"clickcannon/internal/otelsim/spec"

	"github.com/goccy/go-yaml"
)

const (
	dockerConfig = "../../docker/otelsim/config.yaml"
	dockerSpec   = "../../docker/otelsim/spec.yaml"
)

func lookup(vars map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

// dockerEnv is every variable the image's configuration and spec read, with
// a value that is not the default.
var dockerEnv = map[string]string{
	"CLICKHOUSE_ADDRESS":              "db.example.com:9440",
	"CLICKHOUSE_SECURE":               "false",
	"CLICKHOUSE_USER":                 "writer",
	"CLICKHOUSE_PASSWORD":             `p@ss: "w#rd" \ it's 0123`,
	"CLICKHOUSE_DATABASE":             "demo",
	"OTELSIM_LOG_LEVEL":               "debug",
	"OTELSIM_SPEC":                    "/config/spec.yaml",
	"OTELSIM_THREADS":                 "8",
	"OTELSIM_CREATE_TABLES":           "false",
	"OTELSIM_RETENTION":               "36h",
	"OTELSIM_TABLE_LOGS":              "sim_logs",
	"OTELSIM_TABLE_TRACES":            "sim_traces",
	"OTELSIM_TABLE_METRICS_GAUGE":     "sim_gauge",
	"OTELSIM_TABLE_METRICS_SUM":       "sim_sum",
	"OTELSIM_TABLE_METRICS_HISTOGRAM": "sim_histogram",
	"OTELSIM_INSERT_THREADS":          "1",
	"OTELSIM_INSERT_BATCH_SIZE":       "20000",
	"OTELSIM_SEED":                    "mine",
	"OTELSIM_BACKFILL":                "7d",
	"OTELSIM_LIVE":                    "false",
	"OTELSIM_INTERVAL":                "1m",
	"OTELSIM_END":                     "2026-12-17T00:00:00Z",
	"OTELSIM_RPS":                     "50",
}

// The variables the two files read are exactly those the test knows, which
// are the ones the documentation lists.
func TestDockerVariables(t *testing.T) {
	read := map[string]bool{}
	for _, path := range []string{dockerConfig, dockerSpec} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := envsubst.Expand(data, func(name string) (string, bool) {
			read[name] = true
			return dockerEnv[name], true
		}); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	for name := range read {
		if _, ok := dockerEnv[name]; !ok {
			t.Errorf("%s is read by the image's files and not covered by this test", name)
		}
	}
	for name := range dockerEnv {
		if !read[name] {
			t.Errorf("%s is not read by the image's files", name)
		}
	}
	doc, err := os.ReadFile("../../docs/otelsim/README.md")
	if err != nil {
		t.Fatal(err)
	}
	for name := range dockerEnv {
		if !strings.Contains(string(doc), "`"+name+"`") {
			t.Errorf("docs/otelsim/README.md does not describe %s", name)
		}
	}
}

func readDockerConfig(t *testing.T, vars map[string]string) (*app.Config, error) {
	t.Helper()
	data, err := os.ReadFile(dockerConfig)
	if err != nil {
		t.Fatal(err)
	}
	data, err = envsubst.Expand(data, lookup(vars))
	if err != nil {
		return nil, err
	}
	var cfg app.Config
	if err := yaml.UnmarshalWithOptions(data, &cfg, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("the image's configuration: %v\n%s", err, data)
	}
	return &cfg, cfg.Validate()
}

// The image's configuration needs nothing but the address, names only
// options there are, and takes everything else from the environment.
func TestDockerConfig(t *testing.T) {
	if _, err := readDockerConfig(t, nil); err == nil || !strings.Contains(err.Error(), "CLICKHOUSE_ADDRESS") {
		t.Errorf("without an address: error %v; want one naming CLICKHOUSE_ADDRESS", err)
	}

	cfg, err := readDockerConfig(t, map[string]string{"CLICKHOUSE_ADDRESS": "host:9440"})
	if err != nil {
		t.Fatalf("with only an address: %v", err)
	}
	ch, sim := cfg.Insert.ClickHouse, cfg.OTelSim
	if !cfg.App.LogToConsole || cfg.App.LogToFile || cfg.App.LogLevel != "info" {
		t.Errorf("logging: %+v", cfg.App)
	}
	if !sim.Enabled || sim.Spec != "/etc/clickcannon/spec.yaml" || sim.Threads != 0 || !sim.CreateTables || sim.Retention != "7d" {
		t.Errorf("otelsim: %+v", sim)
	}
	if sim.Tables.Logs != "otel_logs" || sim.Tables.Traces != "otel_traces" || sim.Tables.MetricsGauge != "otel_metrics_gauge" ||
		sim.Tables.MetricsSum != "otel_metrics_sum" || sim.Tables.MetricsHistogram != "otel_metrics_histogram" {
		t.Errorf("tables: %+v", sim.Tables)
	}
	if !cfg.Insert.Enabled || cfg.Insert.Threads != 4 || cfg.Insert.BatchSize != 100000 || cfg.OTel.Enabled {
		t.Errorf("sink: insert %+v, otel enabled %v", cfg.Insert, cfg.OTel.Enabled)
	}
	if ch.Address != "host:9440" || !ch.Secure || ch.User != "default" || ch.Password != "" || ch.Database != "otelsim" || ch.Compression != "lz4" {
		t.Errorf("clickhouse: address %q, secure %v, user %q, database %q, compression %q, password set %v",
			ch.Address, ch.Secure, ch.User, ch.Database, ch.Compression, ch.Password != "")
	}

	cfg, err = readDockerConfig(t, dockerEnv)
	if err != nil {
		t.Fatalf("with everything set: %v", err)
	}
	ch, sim = cfg.Insert.ClickHouse, cfg.OTelSim
	if cfg.App.LogLevel != "debug" || sim.Spec != "/config/spec.yaml" || sim.Threads != 8 || sim.CreateTables || sim.Retention != "36h" ||
		sim.Tables.Logs != "sim_logs" || sim.Tables.Traces != "sim_traces" || sim.Tables.MetricsGauge != "sim_gauge" ||
		sim.Tables.MetricsSum != "sim_sum" || sim.Tables.MetricsHistogram != "sim_histogram" ||
		cfg.Insert.Threads != 1 || cfg.Insert.BatchSize != 20000 ||
		ch.Address != "db.example.com:9440" || ch.Secure || ch.User != "writer" || ch.Database != "demo" {
		t.Errorf("with everything set: app %+v, otelsim %+v, insert threads %d, batch %d, address %q, secure %v, user %q, database %q",
			cfg.App, sim, cfg.Insert.Threads, cfg.Insert.BatchSize, ch.Address, ch.Secure, ch.User, ch.Database)
	}
	if ch.Password != dockerEnv["CLICKHOUSE_PASSWORD"] {
		t.Error("the password did not arrive as it was given")
	}
}

// The image's spec is the default spec but for what it sets, and takes each
// of those settings from the environment.
func TestDockerSpec(t *testing.T) {
	parse := func(vars map[string]string) *spec.Spec {
		t.Helper()
		data, err := os.ReadFile(dockerSpec)
		if err != nil {
			t.Fatal(err)
		}
		if data, err = envsubst.Expand(data, lookup(vars)); err != nil {
			t.Fatal(err)
		}
		sp, err := spec.Parse(data)
		if err != nil {
			t.Fatalf("the image's spec: %v\n%s", err, data)
		}
		return sp
	}

	want := spec.New()
	want.Seed, want.Time.Backfill, want.Time.Live, want.Time.Interval, want.Load.RPS = "otelsim", "0", true, 10*time.Second, 500
	if got := parse(nil); !reflect.DeepEqual(got, want) {
		t.Errorf("with nothing set the spec is\n %+v\nwant\n %+v", got, want)
	}

	want.Seed, want.Time.Backfill, want.Time.Live, want.Time.Interval, want.Load.RPS = "mine", "7d", false, time.Minute, 50
	want.Time.End = "2026-12-17T00:00:00Z"
	if got := parse(dockerEnv); !reflect.DeepEqual(got, want) {
		t.Errorf("with everything set the spec is\n %+v\nwant\n %+v", got, want)
	}
}

// Both loaders replace references themselves: a file read from disk takes
// its values from the process's environment.
func TestFilesReadTheEnvironment(t *testing.T) {
	t.Setenv("OTELSIM_RPS", "42")
	t.Setenv("OTELSIM_INTERVAL", "30s")
	sp, err := spec.Load(dockerSpec)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Load.RPS != 42 || sp.Time.Interval != 30*time.Second || sp.Seed != "otelsim" {
		t.Errorf("spec.Load: rps %v, interval %v, seed %q", sp.Load.RPS, sp.Time.Interval, sp.Seed)
	}

	t.Setenv("CLICKHOUSE_ADDRESS", "host:9000")
	t.Setenv("CLICKHOUSE_PASSWORD", `a "quoted" #pass`)
	t.Setenv("OTELSIM_SPEC", dockerSpec)
	cfg, err := app.ReadConfig(dockerConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Insert.ClickHouse.Address != "host:9000" || cfg.Insert.ClickHouse.Password != `a "quoted" #pass` || cfg.OTelSim.Spec != dockerSpec {
		t.Errorf("app.ReadConfig: address %q, spec %q, password as given %v",
			cfg.Insert.ClickHouse.Address, cfg.OTelSim.Spec, cfg.Insert.ClickHouse.Password == `a "quoted" #pass`)
	}

	// What is missing is named, with the file.
	dir := t.TempDir()
	path := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(path, []byte("app:\n  log_level: ${OTELSIM_TEST_NOT_SET}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ReadConfig(path); err == nil || !strings.Contains(err.Error(), "OTELSIM_TEST_NOT_SET (line 2)") || !strings.Contains(err.Error(), path) {
		t.Errorf("a configuration with a variable that is not set: error %v", err)
	}
	if err := os.WriteFile(path, []byte("version: 1\nload:\n  rps: ${OTELSIM_TEST_NOT_SET}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := spec.Load(path); err == nil || !strings.Contains(err.Error(), "OTELSIM_TEST_NOT_SET (line 3)") || !strings.Contains(err.Error(), path) {
		t.Errorf("a spec with a variable that is not set: error %v", err)
	}
}
