package sink

import (
	"context"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
)

func TestParseTimeType(t *testing.T) {
	for in, want := range map[string]int{
		"DateTime":                   -1,
		"DateTime('UTC')":            -1,
		"DateTime64":                 3,
		"DateTime64(9)":              9,
		"DateTime64(3)":              3,
		"DateTime64(6, 'UTC')":       6,
		" DateTime64( 0 ) ":          0,
		"DateTime64(9,'Asia/Tokyo')": 9,
	} {
		got, ok := ParseTimeType(in)
		if !ok || got.Precision != want {
			t.Errorf("ParseTimeType(%q) = %v, %v; want precision %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "Date", "String", "DateTime64(10)", "DateTime64(x)", "DateTime64(-1)", "Nullable(DateTime)", "UInt64"} {
		if got, ok := ParseTimeType(in); ok {
			t.Errorf("ParseTimeType(%q) = %v; want it refused", in, got)
		}
	}
	if Nanos.String() != "DateTime64(9)" || Seconds.String() != "DateTime" {
		t.Errorf("Nanos is %s and Seconds %s", Nanos, Seconds)
	}
}

func TestNormalType(t *testing.T) {
	for in, want := range map[string]string{
		"String":                                     "String",
		"LowCardinality(String)":                     "String",
		"Map(LowCardinality(String), String)":        "Map(String,String)",
		"Array(Map(LowCardinality(String), String))": "Array(Map(String,String))",
		"Array( LowCardinality( String ) )":          "Array(String)",
		"DateTime64(9, 'UTC')":                       "DateTime64(9)",
		"Array(DateTime64(9, 'Europe/Berlin'))":      "Array(DateTime64(9))",
		"DateTime('UTC')":                            "DateTime",
		"DateTime64":                                 "DateTime64(3)",
		"Array(UInt64)":                              "Array(UInt64)",
		"Bool":                                       "Bool",
	} {
		if got := normalType(in); got != want {
			t.Errorf("normalType(%q) = %q; want %q", in, got, want)
		}
	}
}

// ddlColumns reads the columns out of a CREATE TABLE statement as the server
// would report them.
func ddlColumns(t *testing.T, stmt string) []TableColumn {
	t.Helper()
	var out []TableColumn
	for _, line := range strings.Split(stmt, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "`") {
			continue
		}
		end := strings.IndexByte(line[1:], '`')
		if end < 0 {
			t.Fatalf("cannot read the column name in %q", line)
		}
		c := TableColumn{Name: line[1 : 1+end]}
		rest := strings.TrimSuffix(strings.TrimSpace(line[end+2:]), ",")
		for _, kind := range []string{"MATERIALIZED", "DEFAULT", "ALIAS", "EPHEMERAL"} {
			if i := strings.Index(rest, " "+kind+" "); i >= 0 {
				c.DefaultKind, rest = kind, rest[:i]
			}
		}
		if i := strings.Index(rest, " CODEC("); i >= 0 {
			rest = rest[:i]
		}
		c.Type = strings.TrimSpace(rest)
		out = append(out, c)
	}
	return out
}

// The tables otelsim creates are tables it can write to, and the statement
// names the table it is asked for.
func TestDDL(t *testing.T) {
	want := map[Table]Layout{
		Logs:      {Time: Nanos, EventName: true},
		Traces:    DefaultLayout(Traces),
		Gauge:     {Time: Seconds},
		Sum:       {Time: Seconds},
		Histogram: {Time: Seconds},
	}
	for _, tab := range Tables {
		stmt := DDL(tab, "my db", "tab`le", 0)
		if !strings.HasPrefix(stmt, "CREATE TABLE IF NOT EXISTS `my db`.`tab\\`le`") {
			t.Errorf("%s: the statement begins %q", tab, stmt[:60])
		}
		if strings.Contains(stmt, "{{") || strings.Contains(stmt, "--") || strings.Contains(stmt, "TTL ") {
			t.Errorf("%s: the statement keeps a placeholder, a comment or a TTL", tab)
		}
		cols := ddlColumns(t, stmt)
		if len(cols) < len(columns(tab, want[tab])) {
			t.Fatalf("%s: read %d columns from the statement", tab, len(cols))
		}
		got, err := Resolve(tab, "db."+tab.DefaultName(), cols)
		if err != nil {
			t.Errorf("%s: %v", tab, err)
			continue
		}
		if got != want[tab] {
			t.Errorf("%s: layout %+v; want %+v", tab, got, want[tab])
		}
	}
}

func tableColumns(tab Table, l Layout) []TableColumn {
	var out []TableColumn
	for _, c := range columns(tab, l) {
		out = append(out, TableColumn{Name: c.name, Type: c.typ})
	}
	return out
}

func TestResolve(t *testing.T) {
	// The layout follows the table.
	for _, l := range []Layout{{Time: Nanos, EventName: true}, {Time: Nanos}, {Time: TimeType{Precision: 3}, EventName: true}, {Time: Seconds}} {
		got, err := Resolve(Logs, "db.otel_logs", tableColumns(Logs, l))
		if err != nil || got != l {
			t.Errorf("logs with layout %+v resolve to %+v, %v", l, got, err)
		}
	}
	for _, tab := range []Table{Gauge, Sum, Histogram} {
		for _, tt := range []TimeType{Nanos, {Precision: 3}, {Precision: 6}, Seconds} {
			got, err := Resolve(tab, "db.m", tableColumns(tab, Layout{Time: tt}))
			if err != nil || got.Time != tt || got.EventName {
				t.Errorf("%s with %s resolves to %+v, %v", tab, tt, got, err)
			}
		}
	}
	// Time zones, LowCardinality and extra columns make no difference.
	cols := tableColumns(Traces, DefaultLayout(Traces))
	for i := range cols {
		switch cols[i].Name {
		case "Timestamp":
			cols[i].Type = "DateTime64(9, 'UTC')"
		case "SpanName":
			cols[i].Type = "String"
		case "TraceId":
			cols[i].Type = "LowCardinality(String)"
		}
	}
	cols = append(cols, TableColumn{Name: "SampleRate", Type: "UInt64", DefaultKind: "MATERIALIZED"}, TableColumn{Name: "Extra", Type: "String", DefaultKind: "DEFAULT"})
	if got, err := Resolve(Traces, "db.otel_traces", cols); err != nil || got != DefaultLayout(Traces) {
		t.Errorf("traces resolve to %+v, %v", got, err)
	}

	// What cannot be written is refused, with a message that says why.
	edit := func(tab Table, f func(c *TableColumn) bool) []TableColumn {
		var out []TableColumn
		for _, c := range tableColumns(tab, DefaultLayout(tab)) {
			if f(&c) {
				out = append(out, c)
			}
		}
		return out
	}
	for name, tc := range map[string]struct {
		tab  Table
		cols []TableColumn
		want string
	}{
		"no table":       {Logs, nil, "does not exist (set otelsim.create_tables"},
		"no time column": {Gauge, edit(Gauge, func(c *TableColumn) bool { return c.Name != "TimeUnix" }), "has no TimeUnix column"},
		"odd time type":  {Logs, edit(Logs, func(c *TableColumn) bool { c.Type = strings.Replace(c.Type, "DateTime64(9)", "Date", 1); return true }), "column Timestamp is Date"},
		"missing column": {Sum, edit(Sum, func(c *TableColumn) bool { return c.Name != "IsMonotonic" }), "has no IsMonotonic column"},
		"wrong type": {Traces, edit(Traces, func(c *TableColumn) bool {
			if c.Name == "Duration" {
				c.Type = "Int64"
			}
			return true
		}), "column Duration is Int64; otelsim writes UInt64"},
		"trace time": {Traces, edit(Traces, func(c *TableColumn) bool {
			if c.Name == "Timestamp" {
				c.Type = "DateTime64(6)"
			}
			return true
		}), "column Timestamp is DateTime64(6); otelsim writes DateTime64(9)"},
		"mixed times": {Histogram, edit(Histogram, func(c *TableColumn) bool {
			if c.Name == "StartTimeUnix" {
				c.Type = "DateTime"
			}
			return true
		}), "column StartTimeUnix is DateTime; otelsim writes DateTime64(9)"},
		"materialized": {Logs, edit(Logs, func(c *TableColumn) bool {
			if c.Name == "Body" {
				c.DefaultKind = "MATERIALIZED"
			}
			return true
		}), "column Body is materialized and cannot be written"},
		"alias": {Gauge, edit(Gauge, func(c *TableColumn) bool {
			if c.Name == "Value" {
				c.DefaultKind = "ALIAS"
			}
			return true
		}), "column Value is alias and cannot be written"},
	} {
		_, err := Resolve(tc.tab, "db.t", tc.cols)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v; want one saying %q", name, err, tc.want)
		}
	}
}

