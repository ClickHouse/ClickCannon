package catalog

import (
	"fmt"
	"sort"
	"strings"

	"github.com/goccy/go-yaml"
)

// Unit is a logical unit a user switches on or off as a whole: a technology
// such as "kafka" or "postgresql", or an area of the semantic conventions such
// as "http" or "jvm". It is built from one or more source groups.
type Unit struct {
	ID       string
	Title    string
	Category string
	Groups   []*Group // in priority order

	Metrics []*UnitMetric // unique by name, sorted by name
	Events  []*UnitEvent  // unique by name, sorted by name
	Spans   []*UnitSpan   // sorted by id

	metricByName map[string]*UnitMetric
}

// UnitMetric is a metric as it appears in a unit.
type UnitMetric struct {
	*Metric
	Group *Group   // the group whose definition is used
	Also  []string // ids of other groups in the unit that define the same name
}

// UnitEvent is an event as it appears in a unit.
type UnitEvent struct {
	*Event
	Group *Group
}

// UnitSpan is a span definition as it appears in a unit.
type UnitSpan struct {
	*Span
	Group *Group
}

// Metric returns the unit's metric with the given name, or nil.
func (u *Unit) Metric(name string) *UnitMetric { return u.metricByName[name] }

// Sources lists the ids of the groups the unit is built from.
func (u *Unit) Sources() []string {
	out := make([]string, len(u.Groups))
	for i, g := range u.Groups {
		out[i] = g.ID
	}
	return out
}

// UnitMap says which source groups make up each logical unit.
type UnitMap struct {
	Categories []string               `yaml:"categories"`
	Units      map[string]UnitMapUnit `yaml:"units"`
}

// UnitMapUnit is one hand-mapped unit.
type UnitMapUnit struct {
	Title    string   `yaml:"title"`
	Category string   `yaml:"category"`
	Groups   []string `yaml:"groups"` // group ids; a trailing * matches a prefix
}

// ParseUnitMap parses unitmap.yaml.
func ParseUnitMap(data []byte) (*UnitMap, error) {
	um := &UnitMap{}
	if err := yaml.UnmarshalWithOptions(data, um, yaml.Strict()); err != nil {
		return nil, err
	}
	for id, u := range um.Units {
		if id == "" || strings.ContainsAny(id, " /*") {
			return nil, fmt.Errorf("invalid unit id %q", id)
		}
		if len(u.Groups) == 0 {
			return nil, fmt.Errorf("unit %q lists no groups", id)
		}
	}
	return um, nil
}

// DefaultCategory is used for units that unitmap.yaml does not place.
const DefaultCategory = "other"

