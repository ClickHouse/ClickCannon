package plan

import (
	"math"
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/catalog"
)

// This file is the fallback that makes every metric in the catalog emit
// something sensible with no hand-written knowledge: it reads the metric's
// instrument, unit of measure and name, and picks a value model and a
// magnitude. It is deliberately rule-based and readable; when a unit deserves
// better than a guess, write an overlay for it.

// unitInfo is what a unit of measure tells us.
type unitInfo struct {
	raw     string
	ann     string  // the annotation, singular: "{connections}" -> "connection"
	time    float64 // above zero: multiply seconds by this to get the unit
	bytes   float64 // above zero: multiply bytes by this to get the unit
	perSec  bool    // a rate unit such as By/s or {packets}/s
	percent bool    // 0 to 100
	one     bool    // dimensionless: "1" or empty
}

var timeUnits = map[string]float64{
	"s": 1, "sec": 1, "second": 1, "ms": 1e3, "millisecond": 1e3, "us": 1e6, "microsecond": 1e6,
	"ns": 1e9, "nanosecond": 1e9, "min": 1.0 / 60, "h": 1.0 / 3600, "d": 1.0 / 86400,
}

var byteUnits = map[string]float64{
	"by": 1, "byte": 1, "kiby": 1.0 / (1 << 10), "miby": 1.0 / (1 << 20), "giby": 1.0 / (1 << 30),
	"kby": 1e-3, "mby": 1e-6, "gby": 1e-9, "kib": 1.0 / (1 << 10), "mib": 1.0 / (1 << 20), "gib": 1.0 / (1 << 30),
	"bit": 8, "kibit": 8.0 / (1 << 10), "mibit": 8.0 / (1 << 20),
}

func parseUnit(raw string) unitInfo {
	u := unitInfo{raw: raw}
	s := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(s, "/s") {
		u.perSec = true
		s = strings.ReplaceAll(s, "/s", "")
	}
	s = strings.TrimSpace(strings.NewReplacer("{", "", "}", "").Replace(s))
	switch {
	case s == "" || s == "1":
		u.one = true
	case s == "%":
		u.percent = true
	default:
		w := singular(s)
		if f, ok := timeUnits[w]; ok {
			u.time = f
		} else if f, ok := byteUnits[w]; ok {
			u.bytes = f
		} else {
			u.ann = strings.ReplaceAll(w, " ", "_")
		}
	}
	return u
}

func singular(s string) string {
	switch {
	case strings.HasSuffix(s, "ies") && len(s) > 4:
		return s[:len(s)-3] + "y"
	case strings.HasSuffix(s, "sses") || strings.HasSuffix(s, "xes") || strings.HasSuffix(s, "ches"):
		return s[:len(s)-2]
	case strings.HasSuffix(s, "ss") || strings.HasSuffix(s, "us") || strings.HasSuffix(s, "is") || len(s) < 3:
		return s
	case strings.HasSuffix(s, "s"):
		return s[:len(s)-1]
	}
	return s
}

// nameInfo is what a metric name tells us.
type nameInfo struct {
	name  string
	last  string          // the last dotted segment
	toks  map[string]bool // every word, split on "." and "_", singular
	words []string        // the same words, singular, in name order
}

func parseName(name string) nameInfo {
	n := nameInfo{name: name, toks: map[string]bool{}}
	n.last = name[strings.LastIndex(name, ".")+1:]
	for _, t := range strings.FieldsFunc(name, func(r rune) bool { return r == '.' || r == '_' }) {
		n.toks[t] = true
		n.toks[singular(t)] = true
		n.words = append(n.words, singular(t))
	}
	return n
}

// lookup returns the table entry for the word nearest the end of the name
// that has one. Scanning the name, not the table, keeps the result
// independent of map order.
func (n nameInfo) lookup(table map[string]float64) (float64, bool) {
	for i := len(n.words) - 1; i >= 0; i-- {
		if v, ok := table[n.words[i]]; ok {
			return v, true
		}
	}
	return 0, false
}

