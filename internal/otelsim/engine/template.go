package engine

import (
	"math"
	"strconv"
	"strings"
	"time"

	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/rnd"
)

// Template is a string with placeholders that are filled for every record.
//
// A placeholder is {name} or {name:arg:arg}. The built-in ones are:
//
//	{int:lo:hi}               a whole number between lo and hi
//	{float:lo:hi:decimals}    a number between lo and hi (2 decimals by default)
//	{lognorm:median:sigma:d}  a skewed number around median (d decimals, default 2)
//	{took:median:sigma:d}     the same, for how long something took: while
//	                          an incident slows whoever writes the record,
//	                          it is that many times longer
//	{count:median:sigma:d}    the same, for how many of something there
//	                          were in a period: it follows how busy whoever
//	                          writes the record is at that moment
//	{spent:median:sigma:d}    the same, for the time all of them took
//	                          together: it follows both. The counts and
//	                          times of one record share their scatter: a
//	                          minute with a fifth more executions than
//	                          usual has a fifth more rows as well. A time
//	                          has half as much scatter again of its own
//	{hex:n}                   n lowercase hex digits
//	{uuid}                    a random UUID
//	{ip}                      a private IPv4 address
//	{pick:a|b|c}              one of the alternatives
//	{time}                    the record's time, RFC 3339 with milliseconds
//	{time:layout}             the record's time in a named layout: clf
//	                          (16/Dec/2026:14:03:07 +0000), sql (2026-12-16
//	                          14:03:07.123 UTC), syslog (Dec 16 14:03:07),
//	                          iso (2026-12-16T14:03:07Z), date (2026-12-16),
//	                          clock (14:03:07.123), unix, unixms; or one part
//	                          of it, to build any other format from: year,
//	                          yy (26), month (12), day (16), mon (Dec),
//	                          MON (DEC), weekday (Wed),
//	                          hms (14:03:07), ms (123), us (123456), ns
//	{time:-n}                 a time up to n seconds before the record's
//	{time:-n:layout}          both
//	{time:-name}              the time exactly as many seconds before the
//	{time:-name:layout}       record's as the number the record keeps under
//	                          that name: when something that took {took}
//	                          seconds began
//	{seq}                     a number that goes up by one per record,
//	                          from 1
//	{seq:n}                   the same, from n
//	{name=placeholder}        the placeholder's value, kept under a name:
//	                          within one record the same name always gives
//	                          the same value, and {name} alone repeats it, so
//	                          that a line and its attributes can agree
//	                          ({ms=lognorm:40:1:1} in the body, {ms} in an
//	                          attribute). Where in the record the value is
//	                          kept does not matter (see Context.From).
//
// Any other {name} is looked up in the variables the caller passes to Render
// (the trace generator supplies request values such as {order_id} this way).
// Braces that are not a placeholder are kept as they are, so a JSON body needs
// no escaping.
type Template struct {
	parts []part
	// Plain is set when the template has no placeholders.
	Plain bool
	raw   string
	// number is set for an attribute value that is one number and nothing
	// else; see ParseValue.
	number bool
	// keeps are the placeholders of the template that keep a value under a
	// name, each as a template of its own, by name; the first place a name
	// is kept counts.
	keeps map[string]*Template
}

type partKind uint8

const (
	pLiteral partKind = iota
	pInt
	pFloat
	pLogNorm
	pHex
	pUUID
	pIP
	pPick
	pTime
	pSeq
	pVar
)

type part struct {
	kind    partKind
	text    string // literal text, or the variable name
	a, b    float64
	n       int
	choices []string
	save    string // the name the value is kept under, for {name=...}
	off     string // {time:-name}: the name of a kept number of seconds
	slow    bool   // {took}, {spent}: a duration, which an incident's slow-down multiplies
	busy    bool   // {count}, {spent}: a total, which follows the writer's activity
}

// Context is what Render needs besides the template: the random stream, the
// record's time and any variables.
type Context struct {
	Rand *rnd.Rand
	// Time is the record's time in Unix nanoseconds.
	Time int64
	// Seq is the record's sequence number.
	Seq uint64
	// Slow is how many times slower an incident makes things, at the
	// record's time, for whoever writes it: {took} multiplies by it. Zero
	// and one are no slower.
	Slow float64
	// Busy is how busy whoever writes the record is at its time, relative
	// to its long-run mean: {count} and {spent} multiply by it. Zero is as
	// busy as usual.
	Busy float64
	// tide is the scatter the record's {count} and {spent} values share,
	// as a standard normal deviate, once one of them has drawn it.
	tide  float64
	tided bool
	// Var resolves variables. It may be nil.
	Var func(name string) (string, bool)
	// Saved holds the values the record has made under a name so far. The
	// caller calls Reset before each new record.
	Saved []Saved
	// From are the templates this record is made of: the body, the
	// attribute values and the values it keeps without writing them, as
	// they were picked for it. A name that is used before the text that
	// keeps it is filled, is filled from the one of them that keeps it, so
	// that the order in which the parts of a record are written does not
	// matter. It may be nil: a name is then only known once the text that
	// keeps it is filled.
	From []*Template

	scratch []byte
	depth   int
}

