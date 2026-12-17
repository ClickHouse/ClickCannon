package plan

import (
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// appEvents are the events the trace generator emits itself, attached to the
// spans they describe. Every other event is emitted by a LogSource.
var appEvents = set(
	"http.server.request.exception", "http.client.request.exception",
	"rpc.server.call.exception", "rpc.client.call.exception",
	"db.client.operation.exception",
	"messaging.send.exception", "messaging.process.exception",
	"gen_ai.client.inference.exception", "gen_ai.client.embeddings.exception",
	"gen_ai.invoke_agent.exception", "gen_ai.execute_tool.exception",
	"gen_ai.client.inference.operation.details",
	"exception",
)

// planLogs plans a unit's events and the log lines its overlay defines, and
// returns how many of its events will be emitted.
func (p *planner) planLogs(cu *catalog.Unit, ov *Overlay, contexts func() []*instCtx) (int, error) {
	events := 0
	for _, ev := range cu.Events {
		if !p.spec.EventEnabled(cu.ID, ev.Name) {
			continue
		}
		if appEvents[ev.Name] {
			p.plan.AppEvents[ev.Name] = true
			events++
			continue
		}
		ctxs := contexts()
		if len(ctxs) == 0 {
			continue
		}
		// An event has one source per rule the overlay has for it, and one
		// all the same when it has none.
		keys := []string{ev.Name}
		if ov != nil {
			if more := ov.eventRules(ev.Name); len(more) > 0 {
				keys = more
			}
		}
		for _, key := range keys {
			var rule *EventRule
			if ov != nil {
				rule = ov.Events[key]
			}
			for _, ic := range ctxs {
				src, err := p.eventSource(ic, ev, rule, key)
				if err != nil {
					return 0, err
				}
				if rule != nil && !p.writes(rule, rule.When, ic, nil, src.Emitter.Resource) {
					// Not one of the instances the rule is for.
					continue
				}
				if src.Rate > 0 || src.Surge > 0 {
					p.plan.Logs = append(p.plan.Logs, src)
				}
			}
		}
		events++
	}
	if ov == nil {
		return events, nil
	}
	for i, lr := range ov.Logs {
		for _, ic := range contexts() {
			typ := lr.Entity
			if typ == "" {
				typ = "instance"
			}
			ents, err := p.entities(ic, typ)
			if err != nil {
				return 0, err
			}
			for _, e := range ents {
				if len(lr.When) > 0 && !p.writes(lr, lr.When, ic, e, p.logEmitter(ic, e, lr.Scope, lr.Resource == "entity").Resource) {
					// Not one of the instances or entities the line is for.
					continue
				}
				for _, src := range p.logSources(ic, e, lr, i) {
					if src.Rate > 0 || src.Surge > 0 {
						p.plan.Logs = append(p.plan.Logs, src)
					}
				}
			}
		}
	}
	return events, nil
}

// logEmitter is who writes an instance's log lines. A receiver's metrics
// carry no service name, but logs shipped from the same machine usually do:
// whoever set up the pipeline named the thing they came from. What reports
// through an SDK has one identity for all its signals, so the lines of a
// unit the semantic conventions describe carry the identity its metrics do.
//
// A part of an instance (a table, a queue) has no log of its own: what is
// written about it is in the instance's log. With own, the entity is a
// process of its own and its lines carry its resource attributes too.
func (p *planner) logEmitter(ic *instCtx, e *entity, scope string, own bool) *Emitter {
	if ic.svc != nil {
		sc := ic.svc.Svc.Lang.Scope("log")
		if scope != "" {
			sc.Name, sc.Version = scope, ""
		}
		return p.emitter(kv.Merge(ic.svc.Attrs, e.attrs), sc.Name, sc.Version)
	}
	res := e.attrs
	if !e.world {
		res = p.overlayResource(ic)
		if ic.inst != nil && sdkUnit(ic.unit) {
			res = kv.Merge(p.sdkIdentity(ic), res)
		}
		if own {
			res = kv.Merge(res, e.attrs)
		}
	}
	if _, ok := res.Get("host.name"); !ok && e.node != nil {
		res = kv.Merge(res, kv.Set{{Key: "host.name", Value: e.node.Name}})
	}
	if _, ok := res.Get("service.name"); !ok && !e.world {
		res = kv.Merge(res, kv.Set{{Key: "service.name", Value: ic.unit.ID}})
		if _, ok := res.Get("service.instance.id"); !ok && ic.inst != nil {
			// The id the overlay gives the instance's metrics is the id of
			// its log too.
			res = kv.Merge(res, kv.Set{{Key: "service.instance.id", Value: ic.inst.Name}})
		}
	}
	return p.emitter(res, scope, "")
}

// sdkUnit reports whether everything a unit reports is defined by the
// semantic conventions rather than by a receiver: it then comes from an SDK,
// under a service identity.
func sdkUnit(u *catalog.Unit) bool {
	for _, g := range u.Groups {
		if g.Kind == catalog.KindReceiver {
			return false
		}
	}
	return len(u.Groups) > 0
}

// logSources plans a log line for one entity. It is one source, unless the
// line is about the requests users make and an incident changes how often
// it is written: then each kind of request has a source of its own, which
// goes through what that request's operation goes through. A 502 is then
// logged for the route that fails, while it fails, as often as it fails.
func (p *planner) logSources(ic *instCtx, e *entity, lr *LogRule, index int) []*LogSource {
	requests, _ := checkFromTopology(lr.FromTopology)
	byOutcome := lr.Per == "failures" || lr.Per == "successes"
	if !requests || (lr.Role == "" && !byOutcome) || ic.inst == nil {
		return []*LogSource{p.logSource(ic, e, lr, index)}
	}
	var fit []*topoReq
	total, all := 0.0, 0.0
	reqs := p.facts(ic).requests
	for i := range reqs {
		r := &reqs[i]
		all += r.visits
		if r.op != nil && r.visits > 0 && fits(lr.Where, reqFields(r)) {
			fit = append(fit, r)
			total += r.visits
		}
	}
	if len(fit) == 0 {
		return []*LogSource{p.logSource(ic, e, lr, index)}
	}
	// The instance's own actor may already follow every request (a web
	// server's does); a route follows its own, under the instance.
	parent := e.actor
	if parent == ic.actor {
		parent = ic.inst.Actor
	}
	out := make([]*LogSource, 0, len(fit))
	for _, r := range fit {
		one := *lr
		one.Where = map[string]Match{"method": {r.method}, "route": {r.route}}
		src := p.logSource(ic, e, &one, index)
		if byOutcome {
			// So many for each of this route's requests that fails, or
			// that does not: the route's own, as its traces have them.
			calls := ic.calls * e.share * r.visits / all
			share, role, errBase := failScale(lr.Per, r.usualFailures())
			src.Role, src.ErrBase = role, errBase
			src.Rate, src.Surge = lr.Rate*calls*share, lr.Surge*calls
		} else {
			share := r.visits / total
			src.Rate *= share
			src.Surge *= share
		}
		src.Actor = p.w.Following(parent, r.op)
		src.Seed = rnd.Mix(src.Seed, rnd.Hash("request", r.method, r.route))
		out = append(out, src)
	}
	return out
}

func (p *planner) logSource(ic *instCtx, e *entity, lr *LogRule, index int) *LogSource {
	// What a line can name: the entity's resource attributes and the
	// attributes it puts on data points.
	own := e.attrs
	if len(e.point) > 0 {
		own = kv.Merge(e.attrs, e.point)
	}
	sev := strings.ToLower(lr.Severity)
	if sev == "" {
		sev = "info"
	}
	if sev == "warning" {
		sev = "warn"
	}
	src := &LogSource{
		Unit:           ic.unit.ID,
		Label:          "log " + strconv.Itoa(index+1),
		Emitter:        p.logEmitter(ic, e, lr.Scope, lr.Resource == "entity"),
		Actor:          e.actor,
		Rate:           lr.Rate,
		Surge:          lr.Surge,
		Load:           1,
		Role:           roles[lr.Role],
		SeverityText:   strings.ToUpper(sev),
		SeverityNumber: severities[sev],
		Seed:           rnd.Mix(p.w.Seed(), rnd.Hash("log", ic.unit.ID, e.key, lr.Body)+uint64(index)),
	}
	// And the rest of the resource the line is written under: a container's
	// line can name the host it runs on.
	own = kv.Merge(src.Emitter.Resource, own)
	if ic.svc != nil {
		// A service's line names its level the way the service's logging
		// does, as its request logs do.
		src.SeverityText = ic.svc.Svc.Lang.SeverityText(sev)
	}
	if lr.Load != nil {
		src.Load = *lr.Load
	}
	p.onTimer(src, lr.Every, lr.At, 1)
	if lr.Per != "" {
		// What an incident adds for each call follows the calls there are.
		src.SurgeLoad = src.Load
	}
	switch lr.Per {
	case "calls":
		src.Rate *= ic.calls * e.share
		src.Surge *= ic.calls * e.share
	case "failures", "successes":
		// So many for each call that fails, or that does not: as usual,
		// and as an incident changes it. A surge is still for each call.
		share, role, errBase := failScale(lr.Per, p.usualFailures(ic))
		src.Role, src.ErrBase = role, errBase
		src.Rate *= ic.calls * e.share * share
		src.Surge *= ic.calls * e.share
	}
	names := make([]string, 0, len(lr.Attrs))
	texts := []string{lr.Body}
	for k, v := range lr.Attrs {
		names = append(names, k)
		texts = append(texts, v)
	}
	sort.Strings(names)
	for _, row := range lr.Rows {
		for _, v := range row {
			texts = append(texts, v)
		}
	}
	kept := keeps(lr.Keep)
	texts = append(texts, kept...)
	// A name the line keeps a value under means that value wherever the
	// line uses it, not the instance's variable of the same name.
	ivars, own := unshadowed(ic.vars, own, texts...)
	for _, k := range kept {
		src.Keep = append(src.Keep, expand(k, ivars, own))
	}
	if len(lr.FromTopology) == 0 && !p.happens(ic, lr.Where, e.ns) {
		src.Rate, src.Surge = 0, 0
		return src
	}
	if len(lr.FromTopology) == 0 && len(lr.Rows) == 0 {
		src.Body = []string{expand(lr.Body, ivars, own)}
		for _, k := range names {
			src.Attrs = append(src.Attrs, LogAttr{Key: k, Values: []string{expand(lr.Attrs[k], ivars, own)}})
		}
		return src
	}
	// One variant of the line per row: per statement or request the
	// topology has, or per row the rule gives. Its body and its attributes
	// are kept together.
	rows := lr.Rows
	if len(lr.FromTopology) > 0 {
		var known bool
		rows, known = p.topologyRows(ic, lr.FromTopology, lr.Where, e.ns, lr.Cases, true, false)
		if len(rows) == 0 && !(known && len(lr.Where) > 0) {
			// The topology has nothing to say here. Where it does and
			// where keeps none of it, the line is not written at all.
			rows = lr.Rows
		}
	}
	if len(rows) == 0 {
		if len(lr.Where) == 0 {
			// Not a line that where keeps off this instance: the topology
			// has nothing of the kind for it, and no rows stand in.
			p.warnOnce("unit %s: %s is never written: from_topology finds no %s the services make of the unit, and the line has no rows to stand in for them",
				ic.unit.ID, src.Label, reads(lr.FromTopology))
		}
		src.Rate, src.Surge = 0, 0
		return src
	}
	var sets []kv.Set
	for _, row := range rows {
		vars := make(map[string]string, len(ivars)+len(row))
		for k, v := range ivars {
			vars[k] = v
		}
		for k, v := range row {
			// A row's value may itself name something of the instance
			// or the entity ({i}, {address}).
			vars[k] = expand(v, ivars, own)
		}
		src.Body = append(src.Body, expand(lr.Body, vars, own))
		set := make(kv.Set, 0, len(names))
		for _, k := range names {
			set = append(set, kv.KV{Key: k, Value: expand(lr.Attrs[k], vars, own)})
		}
		sets = append(sets, set)
	}
	if len(names) > 0 {
		src.RowSets, src.BodyRows = [][]kv.Set{sets}, true
	}
	return src
}

// eventSource plans one event for one emitter, by the rule the overlay has
// under key: the event's name, or "name#label" for another rule of the same
// event.
func (p *planner) eventSource(ic *instCtx, ev *catalog.UnitEvent, rule *EventRule, key string) (*LogSource, error) {
	ents, err := p.entities(ic, "instance")
	if err != nil {
		return nil, err
	}
	exception := strings.HasSuffix(ev.Name, "exception")
	src := &LogSource{
		Unit:           ic.unit.ID,
		Label:          "event " + strings.Replace(key, "#", " #", 1),
		Emitter:        p.emitterFor(ic, ents[0], ev.Group, ""),
		Actor:          ic.actor,
		Rate:           0.02,
		Load:           0.5,
		SeverityText:   "INFO",
		SeverityNumber: severities["info"],
		EventName:      ev.Name,
		Seed:           rnd.Mix(p.w.Seed(), rnd.Hash("event", ic.unit.ID, key, ic.key)),
	}
	if exception {
		// Rare while all is well, frequent when things fail.
		src.Rate, src.Role = 0.002, RoleErrors
		src.SeverityText, src.SeverityNumber = "ERROR", severities["error"]
	}
	rowKeys := map[string]bool{}
	vars := ic.vars
	if rule != nil {
		vars, _ = unshadowed(ic.vars, nil, rule.texts()...)
		for _, k := range keeps(rule.Keep) {
			src.Keep = append(src.Keep, expand(k, vars, nil))
		}
		if rule.Rate != nil {
			src.Rate = *rule.Rate
		}
		if rule.Body != "" {
			src.Body = []string{expand(rule.Body, vars, nil)}
		}
		if rule.Severity != "" {
			sev := strings.ToLower(rule.Severity)
			if sev == "warning" {
				sev = "warn"
			}
			src.SeverityText, src.SeverityNumber = strings.ToUpper(sev), severities[sev]
		}
		if rule.Role != "" {
			src.Role = roles[rule.Role]
		}
		if rule.Load != nil {
			src.Load = *rule.Load
		}
		src.Surge = rule.Surge
		if rule.Per == "calls" {
			src.Rate *= ic.calls
			src.Surge *= ic.calls
			src.SurgeLoad = src.Load
		}
		if src.Surge > 0 && src.Role == RoleNone {
			return nil, fmt.Errorf("event %s: surge needs a role, which says what kind of incident brings the event on", key)
		}
		rows := rule.Rows
		even := rule.Per == "row"
		fromTopo, known := p.topologyRows(ic, rule.FromTopology, rule.Where, "", rule.Cases, false, even)
		switch {
		case len(fromTopo) > 0:
			rows = fromTopo
		case known && len(rule.Where) > 0, len(rule.FromTopology) == 0 && !p.happens(ic, rule.Where, ""):
			// Nothing the services do here fits: it does not happen.
			src.Rate, src.Surge = 0, 0
		case len(rule.FromTopology) > 0 && len(rows) == 0:
			// The topology has nothing of the kind for the unit, and no
			// rows stand in: what from_topology was to fill is missing.
			p.warnOnce("unit %s: event %s: from_topology finds no %s the services make of the unit, and the rule has no rows to stand in for them: the event has none of what from_topology gives",
				ic.unit.ID, key, reads(rule.FromTopology))
		}
		if even {
			// Something reported about each row on a timer: the rate is
			// each row's, and no row comes more often than another.
			src.Rate *= float64(len(rows))
			src.Surge *= float64(len(rows))
		}
		if rule.Every != "" && src.Rate > 0 {
			n := 1
			if even {
				n = len(rows)
			}
			p.onTimer(src, rule.Every, rule.At, n)
			src.EachRow = even
		}
		addSet := func(rows []map[string]string) {
			var sets []kv.Set
			for _, row := range rows {
				set := make(kv.Set, 0, len(row))
				for k, v := range row {
					rowKeys[k] = true
					set = append(set, kv.KV{Key: k, Value: expand(v, vars, nil)})
				}
				set.Sort()
				sets = append(sets, set)
			}
			if len(sets) > 0 {
				src.RowSets = append(src.RowSets, sets)
			}
		}
		addSet(rows)
		names := make([]string, 0, len(rule.Sets))
		for name := range rule.Sets {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			addSet(rule.Sets[name])
		}
	}
	seen := map[string]bool{}
	for _, list := range [][]string{ev.Attributes, ev.Conditional} {
		for _, ref := range list {
			a := ev.Group.Attr(ref)
			if a == nil || seen[a.Name] || rowKeys[a.Name] || strings.HasSuffix(a.Type, "[]") {
				continue
			}
			seen[a.Name] = true
			var values []string
			ruleVals, inRule := Values{}, false
			if rule != nil {
				ruleVals, inRule = rule.Attrs[a.Name]
			}
			if inRule {
				values = expandAll(p.list(ic, ruleVals), vars)
			} else {
				values = expandAll(p.eventAttrValues(ic, a), vars)
			}
			if len(values) > 0 {
				src.Attrs = append(src.Attrs, LogAttr{Key: a.Name, Values: values})
			}
		}
	}
	// Attributes a rule gives that the event does not declare are kept: an
	// overlay may know more than the definition says.
	if rule != nil {
		extra := make([]string, 0)
		for k := range rule.Attrs {
			if !seen[k] && !rowKeys[k] {
				extra = append(extra, k)
			}
		}
		sort.Strings(extra)
		for _, k := range extra {
			src.Attrs = append(src.Attrs, LogAttr{Key: k, Values: expandAll(p.list(ic, rule.Attrs[k]), vars)})
		}
	}
	return src, nil
}

// onTimer puts a source on the timer its rule's every and at give, if they
// give one: n records each period. Without at, the moment in the period is
// the source's own, so that two instances do not report in the same instant.
func (p *planner) onTimer(src *LogSource, every, at string, n int) {
	period, phase, err := timer(every, at)
	if err != nil || period == 0 {
		return // ParseOverlay has reported it
	}
	if phase < 0 {
		phase = int64(rnd.Mix(src.Seed, rnd.Hash("timer")) % uint64(period*1e9))
	}
	src.Every, src.Phase = period, phase
	src.Rate, src.Load, src.Surge, src.Role = float64(n)/float64(period), 0, 0, RoleNone
}

// stmtFields is what from_topology, where and cases can read of a statement
// the services run on an instance, called from one address.
func stmtFields(ic *instCtx, s *topoStmt, addr string) map[string]string {
	h := rnd.Hash("statement", s.ns, s.text)
	minute := 60 * ic.perVisit
	caps := fmt.Sprintf("%016X", h)
	return map[string]string{
		"statement": s.text, "obfuscated": obfuscate(s.text),
		"namespace": s.ns, "collection": s.coll, "operation": s.op,
		"client": s.client, "client_address": addr,
		"id":                 fmt.Sprintf("%016x", h),
		"id_caps":            caps,
		"id_hexed":           hex.EncodeToString([]byte("0x" + caps)),
		"id_number":          strconv.FormatUint(h>>1, 10),
		"id_short":           strconv.FormatUint(rnd.Mix(h, 4)>>32, 10),
		"id_base32":          base32ID(h),
		"digest":             fmt.Sprintf("%016x%016x%016x%016x", h, rnd.Mix(h, 1), rnd.Mix(h, 2), rnd.Mix(h, 3)),
		"calls_per_minute":   perMinute(s.visits * minute),
		"rows_per_minute":    perMinute(s.rows * minute),
		"seconds_per_minute": perMinute(s.secs * minute),
	}
}

// base32ID writes a statement's hash as Oracle writes a SQL_ID: thirteen
// characters, five bits each, in an alphabet without e, i, l and o. The first
// has the four bits that are left, so it is one of the alphabet's first
// sixteen, as a SQL_ID's is.
func base32ID(h uint64) string {
	const alphabet = "0123456789abcdfghjkmnpqrstuvwxyz"
	var b [13]byte
	for i := 12; i >= 0; i-- {
		b[i] = alphabet[h&31]
		h >>= 5
	}
	return string(b[:])
}

// reads names what a from_topology mapping reads, for a message.
func reads(mapping map[string]string) string {
	if requests, _ := checkFromTopology(mapping); requests {
		return "requests"
	}
	return "statements"
}

// reqFields is what they can read of a kind of request users make.
func reqFields(r *topoReq) map[string]string {
	f := map[string]string{"method": r.method, "route": r.route, "path": routePath(r.route),
		// What the service answers, as its span in the trace has it.
		"status": world.HTTPOKStatus(r.method), "error_status": world.HTTPServerFailure.Code,
		"seconds": "0.05"}
	if r.op != nil {
		// How long the request takes while nothing is wrong.
		if secs, _ := r.op.Usual(); secs > 0 {
			f["seconds"] = perMinute(secs)
		}
	}
	return f
}

// happens reports whether a line or an event that has a where and no
// from_topology is written here. It is not where the topology says what the
// services do (in the namespace ns, when set) and none of that fits: a
// database that is only read has no lock waits.
func (p *planner) happens(ic *instCtx, where map[string]Match, ns string) bool {
	if len(where) == 0 {
		return true
	}
	f := p.facts(ic)
	if whereReads(where) {
		for i := range f.requests {
			if fits(where, reqFields(&f.requests[i])) {
				return true
			}
		}
		return len(f.requests) == 0
	}
	for i := range f.statements {
		s := &f.statements[i]
		if s.visits > 0 && (ns == "" || s.ns == ns) && fits(where, stmtFields(ic, s, "")) {
			return true
		}
	}
	return len(f.statements) == 0
}

// fillFields writes what the topology knows into a case's text: {field} is
// the field, and {field*2.5} a field that is a number, multiplied. Braces
// that hold anything else stay for the engine's placeholders.
func fillFields(text string, fields map[string]string) string {
	var out strings.Builder
	for {
		i := strings.IndexByte(text, '{')
		if i < 0 {
			break
		}
		j := strings.IndexByte(text[i:], '}')
		if j < 0 {
			break
		}
		out.WriteString(text[:i])
		inner := text[i+1 : i+j]
		v, ok := fields[inner]
		if name, factor, cut := strings.Cut(inner, "*"); !ok && cut {
			a, errA := strconv.ParseFloat(fields[name], 64)
			b, errB := strconv.ParseFloat(factor, 64)
			if errA == nil && errB == nil {
				v, ok = perMinute(a*b), true
			}
		}
		if !ok {
			// Not a field: keep the brace and look inside it.
			out.WriteByte('{')
			text = text[i+1:]
			continue
		}
		out.WriteString(v)
		text = text[i+j+1:]
	}
	out.WriteString(text)
	return out.String()
}

// perMinute writes how much of something there is in a minute, to three
// figures and without an exponent, for a placeholder to take as a number.
func perMinute(v float64) string {
	if v <= 0 {
		return "0"
	}
	scale := math.Pow(10, 2-math.Floor(math.Log10(v)))
	return strconv.FormatFloat(math.Round(v*scale)/scale, 'f', -1, 64)
}

// topologyRows builds rows from what the simulated services do: one row per
// statement they run on the instance, or (when the mapping asks for request
// fields) per kind of request users make. A row is repeated in proportion to
// how often its statement or request happens, so that a record which picks a
// row at random reports the busy ones most. ns, when set, keeps only the
// statements of that namespace. It returns nil when the mapping is empty or
// the topology has nothing to offer.
//
// cases give a row more values, by what its statement or request is. With
// every, each row has every name some case gives (empty where no case fits
// it), which a log line needs: its body names them all.
func (p *planner) topologyRows(ic *instCtx, mapping map[string]string, where map[string]Match, ns string, cases []*RowCase, every, even bool) (rows []map[string]string, known bool) {
	if len(mapping) == 0 {
		return nil, false
	}
	requests, _ := checkFromTopology(mapping)
	if requests {
		known = len(p.facts(ic).requests) > 0
	} else {
		known = len(p.facts(ic).statements) > 0
	}
	type item struct {
		row    map[string]string
		visits float64
	}
	var items []item
	// more adds what the cases give to a row made from the fields.
	more := func(row, fields map[string]string) {
		if len(cases) == 0 {
			return
		}
		if every {
			for _, c := range cases {
				for name := range c.Values {
					row[name] = ""
				}
			}
		}
		for _, c := range cases {
			if !fits(c.When, fields) {
				continue
			}
			for name, text := range c.Values {
				row[name] = fillFields(text, fields)
			}
		}
	}
	if requests {
		for _, r := range p.facts(ic).requests {
			fields := reqFields(&r)
			if !fits(where, fields) {
				continue
			}
			row := make(map[string]string, len(mapping))
			for name, field := range mapping {
				row[name] = fields[field]
			}
			more(row, fields)
			items = append(items, item{row, r.visits})
		}
	} else {
		// A mapping that asks where the client calls from has a row for
		// each of the client's instances.
		byAddr := false
		for _, field := range mapping {
			byAddr = byAddr || field == "client_address"
		}
		for _, s := range p.facts(ic).statements {
			if (ns != "" && s.ns != ns) || s.visits <= 0 {
				// Another database's, or one the services never get to.
				continue
			}
			addrs := []string{""}
			if byAddr && len(s.addrs) > 0 {
				addrs = s.addrs
			}
			for _, addr := range addrs {
				fields := stmtFields(ic, &s, addr)
				if !fits(where, fields) {
					continue
				}
				row := make(map[string]string, len(mapping))
				for name, field := range mapping {
					row[name] = fields[field]
				}
				more(row, fields)
				items = append(items, item{row, s.visits / float64(len(addrs))})
			}
		}
	}
	least := 0.0
	for _, it := range items {
		if it.visits > 0 && (least == 0 || it.visits < least) {
			least = it.visits
		}
	}
	for _, it := range items {
		n := 1
		if least > 0 && !even {
			n = int(it.visits/least + 0.5)
		}
		for i := 0; i < min(max(n, 1), 8); i++ {
			rows = append(rows, it.row)
		}
	}
	return rows, known
}

// routePath turns a route into a path a client could have asked for: every
// {parameter} becomes a number, filled per record (and the same wherever the
// path is used within the record).
func routePath(route string) string {
	var b strings.Builder
	for n := 1; ; n++ {
		i := strings.IndexByte(route, '{')
		if i < 0 {
			break
		}
		j := strings.IndexByte(route[i:], '}')
		if j < 0 {
			break
		}
		b.WriteString(route[:i])
		b.WriteString("{path." + strconv.Itoa(n) + "=int:1000:99999}")
		route = route[i+j+1:]
	}
	b.WriteString(route)
	return b.String()
}

// eventAttrValues makes up values for an event attribute nobody has
// described: from the overlay's dimensions, the topology, the attribute's
// enum, the built-in pools, or its name and type. The values are templates
// the engine fills per record.
func (p *planner) eventAttrValues(ic *instCtx, a *catalog.Attribute) []string {
	name := a.Name
	if ic.ov != nil && ic.ov.Dimensions[name] != nil {
		return expandAll(p.list(ic, ic.ov.Dimensions[name].Values), ic.vars)
	}
	if v := ic.dims[name]; len(v) > 0 {
		return v
	}
	if len(a.Enum) > 0 {
		if len(a.Enum) > 8 {
			return a.Enum[:8]
		}
		return a.Enum
	}
	// The type the attribute's values travel as, which is what they have to
	// be written as.
	typ := p.types[name]
	if v := pool(name); v != nil {
		if typ == "" {
			return expandAll(v, ic.vars)
		}
		if v = typedValues(typ, v, ic.vars); len(v) > 0 {
			return v
		}
	}
	n := parseName(name)
	switch name {
	case "exception.type":
		if ic.svc != nil {
			return []string{ic.svc.Svc.Lang.ExceptionType()}
		}
		return []string{"java.lang.IllegalStateException"}
	case "exception.message":
		return []string{"operation failed: upstream returned an unexpected response", "operation timed out after {int:2000:30000} ms", "connection reset by peer"}
	case "exception.stacktrace":
		return nil // only real stack traces are worth their bytes; the trace generator writes those
	}
	switch typ {
	case catalog.TypeBool:
		return []string{"false", "false", "false", "true"}
	case catalog.TypeStringArray:
		return []string{`["` + n.last + `-{int:1:5}"]`}
	case catalog.TypeIntArray:
		return []string{"[{int:0:9}]", "[{int:0:9},{int:10:99}]"}
	case catalog.TypeDoubleArray:
		return []string{"[{int:0:9}.5]", "[{int:0:9}.5,{int:10:99}]"}
	case catalog.TypeBoolArray:
		return []string{"[true]", "[false,true]"}
	case catalog.TypeInt:
		switch {
		case n.lastIs("port"):
			return []string{"{int:32768:60999}"}
		case n.has("pid", "sid", "thread", "session", "serial", "spid"):
			return []string{"{int:1000:65000}"}
		case n.has("id"):
			return []string{"{int:1:500}"}
		case n.has("count", "call", "execution", "row", "read", "write", "get", "block", "blk", "page", "document", "key", "examined", "returned", "processed"):
			return []string{"{lognorm:400:1.3:0}"}
		case n.has("byte", "size", "length", "kb"):
			return []string{"{lognorm:20000:1.5:0}"}
		case n.has("priority", "level", "number"):
			return []string{"{int:0:9}"}
		}
		return []string{"{int:0:1000}"}
	case catalog.TypeDouble:
		switch {
		case n.has("percent", "ratio"):
			return []string{"{float:0:100:1}"}
		case n.has("time", "duration", "elapsed", "wait", "cpu", "latency"):
			return []string{"{lognorm:0.04:1.4:4}"}
		}
		return []string{"{lognorm:2:1:3}"}
	}
	switch {
	case n.lastIs("address") || n.has("ip"):
		return []string{"{ip}"}
	case n.has("hash", "queryid", "digest", "fingerprint") || n.lastIs("id", "sql_id", "query_id", "handle"):
		return []string{"{hex:16}"}
	case n.has("time", "start", "started", "timestamp") && !n.has("timezone"):
		return []string{"{time}"}
	case n.lastIs("hostname", "host"):
		return []string{"{node}"}
	}
	if usable(a.Examples) {
		ex := []string(a.Examples)
		if len(ex) > 4 {
			ex = ex[:4]
		}
		return ex
	}
	return []string{n.last + "-{int:1:5}"}
}

// savedName finds the names a template keeps values under: {name=...}.
var savedName = regexp.MustCompile(`\{([A-Za-z0-9_.-]+)=`)

// unshadowed returns the variables and attributes a record's templates may
// be filled from when the plan is made: all of them but the names the
// templates keep values of their own under.
func unshadowed(vars map[string]string, attrs kv.Set, texts ...string) (map[string]string, kv.Set) {
	var saved map[string]bool
	for _, text := range texts {
		for _, m := range savedName.FindAllStringSubmatch(text, -1) {
			if saved == nil {
				saved = map[string]bool{}
			}
			saved[m[1]] = true
		}
	}
	if saved == nil {
		return vars, attrs
	}
	outVars := make(map[string]string, len(vars))
	for k, v := range vars {
		if !saved[k] {
			outVars[k] = v
		}
	}
	var outAttrs kv.Set
	for _, a := range attrs {
		if !saved[a.Key] {
			outAttrs = append(outAttrs, a)
		}
	}
	return outVars, outAttrs
}

// texts lists every template an event rule holds.
func (r *EventRule) texts() []string {
	out := append([]string{r.Body}, keeps(r.Keep)...)
	for _, row := range r.Rows {
		for _, v := range row {
			out = append(out, v)
		}
	}
	for _, rows := range r.Sets {
		for _, row := range rows {
			for _, v := range row {
				out = append(out, v)
			}
		}
	}
	for _, v := range r.Attrs {
		out = append(out, v.List...)
	}
	return out
}

func expandAll(values []string, vars map[string]string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = expand(v, vars, nil)
	}
	return out
}