func (n nameInfo) has(words ...string) bool {
	for _, w := range words {
		if n.toks[w] {
			return true
		}
	}
	return false
}

func (n nameInfo) lastIs(words ...string) bool {
	for _, w := range words {
		if n.last == w || strings.HasSuffix(n.last, "_"+w) {
			return true
		}
	}
	return false
}

// How fast things happen, per second at normal load, by what is counted.
var counterRate = map[string]float64{
	"request": 20, "operation": 20, "op": 20, "query": 15, "transaction": 8, "message": 30, "packet": 400,
	"row": 150, "document": 40, "command": 40, "call": 20, "connection": 0.4, "fault": 60, "attempt": 0.5,
	"execution": 1, "token": 250, "event": 2, "collection": 0.15, "gc": 0.15, "compaction": 0.01,
	"flush": 0.04, "checkpoint": 0.003, "scan": 4, "lookup": 40, "hit": 70, "read": 50, "write": 25,
	"fetch": 30, "commit": 8, "lock": 4, "sort": 1.5, "block": 150, "page": 80, "interrupt": 250,
	"switch": 1500, "process": 0.15, "thread": 0.08, "job": 0.05, "task": 0.8, "span": 80,
	"log_record": 40, "data_point": 300, "metric": 30, "count": 5, "invocation": 2, "run": 0.02,
	"session": 0.2, "login": 0.1, "record": 60, "item": 20, "key": 30, "entry": 20, "batch": 2,
	"file": 0.2, "object": 5, "search": 6, "index": 10, "merge": 0.02, "refresh": 0.5, "cycle": 0.2,
	"segment": 0.1, "frame": 200, "datagram": 100, "allocation": 500, "inode": 1, "get": 60, "set": 20,
	"sector": 2000, "seek": 30, "sync": 0.5, "fsync": 0.5, "poll": 5, "tick": 100, "bytes": 2e5,
}

// How many of a thing there are at normal load, by what is counted.
var levelBase = map[string]float64{
	"connection": 24, "thread": 32, "process": 140, "session": 14, "client": 18, "cpu": 0.4,
	"queue": 5, "message": 35, "lock": 3, "cursor": 4, "file_descriptor": 180, "fd": 180,
	"inode": 2.5e5, "object": 8000, "document": 2e5, "row": 1.5e5, "key": 5e4, "item": 1e4,
	"segment": 30, "task": 4, "job": 2, "worker": 4, "consumer": 3, "request": 5, "operation": 2,
	"op": 2, "slot": 4, "user": 8, "page": 2e4, "block": 2e5, "buffer": 800, "query": 2,
	"transaction": 2, "handle": 300, "goroutine": 120, "class": 9000, "resource": 6, "entry": 1500,
	"event": 3, "packet": 30, "count": 10, "search_artifact": 12, "socket": 60, "timer": 20,
	"subscription": 6, "channel": 12, "stream": 8, "file": 400, "record": 2e4, "credit": 40,
	"bytes": 6e7, "hugepage": 0, "fault": 0.5,
}

// Things that exist in small, stable numbers: their counts are constants.
var inventory = map[string]float64{
	"pod": 2, "node": 3, "replica": 3, "broker": 3, "partition": 6, "topic": 8, "container": 1,
	"database": 3, "table": 40, "index": 60, "shard": 5, "member": 3, "cluster": 1, "core": 8,
	"disk": 2, "device": 2, "namespace": 4, "datastore": 3, "vm": 12, "host": 3, "instance": 2,
	"volume": 1, "interface": 2, "cpus": 8, "persistentvolumeclaim": 1, "license": 1, "zone": 3,
}

