package sink

import (
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/plan"

	"github.com/ClickHouse/ch-go/proto"
)

// Aggregation temporalities, as OTLP numbers them.
const (
	temporalityDelta      = 1
	temporalityCumulative = 2
)

// MetricColumns is a block of metric data points of one kind, for the gauge,
// sum or histogram table.
type MetricColumns struct {
	base
	table Table

	resource     attrColumn
	scopeName    proto.ColStr
	scopeVersion proto.ColStr
	serviceName  *proto.ColLowCardinality[string]
	metricName   *proto.ColLowCardinality[string]
	description  proto.ColStr
	unit         proto.ColStr
	attributes   attrColumn
	startTime    timeColumn
	time         timeColumn

	// Gauge and sum.
	value proto.ColFloat64
	// Sum and histogram.
	temporality proto.ColInt32
	// Sum.
	monotonic proto.ColBool
	// Histogram.
	count        proto.ColUInt64
	sum          proto.ColFloat64
	min          proto.ColFloat64
	max          proto.ColFloat64
	bucketCounts *proto.ColArr[uint64]
	bounds       *proto.ColArr[float64]
	bucketData   *proto.ColUInt64
	boundData    *proto.ColFloat64

	// series is the series of each row. The OTLP exporter reads a row's
	// identity from it, which costs nothing, where reading it back out of
	// the columns would copy every string.
	series []*plan.Series
}

// NewMetricColumns makes an empty block for one of the metric tables.
func NewMetricColumns(t Table, l Layout) *MetricColumns {
	c := &MetricColumns{
		table:       t,
		resource:    newAttrColumn(),
		serviceName: lowCardinality(),
		metricName:  lowCardinality(),
		attributes:  newAttrColumn(),
	}
	c.startTime.init(l.Time)
	c.time.init(l.Time)
	cols := []proto.Column{
		c.resource.col,
		&c.scopeName,
		&c.scopeVersion,
		c.serviceName,
		c.metricName,
		&c.description,
		&c.unit,
		c.attributes.col,
		c.startTime.column(),
		c.time.column(),
	}
	switch t {
	case Gauge:
		cols = append(cols, &c.value)
	case Sum:
		cols = append(cols, &c.value, &c.temporality, &c.monotonic)
	case Histogram:
		c.bucketData, c.boundData = new(proto.ColUInt64), new(proto.ColFloat64)
		c.bucketCounts = proto.NewArray[uint64](c.bucketData)
		c.bounds = proto.NewArray[float64](c.boundData)
		cols = append(cols, &c.count, &c.sum, c.bucketCounts, c.bounds, &c.min, &c.max, &c.temporality)
	default:
		panic("sink: " + t.String() + " is not a metric table")
	}
	c.setColumns(columns(t, l), cols)
	return c
}

// Reset empties the block.
func (c *MetricColumns) Reset() {
	c.base.Reset()
	clear(c.series)
	c.series = c.series[:0]
}

// Rows returns the number of points in the block.
func (c *MetricColumns) Rows() int { return len(c.series) }

// FirstTimestamp returns the time of the first point.
func (c *MetricColumns) FirstTimestamp() time.Time { return c.time.time(0) }

// LastTimestamp returns the time of the last point.
func (c *MetricColumns) LastTimestamp() time.Time { return c.time.time(c.time.rows() - 1) }

// identity appends the columns every metric table shares.
func (c *MetricColumns) identity(s *plan.Series, start, ts int64) {
	e, m := s.Emitter, s.Metric
	c.resource.append(e.Resource)
	c.scopeName.Append(e.ScopeName)
	c.scopeVersion.Append(e.ScopeVersion)
	c.serviceName.Values = append(c.serviceName.Values, e.Service)
	c.metricName.Values = append(c.metricName.Values, m.Name)
	c.description.Append(m.Description)
	c.unit.Append(m.UnitStr)
	c.attributes.append(s.Attrs)
	c.startTime.append(start)
	c.time.append(ts)
	c.series = append(c.series, s)
}

// AppendGauge adds a gauge point.
func (c *MetricColumns) AppendGauge(s *plan.Series, start, ts int64, v float64) {
	c.identity(s, start, ts)
	c.value = append(c.value, v)
}

// AppendSum adds a cumulative sum point.
func (c *MetricColumns) AppendSum(s *plan.Series, start, ts int64, v float64) {
	c.identity(s, start, ts)
	c.value = append(c.value, v)
	c.temporality = append(c.temporality, temporalityCumulative)
	c.monotonic = append(c.monotonic, s.Metric.Monotonic)
}

// AppendHistogram adds a cumulative histogram point.
func (c *MetricColumns) AppendHistogram(s *plan.Series, start, ts int64, h *engine.Hist) {
	c.identity(s, start, ts)
	c.count = append(c.count, h.Count)
	c.sum = append(c.sum, h.Sum)
	c.min = append(c.min, h.Min)
	c.max = append(c.max, h.Max)
	*c.bucketData = append(*c.bucketData, h.Buckets...)
	c.bucketCounts.Offsets = append(c.bucketCounts.Offsets, uint64(len(*c.bucketData)))
	*c.boundData = append(*c.boundData, h.Bounds...)
	c.bounds.Offsets = append(c.bounds.Offsets, uint64(len(*c.boundData)))
	c.temporality = append(c.temporality, temporalityCumulative)
}

// ReadMetricRow implements block.MetricsReader.
func (c *MetricColumns) ReadMetricRow(i int, dst *block.MetricRow) {
	s := c.series[i]
	e, m := s.Emitter, s.Metric
	dst.ServiceName = e.Service
	dst.ResourceAttrs = appendKV(dst.ResourceAttrs[:0], e.Resource)
	dst.ScopeName = e.ScopeName
	dst.ScopeVersion = e.ScopeVersion
	dst.Name = m.Name
	dst.Description = m.Description
	dst.Unit = m.UnitStr
	dst.Attrs = appendKV(dst.Attrs[:0], s.Attrs)
	dst.StartTime = time.Unix(0, c.startTime.nanos(i))
	dst.Time = time.Unix(0, c.time.nanos(i))
	dst.Int = m.Int
	dst.Value, dst.Monotonic, dst.Temporality = 0, false, 0
	dst.Count, dst.Sum, dst.Min, dst.Max = 0, 0, 0, 0
	dst.BucketCounts, dst.ExplicitBounds = dst.BucketCounts[:0], dst.ExplicitBounds[:0]

	switch c.table {
	case Gauge:
		dst.Kind = block.MetricGauge
		dst.Value = c.value[i]
	case Sum:
		dst.Kind = block.MetricSum
		dst.Value = c.value[i]
		dst.Monotonic = c.monotonic[i]
		dst.Temporality = c.temporality[i]
	case Histogram:
		dst.Kind = block.MetricHistogram
		dst.Count, dst.Sum, dst.Min, dst.Max = c.count[i], c.sum[i], c.min[i], c.max[i]
		dst.Temporality = c.temporality[i]
		lo, hi := arrayRow(c.bucketCounts.Offsets, i)
		dst.BucketCounts = append(dst.BucketCounts, (*c.bucketData)[lo:hi]...)
		lo, hi = arrayRow(c.bounds.Offsets, i)
		dst.ExplicitBounds = append(dst.ExplicitBounds, (*c.boundData)[lo:hi]...)
	}
}

// arrayRow returns the range of an array column's data that row i holds.
func arrayRow(offsets proto.ColUInt64, i int) (lo, hi int) {
	if i > 0 {
		lo = int(offsets[i-1])
	}
	return lo, int(offsets[i])
}
