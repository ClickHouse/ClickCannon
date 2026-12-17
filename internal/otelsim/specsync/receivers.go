package specsync

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"clickcannon/internal/otelsim/catalog"

	"github.com/goccy/go-yaml"
)

// The collector's mdatagen metadata.yaml, reduced to what otelsim needs.
type recvMeta struct {
	DisplayName string `yaml:"display_name"`
	Type        string `yaml:"type"`
	Status      struct {
		Class     string              `yaml:"class"`
		Stability map[string][]string `yaml:"stability"`
	} `yaml:"status"`
	ResourceAttributes map[string]recvAttr   `yaml:"resource_attributes"`
	Attributes         map[string]recvAttr   `yaml:"attributes"`
	Metrics            map[string]recvMetric `yaml:"metrics"`
	Events             map[string]recvEvent  `yaml:"events"`
	Entities           []recvEntity          `yaml:"entities"`
}

type recvAttr struct {
	NameOverride     string `yaml:"name_override"`
	Description      string `yaml:"description"`
	Type             string `yaml:"type"`
	Enum             []any  `yaml:"enum"`
	RequirementLevel string `yaml:"requirement_level"`
	Enabled          *bool  `yaml:"enabled"`
}

type recvMetric struct {
	Enabled     bool      `yaml:"enabled"`
	Description string    `yaml:"description"`
	Stability   any       `yaml:"stability"`
	Unit        any       `yaml:"unit"`
	Sum         *recvData `yaml:"sum"`
	Gauge       *recvData `yaml:"gauge"`
	Histogram   *recvData `yaml:"histogram"`
	Attributes  []string  `yaml:"attributes"`
	Entity      string    `yaml:"entity"`
}

type recvData struct {
	ValueType              string `yaml:"value_type"`
	Monotonic              bool   `yaml:"monotonic"`
	AggregationTemporality string `yaml:"aggregation_temporality"`
}

type recvEvent struct {
	Enabled     bool     `yaml:"enabled"`
	Description string   `yaml:"description"`
	Attributes  []string `yaml:"attributes"`
}

type recvEntity struct {
	Type        string    `yaml:"type"`
	Brief       string    `yaml:"brief"`
	Stability   string    `yaml:"stability"`
	Identity    []recvRef `yaml:"identity"`
	Description []recvRef `yaml:"description"`
}

type recvRef struct {
	Ref string `yaml:"ref"`
}

const contribModule = "github.com/open-telemetry/opentelemetry-collector-contrib"

