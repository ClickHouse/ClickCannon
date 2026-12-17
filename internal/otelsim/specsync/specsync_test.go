package specsync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"clickcannon/internal/otelsim/catalog"
)

// A resolved registry in miniature, with the cases the parser has to get
// right: enums, deprecated attributes and definitions, requirement levels,
// two refinements of one metric, value-type annotations.
const registryYAML = `
file_format: resolved/2.0.0
schema_url: https://opentelemetry.io/schemas/9.9.0
attribute_catalog:
  - key: widget.name
    type: string
    examples: [left, right]
    brief: The widget's name.
    stability: stable
  - key: widget.state
    type:
      members:
        - {id: idle, value: idle}
        - {id: busy, value: busy}
        - {id: old, value: old, deprecated: {reason: obsoleted}}
    brief: "The state. More is said about it here."
  - key: widget.size
    type: int
    examples: [3, 5]
  - key: widget.fragile
    type: boolean
  - key: widget.old
    type: string
    deprecated: {reason: renamed}
  - key: widget.code
    type:
      members:
        - {id: ok, value: 0}
        - {id: bad, value: 2}
  - key: widget.tags
    type: string[]
    examples: [[a, b]]
refinements:
  metrics:
    - id: metric.widget.count
      name: widget.count
      instrument: updowncounter
      unit: "{widget}"
      brief: Widgets.
      stability: development
      attributes:
        - {base: 0, requirement_level: required}
        - {base: 1, requirement_level: {conditionally_required: when known}}
        - {base: 2, requirement_level: opt_in}
        - {base: 4}
        - {base: 99}
      entity_associations: [widget]
    - id: metric.widget.duration
      name: widget.duration
      instrument: histogram
      unit: s
      attributes: [{base: 0}]
    - id: metric.widget.count.fragile
      name: widget.count
      instrument: updowncounter
      unit: "{widget}"
      attributes: [{base: 3}]
    - id: metric.widget.gone
      name: widget.gone
      instrument: counter
      unit: "1"
      deprecated: {reason: obsoleted}
    - id: metric.gadget.uses
      name: gadget.uses
      instrument: counter
      unit: "{use}"
      annotations: {code_generation: {metric_value_type: double}}
    - id: metric.gadget.level
      name: gadget.level
      instrument: gauge
      unit: "1"
      annotations: {code_generation: {metric_value_type: int}}
  spans:
    - id: span.widget.client
      type: widget.client
      kind: client
      attributes:
        - {base: 0}
        - {base: 5, requirement_level: {conditionally_required: on failure}}
        - {base: 6, requirement_level: {opt_in: null}}
    - id: span.widget.old
      type: widget.old
      kind: client
      deprecated: {reason: gone}
  events:
    - id: event.widget.broken
      name: widget.broken
      brief: A widget broke.
      attributes: [{base: 0}, {base: 3, requirement_level: opt_in}]
    - id: event.widget.old
      name: widget.old_event
      deprecated: {reason: gone}
  entities:
    - id: entity.widget
      type: widget
      identity: [0]
      description: [{base: 2}]
      brief: A widget.
`

const widgetReceiverYAML = `
display_name: Widget Receiver
type: widget
status:
  class: receiver
  stability:
    beta: [metrics]
    development: [logs]
resource_attributes:
  widget.host: {description: The host., type: string, enabled: true}
  widget.zone: {description: The zone., type: string, enabled: false}
attributes:
  state:
    description: The state.
    type: string
    enum: [idle, busy]
  widget_kind:
    name_override: kind
    description: The kind.
    type: string
    enum: [a, b]
  shard:
    description: The shard.
    type: int
    requirement_level: opt_in
  fragile:
    description: Whether it is fragile.
    type: bool
metrics:
  widget.count:
    enabled: true
    description: Number of widgets.  It has
      a long description.
    unit: "{widgets}"
    sum: {value_type: int, monotonic: false, aggregation_temporality: cumulative}
    attributes: [state, widget_kind, shard]
    entity: widget
  widget.spins:
    enabled: false
    description: Spins.
    unit: 1
    sum: {value_type: double, monotonic: true, aggregation_temporality: cumulative}
  widget.temperature:
    enabled: true
    description: Temperature.
    unit: Cel
    gauge: {value_type: double}
  widget.latency:
    enabled: true
    description: Latency.
    unit: ms
    histogram: {value_type: other}
    attributes: [fragile]
  widget.old:
    enabled: true
    stability: deprecated
    description: Old.
    unit: "1"
    gauge: {value_type: int}
events:
  widget.broken:
    enabled: true
    description: A widget broke.
    attributes: [state]
entities:
  - type: widget
    brief: A widget.
    stability: development
    identity: [{ref: widget.host}]
    description: [{ref: widget.zone}]
`

