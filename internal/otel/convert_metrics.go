package otel

import (
	"clickcannon/internal/block"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// metricsGroupKey identifies one (resource, scope) group, as tracesGroupKey
// does for spans.
type metricsGroupKey struct {
	scalar uint64
	res    kvSetHash
}

// metricKey identifies one metric within a (resource, scope) group. Rows that
// agree on all of it are data points of the same OTLP metric.
type metricKey struct {
	name        string
	unit        string
	description string
	kind        block.MetricKind
	monotonic   bool
	temporality int32
}

type metricsGroup struct {
	sm      *metricspb.ScopeMetrics
	metrics map[metricKey]*metricspb.Metric
}

// metricsBuilder groups metric rows, one data point each, into OTLP
// ResourceMetrics: by resource and scope, then by metric, so the points of
// one metric travel together as they do from a real exporter.
type metricsBuilder struct {
	groups map[metricsGroupKey]*metricsGroup
	order  []*metricspb.ResourceMetrics
	count  int
	// types restores the types of attribute values; nil exports strings.
	types AttrTypes
}

func newMetricsBuilder() *metricsBuilder {
	return &metricsBuilder{groups: make(map[metricsGroupKey]*metricsGroup)}
}

func (b *metricsBuilder) len() int { return b.count }

func (b *metricsBuilder) add(r *block.MetricRow) {
	// See logsBuilder.add for the delimiter rationale.
	scalar := fnvStr(fnvOffset64, r.ServiceName)
	scalar = (scalar ^ 0x01) * fnvPrime64
	scalar = fnvStr(scalar, r.ScopeName)
	scalar = (scalar ^ 0x03) * fnvPrime64
	scalar = fnvStr(scalar, r.ScopeVersion)
	key := metricsGroupKey{scalar: scalar, res: hashKVSet(r.ResourceAttrs)}

	g := b.groups[key]
	if g == nil {
		g = &metricsGroup{
			sm:      &metricspb.ScopeMetrics{Scope: &commonpb.InstrumentationScope{Name: r.ScopeName, Version: r.ScopeVersion}},
			metrics: make(map[metricKey]*metricspb.Metric),
		}
		b.groups[key] = g
		b.order = append(b.order, &metricspb.ResourceMetrics{
			Resource:     buildResource(r.ServiceName, r.ResourceAttrs, b.types),
			ScopeMetrics: []*metricspb.ScopeMetrics{g.sm},
		})
	}

	mk := metricKey{name: r.Name, unit: r.Unit, description: r.Description, kind: r.Kind, monotonic: r.Monotonic, temporality: r.Temporality}
	m := g.metrics[mk]
	if m == nil {
		m = &metricspb.Metric{Name: r.Name, Description: r.Description, Unit: r.Unit}
		switch r.Kind {
		case block.MetricGauge:
			m.Data = &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{}}
		case block.MetricSum:
			m.Data = &metricspb.Metric_Sum{Sum: &metricspb.Sum{
				AggregationTemporality: metricspb.AggregationTemporality(r.Temporality),
				IsMonotonic:            r.Monotonic,
			}}
		case block.MetricHistogram:
			m.Data = &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
				AggregationTemporality: metricspb.AggregationTemporality(r.Temporality),
			}}
		default:
			return
		}
		g.metrics[mk] = m
		g.sm.Metrics = append(g.sm.Metrics, m)
	}

	attrs := attrsFromKV(r.Attrs, b.types)
	start, ts := nano(r.StartTime), nano(r.Time)
	switch d := m.Data.(type) {
	case *metricspb.Metric_Gauge:
		d.Gauge.DataPoints = append(d.Gauge.DataPoints, numberPoint(r, attrs, start, ts))
	case *metricspb.Metric_Sum:
		d.Sum.DataPoints = append(d.Sum.DataPoints, numberPoint(r, attrs, start, ts))
	case *metricspb.Metric_Histogram:
		p := &metricspb.HistogramDataPoint{
			Attributes:        attrs,
			StartTimeUnixNano: start,
			TimeUnixNano:      ts,
			Count:             r.Count,
			// The row's slices are reused for the next row; the point keeps
			// its own.
			BucketCounts:   append([]uint64(nil), r.BucketCounts...),
			ExplicitBounds: append([]float64(nil), r.ExplicitBounds...),
		}
		sum := r.Sum
		p.Sum = &sum
		if r.Count > 0 {
			lo, hi := r.Min, r.Max
			p.Min, p.Max = &lo, &hi
		}
		d.Histogram.DataPoints = append(d.Histogram.DataPoints, p)
	}
	b.count++
}

func numberPoint(r *block.MetricRow, attrs []*commonpb.KeyValue, start, ts uint64) *metricspb.NumberDataPoint {
	p := &metricspb.NumberDataPoint{Attributes: attrs, StartTimeUnixNano: start, TimeUnixNano: ts}
	if r.Int {
		p.Value = &metricspb.NumberDataPoint_AsInt{AsInt: int64(r.Value)}
	} else {
		p.Value = &metricspb.NumberDataPoint_AsDouble{AsDouble: r.Value}
	}
	return p
}

func (b *metricsBuilder) build() *colmetricspb.ExportMetricsServiceRequest {
	return &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: b.order}
}

func (b *metricsBuilder) reset() {
	clear(b.groups)
	b.order = b.order[:0]
	b.count = 0
}