var errWords = []string{
	"error", "fail", "failed", "failure", "timeout", "rejected", "reject", "dropped", "drop",
	"evicted", "eviction", "retry", "retries", "retransmit", "abort", "aborted", "denied",
	"deadlock", "conflict", "corrupt", "corrupted", "panic", "crash", "oom", "throttled",
	"lost", "invalid", "expired", "miss", "exception", "refused", "reset", "discard",
	"discarded", "unavailable", "degraded", "killed", "canceled", "cancelled", "rollback",
	"overflow", "underflow", "unhealthy", "faulted", "violation",
}

var satWords = []string{
	"queued", "pending", "backlog", "lag", "waiting", "blocked", "inflight", "utilization",
	"saturation", "pressure", "delayed", "unacked", "unacknowledged", "throttle", "active", "busy",
}

var limitWords = []string{
	"limit", "max", "maximum", "capacity", "allocatable", "hard", "soft", "quota", "desired",
	"total", "configured", "min", "minimum", "request", "threshold", "reserved",
}

// stateShare is the share of a total that a well-known state takes at rest,
// and whether it grows with load. States not listed split what is left.
var stateShare = map[string]struct {
	share float64
	busy  bool
}{
	// CPU
	"user": {0.14, true}, "system": {0.06, true}, "kernel": {0.06, true}, "nice": {0.004, true},
	"iowait": {0.015, true}, "wait": {0.015, true}, "irq": {0.003, true}, "interrupt": {0.003, true},
	"softirq": {0.008, true}, "steal": {0.003, true}, "guest": {0, false}, "guest_nice": {0, false},
	// Memory
	"used": {0.46, true}, "cached": {0.26, false}, "buffered": {0.04, false}, "buffers": {0.04, false},
	"slab_reclaimable": {0.03, false}, "slab_unreclaimable": {0.015, false}, "shared": {0.01, false},
	"inactive": {0.1, false}, "page_tables": {0.004, false}, "kernel_stack": {0.002, false},
	"wired": {0.08, false}, "compressed": {0.02, false}, "sreclaimable": {0.03, false},
	// Storage
	"reserved": {0.05, false},
	// Generic activity
	"running": {0.3, true}, "sleeping": {0.6, false}, "stopped": {0.002, false}, "zombie": {0.001, false},
	"blocked": {0.01, true}, "runnable": {0.25, true}, "timed_waiting": {0.3, false}, "new": {0, false},
	"terminated": {0, false}, "in_use": {0.4, true},
}

// slackStates take whatever the others leave.
var slackStates = []string{"idle", "free", "available", "unused", "waiting"}

// noSlack is what a rule writes as its slack to say that no part takes the
// rest, when one of the parts has a name the heuristics would give the role
// to: the parts then keep the proportions the rule wrote.
const noSlack = "none"

// healthyStates are picked as the current state of a one-hot indicator.
var healthyStates = []string{
	"ok", "ready", "running", "active", "healthy", "up", "online", "normal", "true", "available",
	"bound", "connected", "enabled", "on", "open", "started", "succeeded", "synced", "primary",
	"present", "good", "green",
}

// guess is the heuristics' answer for one metric.
type guess struct {
	Model
	// Spread is how much sibling series differ in size.
	Spread float64
	// By is the attribute a Share, ShareRate or State model splits on.
	By string
	// Ceil, when positive, gives a Level a ceiling of that many times its
	// base. It is relative so that it follows the base wherever the base
	// comes from: a series' weight, the size of its node, or a number an
	// overlay wrote. A rule that gives max or names another model clears it.
	Ceil float64
	// name is the metric's name and timeUnit whether its unit is a time
	// unit; both decide the bucket boundaries of a duration histogram.
	// advised says that the boundaries are the ones the semantic conventions
	// advise for the metric, which hold whatever its typical value is.
	name     string
	timeUnit bool
	advised  bool
	// explicit says that an overlay gave the base as a number, which is then
	// taken as written (see planMetric); exactMedian the same of a
	// distribution's median.
	explicit    bool
	exactMedian bool
}