var (
	testEmitter = &plan.Emitter{
		Resource:     kv.Set{{Key: "host.name", Value: "node-1"}, {Key: "service.name", Value: "checkout"}},
		Service:      "checkout",
		ScopeName:    "scope/a",
		ScopeVersion: "1.2.3",
	}
	testTime = time.Date(2026, 12, 16, 12, 0, 1, 123456789, time.UTC).UnixNano()
)

func kvs(pairs ...string) []block.KV {
	out := []block.KV{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, block.KV{Key: pairs[i], Value: pairs[i+1]})
	}
	return out
}

// checkInput checks that a block is a valid INSERT input for its table: the
// table's columns, in order, each as long as the block.
func checkInput(t *testing.T, b block.SharedColumns, tab Table, l Layout, rows int) {
	t.Helper()
	in := b.Input()
	want := columns(tab, l)
	if len(in) != len(want) {
		t.Fatalf("%s: the block has %d columns; the table takes %d", tab, len(in), len(want))
	}
	for i, c := range in {
		if c.Name != want[i].name {
			t.Errorf("%s: column %d is %s; want %s", tab, i, c.Name, want[i].name)
		}
		if normalType(string(c.Data.Type())) != normalType(want[i].typ) {
			t.Errorf("%s: column %s is sent as %s; want %s", tab, c.Name, c.Data.Type(), want[i].typ)
		}
		if c.Data.Rows() != rows {
			t.Errorf("%s: column %s has %d rows; the block has %d", tab, c.Name, c.Data.Rows(), rows)
		}
	}
}

