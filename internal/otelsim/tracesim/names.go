package tracesim

import (
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// names holds what a service's code would be called in its language: the
// package, the classes, the loggers. Stack traces and logger names are made
// from them, so a service looks the same in every signal.
type names struct {
	lang     string
	service  string // "checkout-service"
	short    string // "checkout"
	pascal   string // "Checkout"
	snake    string // "checkout_service"
	ns       string // "shop"
	nsPascal string // "Shop"
}

func newNames(s *world.Service) *names {
	short := s.Name
	for _, suffix := range []string{"-service", "-svc", "-api", "-server", "-worker"} {
		if strings.HasSuffix(short, suffix) && len(short) > len(suffix) {
			short = strings.TrimSuffix(short, suffix)
			break
		}
	}
	ns := identifier(s.Namespace)
	if ns == "" {
		ns = "app"
	}
	return &names{
		lang:     s.Lang.ID,
		service:  s.Name,
		short:    strings.ToLower(identifier(short)),
		pascal:   pascal(short),
		snake:    strings.ToLower(strings.ReplaceAll(identifier(strings.ReplaceAll(s.Name, "-", "_")), "__", "_")),
		ns:       strings.ToLower(ns),
		nsPascal: pascal(ns),
	}
}

// identifier keeps the letters, digits and underscores of s.
func identifier(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// words splits a name on anything that is not a letter or a digit.
func words(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	})
}

func pascal(s string) string {
	var b strings.Builder
	for _, w := range words(s) {
		b.WriteString(strings.ToUpper(w[:1]))
		b.WriteString(w[1:])
	}
	return b.String()
}

func camel(s string) string {
	p := pascal(s)
	if p == "" {
		return p
	}
	return strings.ToLower(p[:1]) + p[1:]
}

func snake(s string) string { return strings.ToLower(strings.Join(words(s), "_")) }

func singular(s string) string {
	switch {
	case strings.HasSuffix(s, "ies") && len(s) > 3:
		return s[:len(s)-3] + "y"
	case strings.HasSuffix(s, "ss"):
		return s
	case strings.HasSuffix(s, "s") && len(s) > 1:
		return s[:len(s)-1]
	}
	return s
}

// line is a stable line number for a place in the code.
func line(parts ...string) string {
	return strconv.Itoa(24 + int(rnd.Hash(parts...)%310))
}

// handlerWords names what an operation does, as the words a function name is
// made of: "get order", "create payment", "reserve".
func handlerWords(op *world.Operation) string {
	switch op.Kind {
	case world.OpGRPC:
		return op.RPCMethod
	case world.OpConsumer:
		return "handle message"
	}
	verb := map[string]string{"GET": "get", "POST": "create", "PUT": "update", "PATCH": "update", "DELETE": "delete", "HEAD": "head", "OPTIONS": "options"}[op.Method]
	noun, param := "", false
	for _, seg := range strings.Split(op.Route, "/") {
		switch {
		case seg == "":
		case strings.HasPrefix(seg, "{"):
			param = true
		default:
			noun, param = seg, false
		}
	}
	if noun == "" {
		return verb + " index"
	}
	if param || op.Method == "POST" {
		noun = singular(noun)
	}
	return verb + " " + noun
}

// handler is the name of the function that handles an operation, in the
// language's style.
func (n *names) handler(op *world.Operation) string {
	w := handlerWords(op)
	switch n.lang {
	case "python":
		if op.Kind == world.OpGRPC {
			return op.RPCMethod
		}
		return snake(w)
	case "dotnet":
		if op.Kind == world.OpConsumer {
			return "HandleAsync"
		}
		return pascal(w)
	case "java":
		if op.Kind == world.OpConsumer {
			return "onMessage"
		}
	case "nodejs":
		if op.Kind == world.OpConsumer {
			return "eachMessage"
		}
	}
	return camel(w)
}

// logger is the name of the logger the service's own code writes to. Java,
// .NET and Python report it as the instrumentation scope of their log
// records; an empty name means the language reports its logging bridge
// instead.
func (n *names) logger() string {
	switch n.lang {
	case "java":
		return "com." + n.ns + "." + n.short + "." + n.pascal + "Service"
	case "dotnet":
		return n.nsPascal + "." + n.pascal + ".Services." + n.pascal + "Service"
	case "python":
		return n.snake + ".service"
	}
	return ""
}

// Loggers the frameworks write to, by purpose.
const (
	logAccess = iota // one line per request served
	logErrHTTP
	logErrRPC
	logErrConsumer
	numLoggers
)

