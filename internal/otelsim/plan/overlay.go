package plan

import (
	"embed"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-yaml"

	"clickcannon/internal/otelsim/world"
)

//go:embed overlays/*.yaml pools.yaml bounds.yaml
var overlayFS embed.FS

// Overlay is the hand-written knowledge about one unit: what its entities
// are called, which values its attributes take, and how its metrics behave.
// Everything is optional; whatever an overlay leaves out is decided by the
// heuristics. See docs/otelsim/overlays.md.
type Overlay struct {
	Unit string `yaml:"unit"`
	// Instances is how many instances to simulate when the spec does not say.
	Instances int `yaml:"instances"`
	// UsualFailures is the share of the calls made of an instance that fail
	// while nothing is wrong, for per: failures and per: successes, when the
	// topology does not say: when no service calls the unit and a stand-in
	// client does. Unset, it is the share of the users' requests that fail;
	// zero is never.
	UsualFailures *float64 `yaml:"usual_failures"`
	// Emitter says what reports the unit's metrics:
	//   instance  an infrastructure instance scraped by a collector (default)
	//   service   every service instance (optionally only some languages)
	//   world     entities of the simulated cluster, chosen per metric by Scopes
	Emitter   string   `yaml:"emitter"`
	Languages []string `yaml:"languages"`
	// Uses narrows a service emitter to the services that take part in a kind
	// of call: http, rpc, db, messaging or gen_ai.
	Uses string `yaml:"uses"`
	// ScopeFamily picks the instrumentation scope of a service emitter, for
	// example "runtime".
	ScopeFamily string `yaml:"scope_family"`
	// Resource adds resource attributes to everything an instance reports.
	Resource map[string]string `yaml:"resource"`
	// Entities are the things metrics are reported about, below the instance.
	Entities map[string]*EntityDef `yaml:"entities"`
	// Scopes map metric name prefixes to entities. The first match wins.
	Scopes []ScopeRule `yaml:"scopes"`
	// Dimensions give the values of metric attributes, by attribute name.
	Dimensions map[string]*Dimension `yaml:"dimensions"`
	// Defaults apply to every metric of the unit before its own entry.
	Defaults *MetricRule `yaml:"defaults"`
	// Metrics shape individual metrics, by name. A key ending in * matches a
	// prefix; the longest match wins and an exact name beats any prefix.
	Metrics map[string]*MetricRule `yaml:"metrics"`
	// Logs are log lines the unit's instances write.
	Logs []*LogRule `yaml:"logs"`
	// Events shape the unit's events, by name. An event can have more than
	// one rule: a key "name#label", with a label of the overlay's choosing,
	// is another rule for the event "name". Each rule is a source of its
	// own, with its own rate, role and surge: the sessions an incident
	// blocks, beside the ordinary ones.
	Events map[string]*EventRule `yaml:"events"`

	// builtIn marks an overlay that ships with the program. What such an
	// overlay says about particular values (a case for one service, one
	// table) was written against the default world, and is not worth a
	// warning when somebody else's world has no such value.
	builtIn bool
}

// EntityDef defines an entity type of a unit.
type EntityDef struct {
	// World binds the entity to a kind of world entity (node, pod, container,
	// ...), so its attributes come from the simulated cluster.
	World string `yaml:"world"`
	// In nests the entity under another: one set per parent.
	In string `yaml:"in"`
	// Attrs are the attributes that identify the entity and the values they
	// take. The entity set is the product of the lists. A value can refer to
	// the instance ({instance}, {address}, {port}, {i}) and to attributes of
	// the parent ({postgresql.table.name}).
	Attrs map[string]Values `yaml:"attrs"`
	// Rows list the entities one by one, for attributes that belong together
	// (a cron job's name, its uid and its namespace): one entity per row.
	// Attrs, if also given, multiply each row out further.
	Rows []map[string]string `yaml:"rows"`
	// Point puts the entity's attributes on every data point instead of on
	// the resource, for sources that report everything under one resource
	// and tell the parts apart by attribute (a Kafka topic and partition).
	Point bool `yaml:"point"`
}

// ScopeRule sends metrics whose name starts with Prefix to an entity.
type ScopeRule struct {
	Prefix string `yaml:"prefix"`
	Entity string `yaml:"entity"`
}

// Dimension is the set of values a metric attribute takes.
type Dimension struct {
	Values Values
	// Weights make some values busier than others (default 1).
	Weights map[string]float64
}

// Values is where an attribute's values come from. In an overlay it is
// written as one of:
//
//	[orders, payments]                 a list
//	{range: [0, 5]}                    the whole numbers from 0 to 5
//	{topology: namespaces, ...}        what the simulated services use
//
// The last form reads a list from the service topology, so that a database's
// own metrics name the databases and tables the traces name. The lists are
// namespaces, collections, operations (database calls), destinations, groups
// (messaging) and clients (the services that call the instance). Nested under
// an entity that came from a namespace or a destination, collections and
// groups are the ones that belong to it. `default` is used when the topology
// gives nothing (no service uses the instance) and `also` is added to
// whatever it gives.
type Values struct {
	List     []string
	Topology string
	Default  []string
	Also     []string
}

func (v Values) empty() bool { return len(v.List) == 0 && v.Topology == "" }

// topologyLists are the lists a Values can read from the topology.
var topologyLists = map[string]bool{
	"namespaces": true, "collections": true, "operations": true,
	"destinations": true, "groups": true, "clients": true,
}