// truncate cuts Unix nanoseconds to what a time type keeps.
func truncate(ns int64, tt TimeType) time.Time {
	div := int64(1e9)
	if tt.Precision >= 0 {
		div = 1
		for i := tt.Precision; i < 9; i++ {
			div *= 10
		}
	}
	return time.Unix(0, ns/div*div)
}

func TestMetricBlocks(t *testing.T) {
	gauge := &plan.Metric{Unit: "u", Name: "queue.depth", Description: "Depth.", UnitStr: "{message}", Kind: plan.Gauge, Int: true}
	sum := &plan.Metric{Unit: "u", Name: "requests", Description: "Requests.", UnitStr: "{request}", Kind: plan.Sum, Monotonic: true}
	updown := &plan.Metric{Unit: "u", Name: "connections", Description: "Open connections.", UnitStr: "{connection}", Kind: plan.Sum}
	hist := &plan.Metric{Unit: "u", Name: "duration", Description: "Duration.", UnitStr: "s", Kind: plan.Histogram}
	attrs := kv.Set{{Key: "queue", Value: "orders"}, {Key: "state", Value: "ready"}}

	for _, tt := range []TimeType{Nanos, {Precision: 3}, Seconds} {
		l := Layout{Time: tt}
		start := testTime - int64(time.Hour)

		g := NewMetricColumns(Gauge, l)
		g.AppendGauge(&plan.Series{Metric: gauge, Emitter: testEmitter, Attrs: attrs}, start, testTime, 42)
		g.AppendGauge(&plan.Series{Metric: gauge, Emitter: testEmitter}, start, testTime+2e9, 43)
		checkInput(t, g, Gauge, l, 2)
		var row block.MetricRow
		g.ReadMetricRow(0, &row)
		want := block.MetricRow{
			Kind: block.MetricGauge, ServiceName: "checkout", ResourceAttrs: kvs("host.name", "node-1", "service.name", "checkout"),
			ScopeName: "scope/a", ScopeVersion: "1.2.3", Name: "queue.depth", Description: "Depth.", Unit: "{message}",
			Attrs: kvs("queue", "orders", "state", "ready"), StartTime: truncate(start, tt), Time: truncate(testTime, tt),
			Value: 42, Int: true, BucketCounts: []uint64{}, ExplicitBounds: []float64{},
		}
		row.BucketCounts, row.ExplicitBounds = []uint64{}, []float64{}
		if !reflect.DeepEqual(row, want) {
			t.Errorf("%s gauge row:\n got %+v\nwant %+v", tt, row, want)
		}
		g.ReadMetricRow(1, &row)
		if row.Value != 43 || len(row.Attrs) != 0 || !row.Time.Equal(truncate(testTime+2e9, tt)) {
			t.Errorf("%s: the second gauge row is %+v", tt, row)
		}
		if !g.FirstTimestamp().Equal(truncate(testTime, tt)) || !g.LastTimestamp().Equal(truncate(testTime+2e9, tt)) {
			t.Errorf("%s: the block runs from %s to %s", tt, g.FirstTimestamp(), g.LastTimestamp())
		}

		s := NewMetricColumns(Sum, l)
		s.AppendSum(&plan.Series{Metric: sum, Emitter: testEmitter, Attrs: attrs}, start, testTime, 1234.5)
		s.AppendSum(&plan.Series{Metric: updown, Emitter: testEmitter}, start, testTime, 7)
		checkInput(t, s, Sum, l, 2)
		s.ReadMetricRow(0, &row)
		if row.Kind != block.MetricSum || row.Value != 1234.5 || !row.Monotonic || row.Temporality != 2 || row.Int || row.Name != "requests" {
			t.Errorf("%s: the counter row is %+v", tt, row)
		}
		s.ReadMetricRow(1, &row)
		if row.Value != 7 || row.Monotonic || row.Temporality != 2 || row.Name != "connections" {
			t.Errorf("%s: the up-down counter row is %+v", tt, row)
		}

		h := NewMetricColumns(Histogram, l)
		h.AppendHistogram(&plan.Series{Metric: hist, Emitter: testEmitter, Attrs: attrs}, start, testTime,
			&engine.Hist{Count: 6, Sum: 1.5, Min: 0.01, Max: 0.9, Buckets: []uint64{1, 2, 3}, Bounds: []float64{0.1, 0.5}})
		h.AppendHistogram(&plan.Series{Metric: hist, Emitter: testEmitter}, start, testTime,
			&engine.Hist{Count: 0, Buckets: []uint64{0, 0, 0, 0}, Bounds: []float64{1, 2, 3}})
		h.AppendHistogram(&plan.Series{Metric: hist, Emitter: testEmitter}, start, testTime,
			&engine.Hist{Count: 9, Sum: 90, Min: 10, Max: 10, Buckets: []uint64{9}})
		checkInput(t, h, Histogram, l, 3)
		h.ReadMetricRow(0, &row)
		if row.Kind != block.MetricHistogram || row.Count != 6 || row.Sum != 1.5 || row.Min != 0.01 || row.Max != 0.9 || row.Temporality != 2 ||
			!reflect.DeepEqual(row.BucketCounts, []uint64{1, 2, 3}) || !reflect.DeepEqual(row.ExplicitBounds, []float64{0.1, 0.5}) || row.Value != 0 {
			t.Errorf("%s: the histogram row is %+v", tt, row)
		}
		h.ReadMetricRow(1, &row)
		if row.Count != 0 || !reflect.DeepEqual(row.BucketCounts, []uint64{0, 0, 0, 0}) || !reflect.DeepEqual(row.ExplicitBounds, []float64{1, 2, 3}) {
			t.Errorf("%s: the second histogram row is %+v", tt, row)
		}
		h.ReadMetricRow(2, &row)
		if row.Count != 9 || !reflect.DeepEqual(row.BucketCounts, []uint64{9}) || len(row.ExplicitBounds) != 0 {
			t.Errorf("%s: the third histogram row is %+v", tt, row)
		}

		// A block that has been reset is empty and can be filled again.
		for tab, b := range map[Table]*MetricColumns{Gauge: g, Sum: s, Histogram: h} {
			b.Reset()
			checkInput(t, b, tab, l, 0)
			if b.Rows() != 0 || !b.FirstTimestamp().IsZero() || !b.LastTimestamp().IsZero() {
				t.Errorf("%s: a reset %s block has %d rows", tt, tab, b.Rows())
			}
		}
		h.AppendHistogram(&plan.Series{Metric: hist, Emitter: testEmitter}, start, testTime, &engine.Hist{Count: 1, Buckets: []uint64{1, 0}, Bounds: []float64{5}})
		checkInput(t, h, Histogram, l, 1)
		h.ReadMetricRow(0, &row)
		if !reflect.DeepEqual(row.BucketCounts, []uint64{1, 0}) || !reflect.DeepEqual(row.ExplicitBounds, []float64{5}) {
			t.Errorf("%s: after a reset the histogram row is %+v", tt, row)
		}
	}
}