const cpuScraperYAML = `
type: cpu
status: {class: scraper, stability: {beta: [metrics]}}
attributes:
  cpu: {description: The CPU., type: string}
metrics:
  system.cpu.time:
    enabled: true
    description: CPU time.
    unit: s
    sum: {value_type: double, monotonic: true, aggregation_temporality: cumulative}
    attributes: [cpu]
`

func registryInput(version, text string) Fetched {
	return Fetched{Repo: RepoSemconv, Version: version, URL: "file://registry", SHA256: sum([]byte(text)),
		Files: []File{{Path: "registry-dev.yaml", Data: []byte(text)}}}
}

func contribInput(version string, files map[string]string) Fetched {
	f := Fetched{Repo: RepoContrib, Version: version, URL: "file://contrib"}
	for p, text := range files {
		f.Files = append(f.Files, File{Path: p, Data: []byte(text)})
	}
	sortFiles(f.Files)
	f.SHA256 = sumFiles(f.Files)
	return f
}

func group(t *testing.T, groups []*catalog.Group, id string) *catalog.Group {
	t.Helper()
	for _, g := range groups {
		if g.ID == id {
			return g
		}
	}
	var ids []string
	for _, g := range groups {
		ids = append(ids, g.ID)
	}
	t.Fatalf("no group %s among %v", id, ids)
	return nil
}

func TestParseRegistry(t *testing.T) {
	groups, err := parseRegistry("semconv", registryInput("v9.9.0", registryYAML))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].ID != "semconv/gadget" || groups[1].ID != "semconv/widget" {
		t.Fatalf("the groups are %v; want one per root namespace, sorted", groups)
	}
	w := group(t, groups, "semconv/widget")
	if w.Kind != catalog.KindSemconv || w.Version != "v9.9.0" || w.Title != "widget" {
		t.Errorf("the widget group is %+v", w)
	}

	// Attributes: those a kept definition uses, minus the deprecated one.
	wantAttrs := []catalog.Attribute{
		{Name: "widget.code", Type: "int", Enum: catalog.Strs{"0", "2"}},
		{Name: "widget.fragile", Type: "bool"},
		{Name: "widget.name", Type: "string", Examples: catalog.Strs{"left", "right"}, Brief: "The widget's name.", Stability: "stable"},
		{Name: "widget.size", Type: "int", Examples: catalog.Strs{"3", "5"}},
		{Name: "widget.state", Type: "string", Enum: catalog.Strs{"idle", "busy"}, Brief: "The state."},
		{Name: "widget.tags", Type: "string[]"},
	}
	if !reflect.DeepEqual(w.Attributes, wantAttrs) {
		t.Errorf("the widget attributes are\n %+v\nwant\n %+v", w.Attributes, wantAttrs)
	}

	// Metrics: sorted, the deprecated one gone, the two refinements of
	// widget.count joined.
	var names []string
	for _, m := range w.Metrics {
		names = append(names, m.Name)
	}
	if !reflect.DeepEqual(names, []string{"widget.count", "widget.duration"}) {
		t.Fatalf("the widget metrics are %v", names)
	}
	count := w.Metrics[0]
	want := catalog.Metric{
		Name: "widget.count", Instrument: catalog.InstrumentUpDownCounter, Unit: "{widget}", ValueType: "int",
		Attributes: []string{"widget.fragile", "widget.name"}, Conditional: []string{"widget.state"}, OptIn: []string{"widget.size"},
		Entities: []string{"widget"}, Brief: "Widgets.", Stability: "development", UpstreamEnabled: true,
	}
	if !reflect.DeepEqual(count, want) {
		t.Errorf("widget.count is\n %+v\nwant\n %+v", count, want)
	}
	if d := w.Metrics[1]; d.Instrument != catalog.InstrumentHistogram || d.ValueType != "double" || d.Unit != "s" {
		t.Errorf("widget.duration is %+v", d)
	}
	// The value type comes from the annotation when there is one, else from
	// the instrument.
	g := group(t, groups, "semconv/gadget")
	if len(g.Metrics) != 2 || g.Metrics[0].Name != "gadget.level" || g.Metrics[0].ValueType != "int" ||
		g.Metrics[1].Name != "gadget.uses" || g.Metrics[1].ValueType != "double" || g.Metrics[1].Instrument != catalog.InstrumentCounter {
		t.Errorf("the gadget metrics are %+v", g.Metrics)
	}

	if len(w.Spans) != 1 || !reflect.DeepEqual(w.Spans[0], catalog.Span{ID: "span.widget.client", Type: "widget.client", Kind: "client",
		Attributes: []string{"widget.name"}, Conditional: []string{"widget.code"}, OptIn: []string{"widget.tags"}}) {
		t.Errorf("the widget spans are %+v", w.Spans)
	}
	if len(w.Events) != 1 || !reflect.DeepEqual(w.Events[0], catalog.Event{Name: "widget.broken", Attributes: []string{"widget.name"},
		OptIn: []string{"widget.fragile"}, Brief: "A widget broke.", UpstreamEnabled: true}) {
		t.Errorf("the widget events are %+v", w.Events)
	}
	if len(w.Entities) != 1 || !reflect.DeepEqual(w.Entities[0], catalog.Entity{Type: "widget", Identity: []string{"widget.name"},
		Description: []string{"widget.size"}, Brief: "A widget."}) {
		t.Errorf("the widget entities are %+v", w.Entities)
	}

	// The same registry under another prefix.
	gen, err := parseRegistry("genai", registryInput("v0.1.0", registryYAML))
	if err != nil || len(gen) != 2 || gen[1].ID != "genai/widget" || gen[1].Version != "v0.1.0" {
		t.Errorf("under another prefix: %v, %v", gen, err)
	}

	for name, tc := range map[string]struct{ text, want string }{
		"not resolved":       {strings.Replace(registryYAML, "resolved/2.0.0", "definition/2", 1), "unsupported registry file_format"},
		"no attributes":      {"file_format: resolved/2.0.0\nrefinements: {}\n", "empty attribute catalog"},
		"unknown instrument": {strings.Replace(registryYAML, "instrument: histogram", "instrument: summary", 1), `metric widget.duration: unknown instrument "summary"`},
		"not yaml":           {"file_format: [resolved", "parsing resolved registry"},
	} {
		if _, err := parseRegistry("semconv", registryInput("v1", tc.text)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v; want one saying %q", name, err, tc.want)
		}
	}
	two := registryInput("v1", registryYAML)
	two.Files = append(two.Files, two.Files[0])
	if _, err := parseRegistry("semconv", two); err == nil {
		t.Error("two registry files are accepted")
	}
}

