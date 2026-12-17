package tracesim

import (
	"strconv"

	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/world"
)

// This file writes the log records of the simulated services: the lines the
// topology gives an operation, the request logs each language's framework
// writes on its own, warnings about slow and failed calls, error logs with
// their exceptions, and the exception events of the conventions.
//
// Each language logs in its own way, as its real logging bridge does: the
// severity names differ, .NET keeps the message template and its values as
// attributes, Python says which line of code logged, Go logs a fixed message
// with the details as attributes.

// Levels, as indexes into the per-language severity names.
const (
	lvInfo = iota
	lvWarn
	lvError
)

// eventSeverity names the severity of an event record.
var eventSeverity = [...]string{"INFO", "WARN", "ERROR"}

// uvicornAccess is where uvicorn writes its access log from.
var uvicornAccess = kv.Set{
	{Key: "code.file.path", Value: "/usr/local/lib/python3.12/site-packages/uvicorn/protocols/http/httptools_impl.py"},
	{Key: "code.function.name", Value: "send"},
	{Key: "code.line.number", Value: "483"},
}

// record adds a log record written inside a span. Its attributes are
// everything added to the trace's attributes since mark.
func (sh *Shard) record(mark int, em *plan.Emitter, si *svcInfo, level int, body string, at int64, span spanCtx) {
	b := sh.buf
	b.logs = append(b.logs, engine.LogRecord{
		Time: at, Emitter: em,
		SeverityText: si.sev[level], SeverityNumber: severityNumber[level],
		Body:    body,
		Attrs:   b.attrs[mark:len(b.attrs):len(b.attrs)],
		TraceID: sh.traceID, SpanID: span.id, HasSpan: span.has, TraceFlags: 1,
	})
	if at > b.end {
		b.end = at
	}
}

// event adds an event record: a log record with an event name and no body,
// written by the instrumentation that made the span.
func (sh *Shard) event(em *plan.Emitter, name string, level int, at int64, span spanCtx, attrs kv.Set) {
	b := sh.buf
	b.logs = append(b.logs, engine.LogRecord{
		Time: at, Emitter: em,
		SeverityText: eventSeverity[level], SeverityNumber: severityNumber[level],
		EventName: name,
		Attrs:     attrs,
		TraceID:   sh.traceID, SpanID: span.id, HasSpan: span.has, TraceFlags: 1,
	})
	if at > b.end {
		b.end = at
	}
}

// appLog writes one of an operation's own log lines.
func (sh *Shard) appLog(op *opInfo, pod *podInfo, l *logLine, at int64, span spanCtx) {
	b := sh.buf
	mark := len(b.attrs)
	b.attrs = append(b.attrs, l.attrs...)
	for _, v := range l.vars {
		sh.attr(v.key, sh.req.get(v.name))
	}
	body := l.tmpl.String()
	if !l.tmpl.Plain {
		sh.ctx.Time = at
		sh.ctx.Reset()
		sh.scratch = l.tmpl.Render(sh.scratch[:0], &sh.ctx)
		body = string(sh.scratch)
	}
	sh.record(mark, op.svc.logApp[pod.index], op.svc, lvInfo, body, at, span)
}

// handled warns that a step failed and the operation carried on.
func (sh *Shard) handled(st, cause *stepInfo, pod *podInfo, at int64, span spanCtx) {
	si := st.op.svc
	mark := len(sh.buf.attrs)
	body := st.desc + " failed, continuing without it: " + cause.exc.msg
	if si.svc.Lang.ID == "go" {
		sh.attr("error", cause.exc.msg)
		body = st.desc + " failed, continuing without it"
	}
	sh.record(mark, si.logApp[pod.index], si, lvWarn, body, at, span)
}

// slow warns that a call took much longer than it usually does.
func (sh *Shard) slow(st *stepInfo, pod *podInfo, d, at int64, span spanCtx) {
	si := st.op.svc
	mark := len(sh.buf.attrs)
	ms := d / 1e6
	buf := sh.scratch[:0]
	if st.kind == world.StepDB {
		buf = append(buf, "slow query ("...)
		buf = strconv.AppendInt(buf, ms, 10)
		buf = append(buf, " ms): "...)
		if q := st.st.DB.Statement; q != "" {
			buf = append(buf, q...)
		} else {
			buf = append(buf, st.name...)
		}
	} else {
		buf = append(buf, "slow response from "...)
		buf = append(buf, st.desc...)
		buf = append(buf, ": "...)
		buf = strconv.AppendInt(buf, ms, 10)
		buf = append(buf, " ms"...)
	}
	sh.scratch = buf
	sh.record(mark, si.logApp[pod.index], si, lvWarn, string(buf), at, span)
}

// appendMillis appends a duration in milliseconds with the given number of
// decimals.
func appendMillis(dst []byte, ns int64, decimals int) []byte {
	return strconv.AppendFloat(dst, float64(ns)/1e6, 'f', decimals, 64)
}