// Reset readies the context for the next record: what the last one kept
// under a name is forgotten, and the scatter its counts shared.
func (c *Context) Reset() {
	c.Saved = c.Saved[:0]
	c.tided = false
}

// Saved is a value made by {name=placeholder}.
type Saved struct {
	Name string
	// Text is the value as it was written. A number ({float}, {lognorm}) is
	// kept as Num with its decimals instead, because how it is written
	// depends on where: fixed decimals inside text, shortest form as an
	// attribute's whole value.
	Text  string
	Num   float64
	Dec   int
	IsNum bool
}

func (c *Context) saved(name string) *Saved {
	for i := range c.Saved {
		if c.Saved[i].Name == name {
			return &c.Saved[i]
		}
	}
	return nil
}

// lookup returns the value the record keeps under a name: the one made
// already, or the one that the template of the record which keeps it makes
// now.
func (c *Context) lookup(name string) *Saved {
	if s := c.saved(name); s != nil {
		return s
	}
	if c.depth > 3 {
		// The values are defined in terms of each other.
		return nil
	}
	for _, t := range c.From {
		k := t.keeps[name]
		if k == nil {
			continue
		}
		c.depth++
		c.scratch = k.Render(c.scratch[:0], c)
		c.depth--
		return c.saved(name)
	}
	// Nothing keeps it.
	return nil
}

// seconds is a kept value as a number of seconds, or 0: the number as it is
// written, with the decimals it is written with, so that a time which goes
// back by it agrees with it to the last digit.
func (s *Saved) seconds() float64 {
	if s == nil {
		return 0
	}
	if s.IsNum {
		scale := math.Pow(10, float64(s.Dec))
		return math.Round(s.Num*scale) / scale
	}
	v, _ := strconv.ParseFloat(s.Text, 64)
	return v
}

// goesBack lists the names of kept numbers the template's times go back by
// ({time:-name}), and keeps the names it keeps a value under.
func (t *Template) goesBack() (back, keeps []string) {
	for i := range t.parts {
		if t.parts[i].off != "" {
			back = append(back, t.parts[i].off)
		}
		if t.parts[i].save != "" {
			keeps = append(keeps, t.parts[i].save)
		}
	}
	return back, keeps
}

func (s *Saved) append(dst []byte, number bool) []byte {
	switch {
	case !s.IsNum:
		return append(dst, s.Text...)
	case number:
		return kv.AppendNumber(dst, s.Num, s.Dec)
	}
	return strconv.AppendFloat(dst, s.Num, 'f', s.Dec, 64)
}

// Parse compiles a template. It never fails: anything it does not recognise
// stays literal text.
func Parse(s string) *Template {
	t := &Template{raw: s}
	lit := func(text string) {
		if text == "" {
			return
		}
		if n := len(t.parts); n > 0 && t.parts[n-1].kind == pLiteral {
			t.parts[n-1].text += text
			return
		}
		t.parts = append(t.parts, part{kind: pLiteral, text: text})
	}
	rest := s
	for {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			lit(rest)
			break
		}
		j := strings.IndexByte(rest[i:], '}')
		if j < 0 {
			lit(rest)
			break
		}
		lit(rest[:i])
		inner := rest[i+1 : i+j]
		if p, ok := parsePlaceholder(inner); ok {
			t.parts = append(t.parts, p)
			rest = rest[i+j+1:]
			continue
		}
		// Not a placeholder: keep the brace and carry on after it, so that a
		// placeholder nested inside (JSON with values to fill) is still found.
		lit("{")
		rest = rest[i+1:]
	}
	t.Plain = len(t.parts) == 0 || (len(t.parts) == 1 && t.parts[0].kind == pLiteral)
	for i := range t.parts {
		p := &t.parts[i]
		if p.save == "" || t.keeps[p.save] != nil {
			continue
		}
		if t.keeps == nil {
			t.keeps = map[string]*Template{}
		}
		t.keeps[p.save] = &Template{parts: []part{*p}}
	}
	return t
}