func TestLogBlocks(t *testing.T) {
	trace := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	span := [8]byte{0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8}
	for _, l := range []Layout{{Time: Nanos, EventName: true}, {Time: Nanos}, {Time: TimeType{Precision: 6}, EventName: true}, {Time: Seconds}} {
		c := NewLogColumns(l)
		c.Append(&engine.LogRecord{Time: testTime, Emitter: testEmitter, SeverityText: "ERROR", SeverityNumber: 17, Body: "payment declined",
			Attrs: kv.Set{{Key: "error.type", Value: "declined"}}, TraceID: trace, SpanID: span, HasSpan: true, TraceFlags: 1})
		c.Append(&engine.LogRecord{Time: testTime + 5e8, Emitter: testEmitter, SeverityText: "INFO", SeverityNumber: 9, EventName: "session.start",
			Attrs: kv.Set{{Key: "session.id", Value: "s-1"}}, TraceID: trace, SpanID: span})
		checkInput(t, c, Logs, l, 2)

		var row block.LogRow
		c.ReadLogRow(0, &row)
		want := block.LogRow{
			Timestamp: truncate(testTime, l.Time), TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "a1a2a3a4a5a6a7a8", TraceFlags: 1,
			SeverityText: "ERROR", SeverityNumber: 17, ServiceName: "checkout", Body: "payment declined",
			ResourceAttrs: kvs("host.name", "node-1", "service.name", "checkout"), ScopeName: "scope/a", ScopeVersion: "1.2.3",
			ScopeAttrs: []block.KV{}, LogAttrs: kvs("error.type", "declined"),
		}
		row.ScopeAttrs = []block.KV{}
		if !reflect.DeepEqual(row, want) {
			t.Errorf("%+v log row:\n got %+v\nwant %+v", l, row, want)
		}
		// A record outside a span names none, whatever ids it carries; an
		// event keeps its name for the OTLP exporter even when the table has
		// no column for it.
		c.ReadLogRow(1, &row)
		if row.TraceID != "" || row.SpanID != "" || row.EventName != "session.start" || row.Body != "" || row.SeverityNumber != 9 ||
			!reflect.DeepEqual(row.LogAttrs, kvs("session.id", "s-1")) {
			t.Errorf("%+v: the event row is %+v", l, row)
		}
		if !c.FirstTimestamp().Equal(truncate(testTime, l.Time)) || !c.LastTimestamp().Equal(truncate(testTime+5e8, l.Time)) {
			t.Errorf("%+v: the block runs from %s to %s", l, c.FirstTimestamp(), c.LastTimestamp())
		}
		c.Reset()
		checkInput(t, c, Logs, l, 0)
		if c.Rows() != 0 || !c.FirstTimestamp().IsZero() {
			t.Errorf("%+v: a reset block has %d rows", l, c.Rows())
		}
	}
}