// appendTarget appends the path and query string of a request.
func appendTarget(dst []byte, in *inbound) []byte {
	dst = append(dst, in.path...)
	if in.query != "" {
		dst = append(dst, '?')
		dst = append(dst, in.query...)
	}
	return dst
}

// dotnetRequest appends how ASP.NET Core names a request in its request
// logs, and adds the attributes its message template carries.
func (sh *Shard) dotnetRequest(dst []byte, op *opInfo, in *inbound) []byte {
	protocol, method, path := "HTTP/1.1", op.op.Method, in.path
	if op.op.Kind == world.OpGRPC {
		protocol, method, path = "HTTP/2", "POST", "/"+op.op.Name
	}
	host := op.host + ":" + op.port
	sh.attr("Protocol", protocol)
	sh.attr("Method", method)
	sh.attr("Scheme", "http")
	sh.attr("Host", host)
	sh.attr("Path", path)
	dst = append(dst, protocol...)
	dst = append(dst, ' ')
	dst = append(dst, method...)
	dst = append(dst, " http://"...)
	dst = append(dst, host...)
	dst = append(dst, path...)
	if in.query != "" {
		dst = append(dst, '?')
		dst = append(dst, in.query...)
	}
	return dst
}

// requestStarting writes what a framework logs when a request arrives.
func (sh *Shard) requestStarting(op *opInfo, pod *podInfo, in *inbound, at int64, span spanCtx) {
	si := op.svc
	if si.svc.Lang.ID != "dotnet" || op.op.Kind == world.OpConsumer {
		return
	}
	mark := len(sh.buf.attrs)
	buf := append(sh.scratch[:0], "Request starting "...)
	buf = sh.dotnetRequest(buf, op, in)
	if op.op.Kind == world.OpGRPC {
		buf = append(buf, " - application/grpc -"...)
	} else {
		buf = append(buf, " - - -"...)
	}
	sh.scratch = buf
	sh.record(mark, si.logFw[logAccess][pod.index], si, lvInfo, string(buf), at, span)
}

