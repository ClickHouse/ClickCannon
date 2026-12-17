// Package spec is the otelsim scenario file: what to simulate, at what scale
// and over what time, and which units and metrics are switched on.
//
// The file is designed to be generated and then edited. `clickcannon otelsim
// init` (and every spec sync) writes one that lists every unit and every
// metric in the catalog, all enabled; turning something off is changing a
// `true` to a `false`. Anything the file leaves out follows `defaults`, so a
// spec written for an older catalog keeps working after a sync.
package spec

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"clickcannon/internal/envsubst"
	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/world"

	"github.com/goccy/go-yaml"
)

// Version is the spec format version this build reads and writes.
const Version = 1

// Spec is one otelsim scenario.
type Spec struct {
	Version int `yaml:"version"`
	// Seed makes a run reproducible. Empty uses ClickCannon's app.seed.
	Seed string `yaml:"seed,omitempty"`

	Time    Time             `yaml:"time"`
	Signals Signals          `yaml:"signals"`
	Load    world.LoadConfig `yaml:"load"`
	World   world.Config     `yaml:"world"`
	// Topology is the path of a service topology file, relative to the spec.
	// Empty uses the built-in online-shop topology.
	Topology string `yaml:"topology,omitempty"`
	// Overlays is a directory of overlay files, relative to the spec. Each
	// file shapes one unit and replaces the built-in overlay of that unit.
	Overlays  string           `yaml:"overlays,omitempty"`
	Limits    Limits           `yaml:"limits"`
	Incidents []world.Incident `yaml:"incidents,omitempty"`
	Defaults  Defaults         `yaml:"defaults"`
	Units     map[string]*Unit `yaml:"units"`

	// dir is the directory the spec was loaded from, for resolving Topology
	// and Overlays.
	dir string
}

// Time says which period to generate.
type Time struct {
	// Backfill is how much history to generate, ending at End, as fast as the
	// sink accepts it: "24h", "7d", or "0" for none.
	Backfill string `yaml:"backfill"`
	// Live keeps generating in real time once the backfill is done.
	Live bool `yaml:"live"`
	// Interval is how often every metric is reported.
	Interval time.Duration `yaml:"interval"`
	// End fixes the end of the backfill window (RFC 3339). Empty means now.
	// Set it, together with a seed, to regenerate exactly the same data.
	End string `yaml:"end,omitempty"`
}

// Signals switches whole signals on and off.
type Signals struct {
	Metrics bool `yaml:"metrics"`
	Traces  bool `yaml:"traces"`
	Logs    bool `yaml:"logs"`
}

// Limits bounds how much is generated.
type Limits struct {
	// SeriesPerMetric caps the attribute combinations one metric reports for
	// one entity (one pod, one database, ...).
	SeriesPerMetric int `yaml:"series_per_metric"`
	// MaxSeries stops a run whose plan has more time series than this, before
	// it writes anything.
	MaxSeries int `yaml:"max_series"`
}

// Defaults decides what happens to things the spec does not list.
type Defaults struct {
	// Units says whether a unit that is not listed is enabled.
	Units bool `yaml:"units"`
	// Metrics says whether a metric or event that is not listed under its
	// unit is enabled.
	Metrics bool `yaml:"metrics"`
}

// Unit is the settings of one logical unit.
type Unit struct {
	// Enabled switches the whole unit. Nil means defaults.units.
	Enabled *bool `yaml:"enabled,omitempty"`
	// Instances is how many independent instances to simulate (database
	// servers, clusters, ...). Zero means the unit's own default. It has no
	// effect on units whose instances come from the simulated cluster (hosts,
	// Kubernetes, language runtimes, application conventions).
	Instances int `yaml:"instances,omitempty"`
	// Interval overrides time.interval for this unit.
	Interval time.Duration `yaml:"interval,omitempty"`
	// Metrics switches individual metrics, by name.
	Metrics map[string]bool `yaml:"metrics,omitempty"`
	// Events switches individual events, by name.
	Events map[string]bool `yaml:"events,omitempty"`
}