// attrView is what the heuristics need to know about a metric's attributes.
type attrView struct {
	name string
	enum []string
}

// guessModel picks a value model for a metric from its instrument, unit and
// name.
func guessModel(m *catalog.Metric, attrs []attrView) guess {
	u := parseUnit(m.Unit)
	n := parseName(m.Name)
	g := guess{Model: Model{Scale: 1}, name: m.Name}
	if u.time > 0 {
		g.Scale, g.timeUnit = u.time, true
	}
	errish := n.has(errWords...)
	satish := n.has(satWords...)
	limitish := n.lastIs(limitWords...)

	// The attribute that names states, if any.
	stateAttr := ""
	for _, a := range attrs {
		l := strings.ToLower(a.name)
		if len(a.enum) >= 2 && (l == "state" || strings.HasSuffix(l, ".state") || strings.HasSuffix(l, "_state") ||
			l == "status" || strings.HasSuffix(l, ".status") || strings.HasSuffix(l, "_status") ||
			l == "cpu.mode" || strings.HasSuffix(l, ".phase") || l == "condition" || strings.HasSuffix(l, ".condition")) {
			stateAttr = a.name
			break
		}
	}

	switch m.Instrument {
	case catalog.InstrumentHistogram:
		g.Kind, g.Base, g.Load, g.Spread, g.Sigma = Distribution, 8, 0.9, 0.6, 0.85
		switch {
		case u.time > 0:
			g.Role = RoleLatency
			g.Median = durationMedian(n) * u.time
			g.Bounds = timeBounds(m.Name, durationMedian(n), u.time)
		case u.bytes > 0:
			g.Median, g.Sigma, g.Bounds = 1800*u.bytes, 1.3, scaleBounds(sizeBounds, u.bytes)
		case u.ann == "token":
			g.Median, g.Sigma, g.Bounds = 600, 1.0, tokenBounds
		default:
			g.Median, g.Sigma, g.Bounds = 6, 1.0, defaultBounds
			if u.ann == "row" || u.ann == "record" {
				g.Median = 12
			}
		}
		if errish {
			g.Role, g.Base = RoleErrors, 0.1
		}
		if b, ok := advisedBounds(m.Name); ok {
			g.Bounds, g.advised = b, true
		}
		return g

	case catalog.InstrumentCounter:
		if n.has("uptime") {
			g.Kind = Uptime
			return g
		}
		g.Kind, g.Load, g.Noise, g.Spread = Rate, 0.9, 0.05, 0.7
		if stateAttr != "" && u.time > 0 {
			// Time split by state: CPU seconds by state and the like.
			g.Kind, g.By, g.Base, g.Load, g.Noise, g.Spread = ShareRate, stateAttr, u.time, 0.8, 0.08, 0
			return g
		}
		switch {
		case u.time > 0:
			g.Base = 0.12 * u.time
			switch {
			case n.has("cpu"):
				g.Base = 0.25 * u.time
			case n.has("wait", "blocked", "lock", "gc", "pause", "stall", "throttled"):
				g.Base, g.Role = 0.004*u.time, RoleLatency
			case n.has("io", "read", "write", "disk"):
				g.Base = 0.03 * u.time
			}
		case u.bytes > 0:
			g.Base = 6e4 * u.bytes
			switch {
			case n.has("network", "net", "transmit", "receive", "sent", "received", "io", "traffic"):
				g.Base = 2.5e5 * u.bytes
			case n.has("disk", "storage", "read", "write", "written", "flushed", "wal", "log"):
				g.Base = 4e5 * u.bytes
			case n.has("allocated", "alloc", "allocation"):
				g.Base = 2e6 * u.bytes
			}
		default:
			g.Base = 5
			if r, ok := counterRate[u.ann]; ok {
				g.Base = r
			} else if r, ok := n.lookup(counterRate); ok {
				g.Base = r
			}
			switch u.ann {
			case "error", "failure", "timeout", "exception", "retry", "eviction", "restart", "deadlock", "rollback", "miss", "drop":
				errish = true
			}
		}
		if n.has("restart", "restarts", "reboot") {
			g.Base, g.Load, g.Role = 0.000002, 0, RoleNone
			return g
		}
		if errish {
			g.Role, g.ErrBase, g.Load = RoleErrors, 0.02, 0.6
			g.Base *= 0.02
		}
		return g
	}

	// Gauges and up-down counters.
	g.Load, g.Noise, g.Spread = 0.6, 0.06, 0.5

	if n.has("uptime") {
		g.Kind = Uptime
		return g
	}
	if n.has("restart", "restarts") {
		g.Kind, g.Base, g.Spread, g.Load, g.Noise = Constant, 0.4, 1.5, 0, 0
		return g
	}

	// One-hot state indicators.
	stateLast := n.lastIs("status", "state", "health", "condition", "phase", "ready")
	stateUnit := u.one || strings.Contains(u.ann, "status") || strings.Contains(u.ann, "state") || u.ann == "condition"
	if stateAttr != "" && stateLast && stateUnit {
		g.Kind, g.By, g.Spread, g.Load, g.Noise = State, stateAttr, 0, 0, 0
		return g
	}
	if stateAttr == "" && stateLast && (u.one || strings.Contains(u.ann, "status")) {
		g.Kind, g.Base, g.Spread, g.Load, g.Noise = Constant, 1, 0, 0, 0
		if n.lastIs("phase") {
			g.Base = 2 // Running
		}
		return g
	}
	if u.one && n.lastIs("up", "healthy", "alive", "enabled", "connected", "leader", "available", "reachable") && !n.has("memory", "cpu", "disk") {
		g.Kind, g.Base, g.Spread, g.Load, g.Noise = Constant, 1, 0, 0, 0
		return g
	}

	// Totals split by state.
	ratioName := n.has("utilization", "ratio", "percent", "percentage", "fraction", "saturation") || n.lastIs("usage_ratio")
	if stateAttr != "" && (u.bytes > 0 || u.percent || (u.one && ratioName)) {
		g.Kind, g.By, g.Load, g.Noise, g.Spread = Share, stateAttr, 0.5, 0.04, 0.15
		switch {
		case u.percent:
			g.Base, g.Spread = 100, 0
		case u.bytes > 0:
			g.Base = byteLevel(n) * u.bytes
		default:
			g.Base, g.Spread = 1, 0
		}
		return g
	}

	switch {
	case u.percent, u.ann == "%":
		g.Kind, g.Base, g.Max, g.Load, g.Noise, g.Spread = Ratio, 35, 100, 0.7, 0.05, 0.3
		if n.has("hit", "success", "available", "free", "idle") {
			g.Base, g.Load = 92, 0
		}
	case u.one && ratioName, u.one && n.lastIs("usage") && n.has("cpu"):
		g.Kind, g.Base, g.Max, g.Load, g.Noise, g.Spread = Ratio, 0.35, 1, 0.7, 0.05, 0.3
		if n.has("hit", "success", "available", "free", "idle") {
			g.Base, g.Load = 0.92, 0
		}
		if n.has("limit", "request") && n.has("utilization") {
			g.Base = 0.45
		}
	case u.time > 0:
		switch {
		case n.has("timestamp", "created", "creation") || (n.has("start") && n.has("time")) || n.has("boot"):
			g.Kind = Timestamp
		case n.has("last", "latest", "recent"):
			// Something about the most recent occurrence. What, the name
			// does not say: every such metric in the catalog is either how
			// long ago it was or how long it took, and none is a point in
			// time. The description tells the two apart.
			if briefHas(m.Brief, "age", "since", "ago") {
				g.Kind, g.Period, g.Base = Age, 3600, 0
			} else {
				g.Kind, g.Base, g.Load, g.Noise = Level, durationMedian(n)*u.time, 0, 0.25
				if n.has("offset", "drift", "skew") {
					g.Base = 0.0004 * u.time
				}
			}
		case n.lastIs("period", "timeout", "interval", "ttl", "retention", "limit", "max", "expiry", "lifetime"):
			g.Kind, g.Base, g.Spread, g.Load, g.Noise = Constant, 300*u.time, 0, 0, 0
			switch {
			case n.has("retention"):
				g.Base = 604800 * u.time
			case n.has("timeout"):
				g.Base = 30 * u.time
			case n.has("interval"):
				g.Base = 60 * u.time
			}
		case n.has("age"):
			g.Kind, g.Base, g.Load, g.Noise = Level, 120*u.time, 0, 0.3
		default:
			g.Kind, g.Base, g.Role, g.Load, g.Noise = Level, 0.012*u.time, RoleLatency, 0.3, 0.2
			if n.has("lag", "delay", "offset", "drift", "skew") {
				g.Base = 0.4 * u.time
			}
			if n.has("cpu") {
				g.Base, g.Role, g.Load = 0.25*u.time, RoleNone, 0.8
			}
		}
	case u.bytes > 0:
		g.Kind, g.Base = Level, byteLevel(n)*u.bytes
		switch {
		case u.perSec:
			g.Base, g.Load, g.Noise = 3e5*u.bytes, 0.9, 0.1
		case limitish:
			g.Kind, g.Load, g.Noise = Constant, 0, 0
		case n.has("memory", "heap", "rss", "cache", "buffer", "working", "committed", "resident", "swap"):
			g.Load, g.Noise = 0.25, 0.02
		case n.has("disk", "filesystem", "storage", "volume", "store", "data", "size", "tablespace", "datastore"):
			g.Load, g.Noise = 0.02, 0.003
		}
		g.Base *= roleFactor(n)
	case u.perSec:
		g.Kind, g.Base, g.Load, g.Noise = Level, 20, 0.9, 0.1
		if r, ok := counterRate[u.ann]; ok {
			g.Base = r
		}
		if errish {
			g.Role, g.ErrBase, g.Base = RoleErrors, 0.02, g.Base*0.02
		}
	case u.ann == "cpu":
		// CPU cores: usage, limits and requests.
		g.Kind, g.Base, g.Load, g.Noise = Level, 0.35, 0.85, 0.08
		if limitish || n.has("logical", "physical") {
			g.Kind, g.Base, g.Load, g.Noise, g.Spread = Constant, 2, 0, 0, 0
			if n.has("request") {
				g.Base = 0.5
			}
		}
	default:
		g.Kind = Level
		base, known := levelBase[u.ann]
		if inv, ok := inventory[u.ann]; ok {
			// Counts of things that rarely change.
			g.Kind, g.Base, g.Load, g.Noise, g.Spread = Constant, inv, 0, 0, 0
			return g
		}
		if !known {
			base = 10
			if b, ok := n.lookup(levelBase); ok {
				base = b
			}
			switch u.raw {
			case "Hz":
				base = 2.4e9
			case "MHz":
				base = 2400
			case "Cel":
				base = 46
			case "W":
				base = 120
			case "V":
				base = 12
			case "A":
				base = 1.5
			case "rpm":
				base = 2400
			case "dBm":
				base = -62
			}
			switch u.raw {
			case "Hz", "MHz", "Cel", "W", "V", "A", "rpm", "dBm":
				g.Load, g.Noise, g.Spread = 0.2, 0.02, 0.1
			}
			switch u.raw {
			case "Cel", "dBm":
				// The two that are routinely below zero.
				g.Min = -200
			}
		}
		g.Base = base * roleFactor(n)
		if limitish {
			g.Kind, g.Load, g.Noise = Constant, 0, 0
			g.Base = base
		}
		if n.has("load") && n.has("average", "avg", "1m", "5m", "15m") {
			g.Base, g.Load, g.Noise = 1.4, 0.9, 0.08
		}
	}
	if g.Kind == Level || g.Kind == Ratio {
		switch {
		case errish && g.Role == RoleNone:
			g.Role, g.ErrBase = RoleErrors, 0.02
			if g.Kind == Level {
				g.Base *= 0.05
			}
		case satish && g.Role == RoleNone:
			g.Role = RoleSaturation
			// Things that are busy have a ceiling; things that queue do not.
			if g.Kind == Level && g.Max == 0 && n.has("active", "busy", "inflight", "utilization") &&
				!n.has("queued", "pending", "backlog", "lag", "waiting", "blocked", "delayed") {
				g.Ceil = busyCeil
			}
		}
	}
	return g
}

