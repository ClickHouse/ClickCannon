package tracesim

import (
	"encoding/binary"
	"math"
	"slices"
	"strconv"

	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// Shard is one independent stream of requests. A shard is not safe for
// concurrent use; different shards may run on different goroutines.
//
// What a shard generates for a second depends only on the generator's seed,
// the shard's index and that second, so a run produces the same traces
// however its shards are spread over threads.
type Shard struct {
	g    *Generator
	seed uint64
	rng  rnd.Rand

	// now is the second the current trace started in; actor states are
	// sampled once per second and kept.
	now      int64
	samples  []world.Sample
	sampleAt []int64

	req     request
	ctx     engine.Context
	traceID [16]byte
	buf     *traceBuf
	free    []*traceBuf
	// pending are the traces that had not finished by the end of the second
	// they were generated in.
	pending []*traceBuf
	times   []int64
	scratch []byte
	// usageIn and usageOut add up the tokens of the model calls under the
	// agent span being generated.
	usageIn, usageOut int64

	traces, spans, logs uint64
}

// traceBuf holds one trace until it is written: its spans, its log records
// and the attributes, events and links they point into.
type traceBuf struct {
	spans  []engine.Span
	logs   []engine.LogRecord
	attrs  []kv.KV
	events []engine.SpanEvent
	links  []engine.SpanLink
	// end is the latest time anything in the trace happens.
	end int64
}

// spanCtx names the span new spans are children of.
type spanCtx struct {
	id  [8]byte
	has bool
}

// inbound is what an operation knows about the request it is handling.
type inbound struct {
	// peer is the pod that called; nil for a user's request and for a
	// message.
	peer *podInfo
	// path and query are the request's path and query string (HTTP).
	path, query string
	msg         *message
}

// message is a message on its way from a producer to its consumers.
type message struct {
	producer  [8]byte
	partition string
	offset    string
	key       string
	id        string
}

// Shard makes shard i of the generator.
func (g *Generator) Shard(i int) *Shard {
	sh := &Shard{
		g:        g,
		seed:     rnd.Mix(g.seed, uint64(i)+1),
		samples:  make([]world.Sample, len(g.actors)),
		sampleAt: make([]int64, len(g.actors)),
	}
	for j := range sh.sampleAt {
		sh.sampleAt[j] = math.MinInt64
	}
	sh.ctx.Rand = &sh.rng
	sh.ctx.Var = sh.req.lookup
	return sh
}

// Counts returns how many traces, spans and log records the shard has
// written so far.
func (sh *Shard) Counts() (traces, spans, logs uint64) { return sh.traces, sh.spans, sh.logs }

// Step generates the requests that arrive during the second starting at t
// (Unix seconds) and writes every trace that is over by the end of that
// second, including ones begun earlier. A trace is written whole, once its
// last span has ended, so nothing written is later than the second's end.
// Either writer may be nil.
func (sh *Shard) Step(t int64, sw engine.SpanWriter, lw engine.LogWriter) {
	limit := (t + 1) * 1e9
	sh.flush(limit, sw, lw)

	g := sh.g
	sh.rng = rnd.New(rnd.Mix(sh.seed, uint64(t)))
	sh.now = t
	rate := g.w.LoadCfg.RPS / float64(g.shards) * sh.sample(g.root).Activity
	n := int(sh.rng.Poisson(rate))
	if n <= 0 {
		return
	}
	sh.times = sh.times[:0]
	for i := 0; i < n; i++ {
		sh.times = append(sh.times, t*1e9+int64(sh.rng.Float64()*1e9))
	}
	slices.Sort(sh.times)
	for _, at := range sh.times {
		b := sh.trace(at)
		if b.end <= limit {
			sh.emit(b, sw, lw)
		} else {
			sh.pending = append(sh.pending, b)
		}
	}
}

// Drain ends the shard's run: it writes the traces still in flight that are
// over by limit (Unix nanoseconds) and discards the rest, as a system stopped
// at that moment would never have reported them. Call it once, after the last
// Step. A limit of math.MaxInt64 writes them all.
func (sh *Shard) Drain(limit int64, sw engine.SpanWriter, lw engine.LogWriter) {
	sh.flush(limit, sw, lw)
	for _, b := range sh.pending {
		sh.recycle(b)
	}
	clear(sh.pending)
	sh.pending = sh.pending[:0]
}

// Pending returns the number of traces generated but not yet written.
func (sh *Shard) Pending() int { return len(sh.pending) }

func (sh *Shard) flush(limit int64, sw engine.SpanWriter, lw engine.LogWriter) {
	if len(sh.pending) == 0 {
		return
	}
	keep := sh.pending[:0]
	for _, b := range sh.pending {
		if b.end <= limit {
			sh.emit(b, sw, lw)
		} else {
			keep = append(keep, b)
		}
	}
	clear(sh.pending[len(keep):])
	sh.pending = keep
}

// emit writes a trace and takes its buffer back.
func (sh *Shard) emit(b *traceBuf, sw engine.SpanWriter, lw engine.LogWriter) {
	sh.traces++
	if sw != nil {
		for i := range b.spans {
			sw.Span(&b.spans[i])
		}
		sh.spans += uint64(len(b.spans))
	}
	if lw != nil {
		for i := range b.logs {
			lw.Log(&b.logs[i])
		}
		sh.logs += uint64(len(b.logs))
	}
	sh.recycle(b)
}

// recycle empties a trace's buffer for the next trace.
func (sh *Shard) recycle(b *traceBuf) {
	b.spans, b.logs, b.attrs, b.events, b.links, b.end = b.spans[:0], b.logs[:0], b.attrs[:0], b.events[:0], b.links[:0], 0
	sh.free = append(sh.free, b)
}

// sample returns the state of an actor during the second the current trace
// started in.
func (sh *Shard) sample(i int) *world.Sample {
	if i < 0 {
		return &steady
	}
	if sh.sampleAt[i] != sh.now {
		sh.samples[i] = sh.g.actors[i].Sample(sh.now)
		sh.sampleAt[i] = sh.now
	}
	return &sh.samples[i]
}

// steady is the state of something no incident can touch.
var steady = world.Sample{Activity: 1, Latency: 1}

// either is the probability that at least one of two independent things
// happens.
func either(a, b float64) float64 { return 1 - (1-a)*(1-b) }

// trace generates one user request.
func (sh *Shard) trace(at int64) *traceBuf {
	g := sh.g
	var b *traceBuf
	if n := len(sh.free); n > 0 {
		b, sh.free = sh.free[n-1], sh.free[:n-1]
	} else {
		b = &traceBuf{}
	}
	sh.buf = b
	binary.LittleEndian.PutUint64(sh.traceID[:8], sh.rng.Uint64())
	binary.LittleEndian.PutUint64(sh.traceID[8:], sh.rng.Uint64())
	sh.req.reset(sh.rng.Uint64())

	op := g.entries[sh.rng.Pick(g.cum)]
	pod := op.svc.pods[sh.rng.Intn(len(op.svc.pods))]
	in := inbound{}
	in.path, in.query = sh.path(op)
	sh.runOp(op, pod, at, spanCtx{}, &in)
	return b
}

// path renders the path and query string of a request to an HTTP operation.
func (sh *Shard) path(op *opInfo) (path, query string) {
	p := op.path
	if p == nil {
		return "", ""
	}
	path = p.fixed
	if p.parts != nil {
		sh.scratch = p.render(sh.scratch[:0], &sh.req)
		path = string(sh.scratch)
	}
	if p.query != "" {
		sh.scratch = append(sh.scratch[:0], "q="...)
		sh.scratch = appendQuery(sh.scratch, sh.req.get(p.query))
		query = string(sh.scratch)
	}
	return path, query
}

// open starts a span: it takes the span's place in the trace and gives it an
// id, so that children can name it before it is finished.
func (sh *Shard) open(parent spanCtx) (int, spanCtx) {
	b := sh.buf
	idx := len(b.spans)
	b.spans = append(b.spans, engine.Span{TraceID: sh.traceID, ParentID: parent.id, HasParent: parent.has})
	sp := &b.spans[idx]
	binary.LittleEndian.PutUint64(sp.SpanID[:], sh.rng.Uint64())
	return idx, spanCtx{id: sp.SpanID, has: true}
}

// attr adds an attribute to the span or record being finished.
func (sh *Shard) attr(key, value string) {
	sh.buf.attrs = append(sh.buf.attrs, kv.KV{Key: key, Value: value})
}

// close finishes a span whose attributes are everything added to the trace's
// attributes since mark. A failed span gets an error status and, when e is
// set, an exception event.
func (sh *Shard) close(idx int, name string, kind engine.SpanKind, em *plan.Emitter, start, end int64, mark int, failed bool, statusMsg string, e *exc) *engine.Span {
	b := sh.buf
	sp := &b.spans[idx]
	sp.Start, sp.Duration = start, end-start
	sp.Name, sp.Kind, sp.Emitter = name, kind, em
	sp.Attrs = b.attrs[mark:len(b.attrs):len(b.attrs)]
	if failed {
		sp.Status, sp.StatusMessage = engine.StatusError, statusMsg
		if e != nil {
			n := len(b.events)
			b.events = append(b.events, engine.SpanEvent{Time: end, Name: "exception", Attrs: e.attrs})
			sp.Events = b.events[n:len(b.events):len(b.events)]
		}
	}
	if end > b.end {
		b.end = end
	}
	return sp
}

// hop is the time a request or a response spends between two pods.
func (sh *Shard) hop() int64 {
	return int64(sh.rng.LogNorm(float64(world.NetworkHop), 0.3))
}

// port picks an ephemeral port.
func (sh *Shard) port() string {
	return sh.g.ports[sh.rng.Uint64()%uint64(len(sh.g.ports))]
}

// runOp runs an operation on a pod, starting when the request reaches it. It
// returns when the response leaves and whether the operation failed.
func (sh *Shard) runOp(op *opInfo, pod *podInfo, at int64, parent spanCtx, in *inbound) (int64, bool) {
	g := sh.g
	idx, self := sh.open(parent)
	s := sh.sample(op.svc.actor)
	own := int64(sh.rng.LogNorm(op.median*s.Latency, 0.5))
	ownFail := sh.rng.Bool(either(op.errs, s.Errors))
	// Some failures of the operation's own code come before it does
	// anything else; the rest come at the end.
	early := ownFail && sh.rng.Bool(0.3)

	// The peer's side of the connection.
	peerAddr, peerPort := "", ""
	switch {
	case in.peer != nil:
		peerAddr, peerPort = in.peer.pod.IP, sh.port()
	case in.msg == nil:
		peerAddr, peerPort = g.ingress[sh.rng.Uint64()%uint64(len(g.ingress))], sh.port()
	}

	if g.logs {
		sh.requestStarting(op, pod, in, at, self)
		if len(op.lines) > 1 {
			sh.appLog(op, pod, op.lines[0], at+own/8, self)
		}
	}

	t := at + own*35/100
	var cause *stepInfo
	if !early {
		gap := own * 30 / 100 / int64(len(op.steps)+1)
		t, cause = sh.runSteps(op.steps, pod, t, self, gap)
	}
	failed := cause != nil || ownFail
	if failed {
		t += own * 5 / 100
	} else {
		if g.logs {
			for i := 1; i < len(op.lines)-1; i++ {
				sh.appLog(op, pod, op.lines[i], t, self)
			}
		}
		t += own * 35 / 100
	}
	end := t

	var e *exc
	switch {
	case cause != nil:
		e = cause.wrapped
	case ownFail:
		e = op.own
	}

	b := sh.buf
	mark := len(b.attrs)
	b.attrs = append(b.attrs, op.attrs...)
	switch op.op.Kind {
	case world.OpHTTP:
		sh.attr("url.path", in.path)
		if in.query != "" {
			sh.attr("url.query", in.query)
		}
		if in.peer != nil {
			sh.attr("client.address", peerAddr)
			if in.peer.svc.ua != "" {
				sh.attr("user_agent.original", in.peer.svc.ua)
			}
		} else {
			// A user's request: the address is the user's, as the load
			// balancer forwards it, and the peer is the load balancer.
			h := rnd.Hash("user", sh.req.get("user_id"))
			sh.attr("client.address", userAddress(h))
			sh.attr("user_agent.original", browsers[(h>>20)%uint64(len(browsers))])
		}
		sh.attr("network.peer.address", peerAddr)
		sh.attr("network.peer.port", peerPort)
	case world.OpGRPC:
		sh.attr("network.peer.address", peerAddr)
		sh.attr("network.peer.port", peerPort)
	case world.OpConsumer:
		m := in.msg
		sh.attr("messaging.client.id", pod.pod.Name)
		if op.kafka {
			sh.attr("messaging.destination.partition.id", m.partition)
			sh.attr("kafka.offset", m.offset)
			sh.attr("kafka.message.key", m.key)
		} else {
			sh.attr("messaging.message.id", m.id)
			sh.attr("rabbitmq.message.delivery_tag", m.offset)
		}
	}
	msg := ""
	if failed {
		b.attrs = append(b.attrs, op.failAttrs...)
		msg = e.msg
		if op.op.Kind == world.OpGRPC {
			msg = op.failure.Message
		}
	} else {
		b.attrs = append(b.attrs, op.okAttrs...)
	}
	sp := sh.close(idx, op.name, op.kind, op.em[pod.index], at, end, mark, failed, msg, e)
	if m := in.msg; m != nil && op.kafka {
		// A Kafka consumer also links to the span that produced the
		// message, as the conventions ask of a process span.
		n := len(b.links)
		b.links = append(b.links, engine.SpanLink{TraceID: sh.traceID, SpanID: m.producer})
		sp.Links = b.links[n:len(b.links):len(b.links)]
	}

	if g.logs {
		if !failed && len(op.lines) > 0 {
			sh.appLog(op, pod, op.lines[len(op.lines)-1], end-own/10, self)
		}
		sh.requestFinished(op, pod, in, at, end, self, peerAddr, peerPort, e)
		if failed && op.event != "" {
			sh.event(op.em[pod.index], op.event, 2, end, self, e.attrs)
		}
	}
	return end, failed
}

// runSteps runs steps one after another, starting at t with gap between
// them. It returns when they are done and, if one failed and the failure was
// not handled, the step at the root of it.
func (sh *Shard) runSteps(steps []*stepInfo, pod *podInfo, t int64, parent spanCtx, gap int64) (int64, *stepInfo) {
	for _, st := range steps {
		if st.prob < 1 && !sh.rng.Bool(st.prob) {
			continue
		}
		for i := 0; i < st.times; i++ {
			end, cause := sh.runStep(st, pod, t, parent)
			t = end + gap
			if cause == nil {
				continue
			}
			if sh.rng.Bool(world.ErrPropagate) {
				return t, cause
			}
			if sh.g.logs {
				sh.handled(st, cause, pod, end, parent)
			}
		}
	}
	return t, nil
}

func (sh *Shard) runStep(st *stepInfo, pod *podInfo, at int64, parent spanCtx) (int64, *stepInfo) {
	switch st.kind {
	case world.StepCall:
		return sh.runCall(st, pod, at, parent)
	case world.StepInternal:
		return sh.runNested(st, pod, at, parent)
	case world.StepGenAI:
		if st.g.Operation == "invoke_agent" || st.g.Operation == "execute_tool" {
			return sh.runNested(st, pod, at, parent)
		}
	}
	return sh.runLeaf(st, pod, at, parent)
}

// runCall calls an operation of another service: a client span here, the
// operation's server span there, and the network in between.
func (sh *Shard) runCall(st *stepInfo, pod *podInfo, at int64, parent spanCtx) (int64, *stepInfo) {
	t := st.target
	idx, self := sh.open(parent)
	tp := t.svc.pods[sh.rng.Intn(len(t.svc.pods))]
	in := inbound{peer: pod}
	if !st.rpc {
		in.path, in.query = sh.path(t)
	}
	served, failed := sh.runOp(t, tp, at+sh.hop(), self, &in)
	end := served + sh.hop()

	b := sh.buf
	mark := len(b.attrs)
	b.attrs = append(b.attrs, st.attrs...)
	sh.attr("network.peer.address", tp.pod.IP)
	if !st.rpc {
		sh.scratch = append(sh.scratch[:0], st.base...)
		sh.scratch = append(sh.scratch, in.path...)
		if in.query != "" {
			sh.scratch = append(sh.scratch, '?')
			sh.scratch = append(sh.scratch, in.query...)
		}
		sh.attr("url.full", string(sh.scratch))
	}
	sh.finishClient(idx, st, pod, at, end, mark, failed, self)
	if failed {
		return end, st
	}
	return end, nil
}

// finishClient finishes the span of a step, with the attributes added since
// mark, and writes the events and warnings that go with how it ended.
func (sh *Shard) finishClient(idx int, st *stepInfo, pod *podInfo, at, end int64, mark int, failed bool, self spanCtx) *engine.Span {
	b := sh.buf
	var e *exc
	if failed {
		b.attrs = append(b.attrs, st.failAttrs...)
		if st.spanEvent {
			e = st.exc
		}
	} else {
		b.attrs = append(b.attrs, st.okAttrs...)
	}
	em := st.em[pod.index]
	sp := sh.close(idx, st.name, st.spanKind, em, at, end, mark, failed, st.statusMsg, e)
	if sh.g.logs && failed && st.event != "" {
		sh.event(em, st.event, 2, end, self, st.exc.attrs)
	}
	return sp
}

// runLeaf runs a step that calls something outside the simulated services: a
// database, a broker, a model provider, an HTTP API.
func (sh *Shard) runLeaf(st *stepInfo, pod *podInfo, at int64, parent spanCtx) (int64, *stepInfo) {
	g := sh.g
	s := sh.sample(st.actor)
	d := int64(sh.rng.LogNorm(st.median*s.Latency, st.sigma))
	if d < 1000 {
		d = 1000
	}
	failed := sh.rng.Bool(either(st.errs, s.Errors))
	end := at + d

	var msg message
	if st.kind == world.StepPublish {
		sh.newMessage(st, &msg, end)
	}
	if st.pruned {
		// The call is made but nothing instruments it, and without the
		// instrumentation a published message carries no trace context
		// for its consumers to continue.
		if failed {
			return end, st
		}
		return end, nil
	}

	idx, self := sh.open(parent)
	b := sh.buf
	mark := len(b.attrs)
	b.attrs = append(b.attrs, st.attrs...)
	var in, out int64
	switch st.kind {
	case world.StepPublish:
		msg.producer = self.id
		sh.attr("messaging.client.id", pod.pod.Name)
		if st.kafka {
			sh.attr("messaging.destination.partition.id", msg.partition)
			sh.attr("kafka.message.key", msg.key)
			if !failed {
				sh.attr("kafka.offset", msg.offset)
			}
		} else {
			sh.attr("messaging.message.id", msg.id)
		}
	case world.StepGenAI:
		c := st.g
		if st.agent != "" {
			sh.attr("gen_ai.conversation.id", sh.req.get("conversation_id"))
		}
		if !failed {
			in = tokens(&sh.rng, c.InputTokens, 0.5)
			sh.attr("gen_ai.usage.input_tokens", strconv.FormatInt(in, 10))
			if c.Operation == "chat" {
				out = tokens(&sh.rng, c.OutputTokens, 0.6)
				sh.attr("gen_ai.usage.output_tokens", strconv.FormatInt(out, 10))
				// Prompt caching: about half the calls read most of their
				// prompt from the cache, a few write it.
				if sh.rng.Bool(0.5) {
					sh.attr("gen_ai.usage.cache_read.input_tokens", strconv.FormatInt(in*8/10, 10))
				} else if sh.rng.Bool(0.2) {
					sh.attr("gen_ai.usage.cache_write.input_tokens", strconv.FormatInt(in*6/10, 10))
				}
				if sh.rng.Bool(0.5) {
					sh.attr("gen_ai.usage.reasoning.output_tokens", strconv.FormatInt(out/2, 10))
				}
				sh.scratch = append(sh.scratch[:0], st.idPre...)
				sh.scratch = appendAlnum(sh.scratch, &sh.rng, st.idLen)
				sh.attr("gen_ai.response.id", string(sh.scratch))
				first := 0.18 * float64(d) / 1e9 * sh.rng.LogNorm(1, 0.3)
				sh.attr("gen_ai.response.time_to_first_chunk", kv.Number(first, 3))
			}
			sh.usageIn += in
			sh.usageOut += out
		}
	}
	sp := sh.finishClient(idx, st, pod, at, end, mark, failed, self)

	if g.logs {
		if st.details && !failed {
			// The details event repeats what the span says about the call.
			sh.event(st.em[pod.index], "gen_ai.client.inference.operation.details", 0, end, self, sp.Attrs)
		}
		if limit := 5 * st.median; float64(d) > limit && d > 10e6 {
			sh.slow(st, pod, d, end, parent)
		}
	}
	if failed {
		return end, st
	}
	if st.kind == world.StepPublish {
		for _, c := range st.consumers {
			sh.consume(st, c, &msg, end)
		}
	}
	return end, nil
}

// tokens draws a token count around a typical one.
func tokens(r *rnd.Rand, typical int, sigma float64) int64 {
	if typical < 1 {
		typical = 1
	}
	n := int64(r.LogNorm(float64(typical), sigma) + 0.5)
	if n < 1 {
		n = 1
	}
	return n
}

const alnum = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// appendAlnum appends n random letters and digits.
func appendAlnum(dst []byte, r *rnd.Rand, n int) []byte {
	for n > 0 {
		v := r.Uint64()
		for k := 0; k < 10 && n > 0; k++ {
			dst = append(dst, alnum[v%62])
			v /= 62
			n--
		}
	}
	return dst
}

// newMessage fills in the message a publish step sends at time at.
func (sh *Shard) newMessage(st *stepInfo, m *message, at int64) {
	if st.kafka {
		// Messages are keyed by the order they are about, so everything
		// about one order lands on one partition, in order. An offset is
		// its partition's count of messages; here it follows the clock, so
		// it only ever grows.
		m.key = sh.req.get("order_id")
		m.partition = sh.g.partitions[rnd.Hash("partition", m.key)%uint64(len(sh.g.partitions))]
		m.offset = strconv.FormatInt(st.offset+(at-sh.g.origin)/100_000, 10)
		return
	}
	var id [32]byte
	sh.rng.Hex(id[:])
	sh.scratch = append(sh.scratch[:0], id[0:8]...)
	sh.scratch = append(sh.scratch, '-')
	sh.scratch = append(sh.scratch, id[8:12]...)
	sh.scratch = append(sh.scratch, '-', '4')
	sh.scratch = append(sh.scratch, id[13:16]...)
	sh.scratch = append(sh.scratch, '-', 'a')
	sh.scratch = append(sh.scratch, id[17:20]...)
	sh.scratch = append(sh.scratch, '-')
	sh.scratch = append(sh.scratch, id[20:32]...)
	m.id = string(sh.scratch)
	// The delivery tag counts the deliveries on a consumer's channel.
	m.offset = strconv.FormatInt(1+((at-sh.g.origin)/1e6)%1_000_000, 10)
}

// consume hands a published message to a consumer: after a moment in the
// broker, the consumer's operation runs as a child of the producing span.
// How it ends is the consumer's business, not the producer's.
func (sh *Shard) consume(st *stepInfo, c *opInfo, m *message, published int64) {
	median := 4e6
	if st.kafka {
		median = 8e6
	}
	wait := int64(sh.rng.LogNorm(median*sh.sample(st.actor).Latency, 0.8))
	pod := c.svc.pods[sh.rng.Intn(len(c.svc.pods))]
	in := inbound{msg: m}
	sh.runOp(c, pod, published+wait, spanCtx{id: m.producer, has: true}, &in)
}

// runNested runs a step that is a span around further steps: an in-process
// span, an agent invocation, a tool execution.
func (sh *Shard) runNested(st *stepInfo, pod *podInfo, at int64, parent spanCtx) (int64, *stepInfo) {
	s := sh.sample(st.actor)
	own := int64(sh.rng.LogNorm(st.median*s.Latency, st.sigma))
	ownFail := sh.rng.Bool(either(st.errs, s.Errors))

	// With its unit disabled the span is left out and what is under it
	// hangs from the enclosing span.
	idx, self := -1, parent
	if !st.pruned {
		idx, self = sh.open(parent)
	}
	agent := st.kind == world.StepGenAI && st.g.Operation == "invoke_agent"
	var saveIn, saveOut int64
	if agent {
		saveIn, saveOut = sh.usageIn, sh.usageOut
		sh.usageIn, sh.usageOut = 0, 0
	}

	t := at + own*35/100
	gap := own * 30 / 100 / int64(len(st.steps)+1)
	t, cause := sh.runSteps(st.steps, pod, t, self, gap)
	t += own * 35 / 100
	if t-at < 1000 {
		t = at + 1000
	}
	if cause == nil && ownFail {
		cause = st
	}
	end := t
	if idx < 0 {
		return end, cause
	}

	b := sh.buf
	mark := len(b.attrs)
	b.attrs = append(b.attrs, st.attrs...)
	if st.kind == world.StepGenAI {
		if st.agent != "" || agent {
			sh.attr("gen_ai.conversation.id", sh.req.get("conversation_id"))
		}
		if agent {
			if sh.usageIn > 0 {
				sh.attr("gen_ai.usage.input_tokens", strconv.FormatInt(sh.usageIn, 10))
				sh.attr("gen_ai.usage.output_tokens", strconv.FormatInt(sh.usageOut, 10))
			}
			sh.usageIn, sh.usageOut = sh.usageIn+saveIn, sh.usageOut+saveOut
		} else {
			sh.scratch = append(sh.scratch[:0], st.idPre...)
			sh.scratch = appendAlnum(sh.scratch, &sh.rng, st.idLen)
			sh.attr("gen_ai.tool.call.id", string(sh.scratch))
		}
	}
	failed := cause != nil
	var e *exc
	msg := ""
	if failed {
		b.attrs = append(b.attrs, st.failAttrs...)
		e = cause.wrapped
		msg = e.msg
	}
	em := st.em[pod.index]
	sh.close(idx, st.name, st.spanKind, em, at, end, mark, failed, msg, e)
	if sh.g.logs && failed && st.event != "" {
		sh.event(em, st.event, 2, end, self, e.attrs)
	}
	return end, cause
}