func TestTraceBlocks(t *testing.T) {
	trace := [16]byte{0xff, 0xee, 0xdd, 0xcc, 0xbb, 0xaa, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22, 0x11, 0x00}
	other := [16]byte{0x10}
	root, child, far := [8]byte{1}, [8]byte{2}, [8]byte{3}
	c := NewTraceColumns()
	c.Append(&engine.Span{Start: testTime, Duration: 250e6, TraceID: trace, SpanID: root, Name: "POST /checkout", Kind: engine.SpanServer,
		Emitter: testEmitter, Attrs: kv.Set{{Key: "http.request.method", Value: "POST"}, {Key: "http.response.status_code", Value: "500"}},
		Status: engine.StatusError, StatusMessage: "boom",
		Events: []engine.SpanEvent{
			{Time: testTime + 1e6, Name: "exception", Attrs: kv.Set{{Key: "exception.type", Value: "IOError"}, {Key: "exception.message", Value: "boom"}}},
			{Time: testTime + 2e6, Name: "retry"},
		}})
	c.Append(&engine.Span{Start: testTime + 10e6, Duration: 20e6, TraceID: trace, SpanID: child, ParentID: root, HasParent: true,
		Name: "orders process", Kind: engine.SpanConsumer, Emitter: testEmitter, Status: engine.StatusUnset,
		Links: []engine.SpanLink{{TraceID: other, SpanID: far, Attrs: kv.Set{{Key: "messaging.destination.name", Value: "orders"}}}}})
	c.Append(&engine.Span{Start: testTime + 12e6, Duration: -5, TraceID: trace, SpanID: far, ParentID: child, HasParent: true,
		Name: "SELECT", Kind: engine.SpanClient, Emitter: testEmitter, Status: engine.StatusOk})
	checkInput(t, c, Traces, DefaultLayout(Traces), 3)

	var row block.TraceRow
	c.ReadTraceRow(0, &row)
	want := block.TraceRow{
		Timestamp: time.Unix(0, testTime).UTC(), TraceID: hex.EncodeToString(trace[:]), SpanID: "0100000000000000", SpanName: "POST /checkout",
		SpanKind: "Server", ServiceName: "checkout", ResourceAttrs: kvs("host.name", "node-1", "service.name", "checkout"),
		ScopeName: "scope/a", ScopeVersion: "1.2.3", SpanAttrs: kvs("http.request.method", "POST", "http.response.status_code", "500"),
		Duration: 250e6, StatusCode: "Error", StatusMessage: "boom",
		Events: []block.TraceEvent{
			{Timestamp: time.Unix(0, testTime+1e6).UTC(), Name: "exception", Attrs: kvs("exception.type", "IOError", "exception.message", "boom")},
			{Timestamp: time.Unix(0, testTime+2e6).UTC(), Name: "retry", Attrs: kvs()},
		},
		Links: []block.TraceLink{},
	}
	norm := func(r *block.TraceRow) {
		r.Timestamp = r.Timestamp.UTC()
		if r.Links == nil {
			r.Links = []block.TraceLink{}
		}
		if r.Events == nil {
			r.Events = []block.TraceEvent{}
		}
		for i := range r.Events {
			r.Events[i].Timestamp = r.Events[i].Timestamp.UTC()
			if r.Events[i].Attrs == nil {
				r.Events[i].Attrs = []block.KV{}
			}
		}
		if r.SpanAttrs == nil {
			r.SpanAttrs = []block.KV{}
		}
	}
	norm(&row)
	if !reflect.DeepEqual(row, want) {
		t.Errorf("the root span row:\n got %+v\nwant %+v", row, want)
	}

	row = block.TraceRow{}
	c.ReadTraceRow(1, &row)
	norm(&row)
	if row.ParentSpanID != "0100000000000000" || row.SpanKind != "Consumer" || row.StatusCode != "Unset" || len(row.Events) != 0 || len(row.SpanAttrs) != 0 ||
		!reflect.DeepEqual(row.Links, []block.TraceLink{{TraceID: hex.EncodeToString(other[:]), SpanID: "0300000000000000", Attrs: kvs("messaging.destination.name", "orders")}}) {
		t.Errorf("the consumer span row is %+v", row)
	}
	row = block.TraceRow{}
	c.ReadTraceRow(2, &row)
	norm(&row)
	if row.ParentSpanID != "0200000000000000" || row.SpanKind != "Client" || row.StatusCode != "Ok" || row.Duration != 0 || len(row.Events) != 0 || len(row.Links) != 0 {
		t.Errorf("the client span row is %+v", row)
	}
	if !c.FirstTimestamp().Equal(time.Unix(0, testTime)) || !c.LastTimestamp().Equal(time.Unix(0, testTime+12e6)) {
		t.Errorf("the block runs from %s to %s", c.FirstTimestamp(), c.LastTimestamp())
	}
	c.Reset()
	checkInput(t, c, Traces, DefaultLayout(Traces), 0)
	if c.Rows() != 0 || !c.FirstTimestamp().IsZero() || !c.LastTimestamp().IsZero() {
		t.Errorf("a reset block has %d rows", c.Rows())
	}
}

