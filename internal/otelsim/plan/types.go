// Package plan turns a spec, the catalog and the simulated world into the
// concrete list of time series a run will emit, each with the model that
// produces its values.
//
// Planning is where every decision about realism is made:
//
//   - which entity reports a metric (a pod, a node, a database table), and so
//     which resource attributes it carries;
//   - which attribute combinations exist;
//   - how the value behaves: what it is at rest, how it follows load, how it
//     reacts to an incident.
//
// Three layers answer those questions, most specific first: the topology
// (for the application conventions, whose series follow the simulated
// services), a hand-written overlay for the unit if there is one, and
// heuristics that read the metric's instrument, unit and name. The heuristics
// mean a metric added by a spec sync is emitted sensibly with no further work;
// an overlay is how a unit that matters is made convincing.
package plan

import (
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/world"
)

// Kind is the OTLP data point kind of a metric.
type Kind uint8

// Metric kinds.
const (
	Gauge Kind = iota
	Sum
	Histogram
)

func (k Kind) String() string {
	return [...]string{"gauge", "sum", "histogram"}[k]
}

// Metric is the definition shared by every series of one metric.
type Metric struct {
	Unit        string // otelsim unit id, e.g. "kafka"
	Name        string
	Description string
	UnitStr     string // the metric's unit of measure
	Kind        Kind
	Monotonic   bool // sums only
	Int         bool // integer-valued
}

// Emitter is who reports a series: one resource and one instrumentation scope.
type Emitter struct {
	Resource     kv.Set // sorted by key
	Service      string // service.name, or "" when the resource has none
	ScopeName    string
	ScopeVersion string
}

// ModelKind is how a series' value evolves.
type ModelKind uint8

// Model kinds.
const (
	// Constant never changes: a limit, a capacity, an inventory count.
	Constant ModelKind = iota
	// Level wanders around a base value, following load: connections, queue
	// depth, memory in use.
	Level
	// Ratio is a bounded utilisation: 0 to Max, following load.
	Ratio
	// Rate is a monotonic counter: the running total of a rate that follows
	// load.
	Rate
	// Uptime is the time since the entity started.
	Uptime
	// Timestamp is a point in time: when the entity started, or when
	// something last happened.
	Timestamp
	// State is a one-hot indicator: 1 on the series whose state is current,
	// 0 on its siblings.
	State
	// Share is one part of a fixed total split between sibling series (memory
	// by state, filesystem used and free).
	Share
	// ShareRate is one part of a fixed rate split between sibling counters
	// (CPU time by state).
	ShareRate
	// Distribution is an explicit-bucket histogram of observations arriving at
	// a rate that follows load.
	Distribution
	// Age is the time since something last happened, for something that
	// happens every Period seconds: it climbs steadily and falls back to
	// zero. The age of the latest backup, the time since the last save.
	Age
)

func (k ModelKind) String() string {
	return [...]string{"constant", "level", "ratio", "rate", "uptime", "timestamp", "state", "share", "share_rate", "distribution", "age"}[k]
}

// Role says which effect of an incident a series responds to.
type Role uint8

// Roles.
const (
	RoleNone Role = iota
	// RoleErrors rises with the incident's error ratio.
	RoleErrors
	// RoleLatency scales with the incident's latency multiplier.
	RoleLatency
	// RoleSaturation is pushed towards its limit by saturation.
	RoleSaturation
	// RoleSuccesses falls by the incident's error ratio: what counts the
	// requests that do not fail. Overlays reach it with per: successes.
	RoleSuccesses
)

func (r Role) String() string {
	return [...]string{"none", "errors", "latency", "saturation", "successes"}[r]
}

