package spec

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/world"
)

// Default returns the standard spec for a catalog: every unit, metric and
// event listed and enabled, with a few example incidents.
func Default(cat *catalog.Catalog) *Spec {
	s := New()
	s.Incidents = exampleIncidents()
	s.Fill(cat)
	return s
}

// Fill lists every unit, metric and event of the catalog that the spec does
// not mention yet, with the value Defaults gives it. Existing entries are
// kept, so filling a spec written for an older catalog brings it up to date
// without changing what it enables.
func (s *Spec) Fill(cat *catalog.Catalog) {
	for _, cu := range cat.Units {
		u := s.Units[cu.ID]
		if u == nil {
			u = &Unit{}
			s.Units[cu.ID] = u
		}
		if u.Enabled == nil {
			v := s.Defaults.Units
			u.Enabled = &v
		}
		if len(cu.Metrics) > 0 && u.Metrics == nil {
			u.Metrics = map[string]bool{}
		}
		for _, m := range cu.Metrics {
			if _, ok := u.Metrics[m.Name]; !ok {
				u.Metrics[m.Name] = s.MetricDefault(m.Name)
			}
		}
		events := uniqueEvents(cu)
		if len(events) > 0 && u.Events == nil {
			u.Events = map[string]bool{}
		}
		for _, name := range events {
			if _, ok := u.Events[name]; !ok {
				u.Events[name] = s.Defaults.Metrics
			}
		}
	}
}

