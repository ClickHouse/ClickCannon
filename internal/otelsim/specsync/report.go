package specsync

import (
	"fmt"
	"sort"
	"strings"

	"clickcannon/internal/otelsim/catalog"
)

// Report describes what a sync changed, so a reviewer (or a scheduled job
// opening a pull request) can see at a glance what moved upstream.
type Report struct {
	Versions      []VersionChange
	GroupsAdded   []string
	GroupsRemoved []string
	Groups        []GroupChange // groups present before and after, with differences
	Unmatched     []string      // unit-map patterns that match nothing any more

	Totals Totals
}

// VersionChange is one upstream source moving from one version to another.
type VersionChange struct {
	Name, From, To string
}

// GroupChange lists the differences inside one source group.
type GroupChange struct {
	ID             string
	MetricsAdded   []string
	MetricsRemoved []string
	MetricsChanged []string // "name: what changed"
	EventsAdded    []string
	EventsRemoved  []string
	SpansAdded     []string
	SpansRemoved   []string
}

// Totals counts what the new catalog holds.
type Totals struct {
	Groups, Metrics, Events, Spans, Entities, Attributes int
}

// Empty reports whether nothing changed.
func (r *Report) Empty() bool {
	return len(r.Versions) == 0 && len(r.GroupsAdded) == 0 && len(r.GroupsRemoved) == 0 && len(r.Groups) == 0
}

// Diff compares the previous catalog with the new one.
func Diff(old, cur *catalog.Catalog) *Report {
	r := &Report{}

	for _, s := range cur.Lock.Sources {
		if prev := old.Lock.Version(s.Name); prev != s.Version {
			r.Versions = append(r.Versions, VersionChange{Name: s.Name, From: prev, To: s.Version})
		}
	}
	for _, s := range old.Lock.Sources {
		if cur.Lock.Version(s.Name) == "" {
			r.Versions = append(r.Versions, VersionChange{Name: s.Name, From: s.Version, To: ""})
		}
	}

	for _, g := range cur.Groups {
		r.Totals.Groups++
		r.Totals.Metrics += len(g.Metrics)
		r.Totals.Events += len(g.Events)
		r.Totals.Spans += len(g.Spans)
		r.Totals.Entities += len(g.Entities)
		r.Totals.Attributes += len(g.Attributes) + len(g.ResourceAttributes)

		og := old.Group(g.ID)
		if og == nil {
			r.GroupsAdded = append(r.GroupsAdded, fmt.Sprintf("%s (%d metrics, %d events, %d spans)", g.ID, len(g.Metrics), len(g.Events), len(g.Spans)))
			continue
		}
		if gc := diffGroup(og, g); gc != nil {
			r.Groups = append(r.Groups, *gc)
		}
	}
	for _, g := range old.Groups {
		if cur.Group(g.ID) == nil {
			r.GroupsRemoved = append(r.GroupsRemoved, g.ID)
		}
	}
	sort.Strings(r.GroupsAdded)
	sort.Strings(r.GroupsRemoved)
	return r
}

func diffGroup(old, cur *catalog.Group) *GroupChange {
	gc := &GroupChange{ID: cur.ID}

	om := map[string]*catalog.Metric{}
	for i := range old.Metrics {
		om[old.Metrics[i].Name] = &old.Metrics[i]
	}
	cm := map[string]bool{}
	for i := range cur.Metrics {
		m := &cur.Metrics[i]
		cm[m.Name] = true
		prev, ok := om[m.Name]
		if !ok {
			gc.MetricsAdded = append(gc.MetricsAdded, m.Name)
			continue
		}
		if what := diffMetric(old, prev, cur, m); what != "" {
			gc.MetricsChanged = append(gc.MetricsChanged, m.Name+": "+what)
		}
	}
	for name := range om {
		if !cm[name] {
			gc.MetricsRemoved = append(gc.MetricsRemoved, name)
		}
	}

	gc.EventsAdded, gc.EventsRemoved = diffNames(eventNames(old), eventNames(cur))
	gc.SpansAdded, gc.SpansRemoved = diffNames(spanIDs(old), spanIDs(cur))

	sort.Strings(gc.MetricsAdded)
	sort.Strings(gc.MetricsRemoved)
	sort.Strings(gc.MetricsChanged)
	if len(gc.MetricsAdded)+len(gc.MetricsRemoved)+len(gc.MetricsChanged)+
		len(gc.EventsAdded)+len(gc.EventsRemoved)+len(gc.SpansAdded)+len(gc.SpansRemoved) == 0 {
		return nil
	}
	return gc
}

