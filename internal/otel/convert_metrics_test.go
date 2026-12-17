package otel

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/metrics"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/sink"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	gproto "google.golang.org/protobuf/proto"
)

// plain turns an OTLP value into the Go value it holds.
func plain(v *commonpb.AnyValue) any {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_IntValue:
		return x.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return x.DoubleValue
	case *commonpb.AnyValue_BoolValue:
		return x.BoolValue
	case *commonpb.AnyValue_ArrayValue:
		out := []any{}
		for _, e := range x.ArrayValue.Values {
			out = append(out, plain(e))
		}
		return out
	}
	return nil
}

func plainAttrs(attrs []*commonpb.KeyValue) map[string]any {
	out := map[string]any{}
	for _, a := range attrs {
		out[a.Key] = plain(a.Value)
	}
	return out
}

func TestAttrTypes(t *testing.T) {
	types := AttrTypes{
		"i": AttrInt, "d": AttrDouble, "b": AttrBool,
		"sa": AttrStringArray, "ia": AttrIntArray, "da": AttrDoubleArray, "ba": AttrBoolArray,
		"s": AttrString,
	}
	for _, tc := range []struct {
		key, in string
		want    any
	}{
		{"i", "200", int64(200)},
		{"i", "-7", int64(-7)},
		{"i", "9223372036854775807", int64(9223372036854775807)},
		{"i", "1.5", "1.5"}, // not an integer: sent as it is
		{"i", "", ""},
		{"i", "0x10", "0x10"},
		{"d", "0.25", 0.25},
		{"d", "3", float64(3)},
		{"d", "1e-3", 0.001},
		{"d", "fast", "fast"},
		{"b", "true", true},
		{"b", "false", false},
		{"b", "TRUE", "TRUE"},
		{"b", "1", "1"},
		{"sa", `["stop","length"]`, []any{"stop", "length"}},
		{"sa", `[]`, []any{}},
		{"sa", `stop`, "stop"},
		{"sa", `[1]`, "[1]"},
		{"ia", `[1,2,3]`, []any{int64(1), int64(2), int64(3)}},
		{"ia", `[1.5]`, "[1.5]"},
		{"da", `[0.5,2]`, []any{0.5, float64(2)}},
		{"ba", `[true,false]`, []any{true, false}},
		{"ba", `["true"]`, `["true"]`},
		{"s", "200", "200"},
		{"other", "200", "200"},
	} {
		if got := plain(types.value(tc.key, tc.in)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %q is exported as %#v; want %#v", tc.key, tc.in, got, tc.want)
		}
	}
	// With no types every value is a string.
	for _, types := range []AttrTypes{nil, {}} {
		if got := plain(types.value("i", "200")); got != "200" {
			t.Errorf("with no types, 200 is exported as %#v", got)
		}
	}
	got := plainAttrs(attrsFromKV(kvs("i", "5", "name", "x", "b", "true"), types))
	if want := map[string]any{"i": int64(5), "name": "x", "b": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("attributes are exported as %v; want %v", got, want)
	}
	if attrsFromKV(nil, types) != nil {
		t.Error("no attributes are exported as some")
	}
}

func metricRow(kind block.MetricKind, service, name string, attrs []block.KV, v float64) *block.MetricRow {
	return &block.MetricRow{
		Kind: kind, ServiceName: service, ResourceAttrs: kvs("service.name", service, "host.name", "h1"),
		ScopeName: "scope", ScopeVersion: "1.0", Name: name, Description: "about " + name, Unit: "By",
		Attrs: attrs, StartTime: time.Unix(1000, 0), Time: time.Unix(1060, 500), Value: v,
	}
}

