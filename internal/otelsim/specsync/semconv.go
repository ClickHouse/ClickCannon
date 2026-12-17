package specsync

import (
	"fmt"
	"sort"
	"strings"

	"clickcannon/internal/otelsim/catalog"

	"github.com/goccy/go-yaml"
)

// The resolved registry format ("resolved/2.0") published with each
// semantic-conventions release. Attributes live once in attribute_catalog and
// are referenced by index ("base") everywhere else.
type resolvedRegistry struct {
	FileFormat       string  `yaml:"file_format"`
	SchemaURL        string  `yaml:"schema_url"`
	AttributeCatalog []rAttr `yaml:"attribute_catalog"`
	Refinements      struct {
		Spans    []rSpan   `yaml:"spans"`
		Metrics  []rMetric `yaml:"metrics"`
		Events   []rEvent  `yaml:"events"`
		Entities []rEntity `yaml:"entities"`
	} `yaml:"refinements"`
}

type rAttr struct {
	Key        string `yaml:"key"`
	Type       any    `yaml:"type"`
	Examples   any    `yaml:"examples"`
	Brief      string `yaml:"brief"`
	Stability  string `yaml:"stability"`
	Deprecated any    `yaml:"deprecated"`
}

type rRef struct {
	Base             int `yaml:"base"`
	RequirementLevel any `yaml:"requirement_level"`
}

type rMetric struct {
	ID                 string         `yaml:"id"`
	Name               string         `yaml:"name"`
	Instrument         string         `yaml:"instrument"`
	Unit               string         `yaml:"unit"`
	Attributes         []rRef         `yaml:"attributes"`
	EntityAssociations []any          `yaml:"entity_associations"`
	Brief              string         `yaml:"brief"`
	Stability          string         `yaml:"stability"`
	Deprecated         any            `yaml:"deprecated"`
	Annotations        map[string]any `yaml:"annotations"`
}

type rSpan struct {
	ID         string `yaml:"id"`
	Type       string `yaml:"type"`
	Kind       string `yaml:"kind"`
	Attributes []rRef `yaml:"attributes"`
	Brief      string `yaml:"brief"`
	Stability  string `yaml:"stability"`
	Deprecated any    `yaml:"deprecated"`
}

type rEvent struct {
	ID         string `yaml:"id"`
	Name       string `yaml:"name"`
	Attributes []rRef `yaml:"attributes"`
	Brief      string `yaml:"brief"`
	Stability  string `yaml:"stability"`
	Deprecated any    `yaml:"deprecated"`
}

type rEntity struct {
	ID          string `yaml:"id"`
	Type        string `yaml:"type"`
	Identity    []int  `yaml:"identity"`
	Description []rRef `yaml:"description"`
	Brief       string `yaml:"brief"`
	Stability   string `yaml:"stability"`
	Deprecated  any    `yaml:"deprecated"`
}