func testOutputs(blocks int, queue bool) [NumTables]*Output {
	var outs [NumTables]*Output
	for _, tab := range Tables {
		outs[tab] = NewOutput(tab, tab.DefaultName(), DefaultLayout(tab), blocks, queue)
	}
	return outs
}

func rowsOf(b block.SharedColumns) int { return b.(interface{ Rows() int }).Rows() }

// write sends n rows to every table.
func write(w *Writer, n int) {
	m := &plan.Metric{Name: "m"}
	s := &plan.Series{Metric: m, Emitter: testEmitter}
	for i := 0; i < n; i++ {
		ts := testTime + int64(i)*1e9
		w.Gauge(s, ts, ts, float64(i))
		w.Sum(s, ts, ts, float64(i))
		w.Histogram(s, ts, ts, &engine.Hist{Count: uint64(i), Buckets: []uint64{uint64(i)}})
		w.Log(&engine.LogRecord{Time: ts, Emitter: testEmitter, Body: fmt.Sprint("line ", i)})
		w.Span(&engine.Span{Start: ts, Duration: 1, Name: "op", Emitter: testEmitter})
	}
}

// Blocks are handed on when they are full, and by Flush; every row arrives
// once, in order.
func TestWriter(t *testing.T) {
	outs := testOutputs(8, true)
	w := NewWriter(context.Background(), outs, 3)
	write(w, 7)
	for _, tab := range Tables {
		if got := len(outs[tab].Queue); got != 2 {
			t.Errorf("%s: %d blocks queued before the flush; want 2", tab, got)
		}
		if outs[tab].Rows() != 6 || outs[tab].Blocks() != 2 {
			t.Errorf("%s: %d rows in %d blocks handed on before the flush", tab, outs[tab].Rows(), outs[tab].Blocks())
		}
	}
	w.Flush()
	w.Flush() // nothing is left to hand on
	for _, tab := range Tables {
		o := outs[tab]
		if o.Rows() != 7 || o.Blocks() != 3 {
			t.Errorf("%s: %d rows in %d blocks; want 7 in 3", tab, o.Rows(), o.Blocks())
		}
		o.Close()
		var sizes []int
		next := 0
		for b := range o.Queue {
			n := rowsOf(b)
			sizes = append(sizes, n)
			checkInput(t, b, tab, o.Layout, n)
			for i := 0; i < n; i++ {
				var at time.Time
				switch r := b.(type) {
				case *MetricColumns:
					var row block.MetricRow
					r.ReadMetricRow(i, &row)
					at = row.Time
				case *LogColumns:
					var row block.LogRow
					r.ReadLogRow(i, &row)
					at = row.Timestamp
					if row.Body != fmt.Sprint("line ", next) {
						t.Errorf("log row %d is %q", next, row.Body)
					}
				case *TraceColumns:
					var row block.TraceRow
					r.ReadTraceRow(i, &row)
					at = row.Timestamp
				}
				if want := testTime + int64(next)*1e9; at.UnixNano() != want {
					t.Errorf("%s: row %d is of %s; want %s", tab, next, at.UTC(), time.Unix(0, want).UTC())
				}
				next++
			}
			o.Pool.Release(b)
		}
		if !reflect.DeepEqual(sizes, []int{3, 3, 1}) {
			t.Errorf("%s: blocks of %v rows; want [3 3 1]", tab, sizes)
		}
		if free, size := o.Pool.Stats(); free != size || size != 8 {
			t.Errorf("%s: %d of %d blocks are back in the pool", tab, free, size)
		}
	}
	if w.Stopped() {
		t.Error("the writer says it stopped")
	}
}

