package sink

import (
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/plan"

	"github.com/ClickHouse/ch-go/proto"
)

// TraceColumns is a block of spans, for the traces table.
type TraceColumns struct {
	base

	timestamp     proto.ColDateTime64
	traceID       proto.ColStr
	spanID        proto.ColStr
	parentSpanID  proto.ColStr
	traceState    proto.ColStr
	spanName      *proto.ColLowCardinality[string]
	spanKind      *proto.ColLowCardinality[string]
	serviceName   *proto.ColLowCardinality[string]
	resource      attrColumn
	scopeName     proto.ColStr
	scopeVersion  proto.ColStr
	attributes    attrColumn
	duration      proto.ColUInt64
	statusCode    *proto.ColLowCardinality[string]
	statusMessage proto.ColStr

	eventTimes    *proto.ColArr[proto.DateTime64]
	eventTimeData *proto.ColDateTime64Raw
	eventNames    *proto.ColArr[string]
	eventNameData *proto.ColLowCardinality[string]
	eventAttrs    attrArray
	linkTraceIDs  *proto.ColArr[string]
	linkTraceData *proto.ColStr
	linkSpanIDs   *proto.ColArr[string]
	linkSpanData  *proto.ColStr
	linkStates    *proto.ColArr[string]
	linkStateData *proto.ColStr
	linkAttrs     attrArray

	// emitters is the emitter of each row, kept for the OTLP exporter (see
	// MetricColumns.series).
	emitters []*plan.Emitter
}

// NewTraceColumns makes an empty block for the traces table.
func NewTraceColumns() *TraceColumns {
	c := &TraceColumns{
		spanName:      lowCardinality(),
		spanKind:      lowCardinality(),
		serviceName:   lowCardinality(),
		resource:      newAttrColumn(),
		attributes:    newAttrColumn(),
		statusCode:    lowCardinality(),
		eventTimeData: new(proto.ColDateTime64Raw),
		eventNameData: lowCardinality(),
		eventAttrs:    newAttrArray(),
		linkTraceData: new(proto.ColStr),
		linkSpanData:  new(proto.ColStr),
		linkStateData: new(proto.ColStr),
		linkAttrs:     newAttrArray(),
	}
	c.timestamp.WithPrecision(proto.PrecisionNano)
	c.eventTimeData.WithPrecision(proto.PrecisionNano)
	c.eventTimes = proto.NewArray[proto.DateTime64](c.eventTimeData)
	c.eventNames = proto.NewArray[string](c.eventNameData)
	c.linkTraceIDs = proto.NewArray[string](c.linkTraceData)
	c.linkSpanIDs = proto.NewArray[string](c.linkSpanData)
	c.linkStates = proto.NewArray[string](c.linkStateData)
	c.setColumns(columns(Traces, DefaultLayout(Traces)), []proto.Column{
		&c.timestamp,
		&c.traceID,
		&c.spanID,
		&c.parentSpanID,
		&c.traceState,
		c.spanName,
		c.spanKind,
		c.serviceName,
		c.resource.col,
		&c.scopeName,
		&c.scopeVersion,
		c.attributes.col,
		&c.duration,
		c.statusCode,
		&c.statusMessage,
		c.eventTimes,
		c.eventNames,
		c.eventAttrs.col,
		c.linkTraceIDs,
		c.linkSpanIDs,
		c.linkStates,
		c.linkAttrs.col,
	})
	return c
}

// Reset empties the block.
func (c *TraceColumns) Reset() {
	c.base.Reset()
	clear(c.emitters)
	c.emitters = c.emitters[:0]
}

// Rows returns the number of spans in the block.
func (c *TraceColumns) Rows() int { return len(c.emitters) }

// FirstTimestamp returns the start time of the first span.
func (c *TraceColumns) FirstTimestamp() time.Time {
	if len(c.timestamp.Data) == 0 {
		return time.Time{}
	}
	return c.timestamp.Data[0].Time(proto.PrecisionNano)
}