// briefHas reports whether a metric's description contains one of the words,
// as a whole word and in any case.
func briefHas(brief string, words ...string) bool {
	for _, f := range strings.FieldsFunc(strings.ToLower(brief), func(r rune) bool {
		return !(r >= 'a' && r <= 'z')
	}) {
		for _, w := range words {
			if f == w {
				return true
			}
		}
	}
	return false
}

// byteLevel is a plausible amount of bytes for a level metric.
func byteLevel(n nameInfo) float64 {
	switch {
	case n.has("disk", "filesystem", "storage", "volume", "datastore", "tablespace", "store"):
		return 6e10
	case n.has("memory", "heap", "rss", "cache", "working", "resident", "committed", "swap", "buffer"):
		return 6e8
	case n.has("size", "data", "index", "table", "database", "log", "wal", "segment"):
		return 3e9
	case n.has("network", "packet", "message", "request", "response"):
		return 4e4
	}
	return 6e7
}

// roleFactor scales a magnitude by the part a metric plays among its
// siblings, so that "used" stays below "limit" and so on. Sibling metrics get
// the same magnitude (it depends on the unit and the words they share) and
// the same per-entity weight, which leaves this factor as the only difference.
func roleFactor(n nameInfo) float64 {
	switch {
	case n.lastIs("limit", "max", "maximum", "capacity", "total", "allocatable", "hard", "quota", "size", "configured"):
		return 1
	case n.lastIs("committed", "reserved", "soft"):
		return 0.7
	case n.lastIs("peak", "high_water"):
		return 0.62
	case n.lastIs("available", "free", "unused", "idle"):
		return 0.5
	case n.lastIs("usage", "used", "current", "working_set", "rss", "active", "in_use", "allocated"):
		return 0.45
	case n.lastIs("request", "requests"):
		return 0.5
	case n.lastIs("avg", "average", "mean"):
		return 0.4
	case n.lastIs("min", "minimum", "low_water"):
		return 0.2
	}
	return 0.45
}