func TestConvertMetrics(t *testing.T) {
	b := newMetricsBuilder()
	b.types = AttrTypes{"http.response.status_code": AttrInt, "process.pid": AttrInt}

	g1 := metricRow(block.MetricGauge, "api", "queue.depth", kvs("queue", "a"), 5)
	g1.Int = true
	b.add(g1)
	g2 := metricRow(block.MetricGauge, "api", "queue.depth", kvs("queue", "b"), 6.9)
	g2.Int = true
	b.add(g2)
	b.add(metricRow(block.MetricGauge, "api", "cpu.utilization", nil, 0.42))

	s1 := metricRow(block.MetricSum, "api", "requests", kvs("http.response.status_code", "200"), 1234)
	s1.Monotonic, s1.Temporality, s1.Int = true, 2, true
	b.add(s1)
	// The same name as an up-down counter is another metric.
	s2 := metricRow(block.MetricSum, "api", "requests", nil, -3)
	s2.Temporality = 2
	b.add(s2)

	h := metricRow(block.MetricHistogram, "api", "duration", kvs("http.response.status_code", "500"), 0)
	h.Temporality, h.Count, h.Sum, h.Min, h.Max = 2, 6, 1.5, 0.01, 0.9
	h.BucketCounts, h.ExplicitBounds = []uint64{1, 2, 3}, []float64{0.1, 0.5}
	b.add(h)
	// The builder must keep its own copy of the buckets: the row is reused.
	h.BucketCounts[0], h.ExplicitBounds[0] = 99, 99
	empty := metricRow(block.MetricHistogram, "api", "duration", kvs("http.response.status_code", "200"), 0)
	empty.Temporality, empty.BucketCounts, empty.ExplicitBounds = 2, []uint64{0, 0, 0}, []float64{0.1, 0.5}
	b.add(empty)

	// Another resource, with its attributes in another order, and another
	// scope of the first.
	o := metricRow(block.MetricGauge, "web", "queue.depth", nil, 1)
	o.ResourceAttrs = kvs("host.name", "h1", "process.pid", "4242", "service.name", "web")
	b.add(o)
	o2 := metricRow(block.MetricGauge, "web", "queue.depth", nil, 2)
	o2.ResourceAttrs = kvs("process.pid", "4242", "service.name", "web", "host.name", "h1")
	b.add(o2)
	sc := metricRow(block.MetricGauge, "api", "queue.depth", nil, 3)
	sc.ScopeName = "other"
	b.add(sc)
	// A kind the exporter does not know is left out.
	b.add(metricRow(block.MetricKind(9), "api", "odd", nil, 1))

	if b.len() != 10 {
		t.Fatalf("the builder holds %d points; want 10", b.len())
	}
	req := b.build()
	// The request survives the wire.
	raw, err := gproto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var got colmetricspb.ExportMetricsServiceRequest
	if err := gproto.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ResourceMetrics) != 3 {
		t.Fatalf("%d resource groups; want 3 (api, web, api's other scope)", len(got.ResourceMetrics))
	}

	api := got.ResourceMetrics[0]
	if res := plainAttrs(api.Resource.Attributes); !reflect.DeepEqual(res, map[string]any{"service.name": "api", "host.name": "h1"}) || len(api.Resource.Attributes) != 2 {
		t.Errorf("the first resource is %v", api.Resource.Attributes)
	}
	if len(api.ScopeMetrics) != 1 || api.ScopeMetrics[0].Scope.Name != "scope" || api.ScopeMetrics[0].Scope.Version != "1.0" {
		t.Fatalf("the first group's scope is %v", api.ScopeMetrics)
	}
	ms := api.ScopeMetrics[0].Metrics
	var names []string
	for _, m := range ms {
		names = append(names, m.Name)
	}
	if want := []string{"queue.depth", "cpu.utilization", "requests", "requests", "duration"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("the metrics are %v; want %v", names, want)
	}

	depth := ms[0]
	if depth.Description != "about queue.depth" || depth.Unit != "By" || depth.GetGauge() == nil || len(depth.GetGauge().DataPoints) != 2 {
		t.Fatalf("queue.depth is %v", depth)
	}
	p := depth.GetGauge().DataPoints[0]
	if v, ok := p.Value.(*metricspb.NumberDataPoint_AsInt); !ok || v.AsInt != 5 {
		t.Errorf("an integer gauge is exported as %v", p.Value)
	}
	if p.StartTimeUnixNano != 1000e9 || p.TimeUnixNano != 1060e9+500 || !reflect.DeepEqual(plainAttrs(p.Attributes), map[string]any{"queue": "a"}) {
		t.Errorf("the first point is %v", p)
	}
	if v, ok := depth.GetGauge().DataPoints[1].Value.(*metricspb.NumberDataPoint_AsInt); !ok || v.AsInt != 6 {
		t.Errorf("an integer gauge of 6.9 is exported as %v", depth.GetGauge().DataPoints[1].Value)
	}
	if v, ok := ms[1].GetGauge().DataPoints[0].Value.(*metricspb.NumberDataPoint_AsDouble); !ok || v.AsDouble != 0.42 {
		t.Errorf("a double gauge is exported as %v", ms[1].GetGauge().DataPoints[0].Value)
	}

	counter, updown := ms[2].GetSum(), ms[3].GetSum()
	if counter == nil || !counter.IsMonotonic || counter.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || len(counter.DataPoints) != 1 {
		t.Fatalf("the counter is %v", ms[2])
	}
	if got := plainAttrs(counter.DataPoints[0].Attributes); !reflect.DeepEqual(got, map[string]any{"http.response.status_code": int64(200)}) {
		t.Errorf("the counter's attributes are %v", got)
	}
	if updown == nil || updown.IsMonotonic || len(updown.DataPoints) != 1 || updown.DataPoints[0].GetAsDouble() != -3 {
		t.Errorf("the up-down counter is %v", ms[3])
	}

	hist := ms[4].GetHistogram()
	if hist == nil || hist.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || len(hist.DataPoints) != 2 {
		t.Fatalf("the histogram is %v", ms[4])
	}
	hp := hist.DataPoints[0]
	if hp.Count != 6 || hp.GetSum() != 1.5 || hp.Min == nil || *hp.Min != 0.01 || hp.Max == nil || *hp.Max != 0.9 ||
		!reflect.DeepEqual(hp.BucketCounts, []uint64{1, 2, 3}) || !reflect.DeepEqual(hp.ExplicitBounds, []float64{0.1, 0.5}) {
		t.Errorf("the histogram point is %v", hp)
	}
	// A histogram that has seen nothing has a sum of zero and no extremes.
	if ep := hist.DataPoints[1]; ep.Count != 0 || ep.Sum == nil || *ep.Sum != 0 || ep.Min != nil || ep.Max != nil || len(ep.BucketCounts) != 3 {
		t.Errorf("the empty histogram point is %v", ep)
	}

	web := got.ResourceMetrics[1]
	if res := plainAttrs(web.Resource.Attributes); !reflect.DeepEqual(res, map[string]any{"service.name": "web", "host.name": "h1", "process.pid": int64(4242)}) {
		t.Errorf("the second resource is %v", res)
	}
	if n := len(web.ScopeMetrics[0].Metrics[0].GetGauge().DataPoints); n != 2 {
		t.Errorf("the same resource with its attributes in another order has %d points; want both, 2", n)
	}
	if other := got.ResourceMetrics[2]; other.ScopeMetrics[0].Scope.Name != "other" || plainAttrs(other.Resource.Attributes)["service.name"] != "api" {
		t.Errorf("the third group is %v", other)
	}

	b.reset()
	if b.len() != 0 || len(b.build().ResourceMetrics) != 0 {
		t.Error("a reset builder is not empty")
	}
	b.add(g1)
	if b.len() != 1 || len(b.build().ResourceMetrics) != 1 {
		t.Error("a reset builder does not take a point")
	}
}