// BuildUnits assembles logical units from the catalog's groups.
//
// Groups named in the unit map go to their unit. Every other group that
// defines at least one metric, event or span becomes (or joins) a unit named
// after the group: "receiver/postgresql" -> "postgresql",
// "receiver/ciscoos.system" -> "ciscoos", "semconv/http" -> "http". That
// default is what makes a new upstream receiver or namespace show up after a
// sync without anyone editing the map.
func (c *Catalog) BuildUnits(um *UnitMap) error {
	c.Categories = append([]string(nil), um.Categories...)
	hasDefault := false
	for _, cat := range c.Categories {
		hasDefault = hasDefault || cat == DefaultCategory
	}
	if !hasDefault {
		c.Categories = append(c.Categories, DefaultCategory)
	}
	c.Units = nil
	c.unitByID = map[string]*Unit{}

	assigned := map[string]string{} // group id -> unit id
	type draft struct {
		title, category string
		groups          []*Group
	}
	drafts := map[string]*draft{}

	mapped := make([]string, 0, len(um.Units))
	for id := range um.Units {
		mapped = append(mapped, id)
	}
	sort.Strings(mapped)

	for _, id := range mapped {
		mu := um.Units[id]
		d := &draft{title: mu.Title, category: mu.Category}
		for _, pat := range mu.Groups {
			matched := false
			for _, g := range c.Groups {
				if !matchGroup(pat, g.ID) {
					continue
				}
				matched = true
				if prev, taken := assigned[g.ID]; taken {
					if prev == id {
						continue
					}
					return fmt.Errorf("unitmap: group %s is claimed by both %q and %q", g.ID, prev, id)
				}
				assigned[g.ID] = id
				d.groups = append(d.groups, g)
			}
			// An unmatched pattern is not an error: the upstream source may
			// have been removed or renamed. The sync report calls it out.
			_ = matched
		}
		if len(d.groups) > 0 {
			drafts[id] = d
		}
	}

	// Everything else: receivers first, so that if a receiver and a semconv
	// namespace share a derived id the receiver's definitions win.
	rest := make([]*Group, 0, len(c.Groups))
	for _, g := range c.Groups {
		if _, taken := assigned[g.ID]; !taken && groupHasSignals(g) {
			rest = append(rest, g)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool {
		ri, rj := rest[i].Kind == KindReceiver, rest[j].Kind == KindReceiver
		if ri != rj {
			return ri
		}
		return rest[i].ID < rest[j].ID
	})
	for _, g := range rest {
		id := autoUnitID(g.ID)
		d, ok := drafts[id]
		if !ok {
			d = &draft{category: DefaultCategory}
			if g.Kind == KindReceiver {
				d.title = g.Title
			}
			drafts[id] = d
		}
		d.groups = append(d.groups, g)
		assigned[g.ID] = id
	}

	ids := make([]string, 0, len(drafts))
	for id := range drafts {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		d := drafts[id]
		u := &Unit{ID: id, Title: d.title, Category: d.category, Groups: d.groups, metricByName: map[string]*UnitMetric{}}
		if u.Title == "" {
			u.Title = id
		}
		if u.Category == "" {
			u.Category = DefaultCategory
		}
		eventSeen := map[string]bool{}
		for _, g := range d.groups {
			for i := range g.Metrics {
				m := &g.Metrics[i]
				if prev, dup := u.metricByName[m.Name]; dup {
					prev.Also = append(prev.Also, g.ID)
					continue
				}
				um := &UnitMetric{Metric: m, Group: g}
				u.metricByName[m.Name] = um
				u.Metrics = append(u.Metrics, um)
			}
			for i := range g.Events {
				e := &g.Events[i]
				if eventSeen[e.Name] {
					continue
				}
				eventSeen[e.Name] = true
				u.Events = append(u.Events, &UnitEvent{Event: e, Group: g})
			}
			for i := range g.Spans {
				u.Spans = append(u.Spans, &UnitSpan{Span: &g.Spans[i], Group: g})
			}
		}
		if len(u.Metrics) == 0 && len(u.Events) == 0 && len(u.Spans) == 0 {
			continue
		}
		sort.Slice(u.Metrics, func(i, j int) bool { return u.Metrics[i].Name < u.Metrics[j].Name })
		sort.Slice(u.Events, func(i, j int) bool { return u.Events[i].Name < u.Events[j].Name })
		sort.Slice(u.Spans, func(i, j int) bool { return u.Spans[i].ID < u.Spans[j].ID })
		c.Units = append(c.Units, u)
		c.unitByID[id] = u
	}
	return nil
}

// UnmatchedPatterns returns the unit-map group patterns that match no group
// in the catalog (a sign that an upstream source was renamed or removed).
func (c *Catalog) UnmatchedPatterns(um *UnitMap) []string {
	var out []string
	for id, mu := range um.Units {
		for _, pat := range mu.Groups {
			found := false
			for _, g := range c.Groups {
				if matchGroup(pat, g.ID) {
					found = true
					break
				}
			}
			if !found {
				out = append(out, id+": "+pat)
			}
		}
	}
	sort.Strings(out)
	return out
}

func groupHasSignals(g *Group) bool {
	return len(g.Metrics) > 0 || len(g.Events) > 0 || len(g.Spans) > 0
}

func matchGroup(pattern, id string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(id, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == id
}

// autoUnitID derives a unit id from a group id: the part after the prefix, up
// to the first dot.
func autoUnitID(groupID string) string {
	name := groupID
	if i := strings.IndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	return name
}