// durationMedian guesses the typical duration of what a metric times, in
// seconds.
func durationMedian(n nameInfo) float64 {
	switch {
	case n.has("gc", "pause"):
		return 0.006
	case n.has("create_time") || (n.has("connection") && n.has("create")):
		return 0.004
	case n.has("wait_time") || n.has("wait", "queue", "queued"):
		return 0.0015
	case n.has("use_time"):
		return 0.025
	case n.has("first"):
		return 0.35
	case n.has("per"):
		return 0.018
	case n.has("session", "connection"):
		return 45
	case n.has("pipeline", "run", "job", "build", "task", "workflow", "deployment"):
		return 90
	case n.has("invocation", "faas", "init"):
		return 0.12
	case n.has("lookup", "dns", "handshake"):
		return 0.008
	}
	return 0.03
}

// Bucket boundaries. secondBounds are the boundaries the semantic conventions
// advise for request durations in seconds; defaultBounds are the SDK
// defaults, which is what a metric in milliseconds gets.
var (
	secondBounds  = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}
	defaultBounds = []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000}
	longBounds    = []float64{1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200}
	genAIBounds   = []float64{0.01, 0.02, 0.04, 0.08, 0.16, 0.32, 0.64, 1.28, 2.56, 5.12, 10.24, 20.48, 40.96, 81.92}
	tokenBounds   = []float64{1, 4, 16, 64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864}
	sizeBounds    = []float64{64, 256, 1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216}
)