// service.name comes from the row's column when the attributes lack it.
func TestMetricsResourceServiceName(t *testing.T) {
	b := newMetricsBuilder()
	r := metricRow(block.MetricGauge, "db", "m", nil, 1)
	r.ResourceAttrs = kvs("host.name", "h")
	b.add(r)
	none := metricRow(block.MetricGauge, "", "m", nil, 1)
	none.ResourceAttrs = kvs("host.name", "h2")
	b.add(none)
	req := b.build()
	if got := plainAttrs(req.ResourceMetrics[0].Resource.Attributes); !reflect.DeepEqual(got, map[string]any{"host.name": "h", "service.name": "db"}) {
		t.Errorf("the resource is %v", got)
	}
	if got := plainAttrs(req.ResourceMetrics[1].Resource.Attributes); !reflect.DeepEqual(got, map[string]any{"host.name": "h2"}) {
		t.Errorf("a resource with no service is %v", got)
	}
}

func TestConvertLogEvents(t *testing.T) {
	b := newLogsBuilder()
	b.types = AttrTypes{"http.response.status_code": AttrInt, "k8s.pod.restart_count": AttrInt, "gen_ai.response.finish_reasons": AttrStringArray}
	at := time.Unix(2000, 7)
	res := kvs("service.name", "api", "k8s.pod.restart_count", "3")
	b.add(&block.LogRow{Timestamp: at, ServiceName: "api", ResourceAttrs: res, ScopeName: "s", SeverityText: "INFO", SeverityNumber: 9,
		Body: "GET /", LogAttrs: kvs("http.response.status_code", "200", "url.path", "/"), TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "0102030405060708", TraceFlags: 1})
	b.add(&block.LogRow{Timestamp: at, ServiceName: "api", ResourceAttrs: res, ScopeName: "s", SeverityNumber: 9,
		EventName: "gen_ai.choice", LogAttrs: kvs("gen_ai.response.finish_reasons", `["stop"]`)})
	b.add(&block.LogRow{Timestamp: at, ServiceName: "api", ResourceAttrs: res, ScopeName: "s", SeverityNumber: 17,
		EventName: "exception", Body: "boom"})
	b.add(&block.LogRow{Timestamp: at, ServiceName: "api", ResourceAttrs: res, ScopeName: "s", SeverityNumber: 9})

	req := b.build()
	if len(req.ResourceLogs) != 1 || len(req.ResourceLogs[0].ScopeLogs[0].LogRecords) != 4 {
		t.Fatalf("the request is %v", req)
	}
	if got := plainAttrs(req.ResourceLogs[0].Resource.Attributes); !reflect.DeepEqual(got, map[string]any{"service.name": "api", "k8s.pod.restart_count": int64(3)}) {
		t.Errorf("the resource is %v", got)
	}
	recs := req.ResourceLogs[0].ScopeLogs[0].LogRecords
	line := recs[0]
	if line.EventName != "" || line.Body.GetStringValue() != "GET /" || line.TimeUnixNano != 2000e9+7 || line.ObservedTimeUnixNano != line.TimeUnixNano ||
		len(line.TraceId) != 16 || len(line.SpanId) != 8 || line.Flags != 1 || line.SeverityText != "INFO" || line.SeverityNumber != 9 {
		t.Errorf("the log line is %v", line)
	}
	if got := plainAttrs(line.Attributes); !reflect.DeepEqual(got, map[string]any{"http.response.status_code": int64(200), "url.path": "/"}) {
		t.Errorf("the log line's attributes are %v", got)
	}
	// An event with no body has none, not an empty one.
	ev := recs[1]
	if ev.EventName != "gen_ai.choice" || ev.Body != nil || len(ev.TraceId) != 0 || len(ev.SpanId) != 0 {
		t.Errorf("the event is %v", ev)
	}
	if got := plainAttrs(ev.Attributes); !reflect.DeepEqual(got, map[string]any{"gen_ai.response.finish_reasons": []any{"stop"}}) {
		t.Errorf("the event's attributes are %v", got)
	}
	if recs[2].EventName != "exception" || recs[2].Body.GetStringValue() != "boom" {
		t.Errorf("the event with a body is %v", recs[2])
	}
	// A log line with an empty body still has a body.
	if recs[3].Body == nil || recs[3].Body.GetStringValue() != "" || recs[3].EventName != "" {
		t.Errorf("the empty log line is %v", recs[3])
	}
}