// ParseValue compiles the template of an attribute's value. It differs from
// Parse in one case: a value that is a single {float} or {lognorm}
// placeholder is a number, and is written as OTLP consumers print numbers
// (0.25, not 0.2500; 3, not 3.0), with the placeholder's decimals as the
// most it keeps. A typed attribute then reads the same whether the row was
// inserted directly or went through a collector, which reformats numbers.
// Inside text (a log line's "took 0.250 s") the decimals stay fixed.
func ParseValue(s string) *Template {
	t := Parse(s)
	// A lone {name} counts too: it may repeat a number made elsewhere in the
	// record.
	if len(t.parts) == 1 && (t.parts[0].kind == pFloat || t.parts[0].kind == pLogNorm || t.parts[0].kind == pVar) {
		t.number = true
	}
	return t
}

// timeLayouts are the named layouts of {time:layout}.
var timeLayouts = map[string]string{
	"rfc3339": "2006-01-02T15:04:05.000Z",
	"iso":     "2006-01-02T15:04:05Z",
	"clf":     "02/Jan/2006:15:04:05 -0700",
	"sql":     "2006-01-02 15:04:05.000 UTC",
	"syslog":  "Jan _2 15:04:05",
	"date":    "2006-01-02",
	"clock":   "15:04:05.000",
	"unix":    "unix",
	"unixms":  "unixms",
	"year":    "2006",
	"yy":      "06",
	"month":   "01",
	"day":     "02",
	"mon":     "Jan",
	"MON":     "MON",
	"weekday": "Mon",
	"hms":     "15:04:05",
	"ms":      "ms",
	"us":      "us",
	"ns":      "ns",
}

// appendPadded appends v in decimal, left-padded with zeros to width digits.
func appendPadded(dst []byte, v int64, width int) []byte {
	var b [20]byte
	i := len(b)
	for ; v > 0 || i == len(b); v /= 10 {
		i--
		b[i] = byte('0' + v%10)
	}
	for len(b)-i < width {
		i--
		b[i] = '0'
	}
	return append(dst, b[i:]...)
}

func identifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

func parsePlaceholder(inner string) (part, bool) {
	// {name=placeholder}: a value kept under a name.
	if name, rest, ok := strings.Cut(inner, "="); ok && identifier(name) {
		p, ok := parsePlaceholder(rest)
		if !ok || p.kind == pVar || p.save != "" {
			return part{}, false
		}
		p.save = name
		return p, true
	}
	name, args, _ := strings.Cut(inner, ":")
	switch name {
	case "pick":
		if args == "" {
			return part{}, false
		}
		return part{kind: pPick, choices: strings.Split(args, "|")}, true
	case "int", "float", "lognorm", "took", "count", "spent":
		if args == "" && name != "int" && name != "float" && name != "lognorm" {
			// {took} alone is a value kept under that name, as any other
			// name is; so are {count} and {spent}.
			break
		}
		f := strings.Split(args, ":")
		if len(f) < 2 {
			return part{}, false
		}
		a, err1 := strconv.ParseFloat(f[0], 64)
		b, err2 := strconv.ParseFloat(f[1], 64)
		if err1 != nil || err2 != nil {
			return part{}, false
		}
		p := part{a: a, b: b, n: 2}
		if len(f) > 2 {
			n, err := strconv.Atoi(f[2])
			if err != nil || n < 0 || n > 9 {
				return part{}, false
			}
			p.n = n
		}
		switch name {
		case "int":
			if b < a {
				return part{}, false
			}
			p.kind = pInt
		case "float":
			if b < a {
				return part{}, false
			}
			p.kind = pFloat
		default:
			if a <= 0 || b < 0 {
				return part{}, false
			}
			p.kind = pLogNorm
			p.slow = name == "took" || name == "spent"
			p.busy = name == "count" || name == "spent"
		}
		return p, true
	case "hex":
		n, err := strconv.Atoi(args)
		if err != nil || n < 1 || n > 128 {
			return part{}, false
		}
		return part{kind: pHex, n: n}, true
	case "uuid":
		if args != "" {
			return part{}, false
		}
		return part{kind: pUUID}, true
	case "ip":
		if args != "" {
			return part{}, false
		}
		return part{kind: pIP}, true
	case "seq":
		// {seq:n} counts from n and not from 1.
		p := part{kind: pSeq, a: 1}
		if args != "" {
			n, err := strconv.ParseUint(args, 10, 53)
			if err != nil {
				return part{}, false
			}
			p.a = float64(n)
		}
		return p, true
	case "time":
		p := part{kind: pTime, text: timeLayouts["rfc3339"]}
		for i, arg := range strings.Split(args, ":") {
			if arg == "" && args == "" {
				break
			}
			if n, err := strconv.ParseFloat(arg, 64); err == nil && i == 0 {
				p.a = math.Abs(n)
				continue
			}
			if i == 0 && strings.HasPrefix(arg, "-") && identifier(arg[1:]) && timeLayouts[arg[1:]] == "" {
				// Back by the number kept under a name.
				p.off = arg[1:]
				continue
			}
			layout, ok := timeLayouts[arg]
			if !ok || (i > 0 && p.n > 0) {
				return part{}, false
			}
			p.text, p.n = layout, 1
		}
		// n marked that a layout was given; as the decimals of a kept value
		// it means nothing for a time.
		p.n = 0
		return p, true
	}
	// A variable: a plain identifier, as in {order_id} or {k8s.pod.name}.
	if !identifier(inner) {
		return part{}, false
	}
	return part{kind: pVar, text: inner}, true
}

