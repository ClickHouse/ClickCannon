package spec

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/otelsim/catalog"
)

func loadCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

// The default spec lists everything, enabled (but for the second forms of
// metrics, which are listed switched off), and survives a round trip.
func TestDefaultRoundTrip(t *testing.T) {
	cat := loadCatalog(t)
	def := Default(cat)
	out := Render(def, cat)
	got, err := Parse(out)
	if err != nil {
		t.Fatalf("the rendered default spec does not parse: %v", err)
	}
	r := got.Check(cat)
	if len(r.Unknown) != 0 || len(r.Unlisted) != 0 {
		t.Fatalf("default spec is out of step with the catalog: unknown=%v unlisted=%v", r.Unknown, r.Unlisted)
	}
	variants := 0
	for _, cu := range cat.Units {
		for _, m := range cu.Metrics {
			if _, form := catalog.Variant(m.Name); form != "" {
				variants++
			}
		}
	}
	if variants == 0 {
		t.Error("the catalog has no second form of a metric; the test no longer covers them")
	}
	if r.EnabledUnits != r.TotalUnits || r.EnabledMetrics != r.TotalMetrics-variants || r.EnabledEvents != r.TotalEvents {
		t.Fatalf("default spec does not enable everything but the %d second forms: %+v", variants, r)
	}
	if r.TotalMetrics < 1500 {
		t.Fatalf("suspiciously few metrics: %d", r.TotalMetrics)
	}
	for _, cu := range cat.Units {
		u := got.Units[cu.ID]
		if u == nil {
			t.Fatalf("unit %s is not listed", cu.ID)
		}
		for _, m := range cu.Metrics {
			_, form := catalog.Variant(m.Name)
			if v, ok := u.Metrics[m.Name]; !ok || v != (form == "") {
				t.Fatalf("metric %s/%s is listed as %t (listed: %t)", cu.ID, m.Name, v, ok)
			}
		}
	}
	if len(got.Incidents) != len(def.Incidents) {
		t.Errorf("incidents lost in the round trip: %d != %d", len(got.Incidents), len(def.Incidents))
	}
	// Rendering is stable.
	if string(Render(got, cat)) != string(out) {
		t.Error("rendering a parsed spec changes it")
	}
}

