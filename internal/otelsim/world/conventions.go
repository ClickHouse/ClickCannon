package world

import (
	"strconv"
	"strings"
)

// This file holds the conventions the metric planner and the trace generator
// must agree on, so that a failing span and the metric series that counts it
// carry the same names and values.

// Ports the simulated services listen on.
const (
	HTTPPort = 8080
	GRPCPort = 9090
)

// KafkaPartitions is how many partitions each simulated Kafka topic has.
const KafkaPartitions = 3

// Address is the name other services reach this one by.
func (s *Service) Address() string { return s.Name }

// Port is the port the service listens on: the gRPC port when gRPC methods
// are all it serves, and the HTTP port otherwise.
func (s *Service) Port() int {
	grpc := false
	for _, op := range s.Operations {
		switch op.Kind {
		case OpHTTP:
			return HTTPPort
		case OpGRPC:
			grpc = true
		}
	}
	if grpc {
		return GRPCPort
	}
	return HTTPPort
}

// Failure is how a failed call shows up in telemetry.
type Failure struct {
	// Code is the protocol's own status: an HTTP status code, a gRPC status
	// name, a database error code. Empty when the protocol reports none.
	Code string
	// Type is the error.type attribute.
	Type string
	// Message is the status message.
	Message string
}

// HTTPServerFailure is a failed HTTP server request.
var HTTPServerFailure = Failure{Code: "500", Type: "500", Message: "Internal Server Error"}

// HTTPClientFailure is a failed outgoing HTTP request: to another simulated
// service (which answered 500) or to an API outside the system.
func HTTPClientFailure(external bool) Failure {
	if external {
		return Failure{Code: "503", Type: "503", Message: "Service Unavailable"}
	}
	return HTTPServerFailure
}

// HTTPOKStatus is the status code of a successful request with the method.
func HTTPOKStatus(method string) string {
	if method == "POST" {
		return "201"
	}
	return "200"
}

// GRPCFailure is a failed gRPC call, as both sides report it.
var GRPCFailure = Failure{Code: "INTERNAL", Type: "INTERNAL", Message: "internal error"}

// GRPCOK is the status of a successful gRPC call.
const GRPCOK = "OK"

// DBFailure is a failed database call for a db.system.name. The failures are
// ones that come back quickly (conflicts, deadlocks, rejections), not
// timeouts, so a failed call takes about as long as a successful one.
func DBFailure(system string) Failure {
	switch system {
	case "postgresql":
		return Failure{Code: "40001", Type: "40001", Message: "ERROR: could not serialize access due to concurrent update"}
	case "mysql", "mariadb":
		return Failure{Code: "1213", Type: "1213", Message: "Deadlock found when trying to get lock; try restarting transaction"}
	case "microsoft.sql_server":
		return Failure{Code: "1205", Type: "1205", Message: "Transaction (Process ID 64) was deadlocked on lock resources with another process and has been chosen as the deadlock victim. Rerun the transaction."}
	case "oracle.db":
		return Failure{Code: "ORA-00060", Type: "ORA-00060", Message: "ORA-00060: deadlock detected while waiting for resource"}
	case "mongodb":
		return Failure{Code: "112", Type: "112", Message: "WriteConflict error: this operation conflicted with another operation. Please retry your operation or multi-document transaction."}
	case "elasticsearch":
		return Failure{Code: "429", Type: "429", Message: "es_rejected_execution_exception: rejected execution of coordinating operation"}
	case "redis":
		return Failure{Code: "LOADING", Type: "LOADING", Message: "LOADING Redis is loading the dataset in memory"}
	}
	return Failure{Type: "timeout", Message: "operation timed out"}
}

// MessagingFailure is a failed messaging operation for a messaging.system.name.
func MessagingFailure(system string) Failure {
	switch system {
	case "kafka":
		return Failure{Type: "NOT_ENOUGH_REPLICAS", Message: "Messages are rejected since there are fewer in-sync replicas than required."}
	case "rabbitmq":
		return Failure{Type: "CONNECTION_FORCED", Message: "CONNECTION_FORCED - broker forced connection closure"}
	}
	return Failure{Type: "timeout", Message: "operation timed out"}
}

// GenAIFailure is a failed call to a generative-AI provider.
func GenAIFailure(provider string) Failure {
	switch provider {
	case "anthropic":
		return Failure{Code: "529", Type: "529", Message: "Overloaded"}
	case "openai", "azure.ai.openai":
		return Failure{Code: "429", Type: "429", Message: "Rate limit reached for requests"}
	}
	return Failure{Code: "500", Type: "500", Message: "Internal server error"}
}

// ExceptionType is the exception class a service written in the language
// reports when its own code fails.
func (l *Lang) ExceptionType() string {
	switch l.ID {
	case "java":
		return "java.lang.IllegalStateException"
	case "dotnet":
		return "System.InvalidOperationException"
	case "python":
		return "RuntimeError"
	case "nodejs":
		return "Error"
	}
	return "*errors.errorString"
}

// MessagingOps are the messaging.operation.name values for publishing,
// receiving and processing on a messaging system.
func MessagingOps(system string) (send, receive, process string) {
	if system == "kafka" {
		return "send", "poll", "process"
	}
	return "publish", "receive", "process"
}

