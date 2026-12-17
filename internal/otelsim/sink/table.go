// Package sink is where generated telemetry lands: column blocks in the shape
// of the OpenTelemetry tables, handed to ClickCannon's insert workers (native
// protocol) or its OTLP exporter.
//
// One block type exists per table. A generator thread owns a Writer, which
// fills one block per table and queues each as it fills; the consumers return
// blocks to the table's pool, so a slow consumer slows the generator down
// and nothing accumulates in memory.
package sink

import (
	"fmt"
	"strconv"
	"strings"
)

// Table is one of the tables otelsim writes.
type Table uint8

// Tables.
const (
	Logs Table = iota
	Traces
	Gauge
	Sum
	Histogram
	NumTables
)

// Tables lists every table, in order.
var Tables = [NumTables]Table{Logs, Traces, Gauge, Sum, Histogram}

func (t Table) String() string {
	return [...]string{"logs", "traces", "metrics_gauge", "metrics_sum", "metrics_histogram"}[t]
}

// DefaultName is the table's name in the OpenTelemetry Collector's ClickHouse
// exporter and in ClickStack.
func (t Table) DefaultName() string {
	return [...]string{"otel_logs", "otel_traces", "otel_metrics_gauge", "otel_metrics_sum", "otel_metrics_histogram"}[t]
}

// Signal is the OTLP signal the table belongs to: "logs", "traces" or
// "metrics".
func (t Table) Signal() string {
	switch t {
	case Logs:
		return "logs"
	case Traces:
		return "traces"
	}
	return "metrics"
}

// TimeType is the ClickHouse type of a time column.
type TimeType struct {
	// Precision is the number of fractional digits of a DateTime64, or -1 for
	// a DateTime.
	Precision int
}

// Nanos is DateTime64(9), the type the tables use for nanosecond times.
var Nanos = TimeType{Precision: 9}

// Seconds is DateTime.
var Seconds = TimeType{Precision: -1}

func (t TimeType) String() string {
	if t.Precision < 0 {
		return "DateTime"
	}
	return "DateTime64(" + strconv.Itoa(t.Precision) + ")"
}

// ParseTimeType reads a ClickHouse DateTime or DateTime64 type, with or
// without a time zone.
func ParseTimeType(typ string) (TimeType, bool) {
	typ = strings.TrimSpace(typ)
	switch {
	case typ == "DateTime", strings.HasPrefix(typ, "DateTime("):
		return Seconds, true
	case typ == "DateTime64":
		return TimeType{Precision: 3}, true
	case strings.HasPrefix(typ, "DateTime64(") && strings.HasSuffix(typ, ")"):
		arg := typ[len("DateTime64(") : len(typ)-1]
		if i := strings.IndexByte(arg, ','); i >= 0 {
			arg = arg[:i]
		}
		p, err := strconv.Atoi(strings.TrimSpace(arg))
		if err != nil || p < 0 || p > 9 {
			return TimeType{}, false
		}
		return TimeType{Precision: p}, true
	}
	return TimeType{}, false
}

// Layout is what otelsim needs to know about a table's columns beyond its
// kind: the choices that differ between versions of the schema.
type Layout struct {
	// Time is the type of the table's time columns: Timestamp for logs,
	// StartTimeUnix and TimeUnix for metrics.
	Time TimeType
	// EventName says the logs table has an EventName column.
	EventName bool
}

// DefaultLayout is the layout of the table in the current schema, used when
// there is no table to look at.
func DefaultLayout(t Table) Layout {
	return Layout{Time: Nanos, EventName: t == Logs}
}

// column is a column otelsim writes: its name and the type it is sent as.
type column struct {
	name string
	typ  string
}