// busyCeil is the ceiling the heuristics give a level that counts busy
// things, as a multiple of its base: a pool three times its usual occupancy
// is full.
const busyCeil = 3

func scaleBounds(b []float64, f float64) []float64 {
	if f == 1 {
		return b
	}
	out := make([]float64, len(b))
	for i, v := range b {
		out[i] = roundSig(v * f)
	}
	return out
}

// roundSig rounds to twelve significant digits, which removes the error a
// multiplication by a power of ten leaves behind: a boundary of 0.005 moved
// down four decades is 5e-07, not 5.000000000000001e-07.
func roundSig(v float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 12, 64), 64)
	if err != nil {
		return v
	}
	return r
}

// timeBounds picks bucket boundaries for a duration histogram whose typical
// value is median seconds, in a unit that is scale units per second. It is
// for histograms the semantic conventions advise no boundaries for.
func timeBounds(name string, median, scale float64) []float64 {
	var b []float64
	switch {
	case strings.HasPrefix(name, "gen_ai.") && median < 30:
		b = scaleBounds(genAIBounds, scale)
	case median >= 5:
		return scaleBounds(longBounds, scale)
	case scale == 1e3:
		b = defaultBounds
	default:
		b = scaleBounds(secondBounds, scale)
	}
	return fitBounds(b, median*scale)
}

