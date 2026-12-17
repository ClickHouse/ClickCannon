package world

import "strings"

// Scope is an instrumentation scope: the library that produced a span, a
// metric or a log record.
type Scope struct {
	Name    string
	Version string
}

// Lang describes how services written in one language are instrumented:
// which SDK they report and which instrumentation library emits each kind of
// telemetry. The names follow what the real OpenTelemetry instrumentation for
// that language emits.
type Lang struct {
	ID             string
	SDKLanguage    string
	SDKVersion     string
	RuntimeName    string
	RuntimeVersion string
	Distro         string
	DistroVersion  string
	Executable     string
	// Units are the runtime units services in this language emit.
	Units  []string
	scopes map[string]Scope
}

// Scope returns the instrumentation scope for a family of telemetry such as
// "http.server", "db.postgresql" or "messaging.kafka". A family falls back to
// its parent ("db.postgresql" to "db") and finally to the service's own code.
func (l *Lang) Scope(family string) Scope {
	for f := family; f != ""; {
		if s, ok := l.scopes[f]; ok {
			return s
		}
		i := strings.LastIndex(f, ".")
		if i < 0 {
			break
		}
		f = f[:i]
	}
	return l.scopes["app"]
}

// SeverityText is how the language's usual logging library names a level,
// given as trace, debug, info, warn, error or fatal: .NET writes
// Information and Critical, Python WARNING and CRITICAL, Node.js lower case.
func (l *Lang) SeverityText(level string) string {
	var names map[string]string
	switch l.ID {
	case "dotnet":
		names = map[string]string{"trace": "Trace", "debug": "Debug", "info": "Information", "warn": "Warning", "error": "Error", "fatal": "Critical"}
	case "nodejs":
		return level
	case "python":
		names = map[string]string{"trace": "DEBUG", "warn": "WARNING", "fatal": "CRITICAL"}
	}
	if n, ok := names[level]; ok {
		return n
	}
	return strings.ToUpper(level)
}

// Langs returns the known language ids.
func Langs() []string { return []string{"dotnet", "go", "java", "nodejs", "python"} }

// LangByID returns a language profile, or nil.
func LangByID(id string) *Lang { return langs[id] }