func TestToggles(t *testing.T) {
	s, err := Parse([]byte(`
version: 1
units:
  kafka:
    enabled: true
    metrics:
      kafka.brokers: false
  redis:
    enabled: false
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		unit, metric string
		want         bool
	}{
		{"kafka", "kafka.brokers", false},
		{"kafka", "kafka.topic.partitions", true}, // not listed: follows defaults.metrics
		{"redis", "redis.uptime", false},          // unit off
		{"postgresql", "postgresql.backends", true},
	} {
		if got := s.MetricEnabled(c.unit, c.metric); got != c.want {
			t.Errorf("MetricEnabled(%s, %s) = %v, want %v", c.unit, c.metric, got, c.want)
		}
	}

	// Opting in instead of out.
	s, err = Parse([]byte(`
version: 1
defaults: {units: false, metrics: true}
units:
  kafka: {enabled: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	if !s.UnitEnabled("kafka") || s.UnitEnabled("redis") {
		t.Error("defaults.units: false should leave only kafka on")
	}
	cat := loadCatalog(t)
	r := s.Check(cat)
	if r.EnabledUnits != 1 || r.EnabledMetrics != len(cat.Unit("kafka").Metrics) {
		t.Errorf("unexpected counts: %+v", r)
	}
}

func TestCheckUnknown(t *testing.T) {
	s, err := Parse([]byte(`
version: 1
units:
  kafak: {enabled: true}
  kafka:
    metrics:
      kafka.broker: false
`))
	if err != nil {
		t.Fatal(err)
	}
	r := s.Check(loadCatalog(t))
	joined := strings.Join(r.Unknown, "\n")
	if !strings.Contains(joined, "unit kafak (did you mean kafka?)") {
		t.Errorf("missing unit suggestion in:\n%s", joined)
	}
	if !strings.Contains(joined, "metric kafka/kafka.broker (did you mean kafka.brokers?)") {
		t.Errorf("missing metric suggestion in:\n%s", joined)
	}
}

// Upgrading keeps the user's choices and lists what is new.
func TestFillKeepsChoices(t *testing.T) {
	cat := loadCatalog(t)
	s, err := Parse([]byte(`
version: 1
time: {backfill: 2h, live: false, interval: 30s}
units:
  kafka:
    instances: 3
    metrics:
      kafka.brokers: false
  gone: {enabled: false}
`))
	if err != nil {
		t.Fatal(err)
	}
	s.Fill(cat)
	out := Render(s, cat)
	got, err := Parse(out)
	if err != nil {
		t.Fatalf("upgraded spec does not parse: %v\n", err)
	}
	if got.MetricEnabled("kafka", "kafka.brokers") || !got.MetricEnabled("kafka", "kafka.topic.partitions") {
		t.Error("upgrade changed the kafka toggles")
	}
	if got.Units["kafka"].Instances != 3 {
		t.Error("upgrade dropped instances")
	}
	if got.Time.Interval != 30*time.Second || got.Time.Live || got.Time.Backfill != "2h" {
		t.Errorf("upgrade changed time settings: %+v", got.Time)
	}
	if u := got.Units["gone"]; u == nil || u.Enabled == nil || *u.Enabled {
		t.Error("upgrade dropped a unit the catalog does not know")
	}
	if r := got.Check(cat); len(r.Unlisted) != 0 {
		t.Errorf("upgraded spec still has unlisted entries: %v", r.Unlisted[:min(5, len(r.Unlisted))])
	}
}

func TestWindow(t *testing.T) {
	s := New()
	s.Time.Backfill = "7d"
	// The window ends on the second it is asked for, not on a whole interval
	// before it: a run that takes over from another starts where the clock
	// is, after everything the other wrote.
	now := time.Date(2026, 3, 11, 12, 34, 56, 789e6, time.UTC)
	start, end, err := s.Window(now)
	if err != nil {
		t.Fatal(err)
	}
	if !end.Equal(time.Date(2026, 3, 11, 12, 34, 56, 0, time.UTC)) || end.Sub(start) != 7*24*time.Hour {
		t.Errorf("window = %v .. %v", start, end)
	}
	// Its length is a whole number of intervals.
	s.Time.Backfill = "150s"
	if start, end, _ = s.Window(now); end.Sub(start) != 2*time.Minute {
		t.Errorf("a backfill of 150s with an interval of 1m gives %v", end.Sub(start))
	}
	s.Time.Backfill = "0"
	if start, end, _ = s.Window(now); !start.Equal(end) || !end.Equal(now.Truncate(time.Second)) {
		t.Errorf("no backfill: window = %v .. %v", start, end)
	}
	// An end that is given is kept, to the second.
	s.Time.End = "2026-01-01T00:00:00Z"
	start, end, _ = s.Window(now)
	if !start.Equal(end) || !end.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("fixed window = %v .. %v", start, end)
	}
	s.Time.End = "2026-01-01T02:00:42.5+02:00"
	s.Time.Backfill = "1h"
	start, end, _ = s.Window(now)
	if !end.Equal(time.Date(2026, 1, 1, 0, 0, 42, 0, time.UTC)) || end.Sub(start) != time.Hour || end.Location() != time.UTC {
		t.Errorf("fixed window with an end between intervals = %v .. %v", start, end)
	}
}

func TestValidate(t *testing.T) {
	for name, y := range map[string]string{
		"version":        "version: 2",
		"interval":       "version: 1\ntime: {interval: 100ms}",
		"backfill":       "version: 1\ntime: {backfill: soon}",
		"short backfill": "version: 1\ntime: {backfill: 20s}",
		"unknown field":  "version: 1\nunit: {}",
		"all off":        "version: 1\nsignals: {metrics: false, traces: false, logs: false}",
		"incident":       "version: 1\nincidents: [{name: x, start: \"-1h\", duration: 0s, target: redis}]",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// The default spec is also kept as a file at the root of the repository, for
// reading and for copying. It has to be what the catalog and the renderer
// give now: a change to either without regenerating the file would leave a
// spec that does not list everything.
func TestDefaultSpecFileIsCurrent(t *testing.T) {
	const path = "../../../otelsim.default.yaml"
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cat := loadCatalog(t)
	if want := Render(Default(cat), cat); !bytes.Equal(file, want) {
		t.Errorf("otelsim.default.yaml is out of date (%d bytes, the catalog now renders %d): regenerate it with\n"+
			"  go run . otelsim init -o otelsim.default.yaml --force", len(file), len(want))
	}
}