// builtins are the names of the built-in placeholders.
var builtins = map[string]string{
	"int":     "{int:lo:hi} needs two numbers, the second not below the first",
	"float":   "{float:lo:hi:decimals} needs two numbers, the second not below the first, and at most 9 decimals",
	"lognorm": "{lognorm:median:sigma:decimals} needs a median above zero, a sigma, and at most 9 decimals",
	"took":    "{took:median:sigma:decimals} needs a median above zero, a sigma, and at most 9 decimals",
	"count":   "{count:median:sigma:decimals} needs a median above zero, a sigma, and at most 9 decimals",
	"spent":   "{spent:median:sigma:decimals} needs a median above zero, a sigma, and at most 9 decimals",
	"hex":     "{hex:n} needs a count of digits from 1 to 128",
	"uuid":    "{uuid} takes no argument",
	"ip":      "{ip} takes no argument",
	"seq":     "{seq:n} needs a whole number to count from, and {seq} nothing",
	"pick":    "{pick:a|b|c} needs its alternatives",
	"time":    "{time:layout} needs a layout it knows, {time:-n} a number of seconds or the name of a kept one, and {time:-n:layout} both in that order",
}

// Malformed lists the parts of a template that are written as a built-in
// placeholder but are not one: {int:5} lacks a bound, {time:nosuch} names no
// layout. Parse keeps such text as it stands, which is right for braces that
// were never meant as a placeholder (JSON) and wrong for these: the line
// would be written with the braces in it. Each entry names the text and says
// what the placeholder needs.
//
// It also lists a {pick} with a brace among its alternatives. A placeholder
// ends at the first closing brace, so {pick:{a}|{b}} is a pick of the one
// alternative "{a", and the rest is text.
func Malformed(s string) []string {
	var out []string
	rest := s
	for {
		i := strings.IndexByte(rest, '{')
		if i < 0 {
			break
		}
		j := strings.IndexByte(rest[i:], '}')
		if j < 0 {
			break
		}
		inner := rest[i+1 : i+j]
		if p, ok := parsePlaceholder(inner); ok {
			if p.kind == pPick && strings.Contains(inner, "{") {
				out = append(out, "{"+inner+"} is a {pick} with a brace among its alternatives: what is made for each record cannot stand inside another placeholder, and the alternative is written as it stands; pick between whole texts, or keep the choice under a name ({which=pick:a|b})")
			}
			rest = rest[i+j+1:]
			continue
		}
		body := inner
		if name, after, ok := strings.Cut(inner, "="); ok && identifier(name) {
			body = after
		}
		name, _, _ := strings.Cut(body, ":")
		const asItStands = " is not a placeholder, so it is written as it stands; "
		if need, ok := builtins[name]; ok {
			out = append(out, "{"+inner+"}"+asItStands+need)
		} else if body != inner && identifier(body) {
			out = append(out, "{"+inner+"}"+asItStands+"only a built-in placeholder can be kept under a name")
		}
		rest = rest[i+1:]
	}
	return out
}

// Vars returns the names of the variables the template uses, in order of
// first use.
func (t *Template) Vars() []string {
	var out []string
	for i := range t.parts {
		p := &t.parts[i]
		if p.kind != pVar {
			continue
		}
		seen := false
		for _, v := range out {
			if v == p.text {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, p.text)
		}
	}
	return out
}

// String returns the template as written.
func (t *Template) String() string { return t.raw }

