package sink

import (
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/plan"

	"github.com/ClickHouse/ch-go/proto"
)

// LogColumns is a block of log records and events, for the logs table.
type LogColumns struct {
	base
	hasEventName bool

	timestamp      timeColumn
	traceID        proto.ColStr
	spanID         proto.ColStr
	traceFlags     proto.ColUInt8
	severityText   *proto.ColLowCardinality[string]
	severityNumber proto.ColUInt8
	serviceName    *proto.ColLowCardinality[string]
	body           proto.ColStr
	resource       attrColumn
	scopeName      proto.ColStr
	scopeVersion   *proto.ColLowCardinality[string]
	attributes     attrColumn
	eventName      proto.ColStr

	// emitters is the emitter of each row, and eventNames its event name,
	// kept for the OTLP exporter (see MetricColumns.series).
	emitters   []*plan.Emitter
	eventNames []string
}

// NewLogColumns makes an empty block for the logs table.
func NewLogColumns(l Layout) *LogColumns {
	c := &LogColumns{
		hasEventName: l.EventName,
		severityText: lowCardinality(),
		serviceName:  lowCardinality(),
		resource:     newAttrColumn(),
		scopeVersion: lowCardinality(),
		attributes:   newAttrColumn(),
	}
	c.timestamp.init(l.Time)
	cols := []proto.Column{
		c.timestamp.column(),
		&c.traceID,
		&c.spanID,
		&c.traceFlags,
		c.severityText,
		&c.severityNumber,
		c.serviceName,
		&c.body,
		c.resource.col,
		&c.scopeName,
		c.scopeVersion,
		c.attributes.col,
	}
	if l.EventName {
		cols = append(cols, &c.eventName)
	}
	c.setColumns(columns(Logs, l), cols)
	return c
}

// Reset empties the block.
func (c *LogColumns) Reset() {
	c.base.Reset()
	clear(c.emitters)
	c.emitters = c.emitters[:0]
	clear(c.eventNames)
	c.eventNames = c.eventNames[:0]
}

// Rows returns the number of records in the block.
func (c *LogColumns) Rows() int { return len(c.emitters) }

// FirstTimestamp returns the time of the first record.
func (c *LogColumns) FirstTimestamp() time.Time { return c.timestamp.time(0) }

// LastTimestamp returns the time of the last record.
func (c *LogColumns) LastTimestamp() time.Time { return c.timestamp.time(c.timestamp.rows() - 1) }

// Append adds a record.
func (c *LogColumns) Append(r *engine.LogRecord) {
	e := r.Emitter
	c.timestamp.append(r.Time)
	if r.HasSpan {
		appendHex(&c.traceID, r.TraceID[:])
		appendHex(&c.spanID, r.SpanID[:])
	} else {
		c.traceID.Append("")
		c.spanID.Append("")
	}
	c.traceFlags = append(c.traceFlags, r.TraceFlags)
	c.severityText.Values = append(c.severityText.Values, r.SeverityText)
	c.severityNumber = append(c.severityNumber, r.SeverityNumber)
	c.serviceName.Values = append(c.serviceName.Values, e.Service)
	c.body.Append(r.Body)
	c.resource.append(e.Resource)
	c.scopeName.Append(e.ScopeName)
	c.scopeVersion.Values = append(c.scopeVersion.Values, e.ScopeVersion)
	c.attributes.append(r.Attrs)
	if c.hasEventName {
		c.eventName.Append(r.EventName)
	}
	c.emitters = append(c.emitters, e)
	c.eventNames = append(c.eventNames, r.EventName)
}

// ReadLogRow implements block.LogsReader.
func (c *LogColumns) ReadLogRow(i int, dst *block.LogRow) {
	e := c.emitters[i]
	dst.Timestamp = time.Unix(0, c.timestamp.nanos(i))
	dst.TraceID = c.traceID.Row(i)
	dst.SpanID = c.spanID.Row(i)
	dst.TraceFlags = uint32(c.traceFlags[i])
	dst.SeverityText = c.severityText.Values[i]
	dst.SeverityNumber = int32(c.severityNumber[i])
	dst.ServiceName = e.Service
	dst.Body = c.body.Row(i)
	dst.ResourceSchemaURL = ""
	dst.ResourceAttrs = appendKV(dst.ResourceAttrs[:0], e.Resource)
	dst.ScopeSchemaURL = ""
	dst.ScopeName = e.ScopeName
	dst.ScopeVersion = e.ScopeVersion
	dst.ScopeAttrs = dst.ScopeAttrs[:0]
	dst.LogAttrs = block.MapRowKV(dst.LogAttrs[:0], c.attributes.col, i)
	dst.EventName = c.eventNames[i]
}
