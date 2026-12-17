// Package tracesim generates the traces of the simulated services, and the
// logs and events those services write while handling requests.
//
// Every user request enters at one of the topology's entry operations and
// becomes one trace: the operation's server span, a client span for every
// call it makes, the server spans of the services it calls, and so on down to
// the databases, brokers and model providers at the edges. The services' log
// lines carry the ids of the spans they were written in.
//
// The spans follow the same world the metrics are planned from: the same
// durations, the same failure ratios and the same incidents. A slow database
// shows as slow database spans, slower callers, a shifted latency histogram
// and slow-query warnings, all at once.
package tracesim

import (
	"errors"
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// DefaultShards is the number of independent request streams a generator is
// split into unless told otherwise.
const DefaultShards = 16

// Options configures a Generator.
type Options struct {
	World *world.World
	// Plan says which application events are enabled and which kinds of call
	// are left out because their unit is disabled.
	Plan *plan.Plan
	// Spans and Logs say which of the two signals to produce.
	Spans, Logs bool
	// Shards is the number of independent streams the requests are split
	// into (DefaultShards when zero). The output depends on this number, not
	// on how many threads run the shards.
	Shards int
}

// Generator is the read-only model the shards generate from. Make one with
// New, then make its shards with Shard.
type Generator struct {
	w      *world.World
	spans  bool
	logs   bool
	shards int
	seed   uint64
	origin int64 // when the world's data begins, Unix nanoseconds

	entries []*opInfo
	cum     []float64
	actors  []*world.Actor
	actorIx map[*world.Actor]int
	root    int
	svcs    []*svcInfo
	ops     map[*world.Operation]*opInfo

	// ports are ephemeral port numbers, ready as strings.
	ports []string
	// ingress are the addresses user requests arrive from: the load balancer
	// in front of the cluster.
	ingress []string
	// partitions are the partition ids of a Kafka topic.
	partitions []string
}

type svcInfo struct {
	svc   *world.Service
	n     *names
	pods  []*podInfo
	actor int
	// ua is the User-Agent the service's HTTP client sends.
	ua  string
	sev [3]string
	// Log emitters, by pod index: the service's own logger and the loggers
	// of its frameworks.
	logApp []*plan.Emitter
	logFw  [numLoggers][]*plan.Emitter
}

type podInfo struct {
	pod   *world.Pod
	svc   *svcInfo
	index int
	em    map[world.Scope]*plan.Emitter
}

// opInfo is an operation, prepared.
type opInfo struct {
	op   *world.Operation
	svc  *svcInfo
	name string
	kind engine.SpanKind
	em   []*plan.Emitter // by pod index
	// attrs are on every span of the operation; okAttrs or failAttrs are
	// added by how it ends.
	attrs, okAttrs, failAttrs kv.Set
	failure                   world.Failure
	median                    float64 // own work, nanoseconds
	errs                      float64
	steps                     []*stepInfo
	lines                     []*logLine
	// own is the exception of the operation's own failure.
	own *exc
	// event is the exception event the operation writes when it fails; empty
	// when the event is disabled.
	event string
	// access is the function name frameworks mention in request logs.
	rpcMethod string

	// HTTP operations.
	path  *path
	entry bool
	// host is the Host a request to the operation names.
	host string
	port string

	// Consumers.
	system string
	kafka  bool
}

// stepInfo is a step of an operation, prepared.
type stepInfo struct {
	st       *world.Step
	op       *opInfo
	kind     world.StepKind
	prob     float64
	times    int
	name     string
	spanKind engine.SpanKind
	em       []*plan.Emitter // by pod index of the owning service
	// attrs are on every span of the step; okAttrs or failAttrs are added by
	// how it ends.
	attrs, okAttrs, failAttrs kv.Set
	failure                   world.Failure
	// statusMsg is the status message of a failed span.
	statusMsg string
	median    float64 // nanoseconds
	sigma     float64
	errs      float64
	actor     int
	// pruned steps take their time and fail as usual but make no span: the
	// unit that would instrument them is disabled.
	pruned bool
	// exc is the exception the step raises in the service when it fails;
	// wrapped is the exception the enclosing spans report when that failure
	// is not handled.
	exc, wrapped *exc
	// spanEvent says whether a failure is recorded on the span as an
	// "exception" event; event is the exception event written to the logs,
	// empty when disabled.
	spanEvent bool
	event     string
	// desc names the step in log lines.
	desc  string
	steps []*stepInfo

	// Calls to another service.
	target *opInfo
	rpc    bool
	base   string // "http://checkout-service:8080"
	// Calls to an HTTP API outside the system and to Elasticsearch.
	url string
	// Publishing.
	consumers []*opInfo
	kafka     bool
	offset    int64
	// Generative AI.
	g       *world.GenAICall
	agent   string
	details bool // write gen_ai.client.inference.operation.details
	idPre   string
	idLen   int
}

// logLine is one of an operation's own log lines.
type logLine struct {
	tmpl *engine.Template
	// attrs are added to every record of the line.
	attrs kv.Set
	// vars are the request values the language's logging adds as attributes.
	vars []logVar
}

type logVar struct{ key, name string }

// New prepares a generator.
func New(o Options) (*Generator, error) {
	if o.World == nil {
		return nil, errors.New("tracesim: no world")
	}
	w := o.World
	if len(w.Entries) == 0 {
		return nil, errors.New("tracesim: the topology has no entry operation")
	}
	g := &Generator{
		w:       w,
		spans:   o.Spans,
		logs:    o.Logs,
		shards:  o.Shards,
		seed:    rnd.Mix(w.Seed(), rnd.Hash("traces")),
		origin:  w.Origin.UnixNano(),
		actorIx: map[*world.Actor]int{},
		ops:     map[*world.Operation]*opInfo{},
	}
	if g.shards < 1 {
		g.shards = DefaultShards
	}
	events, pruned := map[string]bool{}, map[string]bool{}
	if o.Plan != nil {
		events, pruned = o.Plan.AppEvents, o.Plan.PrunedCalls
	}
	g.root = g.actor(w.Root())
	for i := 0; i < 1024; i++ {
		g.ports = append(g.ports, strconv.Itoa(32768+int(rnd.Mix(uint64(i), 0x70)%28232)))
	}
	for _, n := range w.Nodes {
		g.ingress = append(g.ingress, n.IP)
	}
	for i := 0; i < world.KafkaPartitions; i++ {
		g.partitions = append(g.partitions, strconv.Itoa(i))
	}

	// Services, pods and operations first, so that steps can point at them.
	for _, s := range w.Services {
		si := &svcInfo{svc: s, n: newNames(s), actor: g.actor(s.Actor), ua: userAgent(s.Lang)}
		for l := range si.sev {
			si.sev[l] = severityText(s.Lang, l)
		}
		for i, p := range s.Pods {
			si.pods = append(si.pods, &podInfo{pod: p, svc: si, index: i, em: map[world.Scope]*plan.Emitter{}})
		}
		app := s.Lang.Scope("log")
		if name := si.n.logger(); name != "" {
			app = world.Scope{Name: name}
		}
		si.logApp = si.emitters(app)
		for which := 0; which < numLoggers; which++ {
			sc := app
			if name := si.n.frameworkLogger(which); name != "" {
				sc = world.Scope{Name: name}
			}
			si.logFw[which] = si.emitters(sc)
		}
		g.svcs = append(g.svcs, si)
		for _, op := range s.Operations {
			g.ops[op] = &opInfo{op: op, svc: si}
		}
	}
	for _, si := range g.svcs {
		if len(si.pods) == 0 {
			continue
		}
		for _, op := range si.svc.Operations {
			g.prepareOp(g.ops[op], events, pruned)
		}
	}
	for _, op := range w.Entries {
		oi := g.ops[op]
		oi.entry = true
		oi.host = oi.svc.n.ns + ".example.com"
		oi.port = "80"
		oi.attrs = oi.attrs.With("server.address", oi.host).With("server.port", oi.port)
		g.entries = append(g.entries, oi)
		g.cum = append(g.cum, op.Cum)
	}
	return g, nil
}

// Shards returns the number of shards.
func (g *Generator) Shards() int { return g.shards }

// actor returns the index of an actor in the sample cache, or -1 for none.
func (g *Generator) actor(a *world.Actor) int {
	if a == nil {
		return -1
	}
	if i, ok := g.actorIx[a]; ok {
		return i
	}
	i := len(g.actors)
	g.actors = append(g.actors, a)
	g.actorIx[a] = i
	return i
}

// emitters returns the service's emitter for a scope on each of its pods.
func (si *svcInfo) emitters(sc world.Scope) []*plan.Emitter {
	out := make([]*plan.Emitter, len(si.pods))
	for i, p := range si.pods {
		e := p.em[sc]
		if e == nil {
			e = &plan.Emitter{Resource: p.pod.Resource(), Service: si.svc.Name, ScopeName: sc.Name, ScopeVersion: sc.Version}
			p.em[sc] = e
		}
		out[i] = e
	}
	return out
}

func (si *svcInfo) scope(family string) []*plan.Emitter {
	return si.emitters(si.svc.Lang.Scope(family))
}

func on(events map[string]bool, name string) string {
	if events[name] {
		return name
	}
	return ""
}

func (g *Generator) prepareOp(oi *opInfo, events, pruned map[string]bool) {
	op, si := oi.op, oi.svc
	lang := si.svc.Lang
	oi.median = float64(op.Latency.Nanoseconds())
	oi.errs = op.Errors
	oi.name = op.Name
	oi.kind = engine.SpanServer
	oi.host = si.svc.Address()

	what := op.Name
	switch op.Kind {
	case world.OpHTTP:
		oi.port = strconv.Itoa(world.HTTPPort)
		oi.em = si.scope("http.server")
		oi.path = newPath(op.Route)
		oi.failure = world.HTTPServerFailure
		oi.attrs = kv.Set{
			{Key: "http.request.method", Value: op.Method}, {Key: "http.route", Value: op.Route},
			{Key: "url.scheme", Value: "http"}, {Key: "network.protocol.version", Value: "1.1"},
			{Key: "server.address", Value: oi.host}, {Key: "server.port", Value: oi.port},
		}
		oi.okAttrs = kv.Set{{Key: "http.response.status_code", Value: world.HTTPOKStatus(op.Method)}}
		oi.failAttrs = kv.Set{{Key: "http.response.status_code", Value: oi.failure.Code}, {Key: "error.type", Value: oi.failure.Type}}
		oi.event = on(events, "http.server.request.exception")
	case world.OpGRPC:
		oi.port = strconv.Itoa(world.GRPCPort)
		oi.em = si.scope("rpc.server")
		oi.rpcMethod = op.RPCMethod
		oi.failure = world.GRPCFailure
		oi.attrs = kv.Set{
			{Key: "rpc.system.name", Value: "grpc"}, {Key: "rpc.method", Value: op.Name},
			{Key: "server.address", Value: oi.host}, {Key: "server.port", Value: oi.port},
		}
		oi.okAttrs = kv.Set{{Key: "rpc.status_code", Value: world.GRPCOK}}
		oi.failAttrs = kv.Set{{Key: "rpc.status_code", Value: oi.failure.Code}, {Key: "error.type", Value: oi.failure.Type}}
		oi.event = on(events, "rpc.server.call.exception")
		what = op.RPCMethod
	case world.OpConsumer:
		c := op.Consume
		_, _, process := world.MessagingOps(c.System)
		inst := g.w.Instance(world.SystemUnit(c.System), 0)
		oi.kind = engine.SpanConsumer
		oi.system, oi.kafka = c.System, c.System == "kafka"
		oi.name = process + " " + c.Destination
		oi.em = si.scope("messaging." + c.System)
		oi.failure = world.Failure{Type: lang.ExceptionType()}
		oi.attrs = kv.Set{
			{Key: "messaging.system.name", Value: c.System}, {Key: "messaging.destination.name", Value: c.Destination},
			{Key: "messaging.operation.name", Value: process}, {Key: "messaging.operation.type", Value: "process"},
			{Key: "server.address", Value: inst.ClientAddress()}, {Key: "server.port", Value: strconv.Itoa(inst.Port)},
		}
		if c.Group != "" {
			oi.attrs = append(oi.attrs, kv.KV{Key: "messaging.consumer.group.name", Value: c.Group})
		}
		oi.attrs = append(oi.attrs, brokerAttrs(c.System, c.Destination, inst)...)
		oi.failAttrs = kv.Set{{Key: "error.type", Value: oi.failure.Type}}
		oi.event = on(events, "messaging.process.exception")
		what = "processing a message from " + c.Destination
	}

	// The exception of the operation's own failure, and the frames every
	// exception it reports ends in.
	n := si.n
	hw := handlerWords(op)
	var frames []string
	if lang.ID != "go" {
		frames = append(frames, n.appFrame("service", n.short, hw, op.Kind), n.appFrame("handler", n.short, hw, op.Kind))
		system := ""
		if op.Consume != nil {
			system = op.Consume.System
		}
		frames = append(frames, serverFrames(lang.ID, op.Kind, system)...)
	}
	prefix := what + " failed"
	own := ownFailures[rnd.Hash("own-failure", si.svc.Name, op.Name)%uint64(len(ownFailures))]
	oi.own = newExc(lang.ID, lang.ExceptionType(), prefix+": "+own, frames, nil)

	for _, l := range op.Logs {
		oi.lines = append(oi.lines, newLogLine(si, op, l))
	}
	oi.steps = g.prepareSteps(oi, op.Steps, "", "", events, pruned, prefix, frames)
}

// brokerAttrs are the attributes that name a broker.
func brokerAttrs(system, destination string, inst *world.Instance) kv.Set {
	switch system {
	case "kafka":
		return kv.Set{{Key: "kafka.cluster.id", Value: kafkaClusterID(inst.Name)}}
	case "rabbitmq":
		return kv.Set{
			{Key: "rabbitmq.cluster.name", Value: "rabbit@" + inst.Name},
			{Key: "rabbitmq.vhost.name", Value: "/"},
			{Key: "rabbitmq.destination.routing_key", Value: destination},
		}
	}
	return nil
}

// kafkaClusterID is a stable cluster id in Kafka's own style: 22 characters
// of URL-safe base64.
func kafkaClusterID(name string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	h := rnd.Hash("kafka-cluster", name)
	b := make([]byte, 22)
	for i := range b {
		h = rnd.Mix(h, uint64(i))
		b[i] = alphabet[h%uint64(len(alphabet))]
	}
	return string(b)
}

// prepareSteps prepares the steps of an operation. agent and provider are the
// agent the steps run under and the model provider it uses, if any.
func (g *Generator) prepareSteps(oi *opInfo, steps []*world.Step, agent, provider string, events, pruned map[string]bool, prefix string, frames []string) []*stepInfo {
	var out []*stepInfo
	si := oi.svc
	lang := si.svc.Lang
	n := si.n
	for _, st := range steps {
		s := &stepInfo{st: st, op: oi, kind: st.Kind, prob: st.Prob(), times: st.Times(), actor: g.actor(st.Dep), spanKind: engine.SpanClient, spanEvent: true}
		inner, innerProvider := agent, provider
		// class and method name the place in the service's code the step is
		// called from; libKind and system pick the client library.
		var class, method, libKind, system, msg string

		switch st.Kind {
		case world.StepCall:
			t := g.ops[st.Target]
			s.target, s.actor, s.sigma = t, -1, 0
			s.desc = t.svc.svc.Name + " " + t.op.Name
			class, method = t.svc.n.short+" client", handlerWords(t.op)
			if t.op.Kind == world.OpGRPC {
				s.rpc = true
				s.name = t.op.Name
				s.em = si.scope("rpc.client")
				s.failure = world.GRPCFailure
				s.statusMsg = s.failure.Message
				s.attrs = kv.Set{
					{Key: "rpc.system.name", Value: "grpc"}, {Key: "rpc.method", Value: t.op.Name},
					{Key: "server.address", Value: t.svc.svc.Address()}, {Key: "server.port", Value: strconv.Itoa(world.GRPCPort)},
					{Key: "network.peer.port", Value: strconv.Itoa(world.GRPCPort)},
				}
				s.okAttrs = kv.Set{{Key: "rpc.status_code", Value: world.GRPCOK}}
				s.failAttrs = kv.Set{{Key: "rpc.status_code", Value: s.failure.Code}, {Key: "error.type", Value: s.failure.Type}}
				s.event = on(events, "rpc.client.call.exception")
				libKind, msg = "grpc", rpcMessage(lang.ID, s.failure)
			} else {
				s.name = t.op.Method
				s.em = si.scope("http.client")
				s.failure = world.HTTPClientFailure(false)
				s.base = "http://" + t.svc.svc.Address() + ":" + strconv.Itoa(world.HTTPPort)
				s.attrs = kv.Set{
					{Key: "http.request.method", Value: t.op.Method},
					{Key: "server.address", Value: t.svc.svc.Address()}, {Key: "server.port", Value: strconv.Itoa(world.HTTPPort)},
					{Key: "network.protocol.version", Value: "1.1"},
					{Key: "network.peer.port", Value: strconv.Itoa(world.HTTPPort)},
				}
				s.okAttrs = kv.Set{{Key: "http.response.status_code", Value: world.HTTPOKStatus(t.op.Method)}}
				s.failAttrs = kv.Set{{Key: "http.response.status_code", Value: s.failure.Code}, {Key: "error.type", Value: s.failure.Type}}
				// An error response is not an exception to the client
				// instrumentation; the exception event tells of the one
				// the service's own code raises on seeing it.
				s.spanEvent = false
				s.event = on(events, "http.client.request.exception")
				libKind, msg = "http", httpMessage(lang.ID, s.failure, t.op.Method, s.base+staticPath(t.op.Route))
			}

		case world.StepHTTP:
			h := st.HTTP
			host := world.HostOf(h.URL)
			port := "443"
			if strings.HasPrefix(h.URL, "http://") {
				port = "80"
			}
			s.name, s.url = h.Method, h.URL
			s.desc = host
			s.em = si.scope("http.client")
			s.median, s.sigma, s.errs = float64(h.Latency.Nanoseconds()), 0.55, h.Errors
			s.failure = world.HTTPClientFailure(true)
			s.attrs = kv.Set{
				{Key: "http.request.method", Value: h.Method}, {Key: "url.full", Value: h.URL},
				{Key: "server.address", Value: host}, {Key: "server.port", Value: port},
				{Key: "network.protocol.version", Value: "1.1"},
				{Key: "network.peer.address", Value: externalAddress(host)}, {Key: "network.peer.port", Value: port},
			}
			s.okAttrs = kv.Set{{Key: "http.response.status_code", Value: world.HTTPOKStatus(h.Method)}}
			s.failAttrs = kv.Set{{Key: "http.response.status_code", Value: s.failure.Code}, {Key: "error.type", Value: s.failure.Type}}
			s.spanEvent = false
			s.event = on(events, "http.client.request.exception")
			class, method = hostWords(host)+" client", strings.ToLower(h.Method)+" "+lastSegment(h.URL)
			libKind, msg = "http", httpMessage(lang.ID, s.failure, h.Method, h.URL)

		case world.StepDB:
			d := st.DB
			summary := d.Operation
			if d.Collection != "" {
				summary += " " + d.Collection
			}
			s.name, s.desc = summary, d.System+" "+summary
			s.em = si.scope("db." + d.System)
			s.median, s.sigma, s.errs = float64(d.Latency.Nanoseconds()), 0.6, d.Errors
			s.failure = world.DBFailure(d.System)
			s.statusMsg = s.failure.Message
			s.pruned = pruned["db"]
			port := strconv.Itoa(st.Inst.Port)
			s.attrs = kv.Set{{Key: "db.system.name", Value: d.System}}
			add := func(k, v string) {
				if v != "" {
					s.attrs = append(s.attrs, kv.KV{Key: k, Value: v})
				}
			}
			add("db.namespace", d.Namespace)
			add("db.collection.name", d.Collection)
			add("db.operation.name", d.Operation)
			add("db.query.summary", summary)
			add("db.query.text", d.Statement)
			add("server.address", st.Inst.ClientAddress())
			add("server.port", port)
			switch d.System {
			case "redis":
				add("network.peer.address", st.Inst.Node.IP)
				add("network.peer.port", port)
			case "elasticsearch":
				verb, path := "POST", "/"+d.Collection+"/_"+strings.ToLower(d.Operation)
				add("http.request.method", verb)
				add("url.full", "http://"+st.Inst.ClientAddress()+":"+port+path)
			}
			if s.failure.Code != "" {
				s.failAttrs = append(s.failAttrs, kv.KV{Key: "db.response.status_code", Value: s.failure.Code})
			}
			s.failAttrs = append(s.failAttrs, kv.KV{Key: "error.type", Value: s.failure.Type})
			s.event = on(events, "db.client.operation.exception")
			target := d.Collection
			if target == "" {
				target = d.System
			}
			class, method = target+" repository", dbMethod(d.Operation)
			libKind, system, msg = "db", d.System, s.failure.Message

		case world.StepPublish:
			m := st.Publish
			send, _, _ := world.MessagingOps(m.System)
			s.spanKind = engine.SpanProducer
			s.kafka = m.System == "kafka"
			s.name, s.desc = send+" "+m.Destination, "publishing to "+m.Destination
			s.em = si.scope("messaging." + m.System)
			s.median, s.sigma, s.errs = float64(m.PublishLatency().Nanoseconds()), 0.6, m.Errors
			s.failure = world.MessagingFailure(m.System)
			s.statusMsg = s.failure.Message
			s.pruned = pruned["messaging"]
			s.offset = 1_000_000 + int64(rnd.Hash("offset", m.System, m.Destination)%900_000_000)
			s.attrs = kv.Set{
				{Key: "messaging.system.name", Value: m.System}, {Key: "messaging.destination.name", Value: m.Destination},
				{Key: "messaging.operation.name", Value: send}, {Key: "messaging.operation.type", Value: "send"},
				{Key: "server.address", Value: st.Inst.ClientAddress()}, {Key: "server.port", Value: strconv.Itoa(st.Inst.Port)},
			}
			s.attrs = append(s.attrs, brokerAttrs(m.System, m.Destination, st.Inst)...)
			s.failAttrs = kv.Set{{Key: "error.type", Value: s.failure.Type}}
			s.event = on(events, "messaging.send.exception")
			for _, c := range st.Consumers {
				if ci := g.ops[c]; ci != nil && len(ci.svc.pods) > 0 {
					s.consumers = append(s.consumers, ci)
				}
			}
			class, method = m.Destination+" publisher", "publish"
			libKind, system, msg = "messaging", m.System, s.failure.Message

		case world.StepGenAI:
			c := st.GenAI
			s.g, s.agent = c, agent
			s.median, s.sigma, s.errs = float64(c.Latency.Nanoseconds()), 0.5, c.Errors
			s.pruned = pruned["gen_ai"]
			family := "gen_ai"
			switch c.Operation {
			case "chat", "embeddings":
				family += "." + c.Provider
				s.name, s.desc = c.Operation+" "+c.Model, c.Provider+" "+c.Operation
				s.failure = world.GenAIFailure(c.Provider)
				s.statusMsg = s.failure.Message
				s.attrs = kv.Set{
					{Key: "gen_ai.operation.name", Value: c.Operation}, {Key: "gen_ai.provider.name", Value: c.Provider},
					{Key: "gen_ai.request.model", Value: c.Model},
					{Key: "server.address", Value: g.w.GenAIAddress(c.Provider)}, {Key: "server.port", Value: "443"},
				}
				s.okAttrs = kv.Set{{Key: "gen_ai.response.model", Value: world.ResponseModel(c.Model)}}
				s.failAttrs = kv.Set{{Key: "error.type", Value: s.failure.Type}}
				if c.Operation == "chat" {
					maxTokens := 1024
					if c.OutputTokens > 400 {
						maxTokens = 4096
					}
					s.attrs = append(s.attrs,
						kv.KV{Key: "gen_ai.request.max_tokens", Value: strconv.Itoa(maxTokens)},
						kv.KV{Key: "gen_ai.request.temperature", Value: "0.2"},
						kv.KV{Key: "gen_ai.request.stream", Value: "true"},
						kv.KV{Key: "gen_ai.output.type", Value: "text"})
					s.okAttrs = append(s.okAttrs, kv.KV{Key: "gen_ai.response.finish_reasons", Value: `["` + finishReason(c) + `"]`})
					s.idPre, s.idLen = responseID(c.Provider)
					s.event = on(events, "gen_ai.client.inference.exception")
					s.details = events["gen_ai.client.inference.operation.details"]
					method = "create message"
				} else {
					s.attrs = append(s.attrs, kv.KV{Key: "gen_ai.request.encoding_formats", Value: `["float"]`})
					s.okAttrs = append(s.okAttrs, kv.KV{Key: "gen_ai.embeddings.dimension.count", Value: strconv.Itoa(embeddingDims(c.Model))})
					s.event = on(events, "gen_ai.client.embeddings.exception")
					method = "embed"
				}
				class = c.Provider + " client"
				libKind, system, msg = "gen_ai", c.Provider, genAIMessage(lang.ID, c.Provider, s.failure)
			case "invoke_agent":
				s.spanKind = engine.SpanInternal
				s.name, s.desc = "invoke_agent "+c.Agent, "agent "+c.Agent
				s.failure = world.Failure{Type: lang.ExceptionType()}
				p, model := world.AgentModel(st)
				if p != "" {
					family += "." + p
				}
				inner, innerProvider = c.Agent, p
				s.attrs = kv.Set{{Key: "gen_ai.operation.name", Value: "invoke_agent"}, {Key: "gen_ai.agent.name", Value: c.Agent}}
				if model != "" {
					s.attrs = append(s.attrs, kv.KV{Key: "gen_ai.request.model", Value: model})
				}
				s.failAttrs = kv.Set{{Key: "error.type", Value: s.failure.Type}}
				s.event = on(events, "gen_ai.invoke_agent.exception")
			case "execute_tool":
				s.spanKind = engine.SpanInternal
				s.name, s.desc = "execute_tool "+c.Tool, "tool "+c.Tool
				s.failure = world.Failure{Type: lang.ExceptionType()}
				// Tool call ids are the provider's: the model asked for the call.
				s.idPre, s.idLen = "call_", 24
				if provider == "anthropic" {
					s.idPre, s.idLen = "toolu_01", 22
				}
				if provider != "" {
					family += "." + provider
				}
				s.attrs = kv.Set{
					{Key: "gen_ai.operation.name", Value: "execute_tool"}, {Key: "gen_ai.tool.name", Value: c.Tool},
					{Key: "gen_ai.tool.type", Value: "function"},
				}
				if agent != "" {
					s.attrs = append(s.attrs, kv.KV{Key: "gen_ai.agent.name", Value: agent})
				}
				s.failAttrs = kv.Set{{Key: "error.type", Value: s.failure.Type}}
				s.event = on(events, "gen_ai.execute_tool.exception")
			}
			s.em = si.scope(family)

		case world.StepInternal:
			s.spanKind = engine.SpanInternal
			s.name, s.desc = st.Internal, st.Internal
			s.em = si.scope("app")
			s.actor = si.actor
			s.median, s.sigma, s.errs = float64(st.Latency.Nanoseconds()), 0.5, st.Errors
			s.failure = world.Failure{Type: lang.ExceptionType()}
			s.failAttrs = kv.Set{{Key: "error.type", Value: s.failure.Type}}
			s.event = on(events, "exception")
		}

		// The exceptions the step can lead to.
		if libKind != "" {
			l := libFor(lang.ID, libKind, system)
			typ := l.typ
			if lang.ID == "java" && libKind == "http" {
				typ += map[string]string{"500": "$InternalServerError", "503": "$ServiceUnavailable"}[s.failure.Code]
			}
			var fr []string
			outer := frames
			switch {
			case lang.ID == "python" && len(frames) > 0:
				// Python reports the cause from the frame that caught it, and
				// the new exception from where that frame raised it.
				hw := handlerWords(oi.op)
				fr = append(fr, l.frames...)
				fr = append(fr, n.pyFrame("client", class, method, oi.op.Kind, 0, pyCall(libKind, system, method)))
				fr = append(fr, n.pyFrame("service", n.short, hw, oi.op.Kind, 0, "return self."+snake(class)+"."+snake(method)+"(request)"))
				outer = append([]string{n.pyFrame("service", n.short, hw, oi.op.Kind, 2, "raise RuntimeError(f\"{operation} failed: {exc}\") from exc")}, frames[1:]...)
			case lang.ID != "go":
				fr = append(fr, l.frames...)
				fr = append(fr, n.appFrame("client", class, method, oi.op.Kind))
				if len(frames) > 0 {
					fr = append(fr, frames[0])
				}
			}
			s.exc = newExc(lang.ID, typ, msg, fr, nil)
			s.wrapped = newExc(lang.ID, lang.ExceptionType(), prefix+": "+msg, outer, s.exc)
		} else {
			own := ownFailures[rnd.Hash("own-failure", si.svc.Name, oi.op.Name, s.name)%uint64(len(ownFailures))]
			s.exc = newExc(lang.ID, lang.ExceptionType(), s.name+" failed: "+own, frames, nil)
			s.wrapped = s.exc
		}
		if s.statusMsg == "" && s.spanEvent {
			s.statusMsg = s.exc.msg
		}

		s.steps = g.prepareSteps(oi, st.Steps, inner, innerProvider, events, pruned, prefix, frames)
		out = append(out, s)
	}
	return out
}

// staticPath is a route up to its first parameter, for messages that name a
// URL without naming one request.
func staticPath(route string) string {
	if i := strings.IndexByte(route, '{'); i >= 0 {
		return route[:i]
	}
	return route
}

// hostWords names an outside API by its host: "api.paylane.example" is
// "paylane".
func hostWords(host string) string {
	parts := strings.Split(host, ".")
	for _, p := range parts {
		switch p {
		case "api", "www", "com", "example", "net", "org", "io":
			continue
		}
		return p
	}
	return parts[0]
}

func lastSegment(url string) string {
	s := strings.TrimRight(url, "/")
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	return singular(s)
}

// dbMethod names the repository method a database operation is made from.
func dbMethod(operation string) string {
	switch strings.ToUpper(operation) {
	case "SELECT":
		return "find"
	case "INSERT":
		return "insert"
	case "UPDATE":
		return "update"
	case "DELETE":
		return "delete"
	}
	return strings.ToLower(operation)
}

// finishReason is why a chat call stopped, in the provider's own words.
func finishReason(c *world.GenAICall) string {
	if c.Finish != "" {
		return c.Finish
	}
	if c.Provider == "anthropic" {
		return "end_turn"
	}
	return "stop"
}

// responseID gives the shape of a provider's response ids.
func responseID(provider string) (prefix string, n int) {
	switch provider {
	case "anthropic":
		return "msg_01", 22
	case "openai", "azure.ai.openai":
		return "chatcmpl-", 29
	}
	return "resp_", 24
}

func embeddingDims(model string) int {
	switch {
	case strings.Contains(model, "3-large"):
		return 3072
	case strings.Contains(model, "3-small"), strings.Contains(model, "ada-002"):
		return 1536
	}
	return 1024
}

// newLogLine prepares one of an operation's own log lines.
func newLogLine(si *svcInfo, op *world.Operation, text string) *logLine {
	l := &logLine{tmpl: engine.Parse(text)}
	n := si.n
	switch si.svc.Lang.ID {
	case "python":
		// Python's logging handler reports where the call was made.
		module := "service"
		if op.Kind == world.OpConsumer {
			module = "consumer"
		}
		l.attrs = kv.Set{
			{Key: "code.file.path", Value: "/app/" + n.snake + "/" + module + ".py"},
			{Key: "code.function.name", Value: snake(handlerWords(op))},
			{Key: "code.line.number", Value: line(n.service, op.Name, text)},
		}
	case "dotnet":
		// .NET logs through message templates: the values are attributes
		// and the template is kept beside them.
		format := text
		for _, v := range l.tmpl.Vars() {
			l.vars = append(l.vars, logVar{key: pascal(v), name: v})
			format = strings.ReplaceAll(format, "{"+v+"}", "{"+pascal(v)+"}")
		}
		l.attrs = kv.Set{{Key: "{OriginalFormat}", Value: format}}
	case "go":
		for _, v := range l.tmpl.Vars() {
			l.vars = append(l.vars, logVar{key: v, name: v})
		}
	case "nodejs":
		for _, v := range l.tmpl.Vars() {
			l.vars = append(l.vars, logVar{key: camel(v), name: v})
		}
	}
	return l
}