// Render appends the filled template to dst.
func (t *Template) Render(dst []byte, c *Context) []byte {
	for i := range t.parts {
		p := &t.parts[i]
		start := len(dst)
		if p.save != "" {
			if s := c.saved(p.save); s != nil {
				dst = s.append(dst, t.number)
				continue
			}
		}
		num, isNum := 0.0, false
		switch p.kind {
		case pLiteral:
			dst = append(dst, p.text...)
		case pInt:
			span := int64(p.b) - int64(p.a) + 1
			dst = strconv.AppendInt(dst, int64(p.a)+int64(c.Rand.Uint64()%uint64(span)), 10)
		case pFloat:
			v := p.a + (p.b-p.a)*c.Rand.Float64()
			num, isNum = v, true
			if t.number {
				dst = kv.AppendNumber(dst, v, p.n)
			} else {
				dst = strconv.AppendFloat(dst, v, 'f', p.n, 64)
			}
		case pLogNorm:
			var v float64
			if p.busy {
				// What a period had more of, it had more of throughout.
				if !c.tided {
					c.tide, c.tided = c.Rand.Norm(), true
				}
				v = p.a * math.Exp(p.b*c.tide)
				if c.Busy > 0 {
					v *= c.Busy
				}
				if p.slow {
					// How long each took is not the same from one
					// statement to the next: a time has some scatter of
					// its own beside what it shares.
					v *= math.Exp(p.b / 2 * c.Rand.Norm())
				}
			} else {
				v = c.Rand.LogNorm(p.a, p.b)
			}
			if p.slow && c.Slow > 1 {
				v *= c.Slow
			}
			num, isNum = v, true
			if t.number {
				dst = kv.AppendNumber(dst, v, p.n)
			} else {
				dst = strconv.AppendFloat(dst, v, 'f', p.n, 64)
			}
		case pHex:
			n := len(dst)
			for k := 0; k < p.n; k++ {
				dst = append(dst, 0)
			}
			c.Rand.Hex(dst[n:])
		case pUUID:
			var b [32]byte
			c.Rand.Hex(b[:])
			b[12] = '4'
			b[16] = "89ab"[int(b[16])%4]
			dst = append(dst, b[0:8]...)
			dst = append(dst, '-')
			dst = append(dst, b[8:12]...)
			dst = append(dst, '-')
			dst = append(dst, b[12:16]...)
			dst = append(dst, '-')
			dst = append(dst, b[16:20]...)
			dst = append(dst, '-')
			dst = append(dst, b[20:32]...)
		case pIP:
			v := c.Rand.Uint64()
			dst = append(dst, "10."...)
			dst = strconv.AppendUint(dst, (v>>8)%256, 10)
			dst = append(dst, '.')
			dst = strconv.AppendUint(dst, (v>>16)%256, 10)
			dst = append(dst, '.')
			dst = strconv.AppendUint(dst, 1+(v>>24)%254, 10)
		case pPick:
			dst = append(dst, p.choices[c.Rand.Intn(len(p.choices))]...)
		case pTime:
			ts := c.Time
			if p.a > 0 {
				ts -= int64(c.Rand.Float64() * p.a * 1e9)
			}
			if p.off != "" {
				ts -= int64(math.Round(c.lookup(p.off).seconds() * 1e9))
			}
			switch p.text {
			case "unix":
				dst = strconv.AppendInt(dst, ts/1e9, 10)
			case "unixms":
				dst = strconv.AppendInt(dst, ts/1e6, 10)
			case "ms":
				dst = appendPadded(dst, ts/1e6%1e3, 3)
			case "us":
				dst = appendPadded(dst, ts/1e3%1e6, 6)
			case "ns":
				dst = appendPadded(dst, ts%1e9, 9)
			case "MON":
				n := len(dst)
				dst = time.Unix(0, ts).UTC().AppendFormat(dst, "Jan")
				for i := n; i < len(dst); i++ {
					dst[i] -= 'a' - 'A' // "Dec" to "DEC"
				}
				dst[n] += 'a' - 'A' // the first letter was a capital already
			default:
				dst = time.Unix(0, ts).UTC().AppendFormat(dst, p.text)
			}
		case pSeq:
			n := uint64(p.a)
			if c.Seq > 0 {
				n += c.Seq - 1
			}
			dst = strconv.AppendUint(dst, n, 10)
		case pVar:
			if s := c.lookup(p.text); s != nil {
				dst = s.append(dst, t.number)
				continue
			}
			if c.Var != nil {
				if v, ok := c.Var(p.text); ok {
					dst = append(dst, v...)
					continue
				}
			}
			dst = append(dst, '{')
			dst = append(dst, p.text...)
			dst = append(dst, '}')
		}
		if p.save != "" {
			sv := Saved{Name: p.save, Num: num, Dec: p.n, IsNum: isNum}
			if !isNum {
				sv.Text = string(dst[start:])
			}
			c.Saved = append(c.Saved, sv)
		}
	}
	return dst
}
