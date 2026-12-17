package engine

import (
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
)

// SpanKind is the kind of a span.
type SpanKind uint8

// Span kinds.
const (
	SpanInternal SpanKind = iota
	SpanServer
	SpanClient
	SpanProducer
	SpanConsumer
)

// String returns the kind as the OpenTelemetry Collector's ClickHouse
// exporter writes it.
func (k SpanKind) String() string {
	return [...]string{"Internal", "Server", "Client", "Producer", "Consumer"}[k]
}

// SpanStatus is the status code of a span.
type SpanStatus uint8

// Span statuses.
const (
	StatusUnset SpanStatus = iota
	StatusOk
	StatusError
)

// String returns the status as the ClickHouse exporter writes it.
func (s SpanStatus) String() string {
	return [...]string{"Unset", "Ok", "Error"}[s]
}

// Span is one finished span.
type Span struct {
	// Start is Unix nanoseconds, Duration nanoseconds.
	Start    int64
	Duration int64
	TraceID  [16]byte
	SpanID   [8]byte
	// ParentID is the parent span, when HasParent is set; a root span has
	// none.
	ParentID  [8]byte
	HasParent bool
	Name      string
	Kind      SpanKind
	// Emitter is the service instance and the instrumentation library that
	// made the span.
	Emitter       *plan.Emitter
	Attrs         kv.Set
	Status        SpanStatus
	StatusMessage string
	Events        []SpanEvent
	Links         []SpanLink
}

// SpanEvent is an event recorded on a span.
type SpanEvent struct {
	Time  int64 // Unix nanoseconds
	Name  string
	Attrs kv.Set
}

// SpanLink points from a span to a span of another trace, as a consumer's
// span does to the producer's.
type SpanLink struct {
	TraceID [16]byte
	SpanID  [8]byte
	Attrs   kv.Set
}

// SpanWriter receives spans. A span is only valid during the call.
type SpanWriter interface {
	Span(s *Span)
}
