package otelsim

import (
	"fmt"
	"sort"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/spec"
	"clickcannon/internal/otelsim/tracesim"
	"clickcannon/internal/otelsim/world"
)

// DefaultSeed is the seed of a run whose spec has none and which is given
// none.
const DefaultSeed = "otelsim"

// Model is a run, planned: the spec, the world it describes and everything
// the run will emit. It is read-only once built.
type Model struct {
	Catalog *catalog.Catalog
	Spec    *spec.Spec
	Seed    string
	World   *world.World
	Plan    *plan.Plan
	// Traces generates the traces of the simulated services and the logs
	// written while handling requests. Nil when the spec has neither signal.
	Traces *tracesim.Generator
	// Start and End bound the backfill window, in Unix seconds. A live run
	// carries on from End.
	Start, End int64
	// Warnings are things worth telling the user that do not stop the run.
	Warnings []string
}

// ModelOptions says what to plan.
type ModelOptions struct {
	// CatalogDir is a catalog directory to use in place of the built-in one.
	CatalogDir string
	// SpecPath is the spec file; empty means the default spec.
	SpecPath string
	// Spec, when set, is used in place of SpecPath.
	Spec *spec.Spec
	// Seed is used when the spec has none; empty means DefaultSeed.
	Seed string
	// Now is the time the run starts: the end of the backfill window, unless
	// the spec fixes one.
	Now time.Time
	// OverlayDir is a directory of overlays to use on top of the built-in
	// ones, in place of the directory the spec names.
	OverlayDir string
}

// LoadCatalog returns the catalog in dir, or the built-in one when dir is
// empty.
func LoadCatalog(dir string) (*catalog.Catalog, error) {
	if dir == "" {
		return catalog.Load()
	}
	cat, err := catalog.LoadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("catalog %s: %w", dir, err)
	}
	return cat, nil
}

// BuildModel loads the spec and plans the run it describes.
func BuildModel(o ModelOptions) (*Model, error) {
	cat, err := LoadCatalog(o.CatalogDir)
	if err != nil {
		return nil, err
	}
	sp := o.Spec
	switch {
	case sp != nil:
		if err := sp.Validate(); err != nil {
			return nil, err
		}
	case o.SpecPath != "":
		if sp, err = spec.Load(o.SpecPath); err != nil {
			return nil, err
		}
	default:
		sp = spec.Default(cat)
	}
	m := &Model{Catalog: cat, Spec: sp, Seed: sp.Seed}
	if m.Seed == "" {
		m.Seed = o.Seed
	}
	if m.Seed == "" {
		m.Seed = DefaultSeed
	}

	for _, name := range sp.Check(cat).Unknown {
		m.Warnings = append(m.Warnings, "the spec names "+name+", which the catalog does not have")
	}

	var topo *world.Topology
	if path := sp.TopologyPath(); path != "" {
		if topo, err = world.LoadTopology(path); err != nil {
			return nil, fmt.Errorf("topology %s: %w", path, err)
		}
	} else if topo, err = world.DefaultTopology(); err != nil {
		return nil, fmt.Errorf("built-in topology: %w", err)
	}

	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	start, end, err := sp.Window(now)
	if err != nil {
		return nil, err
	}
	m.Start, m.End = start.Unix(), end.Unix()

	if m.World, err = world.Build(m.Seed, sp.World, sp.Load, sp.Incidents, topo, start, end); err != nil {
		return nil, err
	}
	var overlays map[string]*plan.Overlay
	dir := o.OverlayDir
	if dir == "" {
		dir = sp.OverlaysPath()
	}
	if dir != "" {
		own, err := plan.LoadOverlayDir(dir)
		if err != nil {
			return nil, fmt.Errorf("overlays %s: %w", dir, err)
		}
		if overlays, err = plan.WithOverlays(own); err != nil {
			return nil, err
		}
	}
	if m.Plan, err = plan.Build(plan.Options{Catalog: cat, Spec: sp, World: m.World, Overlays: overlays}); err != nil {
		return nil, err
	}
	m.Warnings = append(m.Warnings, m.Plan.Warnings...)
	m.Warnings = append(m.Warnings, engine.LintLogTypes(m.Plan.Logs, cat.AttrTypes())...)
	m.Warnings = append(m.Warnings, engine.LintTemplates(m.Plan.Logs)...)

	if sp.Signals.Traces || sp.Signals.Logs {
		if len(m.World.Entries) == 0 {
			m.Warnings = append(m.Warnings, "the topology has no entry operation: no traces and no service logs will be generated")
		} else if m.Traces, err = tracesim.New(tracesim.Options{World: m.World, Plan: m.Plan, Spans: sp.Signals.Traces, Logs: sp.Signals.Logs}); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Tables reports which tables the run writes to.
func (m *Model) Tables() [sink.NumTables]bool {
	var need [sink.NumTables]bool
	sig := m.Spec.Signals
	need[sink.Traces] = sig.Traces && m.Traces != nil
	need[sink.Logs] = sig.Logs && (m.Traces != nil || len(m.Plan.Logs) > 0)
	if sig.Metrics {
		for _, st := range m.Plan.Streams {
			for _, s := range st.Series {
				need[metricTable(s.Metric.Kind)] = true
			}
		}
	}
	return need
}

func metricTable(k plan.Kind) sink.Table {
	switch k {
	case plan.Sum:
		return sink.Sum
	case plan.Histogram:
		return sink.Histogram
	}
	return sink.Gauge
}

// Rates estimates how much the run writes per second of simulated time, at
// normal load.
type Rates struct {
	// Points is metric data points per second, by table.
	Points [sink.NumTables]float64
	// Logs is log records and events per second from infrastructure units.
	// The services' own logs come with the traces.
	Logs float64
	// Requests is user requests per second; each is one trace.
	Requests float64
}

// Rates returns the run's estimated output.
func (m *Model) Rates() Rates {
	var r Rates
	for _, st := range m.Plan.Streams {
		for _, s := range st.Series {
			r.Points[metricTable(s.Metric.Kind)] += 1 / float64(st.Interval)
		}
	}
	for _, l := range m.Plan.Logs {
		r.Logs += l.Rate
	}
	if m.Traces != nil {
		r.Requests = m.World.LoadCfg.RPS
	}
	return r
}

// UnitNames returns the ids of the units that were planned, sorted.
func (m *Model) UnitNames() []string {
	out := make([]string, 0, len(m.Plan.Units))
	for _, u := range m.Plan.Units {
		out = append(out, u.Unit)
	}
	sort.Strings(out)
	return out
}