func diffMetric(og *catalog.Group, o *catalog.Metric, cg *catalog.Group, c *catalog.Metric) string {
	var parts []string
	if o.Instrument != c.Instrument {
		parts = append(parts, fmt.Sprintf("instrument %s -> %s", o.Instrument, c.Instrument))
	}
	if o.Unit != c.Unit {
		parts = append(parts, fmt.Sprintf("unit %q -> %q", o.Unit, c.Unit))
	}
	if o.ValueType != c.ValueType {
		parts = append(parts, fmt.Sprintf("value type %s -> %s", o.ValueType, c.ValueType))
	}
	oa, ca := emittedNames(og, o), emittedNames(cg, c)
	if added, removed := diffNames(oa, ca); len(added)+len(removed) > 0 {
		if len(added) > 0 {
			parts = append(parts, "attributes +"+strings.Join(added, " +"))
		}
		if len(removed) > 0 {
			parts = append(parts, "attributes -"+strings.Join(removed, " -"))
		}
	}
	return strings.Join(parts, "; ")
}

// emittedNames resolves a metric's attribute refs to the names it emits.
func emittedNames(g *catalog.Group, m *catalog.Metric) []string {
	var out []string
	for _, list := range [][]string{m.Attributes, m.Conditional} {
		for _, ref := range list {
			if a := g.Attr(ref); a != nil {
				out = append(out, a.Name)
			} else {
				out = append(out, ref)
			}
		}
	}
	sort.Strings(out)
	return dedupe(out)
}

func eventNames(g *catalog.Group) []string {
	out := make([]string, len(g.Events))
	for i := range g.Events {
		out[i] = g.Events[i].Name
	}
	sort.Strings(out)
	return out
}

func spanIDs(g *catalog.Group) []string {
	out := make([]string, len(g.Spans))
	for i := range g.Spans {
		out[i] = g.Spans[i].ID
	}
	sort.Strings(out)
	return out
}

// diffNames returns what is in cur but not old, and what is in old but not cur.
func diffNames(old, cur []string) (added, removed []string) {
	o := map[string]bool{}
	for _, s := range old {
		o[s] = true
	}
	c := map[string]bool{}
	for _, s := range cur {
		c[s] = true
		if !o[s] {
			added = append(added, s)
		}
	}
	for _, s := range old {
		if !c[s] {
			removed = append(removed, s)
		}
	}
	return added, removed
}

// Markdown renders the report.
func (r *Report) Markdown() string {
	var b strings.Builder
	b.WriteString("# otelsim catalog sync report\n\n")
	fmt.Fprintf(&b, "The catalog now holds %d metrics, %d events, %d span definitions and %d entities across %d source groups.\n\n",
		r.Totals.Metrics, r.Totals.Events, r.Totals.Spans, r.Totals.Entities, r.Totals.Groups)

	if r.Empty() {
		b.WriteString("No changes: the catalog already matches these upstream versions.\n")
		writeList(&b, "Unit-map patterns that match no source group", r.Unmatched)
		return b.String()
	}

	if len(r.Versions) > 0 {
		b.WriteString("## Upstream versions\n\n")
		for _, v := range r.Versions {
			switch {
			case v.From == "":
				fmt.Fprintf(&b, "- %s: added at %s\n", v.Name, v.To)
			case v.To == "":
				fmt.Fprintf(&b, "- %s: removed (was %s)\n", v.Name, v.From)
			default:
				fmt.Fprintf(&b, "- %s: %s -> %s\n", v.Name, v.From, v.To)
			}
		}
		b.WriteString("\n")
	}

	writeList(&b, "New source groups (each becomes or joins a unit automatically)", r.GroupsAdded)
	writeList(&b, "Removed source groups", r.GroupsRemoved)
	writeList(&b, "Unit-map patterns that match no source group (update unitmap.yaml)", r.Unmatched)

	if len(r.Groups) > 0 {
		b.WriteString("## Changed source groups\n\n")
		for _, g := range r.Groups {
			fmt.Fprintf(&b, "### %s\n\n", g.ID)
			writeItems(&b, "Metrics added", g.MetricsAdded)
			writeItems(&b, "Metrics removed", g.MetricsRemoved)
			writeItems(&b, "Metrics changed", g.MetricsChanged)
			writeItems(&b, "Events added", g.EventsAdded)
			writeItems(&b, "Events removed", g.EventsRemoved)
			writeItems(&b, "Spans added", g.SpansAdded)
			writeItems(&b, "Spans removed", g.SpansRemoved)
			b.WriteString("\n")
		}
	}
	return b.String()
}

func writeList(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "## %s\n\n", title)
	for _, it := range items {
		fmt.Fprintf(b, "- %s\n", it)
	}
	b.WriteString("\n")
}

func writeItems(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "- %s (%d):\n", title, len(items))
	for _, it := range items {
		fmt.Fprintf(b, "  - `%s`\n", it)
	}
}