// Render writes the spec as a commented YAML document that lists the units in
// catalog order. Units and names the catalog does not know are kept at the
// end, so nothing a user wrote is dropped.
func Render(s *Spec, cat *catalog.Catalog) []byte {
	var b bytes.Buffer
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	w("# otelsim spec: what to simulate and which telemetry to emit.\n")
	w("#\n")
	w("# Generated from the catalog below. Every unit and every metric is listed;\n")
	w("# switch one off by changing its `true` to `false`. After a spec sync, run\n")
	w("#   clickcannon otelsim upgrade <this file>\n")
	w("# to add anything new upstream without losing your choices.\n")
	w("#\n")
	for _, src := range cat.Lock.Sources {
		w("#   %-18s %s (%s)\n", src.Name, src.Version, src.Repo)
	}
	w("\nversion: %d\n\n", s.Version)

	w("# A seed makes the run reproducible: the same spec, seed and time window\n")
	w("# always produce the same telemetry. Left out, ClickCannon's app.seed is used.\n")
	if s.Seed != "" {
		w("seed: %s\n\n", quote(s.Seed))
	} else {
		w("# seed: my-seed\n\n")
	}

	w("time:\n")
	w("  # History to generate before going live, as fast as the sink accepts it.\n")
	w("  # \"24h\", \"7d\", or \"0\" for none.\n")
	w("  backfill: %s\n", quote(s.Time.Backfill))
	w("  # Keep generating in real time once the backfill is done.\n")
	w("  live: %t\n", s.Time.Live)
	w("  # How often every metric is reported.\n")
	w("  interval: %s\n", duration(s.Time.Interval))
	w("  # End of the backfill window (RFC 3339). Left out, it is the moment the run\n")
	w("  # starts. Set it, with a seed, to regenerate exactly the same data.\n")
	if s.Time.End != "" {
		w("  end: %s\n", quote(s.Time.End))
	} else {
		w("  # end: \"2026-01-01T00:00:00Z\"\n")
	}

	w("\n# Whole signals. Logs include the events listed under each unit.\n")
	w("signals:\n  metrics: %t\n  traces: %t\n  logs: %t\n", s.Signals.Metrics, s.Signals.Traces, s.Signals.Logs)

	w("\n# The user traffic that drives everything. Each request is one trace, and\n")
	w("# every load-following metric rises and falls with it.\n")
	w("load:\n")
	w("  rps: %s          # mean user requests per second\n", num(s.Load.RPS))
	w("  diurnal: %s    # day/night swing: 0 is flat, 0.5 is half to one and a half times the mean\n", num(s.Load.Diurnal))
	w("  weekly: %s    # how much quieter weekends are\n", num(s.Load.Weekly))
	w("  peak_hour: %s  # hour of the day (UTC) when traffic peaks\n", num(s.Load.PeakHour))
	w("  noise: %s     # slow random drift around the daily curve\n", num(s.Load.Noise))

	w("\n# The simulated environment. Pods, hosts and infrastructure instances are\n")
	w("# spread across the nodes; the same names appear in every signal.\n")
	w("world:\n")
	w("  cluster: %s\n", quote(s.World.Cluster))
	w("  environment: %s\n", quote(s.World.Environment))
	w("  cloud:\n    provider: %s   # aws | gcp | azure\n    region: %s\n", quote(s.World.Cloud.Provider), quote(s.World.Cloud.Region))
	w("  nodes: %d\n", s.World.Nodes)

	w("\n# The services and how they call each other. Left out, the built-in online\n")
	w("# shop is used; `clickcannon otelsim init --topology <file>` writes it out as\n")
	w("# a starting point for your own.\n")
	if s.Topology != "" {
		w("topology: %s\n", quote(s.Topology))
	} else {
		w("# topology: topology.yaml\n")
	}

	w("\n# A directory of your own overlays: files that say how one unit's metrics\n")
	w("# and logs behave, each replacing the built-in overlay of its unit. See\n")
	w("# docs/otelsim/overlays.md.\n")
	if s.Overlays != "" {
		w("overlays: %s\n", quote(s.Overlays))
	} else {
		w("# overlays: overlays\n")
	}

	w("\nlimits:\n")
	w("  # Most attribute combinations one metric reports for one entity.\n")
	w("  series_per_metric: %d\n", s.Limits.SeriesPerMetric)
	w("  # A run whose plan has more time series than this stops before writing.\n")
	w("  max_series: %d\n", s.Limits.MaxSeries)

	w("\n# Incidents disturb part of the system for a while, in every signal at once:\n")
	w("# spans slow down and fail, error logs appear, latency histograms shift and\n")
	w("# saturation metrics climb. `start` counts from the end of the backfill\n")
	w("# window (\"-5h\" is five hours before the run goes live) or is an RFC 3339\n")
	w("# time; `every` repeats the incident. A target is a unit id, a service name,\n")
	w("# an external dependency, or \"*\". Delete the list for an uneventful run.\n")
	if len(s.Incidents) == 0 {
		w("incidents: []\n")
	} else {
		w("incidents:\n")
		for _, in := range s.Incidents {
			w("  - name: %s\n", quote(in.Name))
			w("    start: %s\n", quote(in.Start))
			w("    duration: %s\n", duration(in.Duration))
			if in.Every > 0 {
				w("    every: %s\n", duration(in.Every))
			}
			w("    target: %s\n", quote(in.Target))
			if in.Latency != 0 {
				w("    latency: %s      # times slower\n", num(in.Latency))
			}
			if in.Errors != 0 {
				w("    errors: %s    # added failure ratio\n", num(in.Errors))
			}
			if in.Load != 0 {
				w("    load: %s         # times the traffic\n", num(in.Load))
			}
			if in.Saturation != 0 {
				w("    saturation: %s # 0 to 1\n", num(in.Saturation))
			}
		}
	}

	w("\n# What happens to a unit, metric or event that is not listed below (for\n")
	w("# example one added by a later spec sync). To run only a few units, set\n")
	w("# `units: false` here and `enabled: true` on the ones you want.\n")
	w("defaults:\n  units: %t\n  metrics: %t\n", s.Defaults.Units, s.Defaults.Metrics)

	w("\n# Units. `enabled` switches a whole unit; each metric and event can also be\n")
	w("# switched on its own. `instances` (not shown) sets how many independent\n")
	w("# instances of an infrastructure unit to simulate, and `interval` overrides\n")
	w("# time.interval for one unit.\n")
	w("#\n")
	w("# Everything is on, with one exception: a metric whose name ends in @v1 is\n")
	w("# the newer form of the metric before the @ (other attributes, sometimes\n")
	w("# another unit of measure). Upstream reports it only behind a feature gate,\n")
	w("# so it is listed switched off. Switched on, the metric is reported in both\n")
	w("# forms under the one name, as a collector with the gate enabled does.\n")
	w("units:\n")

	done := map[string]bool{}
	for _, category := range cat.Categories {
		first := true
		for _, cu := range cat.Units {
			if cu.Category != category {
				continue
			}
			if first {
				w("\n  # %s\n  # %s\n", strings.Repeat("=", 74), category)
				w("  # %s\n", strings.Repeat("=", 74))
				first = false
			}
			done[cu.ID] = true
			renderUnit(&b, s, cu)
		}
	}

	// Units the catalog no longer has: keep what the user wrote.
	var stale []string
	for id := range s.Units {
		if !done[id] {
			stale = append(stale, id)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		w("\n  # %s\n  # not in the catalog (removed upstream, or misspelt)\n  # %s\n", strings.Repeat("=", 74), strings.Repeat("=", 74))
		for _, id := range stale {
			renderStale(&b, id, s.Units[id])
		}
	}
	return b.Bytes()
}

func renderUnit(b *bytes.Buffer, s *Spec, cu *catalog.Unit) {
	u := s.Units[cu.ID]
	if u == nil {
		u = &Unit{}
	}
	events := uniqueEvents(cu)
	desc := fmt.Sprintf("%d metrics", len(cu.Metrics))
	if len(cu.Metrics) == 1 {
		desc = "1 metric"
	}
	if len(events) > 0 {
		desc += fmt.Sprintf(", %d events", len(events))
	}
	if len(cu.Spans) > 0 {
		desc += fmt.Sprintf(", %d span definitions", len(cu.Spans))
	}
	fmt.Fprintf(b, "\n  # %s: %s. From %s.\n", cu.Title, desc, strings.Join(cu.Sources(), ", "))
	fmt.Fprintf(b, "  %s:\n", key(cu.ID))
	fmt.Fprintf(b, "    enabled: %t\n", s.UnitEnabled(cu.ID))
	if u.Instances > 0 {
		fmt.Fprintf(b, "    instances: %d\n", u.Instances)
	}
	if u.Interval > 0 {
		fmt.Fprintf(b, "    interval: %s\n", duration(u.Interval))
	}
	known := map[string]bool{}
	if len(cu.Metrics) > 0 {
		fmt.Fprintf(b, "    metrics:\n")
		for _, m := range cu.Metrics {
			known[m.Name] = true
			v, ok := u.Metrics[m.Name]
			if !ok {
				v = s.MetricDefault(m.Name)
			}
			if base, form := catalog.Variant(m.Name); form != "" {
				fmt.Fprintf(b, "      %s: %t  # %s in its semantic conventions %s form; on, it is reported in both forms\n", key(m.Name), v, base, form)
				continue
			}
			fmt.Fprintf(b, "      %s: %t\n", key(m.Name), v)
		}
		renderUnknown(b, u.Metrics, known)
	}
	if len(events) > 0 {
		known = map[string]bool{}
		fmt.Fprintf(b, "    events:\n")
		for _, name := range events {
			known[name] = true
			v, ok := u.Events[name]
			if !ok {
				v = s.Defaults.Metrics
			}
			fmt.Fprintf(b, "      %s: %t\n", key(name), v)
		}
		renderUnknown(b, u.Events, known)
	}
}

// renderUnknown keeps entries the catalog does not know.
func renderUnknown(b *bytes.Buffer, m map[string]bool, known map[string]bool) {
	var extra []string
	for name := range m {
		if !known[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	for _, name := range extra {
		fmt.Fprintf(b, "      %s: %t  # not in the catalog\n", key(name), m[name])
	}
}

func renderStale(b *bytes.Buffer, id string, u *Unit) {
	fmt.Fprintf(b, "\n  %s:\n", key(id))
	if u.Enabled != nil {
		fmt.Fprintf(b, "    enabled: %t\n", *u.Enabled)
	}
	if u.Instances > 0 {
		fmt.Fprintf(b, "    instances: %d\n", u.Instances)
	}
	if u.Interval > 0 {
		fmt.Fprintf(b, "    interval: %s\n", duration(u.Interval))
	}
	for _, sec := range []struct {
		name string
		m    map[string]bool
	}{{"metrics", u.Metrics}, {"events", u.Events}} {
		if len(sec.m) == 0 {
			continue
		}
		fmt.Fprintf(b, "    %s:\n", sec.name)
		names := make([]string, 0, len(sec.m))
		for n := range sec.m {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(b, "      %s: %t\n", key(n), sec.m[n])
		}
	}
	if u.Enabled == nil && u.Instances == 0 && u.Interval == 0 && len(u.Metrics) == 0 && len(u.Events) == 0 {
		fmt.Fprintf(b, "    {}\n")
	}
}

func exampleIncidents() []world.Incident {
	return []world.Incident{
		{Name: "postgresql slow queries", Start: "-5h", Duration: 25 * time.Minute, Target: "postgresql", Latency: 6, Errors: 0.03, Saturation: 0.85},
		{Name: "payment provider outage", Start: "-90m", Duration: 12 * time.Minute, Target: "api.paylane.example", Latency: 3, Errors: 0.45},
		{Name: "redis memory pressure", Start: "-7h", Duration: 10 * time.Minute, Every: 8 * time.Hour, Target: "redis", Latency: 2.5, Saturation: 0.8},
		// Sessions that queue behind one that holds its locks, and deadlocks:
		// what a database's receiver reports of blocked and blocking sessions
		// only shows while the database is saturated.
		{Name: "sqlserver blocking and deadlocks", Start: "-3h", Duration: 20 * time.Minute, Every: 6 * time.Hour, Target: "sqlserver", Latency: 2, Errors: 0.04, Saturation: 0.8},
		{Name: "oracle row lock contention", Start: "-4h", Duration: 15 * time.Minute, Every: 8 * time.Hour, Target: "oracledb", Latency: 4, Errors: 0.03, Saturation: 0.85},
	}
}

var plainKey = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@/-]*$`)

// key renders a mapping key, quoting it unless it is plainly safe.
func key(s string) string {
	if plainKey.MatchString(s) && !reserved(s) {
		return s
	}
	return strconv.Quote(s)
}

// quote renders a string value, always double-quoted unless it is a simple
// word.
func quote(s string) string {
	if plainKey.MatchString(s) && !reserved(s) && !numeric(s) {
		return s
	}
	return strconv.Quote(s)
}

func reserved(s string) bool {
	switch strings.ToLower(s) {
	case "true", "false", "null", "yes", "no", "on", "off", "y", "n", "~":
		return true
	}
	return false
}

func numeric(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func num(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// duration renders a duration the way people write it ("1m", "25m", "8h").
func duration(d time.Duration) string {
	switch {
	case d == 0:
		return "0s"
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	case d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d%time.Second == 0:
		return strconv.Itoa(int(d/time.Second)) + "s"
	}
	return d.String()
}
