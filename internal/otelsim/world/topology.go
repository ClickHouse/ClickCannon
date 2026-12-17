package world

import (
	_ "embed"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

//go:embed topology.default.yaml
var defaultTopology []byte

// Topology is the set of services and how they call each other.
type Topology struct {
	Services []*ServiceSpec `yaml:"services"`
}

// ServiceSpec is one service.
type ServiceSpec struct {
	Name       string       `yaml:"name"`
	Namespace  string       `yaml:"namespace"`
	Language   string       `yaml:"language"` // go | java | dotnet | nodejs | python
	Version    string       `yaml:"version"`
	Replicas   int          `yaml:"replicas"`
	Operations []*Operation `yaml:"operations"`
}

// OpKind is how an operation is invoked.
type OpKind int

// Kinds of operation.
const (
	OpHTTP OpKind = iota
	OpGRPC
	OpConsumer
)

// Operation is something a service does: an HTTP route, a gRPC method or a
// message consumer.
type Operation struct {
	// Name is "METHOD /route" for HTTP, "package.Service/Method" for gRPC, or
	// any label for a consumer.
	Name string `yaml:"name"`
	// Weight above zero makes this an entry operation and sets its share of
	// user traffic.
	Weight  float64       `yaml:"weight"`
	Latency time.Duration `yaml:"latency"`
	Errors  float64       `yaml:"errors"`
	Consume *Messaging    `yaml:"consume"`
	Steps   []*Step       `yaml:"steps"`
	Logs    []string      `yaml:"logs"`

	// Resolved fields.
	Kind       OpKind   `yaml:"-"`
	Service    *Service `yaml:"-"`
	Method     string   `yaml:"-"` // HTTP method
	Route      string   `yaml:"-"` // HTTP route
	RPCService string   `yaml:"-"`
	RPCMethod  string   `yaml:"-"`
	// Visits is how many times the operation runs per user request, on average.
	Visits float64 `yaml:"-"`
	// Cum is the cumulative entry weight, for picking an entry operation.
	Cum float64 `yaml:"-"`
}

// StepKind is what a step does.
type StepKind int

// Kinds of step.
const (
	StepCall StepKind = iota
	StepDB
	StepPublish
	StepGenAI
	StepHTTP
	StepInternal
)

// Step is one thing an operation does while handling a request.
type Step struct {
	Call     string     `yaml:"call"` // "service/operation name"
	DB       *DBCall    `yaml:"db"`
	Publish  *Messaging `yaml:"publish"`
	GenAI    *GenAICall `yaml:"genai"`
	HTTP     *HTTPCall  `yaml:"http"`
	Internal string     `yaml:"internal"` // name of an in-process span

	// Probability is how often the step runs (default 1).
	Probability float64 `yaml:"probability"`
	// Count repeats the step (default 1).
	Count int `yaml:"count"`
	// Latency and Errors apply to internal steps.
	Latency time.Duration `yaml:"latency"`
	Errors  float64       `yaml:"errors"`
	// Steps nest under internal steps and GenAI agent and tool steps.
	Steps []*Step `yaml:"steps"`

	// Resolved fields.
	Kind      StepKind     `yaml:"-"`
	Target    *Operation   `yaml:"-"` // StepCall
	Inst      *Instance    `yaml:"-"` // StepDB, StepPublish: the endpoint called
	Dep       *Actor       `yaml:"-"` // whose incidents affect the step
	Consumers []*Operation `yaml:"-"` // StepPublish: operations that consume it
	Owner     *Service     `yaml:"-"`
	// Visits is how many times the step runs per user request, on average.
	Visits float64 `yaml:"-"`
}

// DBCall is a database call.
type DBCall struct {
	System     string        `yaml:"system"` // db.system.name
	Namespace  string        `yaml:"namespace"`
	Collection string        `yaml:"collection"`
	Operation  string        `yaml:"operation"`
	Statement  string        `yaml:"statement"`
	Latency    time.Duration `yaml:"latency"`
	Errors     float64       `yaml:"errors"`
	Rows       int           `yaml:"rows"`
}

// Messaging is a message destination, as published to or consumed from.
type Messaging struct {
	System      string        `yaml:"system"` // kafka | rabbitmq | ...
	Destination string        `yaml:"destination"`
	Group       string        `yaml:"group"`
	Latency     time.Duration `yaml:"latency"`
	Errors      float64       `yaml:"errors"`
}

// GenAICall is a generative-AI operation.
type GenAICall struct {
	// Operation is chat, embeddings, invoke_agent or execute_tool.
	Operation    string        `yaml:"operation"`
	Provider     string        `yaml:"provider"`
	Model        string        `yaml:"model"`
	Agent        string        `yaml:"agent"`
	Tool         string        `yaml:"tool"`
	InputTokens  int           `yaml:"input_tokens"`
	OutputTokens int           `yaml:"output_tokens"`
	Finish       string        `yaml:"finish"`
	Latency      time.Duration `yaml:"latency"`
	Errors       float64       `yaml:"errors"`
}

// HTTPCall is a call to an HTTP API outside the simulated system.
type HTTPCall struct {
	Method  string        `yaml:"method"`
	URL     string        `yaml:"url"`
	Latency time.Duration `yaml:"latency"`
	Errors  float64       `yaml:"errors"`
}

// Prob is the step's probability, defaulting to 1.
func (s *Step) Prob() float64 {
	if s.Probability <= 0 {
		return 1
	}
	return math.Min(s.Probability, 1)
}

// Times is the step's repeat count, defaulting to 1.
func (s *Step) Times() int {
	if s.Count < 1 {
		return 1
	}
	return s.Count
}

// DefaultTopology returns the built-in topology.
func DefaultTopology() (*Topology, error) { return ParseTopology(defaultTopology) }

// DefaultTopologyYAML returns the built-in topology file, for writing out as a
// starting point.
func DefaultTopologyYAML() []byte { return append([]byte(nil), defaultTopology...) }

// LoadTopology reads a topology file.
func LoadTopology(path string) (*Topology, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	t, err := ParseTopology(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// ParseTopology reads a topology and checks its shape. References between
// services are resolved later, by Build.
func ParseTopology(data []byte) (*Topology, error) {
	var t Topology
	if err := yaml.UnmarshalWithOptions(data, &t, yaml.DisallowUnknownField()); err != nil {
		return nil, fmt.Errorf("topology: %w", err)
	}
	if len(t.Services) == 0 {
		return nil, errors.New("topology: no services")
	}
	seen := map[string]bool{}
	entries := 0
	for _, s := range t.Services {
		if s.Name == "" {
			return nil, errors.New("topology: a service has no name")
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("topology: service %q is defined twice", s.Name)
		}
		seen[s.Name] = true
		if _, ok := langs[s.Language]; !ok {
			return nil, fmt.Errorf("topology: service %q: language must be one of go, java, dotnet, nodejs, python, not %q", s.Name, s.Language)
		}
		if s.Replicas < 0 || s.Replicas > 10000 {
			return nil, fmt.Errorf("topology: service %q: replicas out of range", s.Name)
		}
		ops := map[string]bool{}
		for _, op := range s.Operations {
			if ops[op.Name] {
				return nil, fmt.Errorf("topology: service %q defines operation %q twice", s.Name, op.Name)
			}
			ops[op.Name] = true
			if err := op.classify(); err != nil {
				return nil, fmt.Errorf("topology: service %q: %w", s.Name, err)
			}
			if op.Weight > 0 {
				if op.Kind != OpHTTP {
					return nil, fmt.Errorf("topology: service %q: entry operation %q must be an HTTP route", s.Name, op.Name)
				}
				entries++
			}
			if err := checkSteps(op.Steps); err != nil {
				return nil, fmt.Errorf("topology: service %q, operation %q: %w", s.Name, op.Name, err)
			}
		}
	}
	if entries == 0 {
		return nil, errors.New("topology: no entry operation (give at least one HTTP operation a weight)")
	}
	return &t, nil
}

var httpOp = regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) (/\S*)$`)

func (op *Operation) classify() error {
	switch {
	case op.Name == "":
		return errors.New("an operation has no name")
	case op.Errors < 0 || op.Errors > 1:
		return fmt.Errorf("operation %q: errors must be between 0 and 1", op.Name)
	case op.Consume != nil:
		if op.Consume.System == "" || op.Consume.Destination == "" {
			return fmt.Errorf("operation %q: consume needs system and destination", op.Name)
		}
		op.Kind = OpConsumer
		return nil
	}
	if m := httpOp.FindStringSubmatch(op.Name); m != nil {
		op.Kind, op.Method, op.Route = OpHTTP, m[1], m[2]
		return nil
	}
	if i := strings.LastIndex(op.Name, "/"); i > 0 && i < len(op.Name)-1 && !strings.Contains(op.Name, " ") {
		op.Kind, op.RPCService, op.RPCMethod = OpGRPC, op.Name[:i], op.Name[i+1:]
		return nil
	}
	return fmt.Errorf(`operation %q is neither an HTTP route ("GET /path"), a gRPC method ("pkg.Service/Method") nor a consumer`, op.Name)
}

func checkSteps(steps []*Step) error {
	for i, s := range steps {
		n := 0
		if s.Call != "" {
			n++
			s.Kind = StepCall
		}
		if s.DB != nil {
			n++
			s.Kind = StepDB
			if s.DB.System == "" || s.DB.Operation == "" {
				return fmt.Errorf("step %d: db needs system and operation", i+1)
			}
		}
		if s.Publish != nil {
			n++
			s.Kind = StepPublish
			if s.Publish.System == "" || s.Publish.Destination == "" {
				return fmt.Errorf("step %d: publish needs system and destination", i+1)
			}
		}
		if s.GenAI != nil {
			n++
			s.Kind = StepGenAI
			switch s.GenAI.Operation {
			case "chat", "embeddings":
				if s.GenAI.Provider == "" || s.GenAI.Model == "" {
					return fmt.Errorf("step %d: genai %s needs provider and model", i+1, s.GenAI.Operation)
				}
			case "invoke_agent":
				if s.GenAI.Agent == "" {
					return fmt.Errorf("step %d: genai invoke_agent needs agent", i+1)
				}
			case "execute_tool":
				if s.GenAI.Tool == "" {
					return fmt.Errorf("step %d: genai execute_tool needs tool", i+1)
				}
			default:
				return fmt.Errorf("step %d: genai operation must be chat, embeddings, invoke_agent or execute_tool, not %q", i+1, s.GenAI.Operation)
			}
		}
		if s.HTTP != nil {
			n++
			s.Kind = StepHTTP
			if s.HTTP.Method == "" || !strings.Contains(s.HTTP.URL, "://") {
				return fmt.Errorf("step %d: http needs method and an absolute url", i+1)
			}
		}
		if s.Internal != "" {
			n++
			s.Kind = StepInternal
		}
		if n != 1 {
			return fmt.Errorf("step %d: must have exactly one of call, db, publish, genai, http, internal", i+1)
		}
		if s.Probability < 0 || s.Probability > 1 {
			return fmt.Errorf("step %d: probability must be between 0 and 1", i+1)
		}
		if len(s.Steps) > 0 {
			nested := s.Kind == StepInternal || (s.Kind == StepGenAI && (s.GenAI.Operation == "invoke_agent" || s.GenAI.Operation == "execute_tool"))
			if !nested {
				return fmt.Errorf("step %d: only internal, genai invoke_agent and genai execute_tool steps can have nested steps", i+1)
			}
			if err := checkSteps(s.Steps); err != nil {
				return err
			}
		}
	}
	return nil
}

// Term is one contribution to an operation's duration and failure ratio:
// its own work, a database call, a downstream service. Metric models sum the
// terms to follow the same latency and error behaviour the traces show.
type Term struct {
	Median float64 // seconds, before any incident
	Actor  *Actor  // whose incidents scale it; nil for none
	Err    float64 // base failure ratio
	Weight float64 // expected executions per execution of the parent
	Prop   float64 // probability that a failure here fails the parent
}

// ErrPropagate is how often a failed step fails the operation it is part of;
// the rest are handled (retried, degraded, ignored).
const ErrPropagate = 0.85

// Terms lists the contributions to the operation's duration and failures.
func (op *Operation) Terms() []Term {
	out := []Term{{Median: op.Latency.Seconds(), Actor: op.Service.Actor, Err: op.Errors, Weight: 1, Prop: 1}}
	return appendStepTerms(out, op.Steps, 1, ErrPropagate)
}

// Terms lists the contributions to one execution of the step. The step's own
// failure is the step's failure; failures of what is nested under it reach it
// with the usual probability.
func (s *Step) Terms() []Term {
	return appendStepTerms(nil, []*Step{{
		Call: s.Call, DB: s.DB, Publish: s.Publish, GenAI: s.GenAI, HTTP: s.HTTP, Internal: s.Internal,
		Latency: s.Latency, Errors: s.Errors, Steps: s.Steps,
		Kind: s.Kind, Target: s.Target, Inst: s.Inst, Dep: s.Dep, Owner: s.Owner,
	}}, 1, 1)
}

// appendStepTerms adds the terms of steps that each run weight times per
// execution of the thing being described and whose failure fails it with
// probability prop.
func appendStepTerms(out []Term, steps []*Step, weight, prop float64) []Term {
	for _, s := range steps {
		w := weight * s.Prob() * float64(s.Times())
		p := prop
		switch s.Kind {
		case StepCall:
			out = append(out, Term{Median: 2 * NetworkHop.Seconds(), Weight: w, Prop: p})
			for _, t := range s.Target.Terms() {
				t.Weight *= w
				t.Prop *= p
				out = append(out, t)
			}
		case StepDB:
			out = append(out, Term{Median: s.DB.Latency.Seconds(), Actor: s.Dep, Err: s.DB.Errors, Weight: w, Prop: p})
		case StepPublish:
			out = append(out, Term{Median: s.Publish.latency().Seconds(), Actor: s.Dep, Err: s.Publish.Errors, Weight: w, Prop: p})
		case StepHTTP:
			out = append(out, Term{Median: s.HTTP.Latency.Seconds(), Actor: s.Dep, Err: s.HTTP.Errors, Weight: w, Prop: p})
		case StepGenAI:
			out = append(out, Term{Median: s.GenAI.Latency.Seconds(), Actor: s.Dep, Err: s.GenAI.Errors, Weight: w, Prop: p})
			out = appendStepTerms(out, s.Steps, w, p*ErrPropagate)
		case StepInternal:
			var a *Actor
			if s.Owner != nil {
				a = s.Owner.Actor
			}
			out = append(out, Term{Median: s.Latency.Seconds(), Actor: a, Err: s.Errors, Weight: w, Prop: p})
			out = appendStepTerms(out, s.Steps, w, p*ErrPropagate)
		}
	}
	return out
}

// NetworkHop is the time a request spends on the wire between two services,
// each way.
const NetworkHop = 350 * time.Microsecond

func (m *Messaging) latency() time.Duration {
	if m.Latency > 0 {
		return m.Latency
	}
	return 2 * time.Millisecond
}

// PublishLatency is the time a publish takes.
func (m *Messaging) PublishLatency() time.Duration { return m.latency() }

// Usual returns how long the operation takes (seconds) and how often it
// fails while nothing is wrong.
func (op *Operation) Usual() (seconds, errRatio float64) { return eval(op.Terms(), 0, true) }

// Eval returns the expected duration (seconds) and failure ratio of the terms
// at t.
func Eval(terms []Term, t int64) (seconds, errRatio float64) { return eval(terms, t, false) }

// eval is Eval; with usual it leaves the actors out and returns what the
// terms come to while nothing is wrong.
func eval(terms []Term, t int64, usual bool) (seconds, errRatio float64) {
	ok := 1.0
	for i := range terms {
		tm := &terms[i]
		lat, add := 1.0, 0.0
		if tm.Actor != nil && !usual {
			s := tm.Actor.Sample(t)
			lat, add = s.Latency, s.Errors
		}
		seconds += tm.Weight * tm.Median * lat
		e := (1 - (1-tm.Err)*(1-add)) * tm.Prop
		if e > 0 {
			ok *= math.Pow(1-math.Min(e, 1), tm.Weight)
		}
	}
	return seconds, 1 - ok
}