func TestParseReceivers(t *testing.T) {
	groups, err := parseReceivers(contribInput("v0.999.0", map[string]string{
		"receiver/widgetreceiver/metadata.yaml":                                  widgetReceiverYAML,
		"receiver/hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml": cpuScraperYAML,
		// Nothing to emit: left out.
		"receiver/emptyreceiver/metadata.yaml": "type: empty\nstatus: {class: receiver}\n",
		"receiver/pastreceiver/metadata.yaml":  "type: past\nmetrics:\n  past.old: {enabled: true, stability: deprecated, unit: \"1\", gauge: {value_type: int}}\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].ID != "receiver/hostmetrics.cpu" || groups[1].ID != "receiver/widget" {
		t.Fatalf("the groups are %v", groups)
	}
	cpu := groups[0]
	if cpu.Title != "hostmetrics.cpu" || cpu.Path != "receiver/hostmetricsreceiver/internal/scraper/cpuscraper" ||
		cpu.Scope != "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/hostmetricsreceiver/internal/scraper/cpuscraper" {
		t.Errorf("the scraper group is %+v", cpu)
	}

	w := groups[1]
	if w.Kind != catalog.KindReceiver || w.Title != "Widget" || w.Version != "v0.999.0" || w.Stability != "beta" ||
		w.Scope != "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/widgetreceiver" {
		t.Errorf("the widget group is %+v", w)
	}
	on, off := true, false
	wantAttrs := []catalog.Attribute{
		{Name: "fragile", Type: "bool", Brief: "Whether it is fragile."},
		{Name: "shard", Type: "int", Brief: "The shard."},
		{Name: "state", Type: "string", Enum: catalog.Strs{"idle", "busy"}, Brief: "The state."},
		{Key: "widget_kind", Name: "kind", Type: "string", Enum: catalog.Strs{"a", "b"}, Brief: "The kind."},
	}
	if !reflect.DeepEqual(w.Attributes, wantAttrs) {
		t.Errorf("the attributes are\n %+v\nwant\n %+v", w.Attributes, wantAttrs)
	}
	wantRes := []catalog.Attribute{
		{Name: "widget.host", Type: "string", Brief: "The host.", Enabled: &on},
		{Name: "widget.zone", Type: "string", Brief: "The zone.", Enabled: &off},
	}
	if !reflect.DeepEqual(w.ResourceAttributes, wantRes) {
		t.Errorf("the resource attributes are\n %+v\nwant\n %+v", w.ResourceAttributes, wantRes)
	}
	wantMetrics := []catalog.Metric{
		{Name: "widget.count", Instrument: catalog.InstrumentUpDownCounter, Unit: "{widgets}", ValueType: "int", Temporality: "cumulative",
			Attributes: []string{"state", "widget_kind"}, OptIn: []string{"shard"}, Entities: []string{"widget"},
			Brief: "Number of widgets.", UpstreamEnabled: true},
		{Name: "widget.latency", Instrument: catalog.InstrumentHistogram, Unit: "ms", ValueType: "double", Attributes: []string{"fragile"},
			Brief: "Latency.", UpstreamEnabled: true},
		{Name: "widget.spins", Instrument: catalog.InstrumentCounter, Unit: "1", ValueType: "double", Temporality: "cumulative", Brief: "Spins."},
		{Name: "widget.temperature", Instrument: catalog.InstrumentGauge, Unit: "Cel", ValueType: "double", Brief: "Temperature.", UpstreamEnabled: true},
	}
	if !reflect.DeepEqual(w.Metrics, wantMetrics) {
		t.Errorf("the metrics are\n %+v\nwant\n %+v", w.Metrics, wantMetrics)
	}
	if len(w.Events) != 1 || !reflect.DeepEqual(w.Events[0], catalog.Event{Name: "widget.broken", Attributes: []string{"state"}, Brief: "A widget broke.", UpstreamEnabled: true}) {
		t.Errorf("the events are %+v", w.Events)
	}
	if len(w.Entities) != 1 || !reflect.DeepEqual(w.Entities[0], catalog.Entity{Type: "widget", Identity: []string{"widget.host"},
		Description: []string{"widget.zone"}, Brief: "A widget.", Stability: "development"}) {
		t.Errorf("the entities are %+v", w.Entities)
	}
	// A metric refers to an attribute by key and emits it under its name.
	if a := w.Attr("widget_kind"); a == nil || a.Name != "kind" {
		t.Errorf("the attribute a metric calls widget_kind is %+v", a)
	}

	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"undefined metric attribute": {map[string]string{"receiver/xreceiver/metadata.yaml": "metrics:\n  x.m: {unit: \"1\", gauge: {value_type: int}, attributes: [nope]}\n"},
			`metric x.m refers to undefined attribute "nope"`},
		"undefined event attribute": {map[string]string{"receiver/xreceiver/metadata.yaml": "events:\n  x.e: {attributes: [nope]}\n"},
			`event x.e refers to undefined attribute "nope"`},
		"no data": {map[string]string{"receiver/xreceiver/metadata.yaml": "metrics:\n  x.m: {unit: \"1\"}\n"}, "metric x.m has no sum, gauge or histogram"},
		"same id twice": {map[string]string{
			"receiver/xreceiver/metadata.yaml": "metrics:\n  x.m: {unit: \"1\", gauge: {value_type: int}}\n",
			"receiver/x/metadata.yaml":         "metrics:\n  x.n: {unit: \"1\", gauge: {value_type: int}}\n",
		}, `receiver id "x" derived from both`},
		"not a receiver": {map[string]string{"processor/xprocessor/metadata.yaml": "metrics:\n  x.m: {unit: \"1\", gauge: {value_type: int}}\n"}, "cannot derive a receiver id"},
		"not yaml":       {map[string]string{"receiver/xreceiver/metadata.yaml": "metrics: [\n"}, "receiver/xreceiver/metadata.yaml"},
	} {
		if _, err := parseReceivers(contribInput("v1", tc.files)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v; want one saying %q", name, err, tc.want)
		}
	}
}

func TestReceiverID(t *testing.T) {
	for dir, want := range map[string]string{
		"receiver/postgresqlreceiver":                                  "postgresql",
		"receiver/hostmetricsreceiver/internal/scraper/cpuscraper":     "hostmetrics.cpu",
		"receiver/hostmetricsreceiver/internal/scraper/processscraper": "hostmetrics.process",
		"receiver/kubeletstatsreceiver":                                "kubeletstats",
		"receiver/k8sclusterreceiver":                                  "k8scluster",
		"receiver":                                                     "",
		"processor/batchprocessor":                                     "",
		"receiver/xreceiver/internal/scraper":                          "",
	} {
		if got := receiverID(dir); got != want {
			t.Errorf("receiverID(%q) = %q; want %q", dir, got, want)
		}
	}
	for in, want := range map[string]string{
		"": "string", "string": "string", "boolean": "bool", "bool": "bool", "slice": "string[]", "int": "int", "double": "double", "map": "map",
	} {
		if got := normType(in); got != want {
			t.Errorf("normType(%q) = %q; want %q", in, got, want)
		}
	}
}

func testInputs(semconv, contrib string, receivers map[string]string) *Inputs {
	gen := registryInput("v0.1.0", registryYAML)
	gen.Repo = RepoGenAI
	return &Inputs{Semconv: registryInput(semconv, registryYAML), GenAI: &gen, Contrib: contribInput(contrib, receivers)}
}

func TestBuildAndDiff(t *testing.T) {
	receivers := map[string]string{"receiver/widgetreceiver/metadata.yaml": widgetReceiverYAML}
	old, err := Build(testInputs("v9.9.0", "v0.999.0", receivers))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range old.Groups {
		ids = append(ids, g.ID)
	}
	if want := []string{"genai/gadget", "genai/widget", "receiver/widget", "semconv/gadget", "semconv/widget"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("the catalog's groups are %v; want %v", ids, want)
	}
	wantLock := []catalog.LockSource{
		{Name: "semconv", Repo: RepoSemconv, Version: "v9.9.0", URL: "file://registry", SHA256: sum([]byte(registryYAML))},
		{Name: "genai", Repo: RepoGenAI, Version: "v0.1.0", URL: "file://registry", SHA256: sum([]byte(registryYAML))},
		{Name: "collector-contrib", Repo: RepoContrib, Version: "v0.999.0", URL: "file://contrib", SHA256: old.Lock.Sources[2].SHA256},
	}
	if !reflect.DeepEqual(old.Lock.Sources, wantLock) || len(old.Lock.Sources[2].SHA256) != 64 {
		t.Errorf("the lock is\n %+v\nwant\n %+v", old.Lock.Sources, wantLock)
	}

	// Nothing changed: an empty report that says so.
	same, err := Build(testInputs("v9.9.0", "v0.999.0", receivers))
	if err != nil {
		t.Fatal(err)
	}
	rep := Diff(old, same)
	if !rep.Empty() || !strings.Contains(rep.Markdown(), "No changes: the catalog already matches these upstream versions.") {
		t.Errorf("the same inputs give the report\n%s", rep.Markdown())
	}
	if rep.Totals.Groups != 5 || rep.Totals.Metrics != 4+4+4 || rep.Totals.Events != 3 || rep.Totals.Spans != 2 || rep.Totals.Entities != 3 {
		t.Errorf("the totals are %+v", rep.Totals)
	}

	// Upstream moves on: versions change, a receiver gains a metric, loses
	// one and changes one; an event goes; a new receiver appears; the GenAI
	// registry is dropped.
	changed := strings.NewReplacer(
		"  widget.spins:\n    enabled: false\n    description: Spins.\n    unit: 1", "  widget.turns:\n    enabled: false\n    description: Turns.\n    unit: 1",
		"unit: Cel\n    gauge: {value_type: double}", "unit: K\n    gauge: {value_type: int}\n    attributes: [state]",
		"events:\n  widget.broken:\n    enabled: true\n    description: A widget broke.\n    attributes: [state]\n", "",
	).Replace(widgetReceiverYAML)
	if changed == widgetReceiverYAML || strings.Contains(changed, "widget.spins") || strings.Contains(changed, "widget.broken") {
		t.Fatal("the test's edits to the receiver did not apply")
	}
	in := testInputs("v9.10.0", "v1.0.0", map[string]string{
		"receiver/widgetreceiver/metadata.yaml":                                  changed,
		"receiver/hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml": cpuScraperYAML,
	})
	in.GenAI = nil
	cur, err := Build(in)
	if err != nil {
		t.Fatal(err)
	}
	rep = Diff(old, cur)
	if rep.Empty() {
		t.Fatal("the report of a changed catalog is empty")
	}
	wantVersions := []VersionChange{{"semconv", "v9.9.0", "v9.10.0"}, {"collector-contrib", "v0.999.0", "v1.0.0"}, {"genai", "v0.1.0", ""}}
	if !reflect.DeepEqual(rep.Versions, wantVersions) {
		t.Errorf("the version changes are %+v; want %+v", rep.Versions, wantVersions)
	}
	if !reflect.DeepEqual(rep.GroupsAdded, []string{"receiver/hostmetrics.cpu (1 metrics, 0 events, 0 spans)"}) ||
		!reflect.DeepEqual(rep.GroupsRemoved, []string{"genai/gadget", "genai/widget"}) {
		t.Errorf("groups added %v, removed %v", rep.GroupsAdded, rep.GroupsRemoved)
	}
	wantGroup := GroupChange{
		ID:             "receiver/widget",
		MetricsAdded:   []string{"widget.turns"},
		MetricsRemoved: []string{"widget.spins"},
		MetricsChanged: []string{`widget.temperature: unit "Cel" -> "K"; value type double -> int; attributes +state`},
		EventsRemoved:  []string{"widget.broken"},
	}
	if len(rep.Groups) != 1 || !reflect.DeepEqual(rep.Groups[0], wantGroup) {
		t.Errorf("the changed groups are\n %+v\nwant\n %+v", rep.Groups, wantGroup)
	}
	rep.Unmatched = []string{"receiver/gone*"}
	md := rep.Markdown()
	for _, want := range []string{
		"# otelsim catalog sync report",
		"- semconv: v9.9.0 -> v9.10.0\n", "- collector-contrib: v0.999.0 -> v1.0.0\n", "- genai: removed (was v0.1.0)\n",
		"## New source groups", "- receiver/hostmetrics.cpu (1 metrics, 0 events, 0 spans)\n",
		"## Removed source groups", "- genai/widget\n",
		"## Unit-map patterns that match no source group (update unitmap.yaml)\n\n- receiver/gone*\n",
		"### receiver/widget\n", "- Metrics added (1):\n  - `widget.turns`\n", "- Metrics removed (1):\n  - `widget.spins`\n",
		"- Metrics changed (1):\n  - `widget.temperature: unit \"Cel\" -> \"K\"; value type double -> int; attributes +state`\n",
		"- Events removed (1):\n  - `widget.broken`\n",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("the report lacks %q:\n%s", want, md)
		}
	}
	// And the other way round, a source that is new.
	back := Diff(cur, old)
	if len(back.Versions) != 3 || back.Versions[1] != (VersionChange{"genai", "", "v0.1.0"}) || !strings.Contains(back.Markdown(), "- genai: added at v0.1.0\n") {
		t.Errorf("the reverse report's versions are %+v", back.Versions)
	}

	// A broken input is reported with the source and version it came from.
	bad := testInputs("v9.9.0", "v0.999.0", map[string]string{"receiver/xreceiver/metadata.yaml": "metrics:\n  x.m: {unit: \"1\"}\n"})
	if _, err := Build(bad); err == nil || !strings.Contains(err.Error(), "collector-contrib v0.999.0") {
		t.Errorf("a broken receiver: %v", err)
	}
	bad = testInputs("v9.9.0", "v0.999.0", receivers)
	bad.Semconv = registryInput("v9.9.0", "file_format: other\n")
	if _, err := Build(bad); err == nil || !strings.Contains(err.Error(), "semantic-conventions v9.9.0") {
		t.Errorf("a broken registry: %v", err)
	}
}