// LastTimestamp returns the start time of the last span.
func (c *TraceColumns) LastTimestamp() time.Time {
	if len(c.timestamp.Data) == 0 {
		return time.Time{}
	}
	return c.timestamp.Data[len(c.timestamp.Data)-1].Time(proto.PrecisionNano)
}

// Append adds a span.
func (c *TraceColumns) Append(s *engine.Span) {
	e := s.Emitter
	c.timestamp.Data = append(c.timestamp.Data, proto.DateTime64(s.Start))
	appendHex(&c.traceID, s.TraceID[:])
	appendHex(&c.spanID, s.SpanID[:])
	if s.HasParent {
		appendHex(&c.parentSpanID, s.ParentID[:])
	} else {
		c.parentSpanID.Append("")
	}
	c.traceState.Append("")
	c.spanName.Values = append(c.spanName.Values, s.Name)
	c.spanKind.Values = append(c.spanKind.Values, s.Kind.String())
	c.serviceName.Values = append(c.serviceName.Values, e.Service)
	c.resource.append(e.Resource)
	c.scopeName.Append(e.ScopeName)
	c.scopeVersion.Append(e.ScopeVersion)
	c.attributes.append(s.Attrs)
	d := s.Duration
	if d < 0 {
		d = 0
	}
	c.duration = append(c.duration, uint64(d))
	c.statusCode.Values = append(c.statusCode.Values, s.Status.String())
	c.statusMessage.Append(s.StatusMessage)

	for i := range s.Events {
		ev := &s.Events[i]
		c.eventTimeData.Data = append(c.eventTimeData.Data, proto.DateTime64(ev.Time))
		c.eventNameData.Values = append(c.eventNameData.Values, ev.Name)
		c.eventAttrs.attrs.append(ev.Attrs)
	}
	c.eventTimes.Offsets = append(c.eventTimes.Offsets, uint64(len(c.eventTimeData.Data)))
	c.eventNames.Offsets = append(c.eventNames.Offsets, uint64(len(c.eventNameData.Values)))
	c.eventAttrs.end()

	for i := range s.Links {
		l := &s.Links[i]
		appendHex(c.linkTraceData, l.TraceID[:])
		appendHex(c.linkSpanData, l.SpanID[:])
		c.linkStateData.Append("")
		c.linkAttrs.attrs.append(l.Attrs)
	}
	c.linkTraceIDs.Offsets = append(c.linkTraceIDs.Offsets, uint64(c.linkTraceData.Rows()))
	c.linkSpanIDs.Offsets = append(c.linkSpanIDs.Offsets, uint64(c.linkSpanData.Rows()))
	c.linkStates.Offsets = append(c.linkStates.Offsets, uint64(c.linkStateData.Rows()))
	c.linkAttrs.end()

	c.emitters = append(c.emitters, e)
}

// ReadTraceRow implements block.TracesReader.
func (c *TraceColumns) ReadTraceRow(i int, dst *block.TraceRow) {
	e := c.emitters[i]
	dst.Timestamp = c.timestamp.Data[i].Time(proto.PrecisionNano)
	dst.TraceID = c.traceID.Row(i)
	dst.SpanID = c.spanID.Row(i)
	dst.ParentSpanID = c.parentSpanID.Row(i)
	dst.TraceState = c.traceState.Row(i)
	dst.SpanName = c.spanName.Values[i]
	dst.SpanKind = c.spanKind.Values[i]
	dst.ServiceName = e.Service
	dst.ResourceAttrs = appendKV(dst.ResourceAttrs[:0], e.Resource)
	dst.ScopeName = e.ScopeName
	dst.ScopeVersion = e.ScopeVersion
	dst.SpanAttrs = block.MapRowKV(dst.SpanAttrs[:0], c.attributes.col, i)
	dst.Duration = c.duration[i]
	dst.StatusCode = c.statusCode.Values[i]
	dst.StatusMessage = c.statusMessage.Row(i)
	dst.Events = block.ReadEvents(dst.Events[:0], c.eventTimes, c.eventNames, c.eventAttrs.col, i)
	dst.Links = block.ReadLinks(dst.Links[:0], c.linkTraceIDs, c.linkSpanIDs, c.linkStates, c.linkAttrs.col, i)
}