// Model is the resolved value model of one series.
type Model struct {
	Kind ModelKind
	// Base is the value at rest: the level, the ratio, the rate per second,
	// the constant, or (for a distribution) the observations per second.
	Base float64
	// Load is how closely the value follows activity: 0 ignores it, 1 is
	// proportional.
	Load float64
	// Noise is the relative size of random variation.
	Noise float64
	// Min and Max clamp the value. Max of zero means no upper bound.
	Min, Max float64
	// Scale converts seconds to the metric's unit, for time-valued models.
	Scale float64
	Role  Role
	// ErrBase is the error ratio already included in Base, for RoleErrors:
	// the value grows by its own size for every ErrBase an incident adds.
	ErrBase float64
	// Surge is what an incident adds at full strength, on top of what Role
	// multiplies: an amount for a Level or a Ratio, a rate per second for a
	// Rate, and observations per second for a Distribution. It is how
	// something that does not happen at rest (rejected connections,
	// evictions) appears in an incident, since a multiple of nothing is
	// nothing. A negative Surge, for a Level or a Ratio, is what an incident
	// takes away (free memory, a cache's hit ratio): Role then multiplies
	// nothing, and only says which kind of incident it is.
	Surge float64
	// Falls says the rule's surge was negative, whatever weights have made
	// of the number: an incident takes from the series and multiplies
	// nothing.
	Falls bool
	// Counts marks a Rate that counts what a Distribution observes (its
	// twin): a slow or saturated incident lengthens the observations and
	// does not add to them, so it leaves the counter's rate alone as well.
	Counts bool
	// EachRole marks a Rate with an Each whose twin counts events that a
	// slow or saturated incident does not add to: the Role then multiplies
	// what each event adds and not how many there are, so that the amount
	// still moves only when the count does.
	EachRole bool
	// SurgeLoad is how closely the Surge of a Rate, a Distribution or a
	// Level follows activity, as Load is for Base: it is Load for a surge
	// that is so much for each call (an incident fails a share of the calls
	// there are), and zero for one that is an amount of its own.
	SurgeLoad float64
	// Plus is a part of a Level, a Rate or a Distribution's rate that does
	// not follow the load: it is added to Base after Load has scaled it.
	Plus float64
	// Each, for a Rate, is how much the counter grows for every event it
	// counts: Base is then events a second, and the counter is an amount
	// that comes with them (bytes with requests, pause time with
	// collections). Zero is a counter of the events themselves. Sigma is
	// then how much one event's amount differs from the next, as a
	// proportion of Each; zero is exactly Each every time.
	Each float64
	// Jitter makes a Level wander by about this much either side of its
	// value, whatever the value is: an amount, where Noise is a proportion.
	// With a negative Min the level can change sign (a clock's offset).
	Jitter float64

	// Distribution: the observed value is log-normal around Median.
	Median float64
	Sigma  float64
	Bounds []float64
	// ErrSide marks a series that counts only failed observations: its rate
	// is the failure ratio of Terms times Base. A series with Terms and
	// without ErrSide counts the successes.
	ErrSide bool

	// Timestamp: zero Period reports the start time; otherwise the time of
	// the most recent multiple of Period. Age: the time since that multiple.
	Period float64

	// Growth makes a Level or a Constant grow by this fraction a day, counted
	// from GrowthFrom (Unix seconds).
	Growth     float64
	GrowthFrom int64

	// State: whether this series is the current state.
	On bool
}

// Series is one time series.
type Series struct {
	Metric  *Metric
	Emitter *Emitter
	Attrs   kv.Set
	// Actor is whose load and incidents drive the value.
	Actor *world.Actor
	Model Model
	// Start is when the reporting entity started (Unix seconds): the start
	// time of cumulative points and the origin of uptime.
	Start int64
	// Group links sibling series of a Share or ShareRate model. Index is this
	// series' position in it.
	Group *ShareGroup
	Index int
	// Terms, when set, give the duration and failure ratio the series follows
	// (application metrics derived from the topology). They split the rate of
	// a Rate or Distribution into successes and failures (see Model.ErrSide),
	// give a Distribution with no Median of its own its typical value, and
	// give a Level its duration for Little's law.
	Terms []world.Term
	// TermsRate, with Terms, makes a Level follow Little's law: the level is
	// the arrival rate times the duration.
	TermsRate float64
	// Seed makes the series' random stream.
	Seed uint64
	// Case names the cases of the metric's overlay rule that apply to the
	// series, counted from 1 and joined with +, or is empty.
	Case string
	// Of, for a Rate, is the gauge whose reading the counter adds up: every
	// second it grows by what the gauge reads, times Each when that is
	// given (CPU time beside a utilisation, energy beside power). The two
	// share a seed, so the counter draws what the gauge draws.
	Of *Series
	// NotMonotonic marks a series of a sum that is declared to only go up
	// and reports a reading all the same, as its receiver does: it is
	// written with the declaration, and its value goes down as well.
	NotMonotonic bool

	// twin is the metric the series follows, when its rule names one, and
	// ownLoad and ownNoise whether the rule says itself how the series
	// follows the load and how much it wanders: a twin takes from the
	// series it follows what its rule leaves unsaid. perCall says a surge
	// is so much for each call.
	twin              string
	ownLoad, ownNoise bool
	perCall           bool
	// addsUp is the gauge the rule asks the series to add up. It has the
	// series' seed, as a twin of what the series follows or as that metric
	// itself.
	addsUp string
}