// parseRegistry converts one resolved registry into catalog groups, one per
// root namespace. prefix is the group id prefix ("semconv" or "genai").
func parseRegistry(prefix string, f Fetched) ([]*catalog.Group, error) {
	if len(f.Files) != 1 {
		return nil, fmt.Errorf("expected one registry file, got %d", len(f.Files))
	}
	var reg resolvedRegistry
	if err := yaml.Unmarshal(f.Files[0].Data, &reg); err != nil {
		return nil, fmt.Errorf("parsing resolved registry: %w", err)
	}
	if !strings.HasPrefix(reg.FileFormat, "resolved/") {
		return nil, fmt.Errorf("unsupported registry file_format %q (want resolved/2.x)", reg.FileFormat)
	}
	if len(reg.AttributeCatalog) == 0 {
		return nil, fmt.Errorf("registry has an empty attribute catalog")
	}

	b := &regBuilder{prefix: prefix, version: f.Version, cat: reg.AttributeCatalog, groups: map[string]*regGroup{}}

	for i := range reg.Refinements.Metrics {
		m := &reg.Refinements.Metrics[i]
		if m.Deprecated != nil || m.Name == "" {
			continue
		}
		g := b.group(rootOf(m.Name))
		req, cond, opt := b.refs(g, m.Attributes)
		if existing, ok := g.metrics[m.Name]; ok {
			// Several refinements can share one metric name (hw.status per
			// component type, for instance). Emit one metric whose attributes
			// are the union.
			existing.Attributes = union(existing.Attributes, req)
			existing.Conditional = union(existing.Conditional, cond)
			existing.OptIn = union(existing.OptIn, opt)
			existing.Entities = union(existing.Entities, entityTypes(m.EntityAssociations))
			continue
		}
		cm := &catalog.Metric{
			Name:            m.Name,
			Instrument:      normInstrument(m.Instrument),
			Unit:            m.Unit,
			ValueType:       metricValueType(m),
			Attributes:      req,
			Conditional:     cond,
			OptIn:           opt,
			Entities:        entityTypes(m.EntityAssociations),
			Brief:           brief(m.Brief),
			Stability:       m.Stability,
			UpstreamEnabled: true,
		}
		if cm.Instrument == "" {
			return nil, fmt.Errorf("metric %s: unknown instrument %q", m.Name, m.Instrument)
		}
		g.metrics[m.Name] = cm
	}

	for i := range reg.Refinements.Spans {
		s := &reg.Refinements.Spans[i]
		if s.Deprecated != nil || s.ID == "" {
			continue
		}
		typ := s.Type
		if typ == "" {
			typ = s.ID
		}
		g := b.group(rootOf(typ))
		req, cond, opt := b.refs(g, s.Attributes)
		g.spans = append(g.spans, catalog.Span{
			ID: s.ID, Type: typ, Kind: s.Kind,
			Attributes: req, Conditional: cond, OptIn: opt,
			Brief: brief(s.Brief), Stability: s.Stability,
		})
	}

	for i := range reg.Refinements.Events {
		e := &reg.Refinements.Events[i]
		if e.Deprecated != nil || e.Name == "" {
			continue
		}
		g := b.group(rootOf(e.Name))
		req, cond, opt := b.refs(g, e.Attributes)
		g.events = append(g.events, catalog.Event{
			Name: e.Name, Attributes: req, Conditional: cond, OptIn: opt,
			Brief: brief(e.Brief), Stability: e.Stability, UpstreamEnabled: true,
		})
	}

	for i := range reg.Refinements.Entities {
		e := &reg.Refinements.Entities[i]
		if e.Deprecated != nil || e.Type == "" {
			continue
		}
		g := b.group(rootOf(e.Type))
		ent := catalog.Entity{Type: e.Type, Brief: brief(e.Brief), Stability: e.Stability}
		for _, idx := range e.Identity {
			if name := b.use(g, idx); name != "" {
				ent.Identity = append(ent.Identity, name)
			}
		}
		for _, r := range e.Description {
			if name := b.use(g, r.Base); name != "" {
				ent.Description = append(ent.Description, name)
			}
		}
		g.entities = append(g.entities, ent)
	}

	return b.finish(), nil
}

type regGroup struct {
	root     string
	attrs    map[string]catalog.Attribute
	metrics  map[string]*catalog.Metric
	spans    []catalog.Span
	events   []catalog.Event
	entities []catalog.Entity
}

type regBuilder struct {
	prefix  string
	version string
	cat     []rAttr
	groups  map[string]*regGroup
}

func (b *regBuilder) group(root string) *regGroup {
	g, ok := b.groups[root]
	if !ok {
		g = &regGroup{root: root, attrs: map[string]catalog.Attribute{}, metrics: map[string]*catalog.Metric{}}
		b.groups[root] = g
	}
	return g
}

// use records that group g references catalog attribute idx and returns its
// name, or "" when the attribute is deprecated or out of range.
func (b *regBuilder) use(g *regGroup, idx int) string {
	if idx < 0 || idx >= len(b.cat) {
		return ""
	}
	a := &b.cat[idx]
	if a.Deprecated != nil || a.Key == "" {
		return ""
	}
	if _, ok := g.attrs[a.Key]; !ok {
		typ, enum := attrType(a.Type)
		g.attrs[a.Key] = catalog.Attribute{
			Name:      a.Key,
			Type:      typ,
			Enum:      enum,
			Examples:  examples(a.Examples),
			Brief:     brief(a.Brief),
			Stability: a.Stability,
		}
	}
	return a.Key
}

// refs splits attribute references by requirement level.
func (b *regBuilder) refs(g *regGroup, refs []rRef) (req, cond, opt []string) {
	for _, r := range refs {
		name := b.use(g, r.Base)
		if name == "" {
			continue
		}
		switch requirement(r.RequirementLevel) {
		case "conditional":
			cond = append(cond, name)
		case "opt_in":
			opt = append(opt, name)
		default:
			req = append(req, name)
		}
	}
	sort.Strings(req)
	sort.Strings(cond)
	sort.Strings(opt)
	return dedupe(req), dedupe(cond), dedupe(opt)
}

