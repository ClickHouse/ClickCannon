package block

import "time"

// MetricKind is the kind of data point a metric row holds.
type MetricKind uint8

// Metric kinds. Each has its own table.
const (
	MetricGauge MetricKind = iota
	MetricSum
	MetricHistogram
)

func (k MetricKind) String() string {
	switch k {
	case MetricGauge:
		return "gauge"
	case MetricSum:
		return "sum"
	case MetricHistogram:
		return "histogram"
	}
	return "unknown"
}

// MetricRow is a neutral view of a single metric data point, in the shape of
// the OpenTelemetry metric tables: one row per point, carrying the identity of
// its metric, resource and scope.
type MetricRow struct {
	Kind          MetricKind
	ServiceName   string
	ResourceAttrs []KV
	ScopeName     string
	ScopeVersion  string
	Name          string
	Description   string
	Unit          string
	Attrs         []KV
	StartTime     time.Time
	Time          time.Time

	// Gauge and sum. Int says the instrument records integers, so the value
	// can be exported as one.
	Value float64
	Int   bool

	// Sum.
	Monotonic bool

	// Sum and histogram: 1 is delta, 2 is cumulative.
	Temporality int32

	// Histogram. BucketCounts has one more entry than ExplicitBounds. The
	// slices are only valid until the next ReadMetricRow call on the same dst.
	Count          uint64
	Sum            float64
	Min            float64
	Max            float64
	BucketCounts   []uint64
	ExplicitBounds []float64
}

// MetricsReader is implemented by any block column set that holds metric rows.
type MetricsReader interface {
	// Rows returns the number of rows currently held.
	Rows() int
	// ReadMetricRow fills dst with the row at index i, reusing dst's slices
	// where possible. All fields of dst are overwritten.
	ReadMetricRow(i int, dst *MetricRow)
}