func TestConvertTracesTypedAttributes(t *testing.T) {
	b := newTracesBuilder()
	b.types = AttrTypes{"http.response.status_code": AttrInt, "server.port": AttrInt, "exception.escaped": AttrBool, "messaging.batch.message_count": AttrInt}
	b.add(&block.TraceRow{
		Timestamp: time.Unix(3000, 0), TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: "0102030405060708", SpanName: "GET /", SpanKind: "Server",
		ServiceName: "api", ResourceAttrs: kvs("service.name", "api", "server.port", "8080"), ScopeName: "s",
		SpanAttrs: kvs("http.response.status_code", "503", "http.route", "/"), Duration: 1500, StatusCode: "Error",
		Events: []block.TraceEvent{{Timestamp: time.Unix(3000, 10), Name: "exception", Attrs: kvs("exception.escaped", "false", "exception.type", "E")}},
		Links:  []block.TraceLink{{TraceID: "100f0e0d0c0b0a090807060504030201", SpanID: "0807060504030201", Attrs: kvs("messaging.batch.message_count", "4")}},
	})
	span := b.build().ResourceSpans[0].ScopeSpans[0].Spans[0]
	if got := plainAttrs(b.build().ResourceSpans[0].Resource.Attributes); !reflect.DeepEqual(got, map[string]any{"service.name": "api", "server.port": int64(8080)}) {
		t.Errorf("the resource is %v", got)
	}
	if got := plainAttrs(span.Attributes); !reflect.DeepEqual(got, map[string]any{"http.response.status_code": int64(503), "http.route": "/"}) {
		t.Errorf("the span's attributes are %v", got)
	}
	if got := plainAttrs(span.Events[0].Attributes); !reflect.DeepEqual(got, map[string]any{"exception.escaped": false, "exception.type": "E"}) {
		t.Errorf("the event's attributes are %v", got)
	}
	if got := plainAttrs(span.Links[0].Attributes); !reflect.DeepEqual(got, map[string]any{"messaging.batch.message_count": int64(4)}) {
		t.Errorf("the link's attributes are %v", got)
	}
	if span.StartTimeUnixNano != 3000e9 || span.EndTimeUnixNano != 3000e9+1500 {
		t.Errorf("the span runs from %d to %d", span.StartTimeUnixNano, span.EndTimeUnixNano)
	}
}