// ResponseModel is the model name a provider reports back for a requested
// model: usually the dated snapshot the alias points to.
func ResponseModel(model string) string {
	switch model {
	case "gpt-4o-mini":
		return "gpt-4o-mini-2024-07-18"
	case "gpt-4o":
		return "gpt-4o-2024-08-06"
	case "gpt-4.1":
		return "gpt-4.1-2025-04-14"
	case "gpt-4.1-mini":
		return "gpt-4.1-mini-2025-04-14"
	case "claude-sonnet-4-5":
		return "claude-sonnet-4-5-20250929"
	case "claude-haiku-4-5":
		return "claude-haiku-4-5-20251001"
	case "claude-opus-4-1":
		return "claude-opus-4-1-20250805"
	}
	return model
}

// PoolName is the name of the connection pool a service uses for a database.
// Java services report HikariCP's own pool names; the rest follow the
// convention's fallback of "address:port/namespace".
func PoolName(lang *Lang, index int, address string, port int, namespace string) string {
	if lang != nil && lang.ID == "java" {
		return "HikariPool-" + strconv.Itoa(index+1)
	}
	var b strings.Builder
	b.WriteString(address)
	if port > 0 {
		b.WriteString(":" + strconv.Itoa(port))
	}
	if namespace != "" {
		b.WriteString("/" + namespace)
	}
	return b.String()
}

// Usage is what one service does, gathered from its operations: the calls it
// serves and the calls it makes.
type Usage struct {
	HTTPServer []*Operation
	RPCServer  []*Operation
	Consumers  []*Operation
	HTTPClient []*Step // calls to HTTP operations of other services and to outside APIs
	RPCClient  []*Step
	DB         []*Step
	Publish    []*Step
	GenAI      []GenAIStep
}

// GenAIStep is a generative-AI step with the agent it runs under, if any.
type GenAIStep struct {
	Step  *Step
	Agent string
	// Provider is the model provider whose SDK makes the step: its own, or
	// for agent and tool steps the provider of the agent's model.
	Provider string
}

// Usage gathers what the service does.
func (s *Service) Usage() *Usage {
	u := &Usage{}
	var walk func(steps []*Step, agent, provider string)
	walk = func(steps []*Step, agent, provider string) {
		for _, st := range steps {
			inner, innerProvider := agent, provider
			switch st.Kind {
			case StepCall:
				if st.Target.Kind == OpGRPC {
					u.RPCClient = append(u.RPCClient, st)
				} else {
					u.HTTPClient = append(u.HTTPClient, st)
				}
			case StepHTTP:
				u.HTTPClient = append(u.HTTPClient, st)
			case StepDB:
				u.DB = append(u.DB, st)
			case StepPublish:
				u.Publish = append(u.Publish, st)
			case StepGenAI:
				gs := GenAIStep{Step: st, Agent: agent, Provider: provider}
				switch st.GenAI.Operation {
				case "invoke_agent":
					gs.Provider, _ = AgentModel(st)
					inner, innerProvider = st.GenAI.Agent, gs.Provider
				case "chat", "embeddings":
					gs.Provider = st.GenAI.Provider
				}
				u.GenAI = append(u.GenAI, gs)
			}
			walk(st.Steps, inner, innerProvider)
		}
	}
	for _, op := range s.Operations {
		switch op.Kind {
		case OpHTTP:
			u.HTTPServer = append(u.HTTPServer, op)
		case OpGRPC:
			u.RPCServer = append(u.RPCServer, op)
		case OpConsumer:
			u.Consumers = append(u.Consumers, op)
		}
		walk(op.Steps, "", "")
	}
	return u
}

// Uses reports whether the service takes part in a kind of call: "http",
// "rpc", "db", "messaging" or "gen_ai".
func (u *Usage) Uses(kind string) bool {
	switch kind {
	case "http":
		return len(u.HTTPServer) > 0 || len(u.HTTPClient) > 0
	case "rpc":
		return len(u.RPCServer) > 0 || len(u.RPCClient) > 0
	case "db":
		return len(u.DB) > 0
	case "messaging":
		return len(u.Publish) > 0 || len(u.Consumers) > 0
	case "gen_ai":
		return len(u.GenAI) > 0
	}
	return false
}

// AgentModel returns the provider and model an agent step runs on: its own,
// or those of the first inference step nested under it.
func AgentModel(st *Step) (provider, model string) {
	if st.GenAI != nil && st.GenAI.Model != "" {
		return st.GenAI.Provider, st.GenAI.Model
	}
	for _, c := range st.Steps {
		if c.Kind == StepGenAI && (c.GenAI.Operation == "chat" || c.GenAI.Operation == "embeddings") {
			return c.GenAI.Provider, c.GenAI.Model
		}
		if p, m := AgentModel(c); m != "" {
			return p, m
		}
	}
	return "", ""
}

// NestedGenAI counts the inference and tool steps an agent step runs per
// invocation, on average.
func NestedGenAI(st *Step) (inference, tools float64) {
	var walk func(steps []*Step, w float64)
	walk = func(steps []*Step, w float64) {
		for _, c := range steps {
			cw := w * c.Prob() * float64(c.Times())
			if c.Kind == StepGenAI {
				switch c.GenAI.Operation {
				case "chat":
					inference += cw
				case "execute_tool":
					tools += cw
				}
			}
			walk(c.Steps, cw)
		}
	}
	walk(st.Steps, 1)
	return inference, tools
}