// The catalog a sync builds survives being written and read back, which is
// how the generator gets it.
func TestBuiltCatalogRoundTrips(t *testing.T) {
	built, err := Build(testInputs("v9.9.0", "v0.999.0", map[string]string{"receiver/widgetreceiver/metadata.yaml": widgetReceiverYAML}))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := built.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	read, err := catalog.LoadGroupsDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if rep := Diff(built, read); !rep.Empty() {
		t.Errorf("the catalog changed on its way through the files:\n%s", rep.Markdown())
	}
	if !reflect.DeepEqual(read.Lock, built.Lock) || len(read.Groups) != len(built.Groups) {
		t.Errorf("read back %d groups and the lock %+v", len(read.Groups), read.Lock)
	}
	for i, g := range built.Groups {
		if !reflect.DeepEqual(read.Groups[i].Metrics, g.Metrics) || !reflect.DeepEqual(read.Groups[i].Attributes, g.Attributes) ||
			!reflect.DeepEqual(read.Groups[i].ResourceAttributes, g.ResourceAttributes) || !reflect.DeepEqual(read.Groups[i].Events, g.Events) {
			t.Errorf("group %s changed on its way through the files", g.ID)
		}
	}
	// Writing the same catalog again changes no file.
	before := map[string]string{}
	walk := func(into map[string]string) {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				b, _ := os.ReadFile(p)
				into[p] = string(b)
			}
			return nil
		})
	}
	walk(before)
	if err := read.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	after := map[string]string{}
	walk(after)
	if !reflect.DeepEqual(before, after) || len(before) < 4 {
		t.Errorf("writing the catalog a second time changed its %d files", len(before))
	}
}