// fitBounds replaces boundaries whose first is above the typical value.
// Left alone, a histogram of scheduler latencies in seconds (a few
// microseconds each) would put every observation in its first bucket, and
// every quantile read from it would be the same. The replacement is the
// progression the semantic conventions recommend for new duration
// histograms, steps of 1, 2.5 and 5 in each power of ten, over five decades
// that start one below the typical value's.
func fitBounds(b []float64, median float64) []float64 {
	first := 0.0
	for _, v := range b {
		if v > 0 {
			first = v
			break
		}
	}
	if first == 0 || median <= 0 || median >= first {
		return b
	}
	decade := math.Floor(math.Log10(median)) - 1
	out := make([]float64, 0, 15)
	for d := 0.0; d < 5; d++ {
		p := math.Pow(10, decade+d)
		for _, step := range []float64{1, 2.5, 5} {
			out = append(out, roundSig(step*p))
		}
	}
	return out
}

// fitScale moves boundaries that do not hold the typical value of what is
// observed: it is below the first of them, or so near the last that more
// than a twentieth of the observations would be above them all. The
// progression stays what it was and moves as a whole, by a power of ten, or
// by a power of two when every boundary is one (sizes in bytes), so that the
// typical value is in the middle of it.
func fitScale(b []float64, median, sigma float64) []float64 {
	var first, last float64
	binary := true
	for _, v := range b {
		if v <= 0 {
			continue
		}
		if first == 0 {
			first = v
		}
		last = v
		if frac, _ := math.Frexp(v); frac != 0.5 {
			binary = false
		}
	}
	if first == 0 || median <= 0 || (median >= first && median*math.Exp(1.645*sigma) <= last) {
		return b
	}
	f := median / math.Sqrt(first*last)
	if binary {
		f = math.Pow(2, math.Round(math.Log2(f)))
		if first*f < 1 {
			// Sizes are whole numbers.
			f = 1 / first
		}
	} else {
		f = math.Pow(10, math.Round(math.Log10(f)))
	}
	return scaleBounds(b, f)
}

// boundsSpan returns the first boundary above zero and the last one.
func boundsSpan(b []float64) (lo, hi float64) {
	for _, v := range b {
		if v > 0 && lo == 0 {
			lo = v
		}
		hi = v
	}
	return lo, hi
}

func fmtNum(v float64) string { return strconv.FormatFloat(v, 'g', 6, 64) }