// With no queue the rows are counted and the blocks go straight back: a dry
// run. A table with no output drops its rows.
func TestWriterDryRun(t *testing.T) {
	outs := testOutputs(1, false)
	outs[Traces] = nil
	w := NewWriter(context.Background(), outs, 4)
	write(w, 10)
	w.Flush()
	for _, tab := range Tables {
		o := outs[tab]
		if o == nil {
			continue
		}
		if o.Rows() != 10 || o.Blocks() != 3 {
			t.Errorf("%s: %d rows in %d blocks; want 10 in 3", tab, o.Rows(), o.Blocks())
		}
		if free, size := o.Pool.Stats(); free != 1 || size != 1 {
			t.Errorf("%s: %d of %d blocks are in the pool", tab, free, size)
		}
		o.Close()
	}
	// A block size below one is one row a block.
	outs = testOutputs(1, false)
	w = NewWriter(context.Background(), outs, 0)
	write(w, 3)
	if outs[Logs].Blocks() != 3 || outs[Logs].Rows() != 3 {
		t.Errorf("with a block size of zero: %d rows in %d blocks", outs[Logs].Rows(), outs[Logs].Blocks())
	}
}

// The pool is all the blocks there are: the writer waits for the consumer
// to return one, so memory is bounded by the pool.
func TestWriterWaitsForConsumer(t *testing.T) {
	outs := testOutputs(2, true)
	const rows = 500
	type result struct{ rows, maxOut int }
	done := make(chan result, NumTables)
	for _, tab := range Tables {
		go func(o *Output) {
			var r result
			for b := range o.Queue {
				r.rows += rowsOf(b)
				free, size := o.Pool.Stats()
				if size-free > r.maxOut {
					r.maxOut = size - free
				}
				time.Sleep(50 * time.Microsecond)
				o.Pool.Release(b)
			}
			done <- r
		}(outs[tab])
	}
	w := NewWriter(context.Background(), outs, 5)
	write(w, rows)
	w.Flush()
	for _, tab := range Tables {
		outs[tab].Close()
	}
	for range Tables {
		select {
		case r := <-done:
			if r.rows != rows || r.maxOut > 2 {
				t.Errorf("a consumer took %d rows with up to %d blocks out; want %d rows and at most 2", r.rows, r.maxOut, rows)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a consumer never finished")
		}
	}
	if w.Stopped() {
		t.Error("the writer says it stopped")
	}
}

// When its context ends the writer stops waiting and drops what it is given.
func TestWriterStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	outs := testOutputs(1, true)
	w := NewWriter(ctx, outs, 2)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		write(w, 100) // nothing takes the blocks: this waits for one
		w.Flush()
	}()
	select {
	case <-finished:
		t.Fatal("the writer did not wait for a block")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer kept waiting after its context ended")
	}
	if !w.Stopped() {
		t.Error("the writer does not say it stopped")
	}
	for _, tab := range Tables {
		if got := outs[tab].Rows(); got > 2 {
			t.Errorf("%s: %d rows were handed on after the writer stopped", tab, got)
		}
	}
	// A stopped writer takes no more.
	before := outs[Logs].Rows()
	write(w, 5)
	w.Flush()
	if outs[Logs].Rows() != before {
		t.Error("a stopped writer handed on more rows")
	}
}

func TestPools(t *testing.T) {
	a := NewPool(3, func() block.SharedColumns { return NewTraceColumns() })
	b := NewPool(2, func() block.SharedColumns { return NewTraceColumns() })
	x := a.Acquire()
	ps := Pools{a, b}
	if free, size := ps.Stats(); free != 4 || size != 5 {
		t.Errorf("the pools report %d of %d free; want 4 of 5", free, size)
	}
	a.Release(x)
	if free, _ := ps.Stats(); free != 5 || ps.TotalRetired() != 0 {
		t.Errorf("after a release %d are free", free)
	}
	ctx, cancel := context.WithCancel(context.Background())
	y, err := b.AcquireContext(ctx)
	z, err2 := b.AcquireContext(ctx)
	if err != nil || err2 != nil || y == nil || z == nil {
		t.Fatalf("acquiring from a pool with free blocks: %v, %v", err, err2)
	}
	cancel()
	if got, err := b.AcquireContext(ctx); err == nil || got != nil {
		t.Errorf("an empty pool gave %v, %v after its context ended", got, err)
	}
	// A free block is given even when the context has ended.
	b.Release(y)
	if got, err := b.AcquireContext(ctx); err != nil || got == nil {
		t.Errorf("a pool with a free block gave %v, %v", got, err)
	}
}