// columns lists what a block of the table holds, in order.
func columns(t Table, l Layout) []column {
	const (
		str    = "String"
		lcStr  = "LowCardinality(String)"
		attrs  = "Map(LowCardinality(String), String)"
		nanos9 = "DateTime64(9)"
	)
	switch t {
	case Logs:
		cols := []column{
			{"Timestamp", l.Time.String()},
			{"TraceId", str},
			{"SpanId", str},
			{"TraceFlags", "UInt8"},
			{"SeverityText", lcStr},
			{"SeverityNumber", "UInt8"},
			{"ServiceName", lcStr},
			{"Body", str},
			{"ResourceAttributes", attrs},
			{"ScopeName", str},
			{"ScopeVersion", lcStr},
			{"LogAttributes", attrs},
		}
		if l.EventName {
			cols = append(cols, column{"EventName", str})
		}
		return cols
	case Traces:
		return []column{
			{"Timestamp", nanos9},
			{"TraceId", str},
			{"SpanId", str},
			{"ParentSpanId", str},
			{"TraceState", str},
			{"SpanName", lcStr},
			{"SpanKind", lcStr},
			{"ServiceName", lcStr},
			{"ResourceAttributes", attrs},
			{"ScopeName", str},
			{"ScopeVersion", str},
			{"SpanAttributes", attrs},
			{"Duration", "UInt64"},
			{"StatusCode", lcStr},
			{"StatusMessage", str},
			{"Events.Timestamp", "Array(" + nanos9 + ")"},
			{"Events.Name", "Array(" + lcStr + ")"},
			{"Events.Attributes", "Array(" + attrs + ")"},
			{"Links.TraceId", "Array(String)"},
			{"Links.SpanId", "Array(String)"},
			{"Links.TraceState", "Array(String)"},
			{"Links.Attributes", "Array(" + attrs + ")"},
		}
	}
	cols := []column{
		{"ResourceAttributes", attrs},
		{"ScopeName", str},
		{"ScopeVersion", str},
		{"ServiceName", lcStr},
		{"MetricName", lcStr},
		{"MetricDescription", str},
		{"MetricUnit", str},
		{"Attributes", attrs},
		{"StartTimeUnix", l.Time.String()},
		{"TimeUnix", l.Time.String()},
	}
	switch t {
	case Gauge:
		cols = append(cols, column{"Value", "Float64"})
	case Sum:
		cols = append(cols,
			column{"Value", "Float64"},
			column{"AggregationTemporality", "Int32"},
			column{"IsMonotonic", "Bool"},
		)
	case Histogram:
		cols = append(cols,
			column{"Count", "UInt64"},
			column{"Sum", "Float64"},
			column{"BucketCounts", "Array(UInt64)"},
			column{"ExplicitBounds", "Array(Float64)"},
			column{"Min", "Float64"},
			column{"Max", "Float64"},
			column{"AggregationTemporality", "Int32"},
		)
	}
	return cols
}

// normalType reduces a ClickHouse type to what decides whether a block can be
// sent to a column of it: LowCardinality is dropped, because the server
// converts it either way, and so are time zones, which do not change how a
// time is stored.
func normalType(typ string) string {
	typ = strings.Join(strings.Fields(typ), "")
	for {
		i := strings.Index(typ, "LowCardinality(")
		if i < 0 {
			break
		}
		// Remove the wrapper and its closing parenthesis.
		rest := typ[i+len("LowCardinality("):]
		depth, end := 1, -1
		for j := 0; j < len(rest); j++ {
			switch rest[j] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = j
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			break
		}
		typ = typ[:i] + rest[:end] + rest[end+1:]
	}
	var b strings.Builder
	for len(typ) > 0 {
		i := strings.Index(typ, "DateTime")
		if i < 0 {
			b.WriteString(typ)
			break
		}
		b.WriteString(typ[:i])
		typ = typ[i:]
		// The type runs to the end of its argument list, if it has one.
		name := "DateTime"
		if strings.HasPrefix(typ, "DateTime64") {
			name = "DateTime64"
		}
		end := len(name)
		if end < len(typ) && typ[end] == '(' {
			if j := strings.IndexByte(typ[end:], ')'); j >= 0 {
				end += j + 1
			}
		}
		if tt, ok := ParseTimeType(typ[:end]); ok {
			b.WriteString(tt.String())
		} else {
			b.WriteString(typ[:end])
		}
		typ = typ[end:]
	}
	return b.String()
}

// TableColumn is a column of an existing table.
type TableColumn struct {
	Name string
	Type string
	// DefaultKind is empty for an ordinary column, or DEFAULT, MATERIALIZED,
	// ALIAS or EPHEMERAL.
	DefaultKind string
}

// Resolve works out the layout of an existing table from its columns, and
// checks that the table can take what otelsim writes. name is the table's
// name, for messages.
func Resolve(t Table, name string, have []TableColumn) (Layout, error) {
	if len(have) == 0 {
		return Layout{}, fmt.Errorf("table %s does not exist (set otelsim.create_tables to have it created)", name)
	}
	byName := make(map[string]TableColumn, len(have))
	for _, c := range have {
		byName[c.Name] = c
	}
	l := DefaultLayout(t)
	timeCol := "Timestamp"
	if t.Signal() == "metrics" {
		timeCol = "TimeUnix"
	}
	if t != Traces {
		c, ok := byName[timeCol]
		if !ok {
			return Layout{}, fmt.Errorf("table %s has no %s column: it is not an OpenTelemetry %s table", name, timeCol, t)
		}
		tt, ok := ParseTimeType(c.Type)
		if !ok {
			return Layout{}, fmt.Errorf("table %s: column %s is %s; otelsim writes DateTime or DateTime64", name, timeCol, c.Type)
		}
		l.Time = tt
	}
	if t == Logs {
		_, l.EventName = byName["EventName"]
	}
	for _, want := range columns(t, l) {
		got, ok := byName[want.name]
		if !ok {
			return Layout{}, fmt.Errorf("table %s has no %s column: it is not an OpenTelemetry %s table", name, want.name, t)
		}
		if got.DefaultKind == "MATERIALIZED" || got.DefaultKind == "ALIAS" {
			return Layout{}, fmt.Errorf("table %s: column %s is %s and cannot be written", name, want.name, strings.ToLower(got.DefaultKind))
		}
		if normalType(got.Type) != normalType(want.typ) {
			return Layout{}, fmt.Errorf("table %s: column %s is %s; otelsim writes %s", name, want.name, got.Type, want.typ)
		}
	}
	return l, nil
}