// ShareGroup is a fixed total split between sibling series.
type ShareGroup struct {
	// Total is the amount (Share) or the rate per second (ShareRate) split.
	Total float64
	// Shares are the parts at rest; they sum to at most 1. The slack member
	// takes whatever the others leave.
	Shares []float64
	// Busy marks the members that grow with load.
	Busy  []bool
	Slack int // index of the slack member, or -1
	Load  float64
	Noise float64
	// Steady keeps saturation from moving the parts (role: none). Otherwise
	// a group with a slack member fills up as a saturated ratio does.
	Steady bool
}

// Stream groups the series one entity reports for one unit, in the order they
// are written. Series of one stream share an actor, so its state is sampled
// once per step.
type Stream struct {
	Unit     string
	Actor    *world.Actor
	Interval int64 // seconds between reports
	// Seed places the stream's reports within the interval.
	Seed   uint64
	Series []*Series
}

// LogSource is a stream of log records or events one emitter writes.
type LogSource struct {
	Unit string
	// Label says which kind of record the source writes: the event's name,
	// or "log 3" for the third log line of the unit's overlay.
	Label   string
	Emitter *Emitter
	Actor   *world.Actor
	// Rate is records per second at normal load.
	Rate float64
	// Load is how closely the rate follows activity.
	Load float64
	// Role makes the rate respond to incidents: RoleErrors scales it with the
	// actor's error ratio, RoleSaturation with its saturation, and
	// RoleSuccesses takes away the share an incident fails.
	Role Role
	// ErrBase is the error ratio Rate already stands for, for RoleErrors:
	// the rate grows by its own size for every ErrBase an incident adds.
	// Zero is 0.02.
	ErrBase float64
	// Surge is the records per second an incident adds at full strength, on
	// top of what Role multiplies: a line that is only written when
	// something is wrong has a Rate of zero and a Surge.
	Surge float64
	// SurgeLoad is how closely Surge follows activity, as Load is for
	// Rate: Load for a surge that is so much for each call, and zero for
	// one that is a rate of its own.
	SurgeLoad float64
	// Every, when set, puts the source on a timer: its records come once
	// each so many seconds, Phase nanoseconds into the period (periods
	// count from the Unix epoch, so a day's begins at midnight UTC), and
	// not at random moments at Rate, which then only says how many that
	// makes. EachRow writes a record for every row of the first of RowSets
	// each time, in order, in place of one row picked at random.
	Every   int64
	Phase   int64
	EachRow bool
	// SeverityText and SeverityNumber are the OTLP severity.
	SeverityText   string
	SeverityNumber uint8
	// EventName is set for events.
	EventName string
	// Body holds the alternatives for the record body; one is picked per
	// record. Empty means no body. Bodies and attribute values are templates;
	// see the engine's template syntax.
	Body []string
	// RowSets are groups of consistent attribute combinations (a query with
	// its id and its plan; a lock with its mode). Each record takes one row
	// from every set.
	RowSets [][]kv.Set
	// BodyRows says that Body and the first of RowSets are parallel: a record
	// that uses Body[i] takes row i, so that a line and its attributes
	// describe the same statement or request.
	BodyRows bool
	// Attrs are attributes filled independently of each other.
	Attrs []LogAttr
	// Keep are templates that keep a value under a name ({name=...}) and
	// are not written: values the record uses and does not show.
	Keep []string
	Seed uint64
}

// LogAttr is one attribute of a log record: its key and the alternatives for
// its value.
type LogAttr struct {
	Key    string
	Values []string
}

// UnitSummary counts what was planned for one unit.
type UnitSummary struct {
	Unit      string
	Category  string
	Overlay   bool // whether a hand-written overlay shaped the unit
	Instances int
	Metrics   int // metrics that produced at least one series
	Enabled   int // metrics enabled in the spec
	Series    int
	Events    int
	// Silent lists enabled metrics that produced no series, with the reason.
	Silent []string
}

// Plan is everything a run emits, resolved.
type Plan struct {
	World   *world.World
	Streams []*Stream
	// Logs are the log and event sources of infrastructure units. Logs and
	// events of the simulated services come from the trace generator.
	Logs []*LogSource
	// AppEvents are the names of the application events the trace generator
	// may emit (the ones enabled in the spec).
	AppEvents map[string]bool
	// PrunedCalls names the kinds of call ("db", "messaging", "gen_ai", "rpc")
	// whose unit is disabled, so the trace generator leaves them out.
	PrunedCalls map[string]bool
	Units       []*UnitSummary
	Series      int
	// Warnings are things worth telling the user that do not stop the run.
	Warnings []string
}
