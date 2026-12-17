package plan

import (
	"fmt"
	"sort"
	"strings"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/kv"
)

// lint reports the parts of an overlay that match nothing in its unit. They
// are nearly always typing mistakes, and an overlay entry that matches
// nothing silently does nothing.
func (p *planner) lint(cu *catalog.Unit, ov *Overlay) {
	var out []string
	warn := func(format string, a ...any) {
		out = append(out, "overlay "+cu.ID+": "+fmt.Sprintf(format, a...))
	}
	// The attributes a rule can give a metric: the ones it always has and
	// the ones it has under some condition or when asked.
	attrsOf := func(m *catalog.UnitMetric) map[string]bool {
		set := map[string]bool{}
		for _, list := range [][]string{m.Attributes, m.Conditional, m.OptIn} {
			for _, ref := range list {
				if a := m.Group.Attr(ref); a != nil {
					set[a.Name] = true
				}
			}
		}
		return set
	}
	// Every attribute name the unit knows: of its metrics, its events and
	// its resources.
	known := map[string]bool{}
	for _, m := range cu.Metrics {
		for name := range attrsOf(m) {
			known[name] = true
		}
	}
	for _, ev := range cu.Events {
		for _, list := range [][]string{ev.Attributes, ev.Conditional, ev.OptIn} {
			for _, ref := range list {
				if a := ev.Group.Attr(ref); a != nil {
					known[a.Name] = true
				}
			}
		}
	}
	for _, g := range cu.Groups {
		for i := range g.ResourceAttributes {
			known[g.ResourceAttributes[i].Name] = true
		}
		for i := range g.Entities {
			for _, name := range g.Entities[i].Identity {
				known[name] = true
			}
		}
	}

	// The attributes the overlay gives its own entities.
	entityAttr := map[string]bool{}
	for _, def := range ov.Entities {
		for name := range def.Attrs {
			entityAttr[name] = true
		}
		for _, row := range def.Rows {
			for name := range row {
				entityAttr[name] = true
			}
		}
	}

	checkRule := func(where string, r *MetricRule, metrics []*catalog.UnitMetric) {
		if r == nil {
			return
		}
		// has: the attributes the metrics can have; always: the ones they
		// have whatever the rule says.
		has, always := map[string]bool{}, map[string]bool{}
		for _, m := range metrics {
			for name := range attrsOf(m) {
				has[name] = true
			}
			for _, ref := range m.Attributes {
				if a := m.Group.Attr(ref); a != nil {
					always[a.Name] = true
				}
			}
		}
		// What switches a conditional attribute on: the rule's own attrs or
		// rows, or the defaults'.
		merged := r
		if r != ov.Defaults {
			merged = mergeRules(ov.Defaults, r)
		}
		names := map[string]string{}
		for name := range r.Attrs {
			names[name] = "attrs"
		}
		for name := range r.Weights {
			names[name] = "weights"
		}
		for _, row := range r.Rows {
			for name := range row {
				names[name] = "rows"
			}
		}
		for name, field := range names {
			if field == "weights" && has[name] && !always[name] && r != ov.Defaults && !namesAttr(nil, merged, name) {
				warn("%s: weights names %q, which %s only when attrs or rows give it values", where, name,
					plural(len(metrics), "the metric has", "the metrics it applies to have"))
				continue
			}
			if has[name] {
				continue
			}
			if field == "weights" {
				// Weights can go by a resource attribute of what reports the
				// metric. The planner looked for one where the metric was
				// planned; where it was not, the name only has to be one
				// the unit or the overlay's entities know.
				tried, found := p.used[usedKey{r, "tried:" + name}], p.used[usedKey{r, "name:" + name}]
				if found || (!tried && (known[name] || entityAttr[name])) {
					continue
				}
				warn("%s: weights names %q, which is not an attribute of %s or of what reports it", where, name, plural(len(metrics), "the metric", "any metric it applies to"))
				continue
			}
			warn("%s: %s names %q, which is not an attribute of %s", where, field, name, plural(len(metrics), "the metric", "any metric it applies to"))
		}
		// A case that names something no series has, or values none has,
		// changes nothing.
		for n, c := range r.Cases {
			var missing []string
			tried := false
			for name := range c.When {
				tried = tried || p.used[usedKey{c, "tried:" + name}]
				if p.used[usedKey{c, "tried:" + name}] && !p.used[usedKey{c, "name:" + name}] {
					missing = append(missing, name)
				}
			}
			sort.Strings(missing)
			for _, name := range missing {
				warn("%s: case %d: when names %q, which is not an attribute of %s, a resource attribute of what reports it or a variable of the instance",
					where, n+1, name, plural(len(metrics), "the metric", "any metric it applies to"))
			}
			if tried && len(missing) == 0 && !p.used[usedKey{c, "matched"}] && !ov.builtIn {
				warn("%s: case %d matches no series", where, n+1)
			}
		}
	}

	for key, r := range ov.Metrics {
		var matched []*catalog.UnitMetric
		for _, m := range cu.Metrics {
			if m.Name == key || (strings.HasSuffix(key, "*") && strings.HasPrefix(m.Name, key[:len(key)-1])) {
				matched = append(matched, m)
			}
		}
		if len(matched) == 0 {
			warn("metrics: %q matches no metric of the unit", key)
			continue
		}
		if owned := appMetrics[cu.ID]; owned != nil {
			// What the simulated services do decides these, so that they
			// agree with the traces; a rule for one is not looked at.
			all := true
			for _, m := range matched {
				all = all && owned[m.Name]
			}
			if all {
				warn("metric %s: %s planned from the topology, to agree with the traces of the simulated services; a rule for %s changes nothing",
					key, plural(len(matched), "it is", "these are"), plural(len(matched), "it", "them"))
				continue
			}
		}
		checkRule("metric "+key, r, matched)
		if r != nil && r.Twin != "" {
			found := false
			for _, m := range cu.Metrics {
				found = found || m.Name == r.Twin
			}
			if !found {
				warn("metric %s: twin names %q, which is not a metric of the unit", key, r.Twin)
			}
		}
	}
	checkRule("defaults", ov.Defaults, cu.Metrics)

	for name := range ov.Dimensions {
		if !known[name] {
			warn("dimensions: %q is not an attribute of any metric, event or resource of the unit", name)
		}
	}
	for key := range ov.Events {
		// "name#label" is another rule for the event "name".
		name, _, _ := strings.Cut(key, "#")
		found := false
		for _, ev := range cu.Events {
			if ev.Name == name {
				found = true
				break
			}
		}
		if !found {
			warn("events: the unit has no event %q", name)
		}
	}
	for _, r := range ov.Scopes {
		found := false
		for _, m := range cu.Metrics {
			if strings.HasPrefix(m.Name, r.Prefix) {
				found = true
				break
			}
		}
		if !found {
			warn("scopes: no metric of the unit starts with %q", r.Prefix)
		}
	}

	// A log line that uses a from_topology name nowhere does nothing with it,
	// and the same goes for a name its rows give.
	for i, l := range ov.Logs {
		uses := func(name string) bool {
			used := strings.Contains(l.Body, "{"+name+"}")
			for _, v := range l.Attrs {
				used = used || strings.Contains(v, "{"+name+"}")
			}
			return used
		}
		for name := range l.FromTopology {
			if !uses(name) {
				warn("log %d: from_topology defines %q, but neither the body nor an attribute uses {%s}", i+1, name, name)
			}
		}
		given := map[string]bool{}
		for _, c := range l.Cases {
			for name := range c.Values {
				if !given[name] && !uses(name) {
					warn("log %d: cases give %q a value, but neither the body nor an attribute uses {%s}", i+1, name, name)
				}
				given[name] = true
			}
		}
		if len(l.FromTopology) == 0 && len(l.Rows) > 0 {
			for name := range l.Rows[0] {
				if !uses(name) {
					warn("log %d: rows give %q a value, but neither the body nor an attribute uses {%s}", i+1, name, name)
				}
			}
		}
		texts := []string{l.Body}
		for _, v := range l.Attrs {
			texts = append(texts, v)
		}
		for _, row := range l.Rows {
			for _, v := range row {
				texts = append(texts, v)
			}
		}
		for _, name := range unusedKeeps(l.Keep, texts) {
			warn("log %d: keep gives %q a value, but nothing in the line uses {%s} or {time:-%s}", i+1, name, name, name)
		}
		p.lintWhen(warn, fmt.Sprintf("log %d", i+1), "the line", l, l.When, ov.builtIn)
	}
	for name, e := range ov.Events {
		if e == nil {
			continue
		}
		var texts []string
		for _, t := range e.texts() {
			if !strings.Contains(t, "=") || !strings.HasPrefix(t, "{") {
				texts = append(texts, t)
				continue
			}
			// One of the keeps themselves; a value written in terms of
			// another kept value still counts as a use of that one.
			if i := strings.Index(t, "="); i > 0 {
				texts = append(texts, t[i:])
			}
		}
		for _, k := range unusedKeeps(e.Keep, texts) {
			warn("event %s: keep gives %q a value, but nothing in the event uses {%s} or {time:-%s}", name, k, k, k)
		}
		p.lintWhen(warn, "event "+name, "the event", e, e.When, ov.builtIn)
	}

	// Entities nothing reports about.
	used := map[string]bool{}
	for _, r := range ov.Scopes {
		used[r.Entity] = true
	}
	for _, r := range ov.Metrics {
		if r != nil && r.Entity != "" {
			used[r.Entity] = true
		}
	}
	if ov.Defaults != nil && ov.Defaults.Entity != "" {
		used[ov.Defaults.Entity] = true
	}
	for _, l := range ov.Logs {
		if l.Entity != "" {
			used[l.Entity] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for name, def := range ov.Entities {
			if used[name] && def.In != "" && !used[def.In] {
				used[def.In], changed = true, true
			}
		}
	}
	for name := range ov.Entities {
		if !used[name] {
			warn("entities: nothing is reported about %q (no scope, metric or log names it)", name)
		}
	}

	sort.Strings(out)
	p.plan.Warnings = append(p.plan.Warnings, out...)
}

// lintWhen warns about the `when` of a log line or an event that names
// something nothing has, or that picks out nobody: the rule then writes
// nothing. (A built-in overlay's when was written against the default world,
// and is not worth a warning where somebody else's has no such instance.)
func (p *planner) lintWhen(warn func(string, ...any), where, what string, rule any, when map[string]Match, builtIn bool) {
	var missing []string
	tried := false
	for name := range when {
		t := p.whens[whenKey{rule, "tried:" + name}]
		tried = tried || t
		if t && !p.whens[whenKey{rule, "name:" + name}] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		warn("%s: when names %q, which is not an attribute of what writes %s, a resource attribute of it or a variable of the instance", where, name, what)
	}
	if tried && len(missing) == 0 && !p.whens[whenKey{rule, "matched"}] && !builtIn {
		warn("%s: when fits no instance%s, so %s is never written", where, map[bool]string{true: " or entity", false: ""}[what == "the line"], what)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// lintTypes warns about attribute values that are not of the attribute's
// type: an integer attribute given a name, a boolean given "yes". Such a
// value is still emitted, as the string it is, but a consumer that expects
// the type will not find it; and a number or array that is not written in
// its canonical form (see catalog.Canonical) is stored differently by the
// native and the OTLP path.
func (p *planner) lintTypes() {
	seen := map[string]bool{}
	check := func(unit, what string, set kv.Set) {
		for i := range set {
			typ := p.types[set[i].Key]
			if typ == "" {
				continue
			}
			c, ok := catalog.Canonical(typ, set[i].Value)
			if ok && c == set[i].Value {
				continue
			}
			key := unit + "\x00" + set[i].Key
			if seen[key] {
				continue
			}
			seen[key] = true
			msg := fmt.Sprintf("unit %s: %s %s is of type %s; the value %q is not one", unit, what, set[i].Key, typ, set[i].Value)
			if ok {
				msg = fmt.Sprintf("unit %s: %s %s is of type %s; write %q as %q", unit, what, set[i].Key, typ, set[i].Value, c)
			}
			p.plan.Warnings = append(p.plan.Warnings, msg)
		}
	}
	emitters := map[*Emitter]bool{}
	for _, st := range p.plan.Streams {
		for _, s := range st.Series {
			check(st.Unit, "attribute", s.Attrs)
			if !emitters[s.Emitter] {
				emitters[s.Emitter] = true
				check(st.Unit, "resource attribute", s.Emitter.Resource)
			}
		}
	}
}

// unusedKeeps lists the names of a keep section that none of the texts
// uses, as {name} or as the offset of a time.
func unusedKeeps(keep map[string]string, texts []string) []string {
	var out []string
	for name := range keep {
		used := false
		for _, t := range texts {
			if strings.Contains(t, "{"+name+"}") || strings.Contains(t, "{time:-"+name+"}") || strings.Contains(t, "{time:-"+name+":") {
				used = true
				break
			}
		}
		if !used {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
