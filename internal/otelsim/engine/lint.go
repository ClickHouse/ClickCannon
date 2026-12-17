package engine

import (
	"fmt"
	"sort"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/plan"
)

// LintLogTypes checks the attribute values that planned log sources and
// events can write against the attributes' types (see catalog.AttrTypes), and
// returns a warning for each attribute of a unit whose value cannot be one of
// its type, or is not written the way that type is.
//
// Values are templates, so only what can be told without filling one is
// checked: a value with no placeholders, and a value that is one placeholder
// and nothing else. Text around a placeholder, and a variable, are taken on
// trust.
func LintLogTypes(sources []*plan.LogSource, types map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	check := func(src *plan.LogSource, key, value string) {
		typ := types[key]
		if typ == "" {
			return
		}
		problem := typeProblem(typ, value)
		if problem == "" {
			return
		}
		id := src.Unit + "\x00" + key
		if seen[id] {
			return
		}
		seen[id] = true
		out = append(out, fmt.Sprintf("unit %s: %s: attribute %s is of type %s; %s", src.Unit, src.Label, key, typ, problem))
	}
	for _, src := range sources {
		for _, rows := range src.RowSets {
			for _, row := range rows {
				for _, a := range row {
					check(src, a.Key, a.Value)
				}
			}
		}
		for _, a := range src.Attrs {
			for _, v := range a.Values {
				check(src, a.Key, v)
			}
		}
	}
	sort.Strings(out)
	return out
}

// LintTemplates checks the bodies and attribute values of planned log sources
// and events for text that is written as a built-in placeholder but is not
// one (see Malformed), and returns a warning for each, once per unit.
func LintTemplates(sources []*plan.LogSource) []string {
	seen := map[string]bool{}
	var out []string
	check := func(src *plan.LogSource, where, text string) {
		for _, problem := range Malformed(text) {
			id := src.Unit + "\x00" + problem
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, fmt.Sprintf("unit %s: %s: %s: %s", src.Unit, src.Label, where, problem))
		}
	}
	for _, src := range sources {
		// A time that goes back by a kept number needs the record to keep
		// one under that name.
		kept := map[string]bool{}
		var back [][2]string // where, name
		check := func(src *plan.LogSource, where, text string) {
			check(src, where, text)
			b, k := Parse(text).goesBack()
			for _, name := range k {
				kept[name] = true
			}
			for _, name := range b {
				back = append(back, [2]string{where, name})
			}
		}
		for _, b := range src.Body {
			check(src, "body", b)
		}
		for _, rows := range src.RowSets {
			for _, row := range rows {
				for _, a := range row {
					check(src, "attribute "+a.Key, a.Value)
				}
			}
		}
		for _, a := range src.Attrs {
			for _, v := range a.Values {
				check(src, "attribute "+a.Key, v)
			}
		}
		for _, k := range src.Keep {
			check(src, "keep", k)
		}
		for _, b := range back {
			id := src.Unit + "\x00" + src.Label + "\x00" + b[1]
			if kept[b[1]] || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, fmt.Sprintf("unit %s: %s: %s: {time:-%s} goes back by the number kept under %q, and nothing in the record keeps one (as in {%s=float:1:60})",
				src.Unit, src.Label, b[0], b[1], b[1], b[1]))
		}
	}
	sort.Strings(out)
	return out
}

// typeProblem says what is wrong with a value template for an attribute of
// the given type, or "" when nothing is, or nothing can be told.
func typeProblem(typ, value string) string {
	t := ParseValue(value)
	if t.Plain {
		return canonicalProblem(typ, value)
	}
	if len(t.parts) != 1 {
		return ""
	}
	p := &t.parts[0]
	number := typ == catalog.TypeInt || typ == catalog.TypeDouble
	switch p.kind {
	case pVar:
		return ""
	case pInt, pSeq:
		if number {
			return ""
		}
	case pFloat, pLogNorm:
		if typ == catalog.TypeDouble || (typ == catalog.TypeInt && p.n == 0) {
			return ""
		}
		if typ == catalog.TypeInt {
			return fmt.Sprintf("%q gives numbers with decimals (ask for none: a third argument of 0)", value)
		}
	case pPick:
		for _, c := range p.choices {
			if problem := canonicalProblem(typ, c); problem != "" {
				return problem
			}
		}
		return ""
	case pTime:
		if typ == catalog.TypeInt && (p.text == "unix" || p.text == "unixms") {
			return ""
		}
	}
	return fmt.Sprintf("%q does not give one", value)
}

func canonicalProblem(typ, value string) string {
	c, ok := catalog.Canonical(typ, value)
	switch {
	case !ok:
		return fmt.Sprintf("the value %q is not one", value)
	case c != value:
		return fmt.Sprintf("write %q as %q", value, c)
	}
	return ""
}
