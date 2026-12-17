package otelsim

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"clickcannon/internal/otelsim/catalog"
)

// cliDescribe prints what the catalog knows about one unit: where its
// definitions come from, the resource attributes its sources report, and
// every metric and event with its attributes. It is the reference to write
// a spec or an overlay against.
func cliDescribe(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("describe", "[flags] <unit>", "Prints one unit of the catalog: its sources, resource attributes, metrics\n(instrument, unit of measure, attributes and their allowed values) and events.\nWithout a unit, lists the units.", stderr)
	catalogDir := fs.String("catalog", "", "catalog directory to use in place of the built-in catalog")
	rest, err := parse(fs, args, stderr, 1)
	if err != nil {
		return err
	}
	cat, err := LoadCatalog(*catalogDir)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		fmt.Fprintf(stdout, "%-20s %-15s %8s %7s  %s\n", "UNIT", "CATEGORY", "METRICS", "EVENTS", "TITLE")
		for _, u := range cat.Units {
			fmt.Fprintf(stdout, "%-20s %-15s %8d %7d  %s\n", u.ID, u.Category, len(u.Metrics), len(u.Events), u.Title)
		}
		return nil
	}
	u := cat.Unit(rest[0])
	if u == nil {
		return fmt.Errorf("no unit %q in the catalog (run \"clickcannon otelsim describe\" for the list)", rest[0])
	}
	describeUnit(stdout, u)
	return nil
}

func describeUnit(w io.Writer, u *catalog.Unit) {
	fmt.Fprintf(w, "unit %s: %s (%s)\n", u.ID, u.Title, u.Category)
	fmt.Fprintf(w, "\nsources\n")
	for _, g := range u.Groups {
		line := fmt.Sprintf("  %s  %s", g.ID, g.Version)
		if g.Scope != "" {
			line += "  scope " + g.Scope
		}
		fmt.Fprintln(w, line)
	}

	for _, g := range u.Groups {
		if len(g.ResourceAttributes) == 0 && len(g.Entities) == 0 {
			continue
		}
		fmt.Fprintf(w, "\nresource attributes of %s\n", g.ID)
		for i := range g.ResourceAttributes {
			a := &g.ResourceAttributes[i]
			note := ""
			if a.Enabled != nil && !*a.Enabled {
				note = "  (off by default upstream)"
			}
			fmt.Fprintf(w, "  %-44s %-8s%s%s\n", a.Name, a.Type, enumNote(a), note)
		}
		for i := range g.Entities {
			e := &g.Entities[i]
			fmt.Fprintf(w, "  entity %-37s identified by %s\n", e.Type, strings.Join(e.Identity, ", "))
		}
	}

	if len(u.Metrics) > 0 {
		fmt.Fprintf(w, "\nmetrics (%d)\n", len(u.Metrics))
	}
	for _, m := range u.Metrics {
		unit := m.Unit
		if unit == "" {
			unit = "1"
		}
		fmt.Fprintf(w, "  %s  [%s, %s, %s]\n", m.Name, m.Instrument, unit, m.ValueType)
		if m.Brief != "" {
			fmt.Fprintf(w, "      %s\n", firstLine(m.Brief))
		}
		printAttrs(w, m.Group, "      ", m.Attributes, "")
		printAttrs(w, m.Group, "      ", m.Conditional, "  (conditional)")
		if len(m.Entities) > 0 {
			fmt.Fprintf(w, "      reported about: %s\n", strings.Join(m.Entities, ", "))
		}
	}

	if len(u.Events) > 0 {
		fmt.Fprintf(w, "\nevents (%d)\n", len(u.Events))
	}
	for _, ev := range u.Events {
		fmt.Fprintf(w, "  %s\n", ev.Name)
		if ev.Brief != "" {
			fmt.Fprintf(w, "      %s\n", firstLine(ev.Brief))
		}
		printAttrs(w, ev.Group, "      ", ev.Attributes, "")
		printAttrs(w, ev.Group, "      ", ev.Conditional, "  (conditional)")
	}

	if len(u.Spans) > 0 {
		ids := make([]string, 0, len(u.Spans))
		for _, s := range u.Spans {
			ids = append(ids, s.ID)
		}
		sort.Strings(ids)
		fmt.Fprintf(w, "\nspan definitions (%d): %s\n", len(ids), strings.Join(ids, ", "))
	}
}

func printAttrs(w io.Writer, g *catalog.Group, indent string, refs []string, note string) {
	for _, ref := range refs {
		a := g.Attr(ref)
		if a == nil {
			continue
		}
		fmt.Fprintf(w, "%s- %-40s %-8s%s%s\n", indent, a.Name, a.Type, enumNote(a), note)
	}
}

// enumNote lists an attribute's allowed values, or failing that its
// examples.
func enumNote(a *catalog.Attribute) string {
	switch {
	case len(a.Enum) > 0:
		return "  one of: " + clip(strings.ReplaceAll(strings.Join(a.Enum, ", "), "\n", " "), 150)
	case len(a.Examples) > 0:
		return "  e.g. " + clip(strings.ReplaceAll(strings.Join(a.Examples, ", "), "\n", " "), 80)
	}
	return ""
}