func TestFetchOffline(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "registry-dev.yaml")
	if err := os.WriteFile(reg, []byte(registryYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	// The contrib directory may be the repository root or its receiver
	// directory.
	for _, root := range []string{"contrib", "onlyreceivers"} {
		base := filepath.Join(dir, root, "receiver")
		if root == "onlyreceivers" {
			base = filepath.Join(dir, root)
		}
		for p, text := range map[string]string{
			"widgetreceiver/metadata.yaml":                                  widgetReceiverYAML,
			"hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml": cpuScraperYAML,
			"widgetreceiver/README.md":                                      "not metadata",
		} {
			full := filepath.Join(base, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	var sums []string
	for _, root := range []string{"contrib", "onlyreceivers"} {
		in, err := Fetch(context.Background(), Options{
			SemconvVersion: "v9.9.0", SemconvFile: reg, GenAIVersion: "v0.1.0", GenAIFile: reg,
			ContribVersion: "v0.999.0", ContribDir: filepath.Join(dir, root),
			HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				t.Errorf("an offline fetch asked for %s", r.URL)
				return nil, io.ErrUnexpectedEOF
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		if in.Semconv.Version != "v9.9.0" || in.Semconv.SHA256 != sum([]byte(registryYAML)) || in.GenAI == nil || in.GenAI.Repo != RepoGenAI || in.At.IsZero() {
			t.Errorf("the registries are %+v and %+v", in.Semconv, in.GenAI)
		}
		var paths []string
		for _, f := range in.Contrib.Files {
			paths = append(paths, f.Path)
		}
		if want := []string{"receiver/hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml", "receiver/widgetreceiver/metadata.yaml"}; !reflect.DeepEqual(paths, want) {
			t.Errorf("%s: the receiver files are %v; want %v", root, paths, want)
		}
		sums = append(sums, in.Contrib.SHA256)
		cat, err := Build(in)
		if err != nil || cat.Group("receiver/widget") == nil || cat.Group("genai/widget") == nil {
			t.Errorf("%s: building from the fetched inputs: %v", root, err)
		}
	}
	if sums[0] != sums[1] || len(sums[0]) != 64 {
		t.Errorf("the same files hash to %q and %q", sums[0], sums[1])
	}

	// Without the GenAI registry.
	in, err := Fetch(context.Background(), Options{SemconvVersion: "v9.9.0", SemconvFile: reg, SkipGenAI: true,
		ContribVersion: "v0.999.0", ContribDir: filepath.Join(dir, "contrib")})
	if err != nil || in.GenAI != nil {
		t.Errorf("skipping GenAI: %+v, %v", in, err)
	}
	// A local file says nothing about its version: it has to be given.
	for name, o := range map[string]Options{
		"registry": {SemconvFile: reg, SkipGenAI: true, ContribVersion: "v1", ContribDir: filepath.Join(dir, "contrib")},
		"latest":   {SemconvVersion: "latest", SemconvFile: reg, SkipGenAI: true, ContribVersion: "v1", ContribDir: filepath.Join(dir, "contrib")},
		"contrib":  {SemconvVersion: "v1", SemconvFile: reg, SkipGenAI: true, ContribDir: filepath.Join(dir, "contrib")},
	} {
		if _, err := Fetch(context.Background(), o); err == nil || !strings.Contains(err.Error(), "a version must be given") {
			t.Errorf("%s without a version: %v", name, err)
		}
	}
	if _, err := Fetch(context.Background(), Options{SemconvVersion: "v1", SemconvFile: filepath.Join(dir, "nope.yaml"), SkipGenAI: true}); err == nil {
		t.Error("a missing registry file is accepted")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// github stands in for GitHub: release lookups, release assets and the
// source archive.
type github struct {
	mu       sync.Mutex
	pages    map[string][]byte
	requests []string
	tokens   map[string]string // host -> Authorization header seen
	agents   map[string]bool
}

func (g *github) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = append(g.requests, r.URL.String())
	if g.tokens == nil {
		g.tokens, g.agents = map[string]string{}, map[string]bool{}
	}
	g.tokens[r.URL.Host] = r.Header.Get("Authorization")
	g.agents[r.Header.Get("User-Agent")] = true
	body, ok := g.pages[r.URL.String()]
	resp := &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{}, Request: r}
	if !ok {
		resp.StatusCode, resp.Status, body = http.StatusNotFound, "404 Not Found", []byte("not found")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// archive builds a source archive as GitHub serves one: everything under a
// directory named after the repository and tag.
func archive(t *testing.T, top string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: top + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	for p, text := range files {
		if err := tw.WriteHeader(&tar.Header{Name: top + "/" + p, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetchFromGitHub(t *testing.T) {
	tarball := archive(t, "opentelemetry-collector-contrib-1.2.3", map[string]string{
		"receiver/widgetreceiver/metadata.yaml":                                  widgetReceiverYAML,
		"receiver/hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml": cpuScraperYAML,
		"receiver/widgetreceiver/README.md":                                      "# Widget",
		"receiver/widgetreceiver/testdata/metadata.yaml.golden":                  "not metadata",
		"processor/batchprocessor/metadata.yaml":                                 "type: batch\n",
		"metadata.yaml":                                                          "type: root\n",
	})
	gh := &github{pages: map[string][]byte{
		"https://api.github.com/repos/open-telemetry/semantic-conventions/releases/latest":                           []byte(`{"tag_name":"v9.9.0","name":"ignored"}`),
		"https://github.com/open-telemetry/semantic-conventions/releases/download/v9.9.0/registry-dev.yaml":          []byte(registryYAML),
		"https://github.com/open-telemetry/semantic-conventions-genai/releases/download/v0.5.0/registry-dev.yaml":    []byte(registryYAML),
		"https://api.github.com/repos/open-telemetry/opentelemetry-collector-contrib/releases/latest":                []byte(`{"tag_name":"v1.2.3"}`),
		"https://codeload.github.com/open-telemetry/opentelemetry-collector-contrib/tar.gz/refs/tags/v1.2.3":         tarball,
		"https://codeload.github.com/open-telemetry/opentelemetry-collector-contrib/tar.gz/refs/tags/v0.0.1":         archive(t, "x", map[string]string{"README.md": "nothing here"}),
		"https://api.github.com/repos/open-telemetry/semantic-conventions-genai/releases/latest":                     []byte(`{"name":"no tag"}`),
		"https://github.com/open-telemetry/semantic-conventions/releases/download/v1.30.0/registry-dev.yaml.missing": nil,
	}}
	var logged []string
	opts := Options{
		// Newest semconv and contrib; a GenAI version given without its v.
		SemconvVersion: "latest", GenAIVersion: "0.5.0", ContribVersion: "",
		Token: "secret-token",
		HTTP:  &http.Client{Transport: gh},
		Logf:  func(f string, a ...any) { logged = append(logged, f) },
	}
	in, err := Fetch(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if in.Semconv.Version != "v9.9.0" || in.GenAI.Version != "v0.5.0" || in.Contrib.Version != "v1.2.3" {
		t.Errorf("the versions are %s, %s and %s", in.Semconv.Version, in.GenAI.Version, in.Contrib.Version)
	}
	if in.Semconv.URL != "https://github.com/open-telemetry/semantic-conventions/releases/download/v9.9.0/registry-dev.yaml" ||
		in.Semconv.SHA256 != sum([]byte(registryYAML)) || string(in.Semconv.Files[0].Data) != registryYAML {
		t.Errorf("the registry is %+v", in.Semconv)
	}
	var paths []string
	for _, f := range in.Contrib.Files {
		paths = append(paths, f.Path)
	}
	if want := []string{"receiver/hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml", "receiver/widgetreceiver/metadata.yaml"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("the receiver files taken from the archive are %v; want %v", paths, want)
	}
	// The digest is of the definitions, so the same files from a directory
	// give the same one.
	local := contribInput("v1.2.3", map[string]string{
		"receiver/widgetreceiver/metadata.yaml":                                  widgetReceiverYAML,
		"receiver/hostmetricsreceiver/internal/scraper/cpuscraper/metadata.yaml": cpuScraperYAML,
	})
	if in.Contrib.SHA256 != local.SHA256 {
		t.Error("the archive's digest differs from that of the same files read from a directory")
	}
	cat, err := Build(in)
	if err != nil || cat.Group("receiver/widget") == nil || cat.Lock.Version("collector-contrib") != "v1.2.3" {
		t.Errorf("building from what was fetched: %v", err)
	}

	// The token goes to GitHub, with a client name, and is never logged.
	for _, host := range []string{"api.github.com", "github.com", "codeload.github.com"} {
		if gh.tokens[host] != "Bearer secret-token" {
			t.Errorf("%s was sent the authorization %q", host, gh.tokens[host])
		}
	}
	if len(gh.agents) != 1 || !gh.agents["otelsim-sync"] {
		t.Errorf("the requests named the clients %v", gh.agents)
	}
	if strings.Contains(strings.Join(logged, "\n"), "secret") || len(logged) < 4 {
		t.Errorf("the log is %q", logged)
	}
	// A pinned version is not looked up.
	for _, u := range gh.requests {
		if strings.Contains(u, "semantic-conventions-genai/releases/latest") {
			t.Errorf("the pinned GenAI version was looked up: %s", u)
		}
	}

	for name, tc := range map[string]struct {
		edit func(*Options)
		want string
	}{
		"no such release":       {func(o *Options) { o.SemconvVersion = "v1.30.0" }, "resolved registries are attached to releases from semantic-conventions v1.46.0 on"},
		"no tag in the lookup":  {func(o *Options) { o.GenAIVersion = "latest" }, "no tag_name in response"},
		"an archive without us": {func(o *Options) { o.ContribVersion = "v0.0.1" }, "no receiver metadata.yaml files found"},
		"no such archive":       {func(o *Options) { o.ContribVersion = "v7.7.7" }, "404 Not Found"},
	} {
		o := opts
		tc.edit(&o)
		if _, err := Fetch(context.Background(), o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v; want one saying %q", name, err, tc.want)
		}
	}

	// Another host is not given the token.
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/x", nil)
	auth(req, &opts)
	if req.Header.Get("Authorization") != "" || req.Header.Get("User-Agent") != "otelsim-sync" {
		t.Errorf("a request to another host carries %v", req.Header)
	}
}