// frameworkLogger is the logger a framework reports a request or a failure
// on. Empty means the service's own logger.
func (n *names) frameworkLogger(which int) string {
	switch n.lang {
	case "java":
		switch which {
		case logErrHTTP:
			return "org.apache.catalina.core.ContainerBase.[Tomcat].[localhost].[/].[dispatcherServlet]"
		case logErrRPC:
			return "io.grpc.internal.SerializingExecutor"
		case logErrConsumer:
			return "org.springframework.kafka.listener.KafkaMessageListenerContainer"
		}
	case "dotnet":
		switch which {
		case logAccess:
			return "Microsoft.AspNetCore.Hosting.Diagnostics"
		case logErrHTTP:
			return "Microsoft.AspNetCore.Diagnostics.ExceptionHandlerMiddleware"
		case logErrRPC:
			return "Grpc.AspNetCore.Server.ServerCallHandler"
		}
	case "python":
		switch which {
		case logAccess:
			return "uvicorn.access"
		case logErrHTTP:
			return "uvicorn.error"
		case logErrRPC:
			return "grpc._server"
		}
	}
	return ""
}

// severityText is how the language's logging names a level: 0 info, 1
// warning, 2 error.
func severityText(lang *world.Lang, level int) string {
	return lang.SeverityText([...]string{"info", "warn", "error"}[level])
}

var severityNumber = [...]uint8{9, 13, 17}

// userAgent is what the language's usual HTTP client sends. Empty means it
// sends none.
func userAgent(l *world.Lang) string {
	switch l.ID {
	case "go":
		return "Go-http-client/1.1"
	case "java":
		return "Java-http-client/" + strings.SplitN(l.RuntimeVersion, "+", 2)[0]
	case "python":
		return "python-requests/2.32.4"
	case "nodejs":
		return "axios/1.11.0"
	}
	return ""
}

// browsers are the user agents of the people using the simulated system.
var browsers = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Safari/605.1.15",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Mobile/15E148 Safari/604.1",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Mobile/15E148 Safari/604.1",
	"Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Mobile Safari/537.36",
	"Mozilla/5.0 (Linux; Android 14; SM-S921B) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/138.0.0.0 Mobile Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:141.0) Gecko/20100101 Firefox/141.0",
	"Mozilla/5.0 (X11; Linux x86_64; rv:141.0) Gecko/20100101 Firefox/141.0",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/139.0.0.0 Safari/537.36 Edg/139.0.0.0",
	"Mozilla/5.0 (iPad; CPU OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Mobile/15E148 Safari/604.1",
	"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
}

// userAddress is the address a user's requests come from. The addresses are
// from the blocks reserved for documentation, so they are nobody's.
func userAddress(h uint64) string {
	blocks := [...]string{"203.0.113.", "198.51.100.", "192.0.2."}
	return blocks[h%3] + strconv.Itoa(1+int((h>>8)%254))
}

// externalAddress is a stable address for a host outside the system.
func externalAddress(host string) string {
	h := rnd.Hash("external-ip", host)
	return "198.51.100." + strconv.Itoa(1+int(h%254))
}

// path renders an HTTP route for one request: "/products/{id}" becomes
// "/products/1042".
type path struct {
	// fixed is the whole path when the route has no parameters.
	fixed string
	// parts alternate literal text and variable names, starting with text.
	parts []string
	// query is the variable a search route passes as its query string.
	query string
}

func newPath(route string) *path {
	p := &path{}
	if i := strings.LastIndex(route, "/"); i >= 0 && route[i+1:] == "search" {
		p.query = "query"
	}
	if !strings.Contains(route, "{") {
		p.fixed = route
		return p
	}
	rest, prev := route, ""
	for {
		i := strings.IndexByte(rest, '{')
		j := strings.IndexByte(rest, '}')
		if i < 0 || j < i {
			p.parts = append(p.parts, rest)
			break
		}
		lit := rest[:i]
		name := rest[i+1 : j]
		if segs := strings.Split(strings.Trim(prev+lit, "/"), "/"); name == "id" && len(segs) > 0 && segs[len(segs)-1] != "" {
			// "/orders/{id}" is an order: use the id the rest of the trace
			// knows it by.
			name = singular(segs[len(segs)-1]) + "_id"
		}
		p.parts = append(p.parts, lit, name)
		prev += lit
		rest = rest[j+1:]
	}
	return p
}

// render appends the path of one request.
func (p *path) render(dst []byte, r *request) []byte {
	if p.parts == nil {
		return append(dst, p.fixed...)
	}
	for i, s := range p.parts {
		if i%2 == 0 {
			dst = append(dst, s...)
		} else {
			dst = append(dst, r.get(s)...)
		}
	}
	return dst
}

// appendQuery appends s escaped for a query string.
func appendQuery(dst []byte, s string) []byte {
	const hex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~':
			dst = append(dst, c)
		case c == ' ':
			dst = append(dst, '+')
		default:
			dst = append(dst, '%', hex[c>>4], hex[c&15])
		}
	}
	return dst
}