// requestFinished writes what the service's framework logs when a request is
// done: the request log, where the language has one, and the error log of a
// failed request. e is the exception the request failed with, nil if it
// succeeded.
func (sh *Shard) requestFinished(op *opInfo, pod *podInfo, in *inbound, at, end int64, span spanCtx, peerAddr, peerPort string, e *exc) {
	si := op.svc
	b := sh.buf
	kind := op.op.Kind
	failed := e != nil
	i := pod.index

	// The status the request log shows, and the size of the response.
	status := ""
	var size int64
	if kind == world.OpHTTP {
		status = op.okAttrs[0].Value
		typical := 2600.0
		if op.op.Method != "GET" {
			typical = 240
		}
		if failed {
			status, typical = op.failure.Code, 140
		}
		size = int64(sh.rng.LogNorm(typical, 0.6)) + 2
	}

	switch si.svc.Lang.ID {
	case "dotnet":
		if kind != world.OpConsumer {
			mark := len(b.attrs)
			buf := append(sh.scratch[:0], "Request finished "...)
			buf = sh.dotnetRequest(buf, op, in)
			// A gRPC call answers 200 whatever its own status is.
			code, content := "200", "application/grpc"
			if kind == world.OpHTTP {
				code, content = status, "application/json; charset=utf-8"
			}
			buf = append(buf, " - "...)
			buf = append(buf, code...)
			buf = append(buf, " - "...)
			buf = append(buf, content...)
			buf = append(buf, ' ')
			n := len(buf)
			buf = appendMillis(buf, end-at, 4)
			sh.attr("StatusCode", code)
			sh.attr("ElapsedMilliseconds", string(buf[n:]))
			buf = append(buf, "ms"...)
			sh.scratch = buf
			sh.record(mark, si.logFw[logAccess][i], si, lvInfo, string(buf), end, span)
		}
		if failed {
			mark := len(b.attrs)
			b.attrs = append(b.attrs, e.attrs...)
			switch kind {
			case world.OpHTTP:
				sh.record(mark, si.logFw[logErrHTTP][i], si, lvError, "An unhandled exception has occurred while executing the request.", end, span)
			case world.OpGRPC:
				sh.record(mark, si.logFw[logErrRPC][i], si, lvError, "Error when executing service method '"+op.rpcMethod+"'.", end, span)
			default:
				sh.record(mark, si.logApp[i], si, lvError, "Error processing message from "+op.op.Consume.Destination+".", end, span)
			}
		}

	case "python":
		if kind == world.OpHTTP {
			mark := len(b.attrs)
			b.attrs = append(b.attrs, uvicornAccess...)
			buf := append(sh.scratch[:0], peerAddr...)
			buf = append(buf, ':')
			buf = append(buf, peerPort...)
			buf = append(buf, " - \""...)
			buf = append(buf, op.op.Method...)
			buf = append(buf, ' ')
			buf = appendTarget(buf, in)
			buf = append(buf, " HTTP/1.1\" "...)
			buf = append(buf, status...)
			sh.scratch = buf
			sh.record(mark, si.logFw[logAccess][i], si, lvInfo, string(buf), end, span)
		}
		if failed {
			mark := len(b.attrs)
			b.attrs = append(b.attrs, e.attrs...)
			switch kind {
			case world.OpHTTP:
				sh.record(mark, si.logFw[logErrHTTP][i], si, lvError, "Exception in ASGI application\n", end, span)
			case world.OpGRPC:
				sh.record(mark, si.logFw[logErrRPC][i], si, lvError, "Exception calling application: "+e.msg, end, span)
			default:
				sh.record(mark, si.logApp[i], si, lvError, "failed to process message from "+op.op.Consume.Destination+": "+e.msg, end, span)
			}
		}

	case "nodejs":
		if kind == world.OpHTTP {
			mark := len(b.attrs)
			buf := append(sh.scratch[:0], op.op.Method...)
			buf = append(buf, ' ')
			buf = appendTarget(buf, in)
			buf = append(buf, ' ')
			buf = append(buf, status...)
			buf = append(buf, ' ')
			buf = strconv.AppendInt(buf, size, 10)
			buf = append(buf, " - "...)
			buf = appendMillis(buf, end-at, 3)
			buf = append(buf, " ms"...)
			sh.scratch = buf
			sh.record(mark, si.logApp[i], si, lvInfo, string(buf), end, span)
		}
		if failed {
			mark := len(b.attrs)
			b.attrs = append(b.attrs, e.attrs...)
			sh.record(mark, si.logApp[i], si, lvError, e.msg, end, span)
		}

	case "go":
		// Go services log a fixed message with the details as attributes,
		// at a level that follows the outcome.
		level := lvInfo
		if failed {
			level = lvError
		}
		mark := len(b.attrs)
		switch kind {
		case world.OpHTTP:
			sh.attr("method", op.op.Method)
			sh.scratch = appendTarget(sh.scratch[:0], in)
			sh.attr("path", string(sh.scratch))
			sh.attr("status", status)
			sh.attr("bytes", strconv.FormatInt(size, 10))
			sh.scratch = appendMillis(sh.scratch[:0], end-at, 3)
			sh.attr("duration_ms", string(sh.scratch))
			sh.attr("remote_addr", peerAddr+":"+peerPort)
			if failed {
				sh.attr("error", e.msg)
			}
			sh.record(mark, si.logApp[i], si, level, "request completed", end, span)
		case world.OpGRPC:
			sh.attr("protocol", "grpc")
			sh.attr("grpc.component", "server")
			sh.attr("grpc.service", op.op.RPCService)
			sh.attr("grpc.method", op.op.RPCMethod)
			sh.attr("grpc.method_type", "unary")
			sh.attr("peer.address", peerAddr+":"+peerPort)
			sh.scratch = appendMillis(sh.scratch[:0], end-at, 3)
			sh.attr("grpc.time_ms", string(sh.scratch))
			if failed {
				sh.attr("grpc.code", "Internal")
				sh.attr("grpc.error", "rpc error: code = Internal desc = "+e.msg)
			} else {
				sh.attr("grpc.code", "OK")
			}
			sh.record(mark, si.logApp[i], si, level, "finished call", end, span)
		default:
			if failed {
				sh.attr("destination", op.op.Consume.Destination)
				sh.attr("error", e.msg)
				sh.record(mark, si.logApp[i], si, lvError, "message processing failed", end, span)
			}
		}

	case "java":
		if !failed {
			return
		}
		mark := len(b.attrs)
		b.attrs = append(b.attrs, e.attrs...)
		switch kind {
		case world.OpHTTP:
			body := "Servlet.service() for servlet [dispatcherServlet] in context with path [] threw exception [Request processing failed: " + e.typ + ": " + e.msg + "] with root cause"
			sh.record(mark, si.logFw[logErrHTTP][i], si, lvError, body, end, span)
		case world.OpGRPC:
			buf := append(sh.scratch[:0], "Exception while executing runnable io.grpc.internal.ServerImpl$JumpToApplicationThreadServerStreamListener$1HalfClosed@"...)
			var id [8]byte
			sh.rng.Hex(id[:])
			buf = append(buf, id[:]...)
			sh.scratch = buf
			sh.record(mark, si.logFw[logErrRPC][i], si, lvError, string(buf), end, span)
		default:
			body := "Execution of Rabbit message listener failed."
			if m := in.msg; op.kafka && m != nil {
				body = "Backoff FixedBackOff{interval=0, currentAttempts=1, maxAttempts=0} exhausted for " + op.op.Consume.Destination + "-" + m.partition + "@" + m.offset
			}
			sh.record(mark, si.logFw[logErrConsumer][i], si, lvError, body, end, span)
		}
	}
}