// parseReceivers converts every receiver/scraper metadata.yaml that defines
// metrics or events into a catalog group.
func parseReceivers(f Fetched) ([]*catalog.Group, error) {
	var out []*catalog.Group
	seen := map[string]string{}
	for _, file := range f.Files {
		var md recvMeta
		if err := yaml.Unmarshal(file.Data, &md); err != nil {
			return nil, fmt.Errorf("%s: %w", file.Path, err)
		}
		if len(md.Metrics) == 0 && len(md.Events) == 0 {
			continue
		}
		dir := path.Dir(file.Path)
		id := receiverID(dir)
		if id == "" {
			return nil, fmt.Errorf("%s: cannot derive a receiver id from the path", file.Path)
		}
		if prev, dup := seen[id]; dup {
			return nil, fmt.Errorf("receiver id %q derived from both %s and %s", id, prev, file.Path)
		}
		seen[id] = file.Path

		g := &catalog.Group{
			ID:        "receiver/" + id,
			Kind:      catalog.KindReceiver,
			Title:     receiverTitle(md.DisplayName, id),
			Version:   f.Version,
			Path:      dir,
			Scope:     contribModule + "/" + dir,
			Stability: metricsStability(md.Status.Stability),
		}

		// Attribute definitions, kept in key order. Receivers refer to
		// attributes by key and may emit them under another name.
		optIn := map[string]bool{}
		keys := sortedKeys(md.Attributes)
		for _, k := range keys {
			a := md.Attributes[k]
			name := a.NameOverride
			if name == "" {
				name = k
			}
			attr := catalog.Attribute{Name: name, Type: normType(a.Type), Enum: stringify(a.Enum), Brief: brief(a.Description)}
			if name != k {
				attr.Key = k
			}
			if a.RequirementLevel == "opt_in" {
				optIn[k] = true
			}
			g.Attributes = append(g.Attributes, attr)
		}
		for _, k := range sortedKeys(md.ResourceAttributes) {
			a := md.ResourceAttributes[k]
			enabled := a.Enabled != nil && *a.Enabled
			g.ResourceAttributes = append(g.ResourceAttributes, catalog.Attribute{
				Name: k, Type: normType(a.Type), Enum: stringify(a.Enum), Brief: brief(a.Description), Enabled: &enabled,
			})
		}

		for _, name := range sortedKeys(md.Metrics) {
			m := md.Metrics[name]
			if fmt.Sprint(m.Stability) == "deprecated" {
				continue
			}
			cm := catalog.Metric{
				Name:            name,
				Unit:            strings.TrimSpace(fmt.Sprint(m.Unit)),
				Brief:           brief(m.Description),
				Stability:       stabilityString(m.Stability),
				UpstreamEnabled: m.Enabled,
			}
			if m.Unit == nil {
				cm.Unit = ""
			}
			switch {
			case m.Sum != nil:
				cm.Instrument = catalog.InstrumentUpDownCounter
				if m.Sum.Monotonic {
					cm.Instrument = catalog.InstrumentCounter
				}
				cm.ValueType = m.Sum.ValueType
				cm.Temporality = m.Sum.AggregationTemporality
			case m.Gauge != nil:
				cm.Instrument = catalog.InstrumentGauge
				cm.ValueType = m.Gauge.ValueType
			case m.Histogram != nil:
				cm.Instrument = catalog.InstrumentHistogram
				cm.ValueType = m.Histogram.ValueType
				cm.Temporality = m.Histogram.AggregationTemporality
			default:
				return nil, fmt.Errorf("%s: metric %s has no sum, gauge or histogram", file.Path, name)
			}
			if cm.ValueType != "int" && cm.ValueType != "double" {
				cm.ValueType = "double"
			}
			for _, k := range m.Attributes {
				if _, ok := md.Attributes[k]; !ok {
					return nil, fmt.Errorf("%s: metric %s refers to undefined attribute %q", file.Path, name, k)
				}
				if optIn[k] {
					cm.OptIn = append(cm.OptIn, k)
				} else {
					cm.Attributes = append(cm.Attributes, k)
				}
			}
			if m.Entity != "" {
				cm.Entities = []string{m.Entity}
			}
			g.Metrics = append(g.Metrics, cm)
		}

		for _, name := range sortedKeys(md.Events) {
			e := md.Events[name]
			ev := catalog.Event{Name: name, Brief: brief(e.Description), UpstreamEnabled: e.Enabled}
			for _, k := range e.Attributes {
				if _, ok := md.Attributes[k]; !ok {
					return nil, fmt.Errorf("%s: event %s refers to undefined attribute %q", file.Path, name, k)
				}
				ev.Attributes = append(ev.Attributes, k)
			}
			g.Events = append(g.Events, ev)
		}

		for _, e := range md.Entities {
			ent := catalog.Entity{Type: e.Type, Brief: brief(e.Brief), Stability: e.Stability}
			for _, r := range e.Identity {
				ent.Identity = append(ent.Identity, r.Ref)
			}
			for _, r := range e.Description {
				ent.Description = append(ent.Description, r.Ref)
			}
			g.Entities = append(g.Entities, ent)
		}
		sort.Slice(g.Entities, func(i, j int) bool { return g.Entities[i].Type < g.Entities[j].Type })

		if len(g.Metrics) == 0 && len(g.Events) == 0 {
			continue
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// receiverID derives a stable id from the upstream directory:
//
//	receiver/postgresqlreceiver                               -> postgresql
//	receiver/hostmetricsreceiver/internal/scraper/cpuscraper  -> hostmetrics.cpu
func receiverID(dir string) string {
	parts := strings.Split(dir, "/")
	if len(parts) < 2 || parts[0] != "receiver" {
		return ""
	}
	id := strings.TrimSuffix(parts[1], "receiver")
	if len(parts) > 2 {
		last := parts[len(parts)-1]
		last = strings.TrimSuffix(last, "scraper")
		if last == "" || last == parts[1] {
			return ""
		}
		id += "." + last
	}
	return id
}

func receiverTitle(display, id string) string {
	display = strings.TrimSpace(display)
	display = strings.TrimSuffix(display, " Receiver")
	display = strings.TrimSuffix(display, " Scraper")
	if display != "" {
		return display
	}
	return id
}

func metricsStability(m map[string][]string) string {
	for level, signals := range m {
		for _, s := range signals {
			if s == "metrics" {
				return level
			}
		}
	}
	return ""
}

func stabilityString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func normType(t string) string {
	switch t {
	case "", "string":
		return "string"
	case "boolean":
		return "bool"
	case "slice":
		return "string[]"
	}
	return t
}

func stringify(in []any) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, fmt.Sprint(v))
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