// scalars reads a YAML list of scalars as strings, so that [0, 1] and
// [true, false] need no quotes.
func scalars(b []byte) ([]string, error) {
	var raw []any
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		s, err := scalar(e)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// absent stands for "the series does not carry this attribute": what a null
// among the values of a metric rule's attrs or rows becomes. It never
// reaches a series.
const absent = "\x00absent"

// Row is one combination of attribute values in a metric rule's rows. A null
// value leaves the attribute off the series of that row.
type Row map[string]string

// UnmarshalYAML implements yaml.BytesUnmarshaler.
func (r *Row) UnmarshalYAML(b []byte) error {
	var raw map[string]any
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(Row, len(raw))
	for k, v := range raw {
		s, err := scalar(v)
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		out[k] = s
	}
	*r = out
	return nil
}

// hasAbsent reports whether a list of values holds a null.
func hasAbsent(lists ...[]string) bool {
	for _, list := range lists {
		for _, v := range list {
			if v == absent {
				return true
			}
		}
	}
	return false
}

// scalar writes a plain YAML value as the string an attribute holds.
func scalar(e any) (string, error) {
	switch x := e.(type) {
	case nil:
		return absent, nil
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	case int:
		return strconv.Itoa(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	}
	return "", fmt.Errorf("%v is not a plain value", e)
}

// Match is the values a case accepts for one attribute: one value or a
// list. A * in a value stands for any text, so "kube-*" accepts everything
// that starts with kube- and "*FOR UPDATE*" everything that has those words.
type Match []string

// UnmarshalYAML implements yaml.BytesUnmarshaler.
func (m *Match) UnmarshalYAML(b []byte) error {
	if list, err := scalars(b); err == nil {
		*m = list
		return nil
	}
	var one any
	if err := yaml.Unmarshal(b, &one); err != nil {
		return err
	}
	s, err := scalar(one)
	if err != nil {
		return fmt.Errorf("expected a value or a list of values, got %s", strings.TrimSpace(string(b)))
	}
	*m = Match{s}
	return nil
}

// accepts reports whether the match takes a value.
func (m Match) accepts(v string) bool {
	for _, want := range m {
		if want == v || glob(want, v) {
			return true
		}
	}
	return false
}

// glob reports whether a value fits a pattern in which * stands for any
// text. A pattern without a * fits nothing here: it is a value to equal.
func glob(pattern, v string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 || !strings.HasPrefix(v, parts[0]) {
		return false
	}
	v = v[len(parts[0]):]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(v, part)
		if i < 0 {
			return false
		}
		v = v[i+len(part):]
	}
	return strings.HasSuffix(v, parts[len(parts)-1])
}

// UnmarshalYAML implements yaml.BytesUnmarshaler.
func (v *Values) UnmarshalYAML(b []byte) error {
	if list, err := scalars(b); err == nil {
		*v = Values{List: list}
		return nil
	}
	var m struct {
		Range    []int  `yaml:"range"`
		Topology string `yaml:"topology"`
		Default  any    `yaml:"default"`
		Also     any    `yaml:"also"`
	}
	bad := fmt.Errorf("expected a list of values, {range: [lo, hi]} or {topology: <list>, default: [...], also: [...]}, got %s", strings.TrimSpace(string(b)))
	if err := yaml.UnmarshalWithOptions(b, &m, yaml.DisallowUnknownField()); err != nil {
		return bad
	}
	list := func(x any) ([]string, error) {
		if x == nil {
			return nil, nil
		}
		y, err := yaml.Marshal(x)
		if err != nil {
			return nil, err
		}
		return scalars(y)
	}
	switch {
	case m.Topology != "":
		if !topologyLists[m.Topology] || len(m.Range) > 0 {
			return fmt.Errorf("topology: %q is not one of namespaces, collections, operations, destinations, groups, clients", m.Topology)
		}
		def, err1 := list(m.Default)
		also, err2 := list(m.Also)
		if err1 != nil || err2 != nil {
			return bad
		}
		*v = Values{Topology: m.Topology, Default: def, Also: also}
	case len(m.Range) == 2 && m.Range[1] >= m.Range[0] && m.Default == nil && m.Also == nil:
		if m.Range[1]-m.Range[0] > 4096 {
			return fmt.Errorf("range %v is too large", m.Range)
		}
		var out []string
		for i := m.Range[0]; i <= m.Range[1]; i++ {
			out = append(out, strconv.Itoa(i))
		}
		*v = Values{List: out}
	default:
		return bad
	}
	return nil
}

// UnmarshalYAML implements yaml.BytesUnmarshaler: a dimension is a list, a
// range, a topology list, or {values: ..., weights: ...}.
func (d *Dimension) UnmarshalYAML(b []byte) error {
	var full struct {
		Values  Values             `yaml:"values"`
		Weights map[string]float64 `yaml:"weights"`
	}
	if err := yaml.UnmarshalWithOptions(b, &full, yaml.DisallowUnknownField()); err == nil && !full.Values.empty() {
		d.Values, d.Weights = full.Values, full.Weights
		return nil
	}
	return d.Values.UnmarshalYAML(b)
}

// Num is a number that can be written with a size suffix: 512Mi, 20G, 1.5k.
type Num float64

var numSuffix = []struct {
	s string
	f float64
}{
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
	{"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12},
}

// UnmarshalYAML implements yaml.BytesUnmarshaler.
func (n *Num) UnmarshalYAML(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"'`)
	f := 1.0
	for _, suf := range numSuffix {
		if strings.HasSuffix(s, suf.s) {
			s, f = strings.TrimSuffix(s, suf.s), suf.f
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("%q is not a number (suffixes k, M, G, T, Ki, Mi, Gi, Ti are allowed)", strings.TrimSpace(string(b)))
	}
	*n = Num(v * f)
	return nil
}

// MetricRule shapes a metric. Every field is optional.
type MetricRule struct {
	// Model is constant, level, ratio, rate, uptime, timestamp, age, state,
	// share, share_rate or distribution.
	Model string `yaml:"model"`
	// Base is the value at rest (see Model.Base). Value is a synonym that
	// reads better for constants.
	Base  *Num `yaml:"base"`
	Value *Num `yaml:"value"`
	// Spread is how much sibling series differ in size (log-normal sigma).
	Spread *float64 `yaml:"spread"`
	Load   *float64 `yaml:"load"`
	Noise  *float64 `yaml:"noise"`
	Min    *Num     `yaml:"min"`
	Max    *Num     `yaml:"max"`
	// Role is none, errors, latency or saturation.
	Role string `yaml:"role"`
	// Surge is what an incident adds at full strength (see Model.Surge), for
	// a level, a ratio, a rate or a distribution with a role. Like Base it
	// is scaled by weights and by Per. A negative surge, for a level or a
	// ratio, is what an incident takes away.
	Surge *Num `yaml:"surge"`
	// Jitter makes a level wander by about this much either side of its
	// value, below zero if Min allows (see Model.Jitter).
	Jitter *Num `yaml:"jitter"`
	// Plus is a part of a level, a rate or a distribution's rate that is
	// there whatever the load: what a database does on its own account
	// beside what its clients ask of it. It is not multiplied by Per.
	Plus *Num `yaml:"plus"`
	// Each, for a rate, makes the counter an amount that comes with
	// events: Base is the events a second and Each how much every one of
	// them adds (see Model.Each).
	Each *Num `yaml:"each"`
	// Entity is the entity that reports the metric (overrides Scopes).
	Entity string `yaml:"entity"`
	// Attrs overrides the values of the metric's attributes. An attribute
	// the definitions call conditional or opt-in is only on the metric when
	// Attrs or Rows name it. A null among the values is a series without
	// the attribute: error.type: [~, timeout].
	Attrs map[string]Values `yaml:"attrs"`
	// Weights scale series by attribute value: {direction: {receive: 1.5}}.
	Weights map[string]map[string]float64 `yaml:"weights"`
	// Per multiplies Base by a property of the reporting entity: "cpu"
	// (node CPU count), "memory" (node memory bytes), "disk" (node disk
	// bytes), or "calls" (how many calls a second the simulated services make
	// to the instance, so that a database's own counters agree with the
	// traces of the services that use it). "failures" and "successes" are
	// those of the calls that fail, and that do not: the usual share of the
	// calls (see Overlay.UsualFailures), which an incident's errors move, so
	// that the two always add up to the calls. They are roles of their own
	// and take no other. "none" multiplies by nothing, for a metric or a
	// case that the defaults or the rule would scale.
	Per string `yaml:"per"`
	// Growth makes a level or a constant grow by this fraction a day (0.01 is
	// 1% a day; negative shrinks): table sizes, disk usage, row counts.
	Growth *float64 `yaml:"growth"`
	// Twin names another metric of the unit whose random stream this one
	// shares. Two metrics that are given the same model and numbers and
	// report the same attributes then report the same values, point for
	// point: connections handled and connections accepted, bytes requested
	// and bytes granted.
	Twin string `yaml:"twin"`
	// AddsUp, for a rate, names a gauge of the unit (a constant, a level or
	// a ratio) whose reading the counter adds up: every second it grows by
	// what the gauge reads, times Each when that is given. CPU time beside
	// a utilisation, energy beside power: the rate of the counter is then
	// the gauge, in an incident as at rest. The series are paired as a
	// twin's are.
	AddsUp string `yaml:"adds_up"`
	// NotMonotonic says that the metric, which its receiver declares a sum
	// that only goes up, really reports a reading that goes down as well
	// (an average, a size), and is to be written as the receiver writes it:
	// with the declaration and with the reading.
	NotMonotonic bool `yaml:"not_monotonic"`
	// Rows are the combinations of attribute values the metric is reported
	// with, for attributes that are not independent: the partitions each
	// topic has, the tables in each database. A metric that has only some of
	// the attributes a row names uses that part of each row. Attributes no
	// row names still take every one of their values. A null value leaves
	// the attribute off the series of that row.
	Rows []Row `yaml:"rows"`

	// share, share_rate and state: By is the attribute that names the parts.
	By string `yaml:"by"`
	// Shares are the parts at rest. Slack names the part that takes the
	// rest, or is "none" for a split in which no part does.
	Shares map[string]float64 `yaml:"shares"`
	Slack  string             `yaml:"slack"`
	// Total is the amount split (share) or the rate per second (share_rate).
	Total *Num `yaml:"total"`
	// Current is the state that is on (state).
	Current string `yaml:"current"`

	// distribution: Median and Sigma of the observed value; Base is the
	// observations per second.
	Median *Num     `yaml:"median"`
	Sigma  *float64 `yaml:"sigma"`
	// Bounds are the histogram's bucket boundaries, ascending, in the
	// metric's unit; an empty list is a single bucket. Without them the
	// metric gets the boundaries the semantic conventions advise for it, or
	// else boundaries picked from its unit and median.
	Bounds []Num `yaml:"bounds"`
	// Period is the seconds between occurrences (timestamp, age).
	Period *Num `yaml:"period"`

	// Cases change the rule for some of the metric's series. A case is a
	// rule with a When; where it matches, the fields it gives replace the
	// rule's own. Every case that matches a series applies, in the order
	// written, so a later one overrides an earlier one.
	Cases []*MetricRule `yaml:"cases"`
	// When, in a case, says which series it is for: each name is an
	// attribute of the series, else a resource attribute of what reports
	// it, else a variable of the instance (i, instance, node), and the
	// series must have one of the values listed for every name.
	When map[string]Match `yaml:"when"`
}

// bounds returns the rule's bucket boundaries as numbers: nil when the rule
// gives none, and an empty list (a single bucket) when it gives `bounds: []`.
func (r *MetricRule) bounds() []float64 {
	if r == nil || r.Bounds == nil {
		return nil
	}
	out := make([]float64, len(r.Bounds))
	for i, b := range r.Bounds {
		out[i] = float64(b)
	}
	return out
}

// LogRule is a log line an instance writes.
type LogRule struct {
	// Rate is lines per second per instance at normal load.
	Rate float64 `yaml:"rate"`
	// Every puts the line on a timer in place of a rate: one line each
	// period ("5m", "1h", "24h"), at the same moment of every period,
	// whatever the load and whatever an incident does. At is how far into
	// the period that moment is ("2h" with every: 24h is two in the
	// morning, UTC); left out, each writer has a moment of its own.
	Every string `yaml:"every"`
	At    string `yaml:"at"`
	// Severity is the log level: trace, debug, info, warn, error or fatal.
	Severity string `yaml:"severity"`
	// Body is the message. {placeholders} are filled per line; see
	// docs/otelsim/overlays.md for the list.
	Body string `yaml:"body"`
	// Attrs are log attributes; values may use placeholders too.
	Attrs map[string]string `yaml:"attrs"`
	// Load is how closely the rate follows activity (default 1).
	Load *float64 `yaml:"load"`
	// Role makes the rate respond to incidents: errors, latency or
	// saturation.
	Role string `yaml:"role"`
	// Surge is the lines per second an incident adds at full strength, on
	// top of what Role multiplies. A line that is only written when
	// something is wrong has a rate of 0 and a surge. Like Rate it is
	// multiplied by Per, and with a Per it follows the load as Rate does.
	Surge float64 `yaml:"surge"`
	// Scope is the logger name (the instrumentation scope).
	Scope string `yaml:"scope"`
	// Entity is the entity the line is about: one stream of lines per
	// entity, which can name the entity's attributes. Defaults to the
	// instance.
	Entity string `yaml:"entity"`
	// Resource says whose log the line is in. By default ("instance") it is
	// the instance's: a table or a queue has no log of its own, and what is
	// written about it is in the log of the server it is part of. "entity"
	// is for an entity that is a process of its own (a function, a worker,
	// a job): its lines are under the instance's resource plus the entity's
	// resource attributes, as its metrics are.
	Resource string `yaml:"resource"`
	// Per multiplies Rate by the calls a second the simulated services make
	// to the entity ("calls"): an access log has a line per request. Or by
	// those of the calls that fail ("failures") or that do not
	// ("successes"), as a metric rule's does: a line for each request that
	// was answered with a 5xx, and one for each that was not. A line about
	// requests (FromTopology) is then planned route by route, and follows
	// what each route goes through in the traces.
	Per string `yaml:"per"`
	// FromTopology makes the line say what the simulated services really do:
	// it maps a placeholder name of your choosing to something the topology
	// knows about a database statement (statement, obfuscated, namespace,
	// collection, operation, client, client_address, id, id_number, id_short,
	// id_base32, id_caps, id_hexed, digest, calls_per_minute,
	// rows_per_minute, seconds_per_minute) or about a
	// request users make (method, route, path, status, error_status,
	// seconds). The body and the attributes can then use {name}. Statements
	// and requests are picked in proportion to how often they run; a line
	// written by a database entity only reports that database's statements.
	FromTopology map[string]string `yaml:"from_topology"`
	// Where keeps only the statements or requests that fit: every name it
	// gives must have one of the values (a lock wait is a write's, never a
	// plain SELECT's). When nothing fits, Rows stand in as they do when the
	// topology has nothing.
	Where map[string]Match `yaml:"where"`
	// When says which of the unit's instances, or which of the line's
	// entities, write the line: the primary and not the secondaries, one
	// database and not the others. Each name is an attribute of the entity,
	// else a resource attribute of what the line is written under, else a
	// variable of the instance (i, instance, node), and the writer must
	// have one of the values listed for every name, as the series of a
	// metric's case must.
	When map[string]Match `yaml:"when"`
	// Cases give the rows made from the topology more names, by what their
	// statement or request is: every case that fits a row applies, a later
	// one over an earlier one.
	Cases []*RowCase `yaml:"cases"`
	// Keep holds values a record uses without writing them: a name and the
	// placeholder that makes its value, "{int:25:90}". The body and the
	// attributes can then say {name}, or {time:-name} for a time that many
	// seconds before the record's.
	Keep map[string]string `yaml:"keep"`
	// Rows are sets of named values that belong together; every line takes
	// one row, and the body and the attributes use its values as {name}. A
	// line that says several things that depend on each other (a code and
	// its message, a size and what was done about it) has a row for each
	// combination. With FromTopology, Rows are what the line says when the
	// topology has nothing to offer (no service uses the instance); without
	// either the line is then not written at all.
	Rows []map[string]string `yaml:"rows"`
}

// RowCase gives some of the rows a rule makes from the topology more
// values: the rows its When picks out get its Values.
type RowCase struct {
	// When maps fields of a statement (statement, namespace, collection,
	// operation, client) or of a request (method, route) to a value or a
	// list of values, as the case of a metric rule does. Without a When the
	// case is for every row.
	When map[string]Match `yaml:"when"`
	// Values are names (of a log line) or attributes (of an event) and what
	// they hold. A field in braces ({collection}) is filled in from the
	// row's statement or request; other placeholders are left for each
	// record.
	Values map[string]string `yaml:"values"`
}

// EventRule shapes an event.
type EventRule struct {
	// Rate is events per second per instance at normal load.
	Rate *float64 `yaml:"rate"`
	// Every puts the event on a timer in place of a rate, as a log line's
	// does: one record each period, or with per: row one for every row, as
	// a receiver reports each statement at each collection. At is how far
	// into the period.
	Every string `yaml:"every"`
	At    string `yaml:"at"`
	// Rows are consistent combinations of attribute values, for attributes
	// that belong together (a query, its id and its plan). Each record uses
	// one row.
	Rows []map[string]string `yaml:"rows"`
	// Sets are further groups of rows, each under a name of your choosing.
	// Every record takes one row from each set, independently of the others:
	// a wait event with its type, and separately a lock with its mode. A row
	// may be empty ({}), which leaves the set's attributes out of that
	// record, so that they appear only some of the time. A set row that
	// gives an attribute Rows gave, or a set earlier in the order of their
	// names, replaces it in that record.
	Sets map[string][]map[string]string `yaml:"sets"`
	// Attrs give the values of the event's other attributes: one of the
	// listed values is picked for each record. Values may use placeholders.
	Attrs map[string]Values `yaml:"attrs"`
	// Keep holds values a record uses without writing them, as a log
	// line's does.
	Keep map[string]string `yaml:"keep"`
	// Body is the log body, if the event has one.
	Body string `yaml:"body"`
	// Severity is the log level (default info).
	Severity string `yaml:"severity"`
	// Role makes the rate respond to incidents: errors, latency or
	// saturation.
	Role string `yaml:"role"`
	// Surge is the events per second an incident adds at full strength, on
	// top of what Role multiplies. Like Rate it is multiplied by Per.
	Surge float64 `yaml:"surge"`
	// Load is how closely the rate follows activity (default 0.5; 0 for an
	// event that comes on a timer, whatever the traffic).
	Load *float64 `yaml:"load"`
	// Per multiplies Rate by the calls a second the simulated services make
	// to the instance ("calls"), or by how many rows the event has ("row"):
	// Rate is then how often each row is reported, and every row is as
	// likely as any other, as for what a receiver reports about each
	// statement once per collection.
	Per string `yaml:"per"`
	// FromTopology fills attributes from the statements the simulated
	// services run on the instance, one row per statement. It maps an
	// attribute to one of: statement (its text), namespace, collection,
	// operation, client (the service that runs it), client_address (where
	// one of that service's instances calls from), or an identifier that is
	// always the same for the same statement: id (16 hex digits), id_caps
	// (the same in capitals), id_hexed (0x and those capitals, hex-encoded
	// once more: what the sqlserver receiver makes of a query hash),
	// id_number (a whole number), id_short (one below 2^32), id_base32 (13
	// digits and letters, as an Oracle SQL_ID) or digest (64 hex digits).
	// Or, for something that
	// sees the requests users make (a web server, a load balancer), to one
	// of: method, route (/products/{id}) or path (/products/48213). Rows is
	// then only used when the topology has nothing to offer.
	FromTopology map[string]string `yaml:"from_topology"`
	// Where keeps only the statements or requests that fit: every name it
	// gives must have one of the values. When nothing fits, Rows stand in.
	Where map[string]Match `yaml:"where"`
	// When says which of the unit's instances report the event under this
	// rule, as a log line's does: each name is a resource attribute of what
	// reports it, else a variable of the instance (i, instance, node).
	When map[string]Match `yaml:"when"`
	// Cases give the rows made from the topology more attributes, by what
	// their statement or request is (a plan that suits the statement):
	// every case that fits a row applies, a later one over an earlier one.
	Cases []*RowCase `yaml:"cases"`
}

// topologyFields are the things FromTopology can read: from a database
// statement (false) or from a request users make (true).
var topologyFields = map[string]bool{
	"statement": false, "obfuscated": false, "namespace": false, "collection": false, "operation": false,
	"client": false, "client_address": false, "id": false, "id_number": false, "digest": false,
	"id_short": false, "id_base32": false, "id_caps": false, "id_hexed": false,
	"calls_per_minute": false, "rows_per_minute": false, "seconds_per_minute": false,
	"method": true, "route": true, "path": true, "status": true, "error_status": true, "seconds": true,
}

// checkFromTopology checks a from_topology mapping and reports whether it
// reads requests rather than statements.
func checkFromTopology(m map[string]string) (requests bool, err error) {
	stmts := false
	for name, field := range m {
		req, ok := topologyFields[field]
		if !ok {
			return false, fmt.Errorf("from_topology maps %s to %q; it must be statement, obfuscated, namespace, collection, operation, client, client_address, id, id_number, id_short, id_base32, id_caps, id_hexed, digest, calls_per_minute, rows_per_minute or seconds_per_minute (of a database statement), or method, route, path, status, error_status or seconds (of a request)", name, field)
		}
		if req {
			requests = true
		} else {
			stmts = true
		}
	}
	if requests && stmts {
		return false, fmt.Errorf("from_topology mixes fields of a statement with fields of a request (method, route, path, status, error_status, seconds)")
	}
	return requests, nil
}

var (
	overlayOnce sync.Once
	overlays    map[string]*Overlay
	pools       map[string]Values
	poolSuffix  []string // keys of pools that start with "*.", longest first
	// advised holds the bucket boundaries the semantic conventions advise,
	// by metric name (bounds.yaml). A list that is empty but not nil is a
	// single bucket.
	advised    map[string][]float64
	overlayErr error
)

func loadOverlays() {
	overlays = map[string]*Overlay{}
	entries, err := fs.ReadDir(overlayFS, "overlays")
	if err != nil {
		overlayErr = err
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		data, err := overlayFS.ReadFile(path.Join("overlays", e.Name()))
		if err != nil {
			overlayErr = err
			return
		}
		o, err := ParseOverlay(data)
		if err != nil {
			overlayErr = fmt.Errorf("overlays/%s: %w", e.Name(), err)
			return
		}
		if want := strings.TrimSuffix(e.Name(), ".yaml"); o.Unit != want {
			overlayErr = fmt.Errorf("overlays/%s: unit is %q; the file must be named after its unit", e.Name(), o.Unit)
			return
		}
		o.builtIn = true
		overlays[o.Unit] = o
	}
	data, err := overlayFS.ReadFile("pools.yaml")
	if err != nil {
		overlayErr = err
		return
	}
	if err := yaml.Unmarshal(data, &pools); err != nil {
		overlayErr = fmt.Errorf("pools.yaml: %w", err)
		return
	}
	for k := range pools {
		if strings.HasPrefix(k, "*.") {
			poolSuffix = append(poolSuffix, k)
		}
	}
	sort.Slice(poolSuffix, func(i, j int) bool {
		if len(poolSuffix[i]) != len(poolSuffix[j]) {
			return len(poolSuffix[i]) > len(poolSuffix[j])
		}
		return poolSuffix[i] < poolSuffix[j]
	})
	if data, err = overlayFS.ReadFile("bounds.yaml"); err != nil {
		overlayErr = err
		return
	}
	if advised, err = parseBounds(data); err != nil {
		overlayErr = fmt.Errorf("bounds.yaml: %w", err)
	}
}

// parseBounds reads a table of bucket boundaries by metric name.
func parseBounds(data []byte) (map[string][]float64, error) {
	var raw map[string][]float64
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	out := make(map[string][]float64, len(raw))
	for name, b := range raw {
		if err := checkBounds(b); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		// Not nil even when empty: an empty list is a single bucket.
		out[name] = append([]float64{}, b...)
	}
	return out, nil
}

// checkBounds says what is wrong with a list of bucket boundaries.
func checkBounds(b []float64) error {
	for i, v := range b {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%v is not a boundary", v)
		}
		if i > 0 && v <= b[i-1] {
			return fmt.Errorf("boundaries must ascend: %v does not follow %v", v, b[i-1])
		}
	}
	return nil
}

// advisedBounds returns the bucket boundaries the semantic conventions advise
// for a histogram, and whether they advise any.
func advisedBounds(name string) ([]float64, bool) {
	b, ok := advised[name]
	return b, ok
}

// Overlays returns the built-in overlays by unit id.
func Overlays() (map[string]*Overlay, error) {
	overlayOnce.Do(loadOverlays)
	return overlays, overlayErr
}

// LoadOverlayDir reads the overlays in a directory: every .yaml file in it,
// each named after its unit.
func LoadOverlayDir(dir string) (map[string]*Overlay, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]*Overlay{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		o, err := ParseOverlay(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if want := strings.TrimSuffix(e.Name(), ".yaml"); o.Unit != want {
			return nil, fmt.Errorf("%s: unit is %q; the file must be named after its unit", e.Name(), o.Unit)
		}
		out[o.Unit] = o
	}
	return out, nil
}

// WithOverlays returns the built-in overlays with extra laid over them: an
// overlay in extra replaces the built-in overlay of its unit.
func WithOverlays(extra map[string]*Overlay) (map[string]*Overlay, error) {
	builtin, err := Overlays()
	if err != nil {
		return nil, fmt.Errorf("overlays: %w", err)
	}
	out := make(map[string]*Overlay, len(builtin)+len(extra))
	for k, v := range builtin {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out, nil
}

// ParseOverlay reads and checks one overlay.
func ParseOverlay(data []byte) (*Overlay, error) {
	var o Overlay
	if err := yaml.UnmarshalWithOptions(data, &o, yaml.DisallowUnknownField()); err != nil {
		return nil, err
	}
	if o.Unit == "" {
		return nil, fmt.Errorf("unit is not set")
	}
	switch o.Emitter {
	case "", "instance", "service", "world":
	default:
		return nil, fmt.Errorf("emitter must be instance, service or world, not %q", o.Emitter)
	}
	switch o.Uses {
	case "", "http", "rpc", "db", "messaging", "gen_ai":
	default:
		return nil, fmt.Errorf("uses must be http, rpc, db, messaging or gen_ai, not %q", o.Uses)
	}
	if (o.Uses != "" || len(o.Languages) > 0) && o.Emitter != "service" {
		return nil, fmt.Errorf("uses and languages only apply to emitter: service")
	}
	if f := o.UsualFailures; f != nil && (*f < 0 || *f > 0.5 || math.IsNaN(*f)) {
		return nil, fmt.Errorf("usual_failures is the share of the calls that fail while nothing is wrong, between 0 and 0.5, not %v", *f)
	}
	for _, l := range o.Languages {
		if world.LangByID(l) == nil {
			return nil, fmt.Errorf("unknown language %q", l)
		}
	}
	for name, e := range o.Entities {
		if e == nil {
			return nil, fmt.Errorf("entity %q is empty", name)
		}
		if e.World != "" && (e.In != "" || len(e.Attrs) > 0 || len(e.Rows) > 0 || e.Point) {
			return nil, fmt.Errorf("entity %q: world cannot be combined with in, attrs, rows or point", name)
		}
		if e.World == "" && len(e.Attrs) == 0 && len(e.Rows) == 0 {
			return nil, fmt.Errorf("entity %q needs attrs, rows or world", name)
		}
		for n, row := range e.Rows {
			if len(row) == 0 || len(row) != len(e.Rows[0]) {
				return nil, fmt.Errorf("entity %q: row %d does not name the same attributes as row 1", name, n+1)
			}
			for k := range row {
				if _, ok := e.Rows[0][k]; !ok {
					return nil, fmt.Errorf("entity %q: row %d does not name the same attributes as row 1", name, n+1)
				}
				if _, ok := e.Attrs[k]; ok {
					return nil, fmt.Errorf("entity %q: %s is given by both rows and attrs", name, k)
				}
			}
		}
		if e.In != "" {
			if _, ok := o.Entities[e.In]; !ok {
				return nil, fmt.Errorf("entity %q is in %q, which is not defined", name, e.In)
			}
		}
	}
	for _, r := range o.Scopes {
		if !o.knownEntity(r.Entity) {
			return nil, fmt.Errorf("scope rule for prefix %q names entity %q, which is not defined", r.Prefix, r.Entity)
		}
	}
	// A null leaves an attribute off some series of a metric, and means
	// nothing anywhere else.
	const nullOnly = "a null value leaves an attribute off some series of a metric: it is for the attrs and rows of a metric rule"
	for name, d := range o.Dimensions {
		if d != nil && hasAbsent(d.Values.List, d.Values.Default, d.Values.Also) {
			return nil, fmt.Errorf("dimensions: %s: %s", name, nullOnly)
		}
	}
	for name, e := range o.Entities {
		for attr, v := range e.Attrs {
			if hasAbsent(v.List, v.Default, v.Also) {
				return nil, fmt.Errorf("entity %q: %s: %s", name, attr, nullOnly)
			}
		}
	}
	for name, e := range o.Events {
		if e == nil {
			continue
		}
		for attr, v := range e.Attrs {
			if hasAbsent(v.List, v.Default, v.Also) {
				return nil, fmt.Errorf("event %q: %s: %s (for an event, an empty list leaves the attribute out)", name, attr, nullOnly)
			}
		}
	}
	rules := []*MetricRule{o.Defaults}
	names := []string{"defaults"}
	for name, r := range o.Metrics {
		rules = append(rules, r)
		names = append(names, "metric "+name)
	}
	// A case is checked as the rule it is, after the rule it belongs to.
	for i, top := 0, len(rules); i < top; i++ {
		r := rules[i]
		if r == nil {
			continue
		}
		if r.When != nil {
			return nil, fmt.Errorf("%s: when belongs to a case (an entry of cases)", names[i])
		}
		if len(r.Cases) > 0 && i == 0 {
			return nil, fmt.Errorf("defaults: cases belong to a metric's own rule")
		}
		for n, c := range r.Cases {
			name := fmt.Sprintf("%s: case %d", names[i], n+1)
			if c == nil {
				return nil, fmt.Errorf("%s is empty", name)
			}
			if err := checkCase(c); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			rules = append(rules, c)
			names = append(names, name)
		}
	}
	for i, r := range rules {
		if r == nil {
			continue
		}
		if r.Model != "" {
			if _, ok := modelKinds[r.Model]; !ok {
				return nil, fmt.Errorf("%s: unknown model %q", names[i], r.Model)
			}
		}
		if r.Role != "" {
			if _, ok := roles[r.Role]; !ok {
				return nil, fmt.Errorf("%s: unknown role %q", names[i], r.Role)
			}
		}
		if r.Entity != "" && !o.knownEntity(r.Entity) {
			return nil, fmt.Errorf("%s: entity %q is not defined", names[i], r.Entity)
		}
		if r.AddsUp != "" {
			if r.Twin != "" && r.Twin != r.AddsUp {
				return nil, fmt.Errorf("%s: adds_up and twin both name a metric to follow; a counter that adds up %s follows that one", names[i], r.AddsUp)
			}
			if r.Model != "" && r.Model != "rate" {
				return nil, fmt.Errorf("%s: adds_up is for a rate, a counter that adds up what a gauge reads; the model is %s", names[i], r.Model)
			}
			// It follows the gauge as a twin does, and counts up.
			r.Twin, r.Model = r.AddsUp, "rate"
		}
		switch r.Per {
		case "", "cpu", "memory", "disk", "calls", "none":
		case "failures":
			if r.Role != "" && r.Role != "errors" {
				return nil, fmt.Errorf("%s: per: failures counts the calls that fail, which is the errors role; it cannot have role %q", names[i], r.Role)
			}
		case "successes":
			if r.Role != "" && r.Role != "none" {
				return nil, fmt.Errorf("%s: per: successes counts the calls that do not fail, and follows an incident's failures by itself; it cannot have role %q", names[i], r.Role)
			}
			if r.Surge != nil && *r.Surge != 0 {
				return nil, fmt.Errorf("%s: per: successes cannot have a surge: an incident adds no successes", names[i])
			}
		default:
			return nil, fmt.Errorf("%s: per must be cpu, memory, disk, calls, failures, successes or none, not %q", names[i], r.Per)
		}
		if err := checkBounds(r.bounds()); err != nil {
			return nil, fmt.Errorf("%s: bounds: %w", names[i], err)
		}
		if r.Jitter != nil && *r.Jitter < 0 {
			return nil, fmt.Errorf("%s: jitter cannot be negative", names[i])
		}
		if r.Plus != nil && *r.Plus < 0 {
			return nil, fmt.Errorf("%s: plus cannot be negative", names[i])
		}
		if r.Each != nil && *r.Each < 0 {
			return nil, fmt.Errorf("%s: each cannot be negative", names[i])
		}
		for n, row := range r.Rows {
			if len(row) == 0 {
				return nil, fmt.Errorf("%s: row %d is empty", names[i], n+1)
			}
			for k := range row {
				if _, ok := r.Rows[0][k]; !ok || len(row) != len(r.Rows[0]) {
					return nil, fmt.Errorf("%s: row %d does not name the same attributes as row 1", names[i], n+1)
				}
			}
		}
	}
	for i, l := range o.Logs {
		if l == nil || l.Body == "" || l.Rate < 0 || l.Surge < 0 || (l.Rate == 0 && l.Surge == 0 && l.Every == "") {
			return nil, fmt.Errorf("log %d needs a body, and a rate or a surge above zero, or every", i+1)
		}
		if _, _, err := timer(l.Every, l.At); err != nil {
			return nil, fmt.Errorf("log %d: %w", i+1, err)
		}
		if l.Every != "" && (l.Rate != 0 || l.Surge != 0 || l.Per != "" || l.Role != "" || (l.Load != nil && *l.Load != 0)) {
			return nil, fmt.Errorf("log %d: a line with every is on a timer: it has no rate, per, load, role or surge", i+1)
		}
		switch l.Per {
		case "", "calls":
		case "failures":
			if l.Role != "" && l.Role != "errors" {
				return nil, fmt.Errorf("log %d: per: failures is a line for each call that fails, which is the errors role; it cannot have role %q", i+1, l.Role)
			}
		case "successes":
			if l.Role != "" && l.Role != "none" {
				return nil, fmt.Errorf("log %d: per: successes is a line for each call that does not fail, and follows an incident's failures by itself; it cannot have role %q", i+1, l.Role)
			}
			if l.Surge > 0 {
				return nil, fmt.Errorf("log %d: per: successes cannot have a surge: an incident adds no successes", i+1)
			}
		default:
			return nil, fmt.Errorf("log %d: per must be calls, failures or successes, not %q", i+1, l.Per)
		}
		if l.Surge > 0 && roles[l.Role] == RoleNone && l.Per != "failures" {
			return nil, fmt.Errorf("log %d: surge needs a role, which says what kind of incident brings the line on", i+1)
		}
		if _, ok := severities[strings.ToLower(l.Severity)]; !ok && l.Severity != "" {
			return nil, fmt.Errorf("log %d: unknown severity %q", i+1, l.Severity)
		}
		if _, ok := roles[l.Role]; !ok && l.Role != "" {
			return nil, fmt.Errorf("log %d: unknown role %q", i+1, l.Role)
		}
		if l.Entity != "" && !o.knownEntity(l.Entity) {
			return nil, fmt.Errorf("log %d: entity %q is not defined", i+1, l.Entity)
		}
		switch l.Resource {
		case "", "instance":
		case "entity":
			if l.Entity == "" || l.Entity == "instance" {
				return nil, fmt.Errorf("log %d: resource: entity needs the entity whose log the line is in", i+1)
			}
		default:
			return nil, fmt.Errorf("log %d: resource must be instance or entity, not %q", i+1, l.Resource)
		}
		if _, err := checkFromTopology(l.FromTopology); err != nil {
			return nil, fmt.Errorf("log %d: %w", i+1, err)
		}
		if err := checkKeep(l.Keep); err != nil {
			return nil, fmt.Errorf("log %d: %w", i+1, err)
		}
		if err := checkWhere(l.FromTopology, l.Where, "where"); err != nil {
			return nil, fmt.Errorf("log %d: %w", i+1, err)
		}
		if err := checkWhen(l.When); err != nil {
			return nil, fmt.Errorf("log %d: %w", i+1, err)
		}
		if err := checkRowCases(l.FromTopology, l.Cases); err != nil {
			return nil, fmt.Errorf("log %d: %w", i+1, err)
		}
		for n, row := range l.Rows {
			if len(l.FromTopology) == 0 {
				// Rows of the line's own: they name the same things.
				if len(row) == 0 || len(row) != len(l.Rows[0]) {
					return nil, fmt.Errorf("log %d: row %d does not name the same values as row 1", i+1, n+1)
				}
				for name := range row {
					if _, ok := l.Rows[0][name]; !ok {
						return nil, fmt.Errorf("log %d: row %d does not name the same values as row 1", i+1, n+1)
					}
				}
				continue
			}
			for name := range l.FromTopology {
				if _, ok := row[name]; !ok {
					return nil, fmt.Errorf("log %d: row %d does not give %q a value", i+1, n+1, name)
				}
			}
			for name := range row {
				if _, ok := l.FromTopology[name]; !ok && !caseGives(l.Cases, name) {
					return nil, fmt.Errorf("log %d: row %d names %q, which from_topology does not", i+1, n+1, name)
				}
			}
		}
	}
	for name, e := range o.Events {
		if e == nil {
			return nil, fmt.Errorf("event %q is empty", name)
		}
		if e.Rate != nil && *e.Rate < 0 {
			return nil, fmt.Errorf("event %q: rate cannot be negative", name)
		}
		if e.Surge < 0 {
			return nil, fmt.Errorf("event %q: surge cannot be negative", name)
		}
		if _, ok := severities[strings.ToLower(e.Severity)]; !ok && e.Severity != "" {
			return nil, fmt.Errorf("event %q: unknown severity %q", name, e.Severity)
		}
		if _, ok := roles[e.Role]; !ok && e.Role != "" {
			return nil, fmt.Errorf("event %q: unknown role %q", name, e.Role)
		}
		if err := checkKeep(e.Keep); err != nil {
			return nil, fmt.Errorf("event %q: %w", name, err)
		}
		if e.Per != "" && e.Per != "calls" && e.Per != "row" {
			return nil, fmt.Errorf("event %q: per must be calls or row, not %q", name, e.Per)
		}
		if e.Per == "row" && len(e.FromTopology) == 0 && len(e.Rows) == 0 {
			return nil, fmt.Errorf("event %q: per: row needs rows or from_topology: the rate is each row's", name)
		}
		if _, _, err := timer(e.Every, e.At); err != nil {
			return nil, fmt.Errorf("event %q: %w", name, err)
		}
		if e.Every != "" && (e.Rate != nil || e.Surge != 0 || e.Per == "calls" || e.Role != "" || (e.Load != nil && *e.Load != 0)) {
			return nil, fmt.Errorf("event %q: an event with every is on a timer: it has no rate, load, role or surge, and no per but row", name)
		}
		if _, err := checkFromTopology(e.FromTopology); err != nil {
			return nil, fmt.Errorf("event %q: %w", name, err)
		}
		if err := checkWhere(e.FromTopology, e.Where, "where"); err != nil {
			return nil, fmt.Errorf("event %q: %w", name, err)
		}
		if err := checkWhen(e.When); err != nil {
			return nil, fmt.Errorf("event %q: %w", name, err)
		}
		if err := checkRowCases(e.FromTopology, e.Cases); err != nil {
			return nil, fmt.Errorf("event %q: %w", name, err)
		}
	}
	return &o, nil
}

// timer reads a rule's every and at: the period in whole seconds, and how
// far into it the moment is, in nanoseconds (-1 when at is left out). A rule
// without every has no timer, and so no at.
func timer(every, at string) (period int64, phase int64, err error) {
	if every == "" {
		if at != "" {
			return 0, 0, fmt.Errorf("at needs every: it is how far into each period the record comes")
		}
		return 0, -1, nil
	}
	d, err := world.ParseDuration(every)
	if err != nil || d < time.Second || d%time.Second != 0 {
		return 0, 0, fmt.Errorf("every must be a whole number of seconds, a second at least (\"30s\", \"5m\", \"24h\"), not %q", every)
	}
	if at == "" {
		return int64(d / time.Second), -1, nil
	}
	a, err := world.ParseDuration(at)
	if err != nil || a < 0 || a >= d {
		return 0, 0, fmt.Errorf("at must be a time from 0 up to the period of %s, not %q", every, at)
	}
	return int64(d / time.Second), int64(a), nil
}

// eventRules lists the keys of the rules the overlay has for an event: its
// name and every "name#label", in order.
func (o *Overlay) eventRules(name string) []string {
	var keys []string
	for key := range o.Events {
		if base, _, _ := strings.Cut(key, "#"); base == name {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// checkWhere checks what a where, or a case's when, asks of the statements
// or requests a from_topology mapping reads. key is the word the overlay
// used. A where may stand without a mapping (a case's when may not): the
// line or event is then one that only happens where the services do
// something that fits, and what it asks about must all be of a statement
// or all of a request.
func checkWhere(mapping map[string]string, where map[string]Match, key string) error {
	if len(where) == 0 {
		return nil
	}
	if len(mapping) == 0 && key != "where" {
		return fmt.Errorf("%s picks among what from_topology reads, and there is no from_topology", key)
	}
	requests, _ := checkFromTopology(mapping)
	reads := "statements"
	if requests {
		reads = "requests"
	}
	names := make([]string, 0, len(where))
	for name := range where {
		names = append(names, name)
	}
	sort.Strings(names)
	first := ""
	for _, name := range names {
		m := where[name]
		req, ok := topologyFields[name]
		switch {
		case !ok:
			return fmt.Errorf("%s names %q, which is not something the topology knows about a statement or a request", key, name)
		case len(mapping) == 0 && first == "":
			first, requests = name, req
		case len(mapping) == 0 && req != requests:
			return fmt.Errorf("%s names %q and %q: one is of a statement, the other of a request", key, first, name)
		case len(mapping) > 0 && req != requests:
			return fmt.Errorf("%s names %q, but from_topology reads %s", key, name, reads)
		}
		if len(m) == 0 || hasAbsent(m) {
			return fmt.Errorf("%s gives %s no value", key, name)
		}
	}
	return nil
}

// whereReads reports whether a where without a mapping asks about requests
// rather than statements.
func whereReads(where map[string]Match) (requests bool) {
	for name := range where {
		return topologyFields[name]
	}
	return false
}

// fits reports whether what the topology knows about a statement or a
// request has, for every name, one of the values asked for.
func fits(where map[string]Match, fields map[string]string) bool {
	for name, want := range where {
		if !want.accepts(fields[name]) {
			return false
		}
	}
	return true
}

// checkRowCases checks the cases of a log line or an event against its
// from_topology mapping.
func checkRowCases(mapping map[string]string, cases []*RowCase) error {
	if len(cases) == 0 {
		return nil
	}
	if len(mapping) == 0 {
		return fmt.Errorf("cases are for the rows from_topology makes, and there is no from_topology")
	}
	for n, c := range cases {
		if c == nil || len(c.Values) == 0 {
			return fmt.Errorf("case %d needs values: the names it gives and what they hold", n+1)
		}
		if err := checkWhere(mapping, c.When, "when"); err != nil {
			return fmt.Errorf("case %d: %w", n+1, err)
		}
		for name := range c.Values {
			if _, ok := mapping[name]; ok {
				return fmt.Errorf("case %d gives %q, which from_topology already maps", n+1, name)
			}
		}
	}
	return nil
}

// caseGives reports whether some case gives a name a value.
func caseGives(cases []*RowCase, name string) bool {
	for _, c := range cases {
		if c == nil {
			continue
		}
		if _, ok := c.Values[name]; ok {
			return true
		}
	}
	return false
}

// checkWhen checks the when of a log line or an event, which says who
// writes it: every name needs a value, and none can be a null.
func checkWhen(when map[string]Match) error {
	for name, m := range when {
		if len(m) == 0 {
			return fmt.Errorf("when gives %s no value", name)
		}
		if hasAbsent(m) {
			return fmt.Errorf("when gives %s a null: it goes by the values the instances and entities have", name)
		}
	}
	return nil
}

// checkCase checks what only a case has to satisfy: it says which series it
// is for, and it leaves alone what is decided for the metric as a whole.
func checkCase(c *MetricRule) error {
	if len(c.When) == 0 {
		return fmt.Errorf("needs a when, which says which series it is for")
	}
	for name, m := range c.When {
		if len(m) == 0 {
			return fmt.Errorf("when gives %s no value", name)
		}
		if hasAbsent(m) {
			return fmt.Errorf("when gives %s a null: a case goes by the values series have", name)
		}
	}
	whole := ""
	switch {
	case c.Entity != "":
		whole = "entity"
	case c.Attrs != nil:
		whole = "attrs"
	case c.Rows != nil:
		whole = "rows"
	case c.Weights != nil:
		whole = "weights"
	case c.Twin != "":
		whole = "twin"
	case c.AddsUp != "":
		whole = "adds_up"
	case c.NotMonotonic:
		whole = "not_monotonic"
	case c.By != "":
		whole = "by"
	case c.Bounds != nil:
		whole = "bounds"
	case c.Cases != nil:
		whole = "cases"
	}
	if whole != "" {
		return fmt.Errorf("%s is decided for the metric as a whole and cannot differ in a case", whole)
	}
	return nil
}

func (o *Overlay) knownEntity(name string) bool {
	if name == "instance" {
		return true
	}
	_, ok := o.Entities[name]
	return ok
}

// rule returns the rule that applies to a metric: Defaults overlaid by the
// longest matching entry of Metrics.
func (o *Overlay) rule(name string) *MetricRule {
	if o == nil {
		return nil
	}
	return mergeRules(o.Defaults, o.own(name))
}

// own returns the entry of Metrics that applies to a metric, without the
// defaults: its exact name, else the longest matching prefix.
func (o *Overlay) own(name string) *MetricRule {
	if o == nil {
		return nil
	}
	if r, ok := o.Metrics[name]; ok {
		return r
	}
	var best *MetricRule
	bestLen := -1
	for k, r := range o.Metrics {
		if strings.HasSuffix(k, "*") && strings.HasPrefix(name, k[:len(k)-1]) && len(k) > bestLen {
			best, bestLen = r, len(k)
		}
	}
	return best
}

// mergeRules overlays b on a, field by field.
func mergeRules(a, b *MetricRule) *MetricRule {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := *a
	if b.Model != "" {
		out.Model = b.Model
	}
	// Base and value are two names for one number: the later one is it.
	if b.Base != nil {
		out.Base, out.Value = b.Base, nil
	}
	if b.Value != nil {
		out.Value = b.Value
		if b.Base == nil {
			out.Base = nil
		}
	}
	if b.Spread != nil {
		out.Spread = b.Spread
	}
	if b.Load != nil {
		out.Load = b.Load
	}
	if b.Noise != nil {
		out.Noise = b.Noise
	}
	if b.Min != nil {
		out.Min = b.Min
	}
	if b.Max != nil {
		out.Max = b.Max
	}
	if b.Role != "" {
		out.Role = b.Role
	}
	if b.Surge != nil {
		out.Surge = b.Surge
	}
	if b.Jitter != nil {
		out.Jitter = b.Jitter
	}
	if b.Plus != nil {
		out.Plus = b.Plus
	}
	if b.Each != nil {
		out.Each = b.Each
	}
	if b.Entity != "" {
		out.Entity = b.Entity
	}
	if b.Attrs != nil {
		out.Attrs = b.Attrs
	}
	if b.Weights != nil {
		out.Weights = b.Weights
	}
	if b.Per != "" {
		out.Per = b.Per
	}
	if b.Growth != nil {
		out.Growth = b.Growth
	}
	if b.Twin != "" {
		out.Twin = b.Twin
	}
	if b.AddsUp != "" {
		out.AddsUp = b.AddsUp
	}
	if b.NotMonotonic {
		out.NotMonotonic = true
	}
	if b.Rows != nil {
		out.Rows = b.Rows
	}
	if b.By != "" {
		out.By = b.By
	}
	if b.Shares != nil {
		out.Shares = b.Shares
	}
	if b.Slack != "" {
		out.Slack = b.Slack
	}
	if b.Total != nil {
		out.Total = b.Total
	}
	if b.Current != "" {
		out.Current = b.Current
	}
	if b.Median != nil {
		out.Median = b.Median
	}
	if b.Sigma != nil {
		out.Sigma = b.Sigma
	}
	if b.Bounds != nil {
		out.Bounds = b.Bounds
	}
	if b.Period != nil {
		out.Period = b.Period
	}
	if b.Cases != nil {
		out.Cases = b.Cases
	}
	out.When = nil
	return &out
}

// withCase is a rule as one of its cases changes it.
func withCase(r, c *MetricRule) *MetricRule {
	out := mergeRules(r, c)
	if out == c {
		// mergeRules hands back the case itself when there is no rule.
		cp := *c
		out = &cp
	}
	out.Cases, out.When = nil, nil
	return out
}

var modelKinds = map[string]ModelKind{
	"constant": Constant, "level": Level, "ratio": Ratio, "rate": Rate, "uptime": Uptime,
	"timestamp": Timestamp, "state": State, "share": Share, "share_rate": ShareRate,
	"distribution": Distribution, "age": Age,
}

var roles = map[string]Role{
	"none": RoleNone, "errors": RoleErrors, "latency": RoleLatency, "saturation": RoleSaturation,
}

// severities maps a level name to its OTLP severity number.
var severities = map[string]uint8{
	"trace": 1, "debug": 5, "info": 9, "warn": 13, "warning": 13, "error": 17, "fatal": 21,
}

// pool returns the built-in values of an attribute, or nil: an exact entry in
// pools.yaml, else the longest "*.suffix" entry the name ends with.
func pool(name string) []string {
	if v, ok := pools[name]; ok {
		return v.List
	}
	for _, k := range poolSuffix {
		if strings.HasSuffix(name, k[1:]) {
			return pools[k].List
		}
	}
	return nil
}

// keepName is what a kept value can be called.
var keepName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkKeep checks a rule's keep section: names, each with one placeholder.
func checkKeep(keep map[string]string) error {
	for name, v := range keep {
		if !keepName.MatchString(name) {
			return fmt.Errorf("keep: %q is not a name (letters, digits and _)", name)
		}
		if len(v) < 3 || v[0] != '{' || v[len(v)-1] != '}' || strings.Contains(v[1:len(v)-1], "}") {
			return fmt.Errorf("keep: %s needs one placeholder, as in {int:25:90}; it has %q", name, v)
		}
	}
	return nil
}

// keeps turns a keep section into templates that keep each value under its
// name, in the order of the names.
func keeps(keep map[string]string) []string {
	names := make([]string, 0, len(keep))
	for name := range keep {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for i, name := range names {
		v := keep[name]
		out[i] = "{" + name + "=" + v[1:]
	}
	return out
}