var langs = map[string]*Lang{
	"go": {
		ID: "go", SDKLanguage: "go", SDKVersion: "1.38.0",
		RuntimeName: "go", RuntimeVersion: "go1.24.6", Executable: "server",
		Units: []string{"go"},
		scopes: map[string]Scope{
			"http":            {"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp", "0.63.0"},
			"rpc":             {"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc", "0.63.0"},
			"db":              {"github.com/XSAM/otelsql", "0.39.0"},
			"db.postgresql":   {"github.com/exaring/otelpgx", "0.9.3"},
			"db.redis":        {"github.com/redis/go-redis/extra/redisotel", "9.12.1"},
			"db.mongodb":      {"go.opentelemetry.io/contrib/instrumentation/go.mongodb.org/mongo-driver/v2/mongo/otelmongo", "0.63.0"},
			"messaging":       {"github.com/twmb/franz-go/plugin/kotel", "1.6.0"},
			"gen_ai":          {"github.com/openai/openai-go/otel", "0.4.0"},
			"runtime":         {"go.opentelemetry.io/contrib/instrumentation/runtime", "0.63.0"},
			"app":             {"app", ""},
			"log":             {"go.opentelemetry.io/contrib/bridges/otelslog", "0.13.0"},
			"otel":            {"go.opentelemetry.io/otel/sdk", "1.38.0"},
			"db.pool":         {"github.com/XSAM/otelsql", "0.39.0"},
			"http.connection": {"go.opentelemetry.io/contrib/instrumentation/net/http/httptrace/otelhttptrace", "0.63.0"},
		},
	},
	"java": {
		ID: "java", SDKLanguage: "java", SDKVersion: "1.52.0",
		RuntimeName: "OpenJDK Runtime Environment", RuntimeVersion: "21.0.8+9-LTS",
		Distro: "opentelemetry-java-instrumentation", DistroVersion: "2.18.1", Executable: "java",
		Units: []string{"jvm"},
		scopes: map[string]Scope{
			"http.server":        {"io.opentelemetry.tomcat-10.0", "2.18.1-alpha"},
			"http.client":        {"io.opentelemetry.java-http-client", "2.18.1-alpha"},
			"rpc":                {"io.opentelemetry.grpc-1.6", "2.18.1-alpha"},
			"db":                 {"io.opentelemetry.jdbc", "2.18.1-alpha"},
			"db.redis":           {"io.opentelemetry.lettuce-5.1", "2.18.1-alpha"},
			"db.mongodb":         {"io.opentelemetry.mongo-4.0", "2.18.1-alpha"},
			"db.elasticsearch":   {"io.opentelemetry.elasticsearch-rest-7.0", "2.18.1-alpha"},
			"db.pool":            {"io.opentelemetry.hikaricp-3.0", "2.18.1-alpha"},
			"messaging.kafka":    {"io.opentelemetry.kafka-clients-2.6", "2.18.1-alpha"},
			"messaging.rabbitmq": {"io.opentelemetry.rabbitmq-2.7", "2.18.1-alpha"},
			"messaging":          {"io.opentelemetry.jms-3.0", "2.18.1-alpha"},
			"gen_ai":             {"io.opentelemetry.openai-java-1.1", "2.18.1-alpha"},
			// The agent registers the JMX-based jvm.* metrics under the java8
			// module's name whichever JVM it runs on; the java17 module only
			// adds JFR-based metrics, which are off by default.
			"runtime":                 {"io.opentelemetry.runtime-telemetry-java8", "2.18.1-alpha"},
			"app":                     {"io.opentelemetry.spring-webmvc-6.0", "2.18.1-alpha"},
			"log":                     {"io.opentelemetry.logback-appender-1.0", "2.18.1-alpha"},
			"otel":                    {"io.opentelemetry.sdk", "1.52.0"},
			"http.connection":         {"io.opentelemetry.netty-4.1", "2.18.1-alpha"},
			"db.microsoft.sql_server": {"io.opentelemetry.jdbc", "2.18.1-alpha"},
		},
	},
	// A .NET 10 service on the auto-instrumentation release of April 2026
	// and the packages that release bundles. The ASP.NET Core metrics for
	// authentication, authorization, identity and the memory pool only exist
	// from .NET 10. The framework's own meters and activity sources are
	// created without a version, so their scopes have none.
	"dotnet": {
		ID: "dotnet", SDKLanguage: "dotnet", SDKVersion: "1.15.3",
		RuntimeName: ".NET", RuntimeVersion: "10.0.6",
		Distro: "opentelemetry-dotnet-instrumentation", DistroVersion: "1.15.0", Executable: "dotnet",
		Units: []string{"dotnet", "aspnetcore", "kestrel", "signalr"},
		scopes: map[string]Scope{
			"http.server":               {"Microsoft.AspNetCore", ""},
			"http.client":               {"System.Net.Http", ""},
			"rpc.server":                {"Microsoft.AspNetCore", ""},
			"rpc.client":                {"OpenTelemetry.Instrumentation.GrpcNetClient", "1.15.1-beta.1"},
			"db":                        {"OpenTelemetry.Instrumentation.EntityFrameworkCore", "1.15.1-beta.1"},
			"db.microsoft.sql_server":   {"OpenTelemetry.Instrumentation.SqlClient", "1.15.2"},
			"db.redis":                  {"OpenTelemetry.Instrumentation.StackExchangeRedis", "1.15.1-beta.1"},
			"db.pool":                   {"Microsoft.Data.SqlClient", "6.0.2"},
			"messaging":                 {"OpenTelemetry.Instrumentation.ConfluentKafka", "0.1.0-alpha.4"},
			"gen_ai":                    {"OpenAI.ChatClient", "2.3.0"},
			"runtime":                   {"System.Runtime", ""},
			"app":                       {"Shop.Diagnostics", "1.0.0"},
			"log":                       {"Microsoft.Extensions.Logging", ""},
			"otel":                      {"OpenTelemetry", "1.15.3"},
			"http.connection":           {"System.Net.Http", ""},
			"aspnetcore":                {"Microsoft.AspNetCore.Hosting", ""},
			"aspnetcore.routing":        {"Microsoft.AspNetCore.Routing", ""},
			"aspnetcore.diagnostics":    {"Microsoft.AspNetCore.Diagnostics", ""},
			"aspnetcore.rate_limiting":  {"Microsoft.AspNetCore.RateLimiting", ""},
			"aspnetcore.memory_pool":    {"Microsoft.AspNetCore.MemoryPool", ""},
			"aspnetcore.authentication": {"Microsoft.AspNetCore.Authentication", ""},
			"aspnetcore.authorization":  {"Microsoft.AspNetCore.Authorization", ""},
			"aspnetcore.identity":       {"Microsoft.AspNetCore.Identity", ""},
			"kestrel":                   {"Microsoft.AspNetCore.Server.Kestrel", ""},
			"signalr":                   {"Microsoft.AspNetCore.Http.Connections", ""},
		},
	},
	"nodejs": {
		ID: "nodejs", SDKLanguage: "nodejs", SDKVersion: "2.0.1",
		RuntimeName: "nodejs", RuntimeVersion: "22.18.0", Executable: "node",
		Units: []string{"nodejs", "v8js"},
		scopes: map[string]Scope{
			"http":               {"@opentelemetry/instrumentation-http", "0.203.0"},
			"rpc":                {"@opentelemetry/instrumentation-grpc", "0.203.0"},
			"db":                 {"@opentelemetry/instrumentation-knex", "0.48.0"},
			"db.mysql":           {"@opentelemetry/instrumentation-mysql2", "0.49.0"},
			"db.postgresql":      {"@opentelemetry/instrumentation-pg", "0.56.0"},
			"db.redis":           {"@opentelemetry/instrumentation-ioredis", "0.51.0"},
			"db.mongodb":         {"@opentelemetry/instrumentation-mongodb", "0.56.0"},
			"db.pool":            {"@opentelemetry/instrumentation-mysql2", "0.49.0"},
			"messaging.kafka":    {"@opentelemetry/instrumentation-kafkajs", "0.13.0"},
			"messaging.rabbitmq": {"@opentelemetry/instrumentation-amqplib", "0.50.0"},
			"messaging":          {"@opentelemetry/instrumentation-kafkajs", "0.13.0"},
			"gen_ai":             {"@opentelemetry/instrumentation-openai", "0.2.0"},
			"runtime":            {"@opentelemetry/instrumentation-runtime-node", "0.17.0"},
			"app":                {"@opentelemetry/instrumentation-express", "0.52.0"},
			"log":                {"@opentelemetry/winston-transport", "0.14.0"},
			"otel":               {"@opentelemetry/sdk-node", "0.203.0"},
			"http.connection":    {"@opentelemetry/instrumentation-undici", "0.14.0"},
		},
	},
	"python": {
		ID: "python", SDKLanguage: "python", SDKVersion: "1.36.0",
		RuntimeName: "cpython", RuntimeVersion: "3.12.11", Executable: "python3.12",
		Units: []string{"cpython"},
		scopes: map[string]Scope{
			"http.server":        {"opentelemetry.instrumentation.fastapi", "0.57b0"},
			"http.client":        {"opentelemetry.instrumentation.requests", "0.57b0"},
			"rpc":                {"opentelemetry.instrumentation.grpc", "0.57b0"},
			"db":                 {"opentelemetry.instrumentation.sqlalchemy", "0.57b0"},
			"db.postgresql":      {"opentelemetry.instrumentation.psycopg", "0.57b0"},
			"db.redis":           {"opentelemetry.instrumentation.redis", "0.57b0"},
			"db.mongodb":         {"opentelemetry.instrumentation.pymongo", "0.57b0"},
			"db.elasticsearch":   {"opentelemetry.instrumentation.elasticsearch", "0.57b0"},
			"db.pool":            {"opentelemetry.instrumentation.sqlalchemy", "0.57b0"},
			"messaging.kafka":    {"opentelemetry.instrumentation.confluent_kafka", "0.57b0"},
			"messaging.rabbitmq": {"opentelemetry.instrumentation.pika", "0.57b0"},
			"messaging":          {"opentelemetry.instrumentation.kafka", "0.57b0"},
			"gen_ai":             {"opentelemetry.instrumentation.openai_v2", "2.1b0"},
			"gen_ai.anthropic":   {"opentelemetry.instrumentation.anthropic", "0.44.1"},
			"runtime":            {"opentelemetry.instrumentation.system_metrics", "0.57b0"},
			"app":                {"app.tracing", ""},
			"log":                {"opentelemetry.sdk._logs._internal", ""},
			"otel":               {"opentelemetry.sdk", "1.36.0"},
			"http.connection":    {"opentelemetry.instrumentation.httpx", "0.57b0"},
		},
	},
}