func TestTableNames(t *testing.T) {
	want := map[Table][3]string{
		Logs:      {"logs", "otel_logs", "logs"},
		Traces:    {"traces", "otel_traces", "traces"},
		Gauge:     {"metrics_gauge", "otel_metrics_gauge", "metrics"},
		Sum:       {"metrics_sum", "otel_metrics_sum", "metrics"},
		Histogram: {"metrics_histogram", "otel_metrics_histogram", "metrics"},
	}
	if len(Tables) != int(NumTables) || len(want) != int(NumTables) {
		t.Fatalf("%d tables", len(Tables))
	}
	for i, tab := range Tables {
		if int(tab) != i {
			t.Errorf("table %d is listed at %d", tab, i)
		}
		if got := [3]string{tab.String(), tab.DefaultName(), tab.Signal()}; got != want[tab] {
			t.Errorf("table %d is %v; want %v", tab, got, want[tab])
		}
	}
}

// With a retention the statement carries a TTL on the table's time column,
// between its keys and its settings, in the unit that divides the retention.
func TestDDLRetention(t *testing.T) {
	for _, tc := range []struct {
		retention time.Duration
		interval  string
	}{
		{7 * 24 * time.Hour, "toIntervalDay(7)"},
		{36 * time.Hour, "toIntervalHour(36)"},
		{90 * time.Minute, "toIntervalMinute(90)"},
		{90 * time.Second, "toIntervalSecond(90)"},
	} {
		for _, tab := range Tables {
			column := "Timestamp"
			if tab.Signal() == "metrics" {
				column = "TimeUnix"
			}
			want := "toDateTime(" + column + ") + " + tc.interval
			if got := TTL(tab, tc.retention); got != want {
				t.Errorf("%s, %s: TTL %q; want %q", tab, tc.retention, got, want)
			}
			stmt := DDL(tab, "db", tab.DefaultName(), tc.retention)
			order, ttl, settings := strings.Index(stmt, "\nORDER BY "), strings.Index(stmt, "\nTTL "+want+"\n"), strings.Index(stmt, "\nSETTINGS ")
			if order < 0 || ttl < order || settings < ttl {
				t.Errorf("%s, %s: the TTL is not between ORDER BY and SETTINGS:\n%s", tab, tc.retention, stmt[max(0, order):])
			}
			if strings.Contains(stmt, "{{") {
				t.Errorf("%s: the statement keeps a placeholder", tab)
			}
			// The rest of the statement is the one without a retention.
			if strings.Replace(stmt, "\nTTL "+want, "", 1) != DDL(tab, "db", tab.DefaultName(), 0) {
				t.Errorf("%s, %s: the retention changed more than the TTL", tab, tc.retention)
			}
		}
	}
	if got := TTL(Logs, 0); got != "" {
		t.Errorf("no retention gives the TTL %q", got)
	}
	if !SameTTL("toDateTime(Timestamp) + toIntervalDay(7)", "toDateTime(`Timestamp`)+toIntervalDay(7)") ||
		SameTTL("toDateTime(Timestamp) + toIntervalDay(7)", "toDateTime(Timestamp) + toIntervalDay(30)") {
		t.Error("SameTTL does not compare expressions as it should")
	}
	for engine, want := range map[string]string{
		"MergeTree PARTITION BY toDate(Timestamp) ORDER BY (ServiceName, Timestamp) SETTINGS index_granularity = 8192":                                                         "",
		"MergeTree PARTITION BY toDate(Timestamp) ORDER BY (ServiceName, Timestamp) TTL toDateTime(Timestamp) + toIntervalDay(7) SETTINGS ttl_only_drop_parts = 1":             "toDateTime(Timestamp) + toIntervalDay(7)",
		"SharedMergeTree('/clickhouse/tables/{uuid}/{shard}', '{replica}') PARTITION BY toDate(TimeUnix) ORDER BY (ServiceName) TTL toDateTime(TimeUnix) + toIntervalHour(36)": "toDateTime(TimeUnix) + toIntervalHour(36)",
	} {
		got := ""
		if m := ttlClause.FindStringSubmatch(engine); m != nil {
			got = strings.TrimSpace(m[1])
		}
		if got != want {
			t.Errorf("TTL read from %q: %q; want %q", engine, got, want)
		}
	}
}