func (b *regBuilder) finish() []*catalog.Group {
	roots := make([]string, 0, len(b.groups))
	for r := range b.groups {
		roots = append(roots, r)
	}
	sort.Strings(roots)

	out := make([]*catalog.Group, 0, len(roots))
	for _, r := range roots {
		g := b.groups[r]
		cg := &catalog.Group{
			ID:      b.prefix + "/" + r,
			Kind:    catalog.KindSemconv,
			Title:   r,
			Version: b.version,
		}
		names := make([]string, 0, len(g.attrs))
		for n := range g.attrs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			cg.Attributes = append(cg.Attributes, g.attrs[n])
		}
		mnames := make([]string, 0, len(g.metrics))
		for n := range g.metrics {
			mnames = append(mnames, n)
		}
		sort.Strings(mnames)
		for _, n := range mnames {
			cg.Metrics = append(cg.Metrics, *g.metrics[n])
		}
		sort.Slice(g.spans, func(i, j int) bool { return g.spans[i].ID < g.spans[j].ID })
		sort.Slice(g.events, func(i, j int) bool { return g.events[i].Name < g.events[j].Name })
		sort.Slice(g.entities, func(i, j int) bool { return g.entities[i].Type < g.entities[j].Type })
		cg.Spans, cg.Events, cg.Entities = g.spans, g.events, g.entities
		out = append(out, cg)
	}
	return out
}

// rootOf returns the first dotted component of a name.
func rootOf(name string) string {
	if i := strings.IndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}

func normInstrument(s string) string {
	switch s {
	case "gauge":
		return catalog.InstrumentGauge
	case "counter":
		return catalog.InstrumentCounter
	case "updowncounter":
		return catalog.InstrumentUpDownCounter
	case "histogram":
		return catalog.InstrumentHistogram
	}
	return ""
}

func metricValueType(m *rMetric) string {
	if cg, ok := m.Annotations["code_generation"].(map[string]any); ok {
		if vt, ok := cg["metric_value_type"].(string); ok && (vt == "int" || vt == "double") {
			return vt
		}
	}
	switch m.Instrument {
	case "counter", "updowncounter":
		return "int"
	}
	return "double"
}

func requirement(v any) string {
	switch t := v.(type) {
	case string:
		if t == "opt_in" {
			return "opt_in"
		}
		return "required"
	case map[string]any:
		if _, ok := t["conditionally_required"]; ok {
			return "conditional"
		}
		if _, ok := t["opt_in"]; ok {
			return "opt_in"
		}
	}
	return "required"
}

func entityTypes(assoc []any) []string {
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case map[string]any:
			if s, ok := t["type"].(string); ok {
				out = append(out, s)
			}
			for _, k := range []string{"one_of", "any_of", "all_of"} {
				if l, ok := t[k].([]any); ok {
					for _, x := range l {
						walk(x)
					}
				}
			}
		case []any:
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(assoc)
	sort.Strings(out)
	return dedupe(out)
}

// attrType normalises a registry attribute type to (type, enum values).
func attrType(v any) (string, []string) {
	switch t := v.(type) {
	case string:
		if t == "boolean" {
			return "bool", nil
		}
		return t, nil
	case map[string]any:
		members, _ := t["members"].([]any)
		typ := "string"
		var enum []string
		for _, m := range members {
			mm, ok := m.(map[string]any)
			if !ok || mm["deprecated"] != nil {
				continue
			}
			switch val := mm["value"].(type) {
			case string:
				enum = append(enum, val)
			case nil:
			default:
				typ = "int"
				enum = append(enum, fmt.Sprint(val))
			}
		}
		return typ, enum
	}
	return "string", nil
}

// examples keeps up to five simple scalar examples.
func examples(v any) []string {
	var out []string
	add := func(x any) {
		switch t := x.(type) {
		case string:
			if t = strings.TrimSpace(t); t != "" && len(t) <= 120 {
				out = append(out, t)
			}
		case bool, int, int64, uint64, float64:
			out = append(out, fmt.Sprint(t))
		}
	}
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			add(x)
		}
	default:
		add(t)
	}
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

// brief collapses a description to a single short line.
func brief(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, ". "); i > 0 && i < 200 {
		s = s[:i+1]
	}
	const limit = 200
	if r := []rune(s); len(r) > limit {
		s = strings.TrimSpace(string(r[:limit-1])) + "…"
	}
	return s
}

func union(a, b []string) []string {
	out := append(append([]string{}, a...), b...)
	sort.Strings(out)
	return dedupe(out)
}

func dedupe(sorted []string) []string {
	if len(sorted) < 2 {
		return sorted
	}
	out := sorted[:1]
	for _, s := range sorted[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}