// New returns a spec with the standard settings and no units listed, which
// (through Defaults) means everything is enabled.
func New() *Spec {
	return &Spec{
		Version:  Version,
		Time:     Time{Backfill: "24h", Live: true, Interval: time.Minute},
		Signals:  Signals{Metrics: true, Traces: true, Logs: true},
		Load:     world.DefaultLoad(),
		World:    world.DefaultConfig(),
		Limits:   Limits{SeriesPerMetric: 48, MaxSeries: 2_000_000},
		Defaults: Defaults{Units: true, Metrics: true},
		Units:    map[string]*Unit{},
	}
}

// Load reads a spec file. References to environment variables in it,
// ${NAME} and ${NAME:-default}, are replaced first (see package envsubst).
func Load(path string) (*Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if data, err = envsubst.Expand(data, os.LookupEnv); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		s.dir = path[:i]
	}
	return s, nil
}

// Parse reads a spec. Settings the document leaves out keep their standard
// values. It checks the spec's own consistency; use Check to compare it
// against a catalog.
func Parse(data []byte) (*Spec, error) {
	s := New()
	if err := yaml.UnmarshalWithOptions(data, s, yaml.DisallowUnknownField()); err != nil {
		return nil, fmt.Errorf("spec: %w", err)
	}
	if s.Units == nil {
		s.Units = map[string]*Unit{}
	}
	for id, u := range s.Units {
		if u == nil {
			s.Units[id] = &Unit{}
		}
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// Validate checks the spec's own consistency.
func (s *Spec) Validate() error {
	if s.Version != Version {
		return fmt.Errorf("spec: version %d is not supported (this build reads version %d)", s.Version, Version)
	}
	if s.Time.Interval < time.Second {
		return errors.New("spec: time.interval must be at least 1s")
	}
	if s.Time.Interval > time.Hour {
		return errors.New("spec: time.interval must be at most 1h")
	}
	if s.Time.Interval%time.Second != 0 {
		return errors.New("spec: time.interval must be a whole number of seconds")
	}
	if d, err := s.backfill(); err != nil {
		return err
	} else if d > 0 && d < s.Time.Interval {
		// The window is a whole number of intervals long: it would be empty.
		return fmt.Errorf("spec: time.backfill %q is shorter than time.interval (%s); the shortest backfill is one interval, and \"0\" is none", s.Time.Backfill, s.Time.Interval)
	}
	if s.Time.End != "" {
		if _, err := time.Parse(time.RFC3339, s.Time.End); err != nil {
			return fmt.Errorf("spec: time.end %q is not an RFC 3339 time", s.Time.End)
		}
	}
	if !s.Signals.Metrics && !s.Signals.Traces && !s.Signals.Logs {
		return errors.New("spec: every signal is off; enable at least one of signals.metrics, signals.traces, signals.logs")
	}
	if err := s.World.Validate(); err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	if err := s.Load.Validate(); err != nil {
		return fmt.Errorf("spec: %w", err)
	}
	for i := range s.Incidents {
		if err := s.Incidents[i].Validate(); err != nil {
			return fmt.Errorf("spec: %w", err)
		}
	}
	if s.Limits.SeriesPerMetric < 1 {
		return errors.New("spec: limits.series_per_metric must be at least 1")
	}
	if s.Limits.MaxSeries < 1 {
		return errors.New("spec: limits.max_series must be at least 1")
	}
	for id, u := range s.Units {
		if u.Instances < 0 || u.Instances > 100000 {
			return fmt.Errorf("spec: units.%s.instances is out of range", id)
		}
		if u.Interval != 0 && (u.Interval < time.Second || u.Interval > time.Hour || u.Interval%time.Second != 0) {
			return fmt.Errorf("spec: units.%s.interval must be a whole number of seconds between 1s and 1h", id)
		}
	}
	return nil
}

func (s *Spec) backfill() (time.Duration, error) {
	b := strings.TrimSpace(s.Time.Backfill)
	if b == "" || b == "0" {
		return 0, nil
	}
	d, err := world.ParseDuration(b)
	if err != nil || d < 0 {
		return 0, fmt.Errorf(`spec: time.backfill %q is not a duration such as "24h" or "7d"`, s.Time.Backfill)
	}
	return d, nil
}

// Window returns the backfill window [start, end), in whole seconds. Its
// length is a whole number of metric intervals. When time.end is not set,
// end is now.
//
// The end is the second it is given and not the start of a metric interval:
// a live run begins there, and a run that takes over from another (a
// container that was restarted) must not begin before the other stopped, or
// it would write the other's last seconds again. Metric report times do not
// depend on it: they are fixed in absolute time.
func (s *Spec) Window(now time.Time) (start, end time.Time, err error) {
	end = now.UTC()
	if s.Time.End != "" {
		if end, err = time.Parse(time.RFC3339, s.Time.End); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("spec: time.end: %w", err)
		}
		end = end.UTC()
	}
	end = end.Truncate(time.Second)
	d, err := s.backfill()
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return end.Add(-d.Truncate(s.Time.Interval)), end, nil
}

// TopologyPath returns the topology file to load, or "" for the built-in one.
func (s *Spec) TopologyPath() string {
	if s.Topology == "" || s.dir == "" || strings.HasPrefix(s.Topology, "/") {
		return s.Topology
	}
	return s.dir + "/" + s.Topology
}

// OverlaysPath returns the directory of the spec's own overlays, or "".
func (s *Spec) OverlaysPath() string {
	if s.Overlays == "" || s.dir == "" || strings.HasPrefix(s.Overlays, "/") {
		return s.Overlays
	}
	return s.dir + "/" + s.Overlays
}

// UnitEnabled reports whether a unit is on.
func (s *Spec) UnitEnabled(id string) bool {
	if u := s.Units[id]; u != nil && u.Enabled != nil {
		return *u.Enabled
	}
	return s.Defaults.Units
}

// MetricEnabled reports whether a metric of a unit is on. A metric is on when
// its unit is on and the metric itself is not switched off.
func (s *Spec) MetricEnabled(unit, metric string) bool {
	if !s.UnitEnabled(unit) {
		return false
	}
	if u := s.Units[unit]; u != nil {
		if v, ok := u.Metrics[metric]; ok {
			return v
		}
	}
	return s.MetricDefault(metric)
}

// MetricDefault is whether a metric the spec does not mention is on. A second
// form of a metric (see catalog.Variant) is off unless asked for: upstream
// only reports it behind a feature gate, and with it on the metric is
// reported twice under one name, once in each form.
func (s *Spec) MetricDefault(metric string) bool {
	if _, form := catalog.Variant(metric); form != "" {
		return false
	}
	return s.Defaults.Metrics
}

// EventEnabled reports whether an event of a unit is on.
func (s *Spec) EventEnabled(unit, event string) bool {
	if !s.UnitEnabled(unit) {
		return false
	}
	if u := s.Units[unit]; u != nil {
		if v, ok := u.Events[event]; ok {
			return v
		}
	}
	return s.Defaults.Metrics
}

// Instances returns how many instances of a unit to simulate, given the
// unit's own default.
func (s *Spec) Instances(unit string, def int) int {
	if u := s.Units[unit]; u != nil && u.Instances > 0 {
		return u.Instances
	}
	if def < 1 {
		return 1
	}
	return def
}

// IntervalFor returns the reporting interval of a unit.
func (s *Spec) IntervalFor(unit string) time.Duration {
	if u := s.Units[unit]; u != nil && u.Interval > 0 {
		return u.Interval
	}
	return s.Time.Interval
}

// Report is the result of comparing a spec with a catalog.
type Report struct {
	// Unknown lists names the spec mentions that the catalog does not have:
	// typos, or definitions removed upstream since the spec was written.
	Unknown []string
	// Unlisted lists units, metrics and events in the catalog that the spec
	// does not mention: usually additions from a spec sync. They follow
	// Defaults.
	Unlisted []string
	// Enabled and Total count metrics.
	EnabledUnits, TotalUnits     int
	EnabledMetrics, TotalMetrics int
	EnabledEvents, TotalEvents   int
}

// Check compares the spec with a catalog.
func (s *Spec) Check(cat *catalog.Catalog) *Report {
	r := &Report{}
	for id, u := range s.Units {
		cu := cat.Unit(id)
		if cu == nil {
			r.Unknown = append(r.Unknown, "unit "+id+suggest(id, unitIDs(cat)))
			continue
		}
		var names []string
		for _, m := range cu.Metrics {
			names = append(names, m.Name)
		}
		for name := range u.Metrics {
			if cu.Metric(name) == nil {
				r.Unknown = append(r.Unknown, "metric "+id+"/"+name+suggest(name, names))
			}
		}
		events := map[string]bool{}
		var eventNames []string
		for _, e := range cu.Events {
			events[e.Name] = true
			eventNames = append(eventNames, e.Name)
		}
		for name := range u.Events {
			if !events[name] {
				r.Unknown = append(r.Unknown, "event "+id+"/"+name+suggest(name, eventNames))
			}
		}
	}
	for _, cu := range cat.Units {
		r.TotalUnits++
		r.TotalMetrics += len(cu.Metrics)
		r.TotalEvents += len(uniqueEvents(cu))
		u := s.Units[cu.ID]
		if u == nil {
			r.Unlisted = append(r.Unlisted, "unit "+cu.ID)
		}
		if !s.UnitEnabled(cu.ID) {
			continue
		}
		r.EnabledUnits++
		for _, m := range cu.Metrics {
			if u != nil && len(u.Metrics) > 0 {
				if _, ok := u.Metrics[m.Name]; !ok {
					r.Unlisted = append(r.Unlisted, "metric "+cu.ID+"/"+m.Name)
				}
			}
			if s.MetricEnabled(cu.ID, m.Name) {
				r.EnabledMetrics++
			}
		}
		for _, name := range uniqueEvents(cu) {
			if u != nil && len(u.Events) > 0 {
				if _, ok := u.Events[name]; !ok {
					r.Unlisted = append(r.Unlisted, "event "+cu.ID+"/"+name)
				}
			}
			if s.EventEnabled(cu.ID, name) {
				r.EnabledEvents++
			}
		}
	}
	sort.Strings(r.Unknown)
	sort.Strings(r.Unlisted)
	return r
}

// uniqueEvents returns a unit's event names without duplicates, in order.
func uniqueEvents(u *catalog.Unit) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range u.Events {
		if !seen[e.Name] {
			seen[e.Name] = true
			out = append(out, e.Name)
		}
	}
	return out
}

func unitIDs(cat *catalog.Catalog) []string {
	out := make([]string, len(cat.Units))
	for i, u := range cat.Units {
		out[i] = u.ID
	}
	return out
}

// suggest returns " (did you mean X?)" for the closest candidate, or "".
func suggest(name string, candidates []string) string {
	best, bestD := "", len(name)/3+2
	for _, c := range candidates {
		if d := editDistance(name, c, bestD); d < bestD {
			best, bestD = c, d
		}
	}
	if best == "" {
		return ""
	}
	return " (did you mean " + best + "?)"
}

// editDistance is the Levenshtein distance, cut off at limit.
func editDistance(a, b string, limit int) int {
	if d := len(a) - len(b); d >= limit || -d >= limit {
		return limit
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			rowMin = min(rowMin, cur[j])
		}
		if rowMin >= limit {
			return limit
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