// otlpServer is an OTLP/HTTP endpoint that keeps what it is sent.
type otlpServer struct {
	mu      sync.Mutex
	logs    []*collogspb.ExportLogsServiceRequest
	traces  []*coltracepb.ExportTraceServiceRequest
	metrics []*colmetricspb.ExportMetricsServiceRequest
	bad     []string
}

func (s *otlpServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		switch r.URL.Path {
		case "/v1/logs":
			req := new(collogspb.ExportLogsServiceRequest)
			if err = gproto.Unmarshal(raw, req); err == nil {
				s.logs = append(s.logs, req)
			}
		case "/v1/traces":
			req := new(coltracepb.ExportTraceServiceRequest)
			if err = gproto.Unmarshal(raw, req); err == nil {
				s.traces = append(s.traces, req)
			}
		case "/v1/metrics":
			req := new(colmetricspb.ExportMetricsServiceRequest)
			if err = gproto.Unmarshal(raw, req); err == nil {
				s.metrics = append(s.metrics, req)
			}
		default:
			s.bad = append(s.bad, "path "+r.URL.Path)
		}
	}
	if err != nil {
		s.bad = append(s.bad, err.Error())
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// What the simulator's blocks hold reaches an OTLP endpoint whole: every row
// once, as the signal its table holds, with attribute types restored.
func TestExportSimulatorBlocks(t *testing.T) {
	srv := &otlpServer{}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	var outs [sink.NumTables]*sink.Output
	for _, tab := range sink.Tables {
		outs[tab] = sink.NewOutput(tab, tab.DefaultName(), sink.DefaultLayout(tab), 6, true)
	}
	types := AttrTypes{"http.response.status_code": AttrInt, "k8s.pod.restart_count": AttrInt}
	cfg := &Config{Enabled: true, Protocol: protocolHTTP, URL: ts.URL, Threads: 2, BatchSize: 20, FlushInterval: 10 * time.Millisecond}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var wg sync.WaitGroup
	for _, o := range outs {
		sch := NewScheduler(log, cfg, o.Table.Signal(), o.Pool, o.Queue, metrics.NewDisabledStore())
		sch.SetAttrTypes(types)
		wg.Go(func() {
			if err := sch.Run(context.Background()); err != nil {
				t.Errorf("%s: %v", o.Table, err)
			}
		})
	}

	em := &plan.Emitter{
		Resource:  kv.Set{{Key: "k8s.pod.restart_count", Value: "2"}, {Key: "service.name", Value: "checkout"}},
		Service:   "checkout",
		ScopeName: "scope", ScopeVersion: "0.1",
	}
	attrs := kv.Set{{Key: "http.response.status_code", Value: "200"}}
	gauge := &plan.Series{Metric: &plan.Metric{Name: "g", Kind: plan.Gauge, Int: true}, Emitter: em, Attrs: attrs}
	sum := &plan.Series{Metric: &plan.Metric{Name: "s", Kind: plan.Sum, Monotonic: true}, Emitter: em, Attrs: attrs}
	hist := &plan.Series{Metric: &plan.Metric{Name: "h", Kind: plan.Histogram}, Emitter: em, Attrs: attrs}
	const rows = 137
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixNano()
	w := sink.NewWriter(context.Background(), outs, 16)
	for i := 0; i < rows; i++ {
		at := base + int64(i)*1e9
		w.Gauge(gauge, base, at, float64(i))
		w.Sum(sum, base, at, float64(i)+0.5)
		w.Histogram(hist, base, at, &engine.Hist{Count: uint64(i), Sum: float64(i), Min: 1, Max: 1, Buckets: []uint64{uint64(i), 0}, Bounds: []float64{5}})
		rec := &engine.LogRecord{Time: at, Emitter: em, SeverityText: "INFO", SeverityNumber: 9, Body: "line", Attrs: attrs}
		if i%2 == 1 {
			rec.Body, rec.EventName = "", "device.app.lifecycle"
		}
		w.Log(rec)
		w.Span(&engine.Span{Start: at, Duration: 5e6, TraceID: [16]byte{1, byte(i)}, SpanID: [8]byte{2, byte(i)}, Name: "op", Kind: engine.SpanServer, Emitter: em, Attrs: attrs})
	}
	w.Flush()
	for _, o := range outs {
		o.Close()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the exporters did not finish")
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.bad) > 0 {
		t.Fatalf("the endpoint could not read %d requests: %v", len(srv.bad), srv.bad[0])
	}
	wantRes := map[string]any{"service.name": "checkout", "k8s.pod.restart_count": int64(2)}
	wantAttrs := map[string]any{"http.response.status_code": int64(200)}

	seen := map[string]map[uint64]float64{"g": {}, "s": {}, "h": {}}
	for _, req := range srv.metrics {
		for _, rm := range req.ResourceMetrics {
			if got := plainAttrs(rm.Resource.Attributes); !reflect.DeepEqual(got, wantRes) || len(rm.Resource.Attributes) != 2 {
				t.Fatalf("a metric resource is %v", rm.Resource.Attributes)
			}
			for _, sm := range rm.ScopeMetrics {
				if sm.Scope.Name != "scope" || sm.Scope.Version != "0.1" {
					t.Fatalf("a metric scope is %v", sm.Scope)
				}
				for _, m := range sm.Metrics {
					switch d := m.Data.(type) {
					case *metricspb.Metric_Gauge:
						for _, p := range d.Gauge.DataPoints {
							if _, isInt := p.Value.(*metricspb.NumberDataPoint_AsInt); !isInt || !reflect.DeepEqual(plainAttrs(p.Attributes), wantAttrs) || p.StartTimeUnixNano != uint64(base) {
								t.Fatalf("a gauge point is %v", p)
							}
							seen[m.Name][p.TimeUnixNano] = float64(p.GetAsInt())
						}
					case *metricspb.Metric_Sum:
						if !d.Sum.IsMonotonic || d.Sum.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
							t.Fatalf("the sum is %v", d.Sum)
						}
						for _, p := range d.Sum.DataPoints {
							seen[m.Name][p.TimeUnixNano] = p.GetAsDouble()
						}
					case *metricspb.Metric_Histogram:
						for _, p := range d.Histogram.DataPoints {
							if len(p.BucketCounts) != 2 || p.BucketCounts[0] != p.Count || !reflect.DeepEqual(p.ExplicitBounds, []float64{5}) {
								t.Fatalf("a histogram point is %v", p)
							}
							seen[m.Name][p.TimeUnixNano] = float64(p.Count)
						}
					}
				}
			}
		}
	}
	for name, add := range map[string]float64{"g": 0, "s": 0.5, "h": 0} {
		if len(seen[name]) != rows {
			t.Errorf("metric %s: %d points arrived; want %d", name, len(seen[name]), rows)
		}
		for i := 0; i < rows; i++ {
			if got, ok := seen[name][uint64(base+int64(i)*1e9)]; !ok || got != float64(i)+add {
				t.Errorf("metric %s: point %d arrived as %v, %v", name, i, got, ok)
				break
			}
		}
	}

	lines, events := 0, 0
	for _, req := range srv.logs {
		for _, rl := range req.ResourceLogs {
			if got := plainAttrs(rl.Resource.Attributes); !reflect.DeepEqual(got, wantRes) {
				t.Fatalf("a log resource is %v", got)
			}
			for _, sl := range rl.ScopeLogs {
				for _, rec := range sl.LogRecords {
					if !reflect.DeepEqual(plainAttrs(rec.Attributes), wantAttrs) {
						t.Fatalf("a log record's attributes are %v", rec.Attributes)
					}
					switch {
					case rec.EventName == "device.app.lifecycle" && rec.Body == nil:
						events++
					case rec.EventName == "" && rec.Body.GetStringValue() == "line":
						lines++
					default:
						t.Fatalf("a log record is %v", rec)
					}
				}
			}
		}
	}
	if lines != (rows+1)/2 || events != rows/2 {
		t.Errorf("%d log lines and %d events arrived; want %d and %d", lines, events, (rows+1)/2, rows/2)
	}

	spans := map[string]bool{}
	for _, req := range srv.traces {
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					if len(sp.TraceId) != 16 || len(sp.SpanId) != 8 || len(sp.ParentSpanId) != 0 || sp.EndTimeUnixNano-sp.StartTimeUnixNano != 5e6 ||
						!reflect.DeepEqual(plainAttrs(sp.Attributes), wantAttrs) || sp.Kind.String() != "SPAN_KIND_SERVER" {
						t.Fatalf("a span is %v", sp)
					}
					spans[string(sp.SpanId)] = true
				}
			}
		}
	}
	if len(spans) != rows {
		t.Errorf("%d spans arrived; want %d", len(spans), rows)
	}
	for _, o := range outs {
		if free, size := o.Pool.Stats(); free != size {
			t.Errorf("%s: %d of %d blocks are back in the pool", o.Table, free, size)
		}
	}
}
