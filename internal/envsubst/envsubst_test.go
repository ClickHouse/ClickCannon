package envsubst

import (
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

func env(vars map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

func TestExpand(t *testing.T) {
	vars := map[string]string{
		"HOST":  "db.example.com",
		"PORT":  "9440",
		"RPS":   "500",
		"TLS":   "false",
		"EMPTY": "",
		"PW":    `p@ss: "w#rd" \ it's`,
	}
	for _, tc := range []struct {
		name, in, want string
	}{
		{"no references", "a: 1\nb: two\n", "a: 1\nb: two\n"},
		{"a value", "rps: ${RPS}\n", "rps: 500\n"},
		{"two in one string", "address: ${HOST}:${PORT}\n", "address: db.example.com:9440\n"},
		{"inside quotes with other text", `url: "https://${HOST}:${PORT}/x"` + "\n", `url: "https://db.example.com:9440/x"` + "\n"},
		{"default used when unset", "interval: ${INTERVAL:-10s}\n", "interval: 10s\n"},
		{"default used when empty", "interval: ${EMPTY:-10s}\n", "interval: 10s\n"},
		{"default not used when set", "secure: ${TLS:-true}\n", "secure: false\n"},
		{"empty default", "spec: \"${SPEC:-}\"\n", "spec: \"\"\n"},
		{"empty value", "x: ${EMPTY}\n", "x: \n"},
		{"default with spaces, quoted", "name: \"${NAME:-two words}\"\n", "name: \"two words\"\n"},
		{"escaped", "body: $${HOST} stays\n", "body: ${HOST} stays\n"},
		{"escaped next to a reference", "body: $${HOST} is ${HOST}\n", "body: ${HOST} is db.example.com\n"},
		{"comment line untouched", "  # password: ${NOT_SET}\nrps: ${RPS}\n", "  # password: ${NOT_SET}\nrps: 500\n"},
		{"any text in double quotes", `password: "${PW}"` + "\n", `password: "p@ss: \"w#rd\" \\ it's"` + "\n"},
		{"any text in single quotes", `password: '${PW}'` + "\n", `password: 'p@ss: "w#rd" \ it''s'` + "\n"},
		{"quoted, then a comment", `password: "${PW}" # secret` + "\n", `password: "p@ss: \"w#rd\" \\ it's" # secret` + "\n"},
		{"in a list", "- \"${PW}\"\n- ${RPS}\n", `- "p@ss: \"w#rd\" \\ it's"` + "\n- 500\n"},
		{"in a flow mapping", `load: {rps: ${RPS}, key: "${PW}"}` + "\n", `load: {rps: 500, key: "p@ss: \"w#rd\" \\ it's"}` + "\n"},
		{"no final newline", "rps: ${RPS}", "rps: 500"},
		{"windows line ends", "rps: ${RPS}\r\npw: \"${PW}\"\r\n", "rps: 500\r\npw: \"p@ss: \\\"w#rd\\\" \\\\ it's\"\r\n"},
		{"a dollar that is not a reference", "price: $5 and $HOME\n", "price: $5 and $HOME\n"},
	} {
		got, err := Expand([]byte(tc.in), env(vars))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestExpandErrors(t *testing.T) {
	vars := map[string]string{"PW": "s3cret word#1", "MULTI": "one\ntwo", "BAD": "\xff\xfe"}
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"not set", "a: 1\naddress: ${ADDRESS}\n", []string{"environment variable is not set: ADDRESS (line 2)"}},
		{"several not set", "a: ${ONE}\nb: ${TWO} ${ONE}\nc: ${THREE:-x}\n", []string{"environment variables are not set: ONE (line 1), TWO (line 2)"}},
		{"unsafe text without quotes", "x: 1\npassword: ${PW}\n", []string{"line 2", "PW", `"${PW}"`}},
		{"unsafe text inside a longer string", `dsn: "user:${PW}@host"` + "\n", []string{"line 1", "PW", "quoted value of its own"}},
		{"quotes that are not around a value", `note: say "${PW}" aloud` + "\n", []string{"line 1", "PW"}},
		{"line break in single quotes", "x: '${MULTI}'\n", []string{"line 1", "MULTI", "double quotes"}},
		{"not text", "x: \"${BAD}\"\n", []string{"line 1", "BAD", "UTF-8"}},
		{"malformed", "x: ${NOT-A-NAME}\n", []string{"line 1", "not a reference"}},
		{"empty name", "x: ${}\n", []string{"line 1", "not a reference"}},
		{"unclosed", "x: ${PW\n", []string{"line 1", "not a reference"}},
	} {
		_, err := Expand([]byte(tc.in), env(vars))
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not mention %q", tc.name, err, want)
			}
		}
		for _, secret := range []string{"s3cret", "word#1"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error gives the value away: %q", tc.name, err)
			}
		}
	}
}

// Whatever a variable holds, a reference alone in quotes gives exactly that
// text to the program, and a document around it keeps its meaning.
func TestQuotedReferenceTakesAnyText(t *testing.T) {
	values := []string{
		"plain", "with space", " leading", "trailing ", "", "p@ss: w#rd", `a"b`, `a\b`, `a\nb`, "it's", "''", `""`,
		"line1\nline2", "tab\there", "cr\rhere", "{x: 1}", "[1, 2]", "- item", "? key", "&anchor", "*alias", "!tag",
		"|", ">", "%directive", "@at", "`tick`", "#hash", ":", "x:", "x: y", "null", "~", "true", "123", "0123",
		"1e3", "0x10", "1_000", "2026-12-17", "${NOT_A_REFERENCE}", "$${", "пароль", "密码", "😀", "a\u2028b", "a\u0085b",
		"\x01\x7f", "k: v # c", "'", `"`, `\`, `C:\path\to`, "--flag", "-",
	}
	type doc struct {
		Before string `yaml:"before"`
		Value  string `yaml:"value"`
		After  int    `yaml:"after"`
	}
	for _, quote := range []string{`"`, `'`} {
		for _, v := range values {
			if quote == `'` && strings.ContainsAny(v, "\n\r") {
				continue // refused, see TestExpandErrors
			}
			src := "before: text\nvalue: " + quote + "${V}" + quote + "\nafter: 7\n"
			out, err := Expand([]byte(src), env(map[string]string{"V": v}))
			if err != nil {
				t.Errorf("%s%q%s: %v", quote, v, quote, err)
				continue
			}
			var d doc
			if err := yaml.Unmarshal(out, &d); err != nil {
				t.Errorf("%s%q%s: the result does not parse: %v\n%s", quote, v, quote, err, out)
				continue
			}
			if d.Value != v || d.Before != "text" || d.After != 7 {
				t.Errorf("%s%q%s: read back %+v from\n%s", quote, v, quote, d, out)
			}
		}
	}
}

// Text that is put in without quotes is only ever text that reads the same
// there: the document keeps its shape.
func TestUnquotedReferenceKeepsTheDocument(t *testing.T) {
	values := []string{
		"plain", "db.example.com:9440", "otel_logs", "/etc/clickcannon/spec.yaml", "user@example.com", "a=b", "50%",
		"~/x", "+x", "-x", "v1.2.3", "http://host:4318/v1",
	}
	type doc struct {
		Value string            `yaml:"value"`
		List  []string          `yaml:"list"`
		Flow  map[string]string `yaml:"flow"`
		Tail  int               `yaml:"tail"`
	}
	for _, v := range values {
		src := "value: ${V}\nlist:\n  - ${V}\n  - \"x-${V}\"\nflow: {a: ${V}, b: 'y-${V}'}\ntail: 3\n"
		out, err := Expand([]byte(src), env(map[string]string{"V": v}))
		if err != nil {
			t.Errorf("%q: %v", v, err)
			continue
		}
		var d doc
		if err := yaml.Unmarshal(out, &d); err != nil {
			t.Errorf("%q: the result does not parse: %v\n%s", v, err, out)
			continue
		}
		if d.Value != v || len(d.List) != 2 || d.List[0] != v || d.List[1] != "x-"+v || d.Flow["a"] != v || d.Flow["b"] != "y-"+v || d.Tail != 3 {
			t.Errorf("%q: read back %+v from\n%s", v, d, out)
		}
	}
	// And everything else is refused there.
	for _, v := range []string{"two words", "a#b", "x:", "a,b", "{x}", "[x]", "it's", `a"b`, "*x", "&x", "!x", "|", ">", "%x", "@x", "`x`", "-", "- x", "a\nb", "$x"} {
		if _, err := Expand([]byte("value: ${V}\n"), env(map[string]string{"V": v})); err == nil {
			t.Errorf("%q was put in without quotes", v)
		}
	}
}

// Without quotes a value is read as YAML reads it: that is what lets a
// number or a switch come from the environment.
func TestUnquotedReferenceIsTyped(t *testing.T) {
	var d struct {
		Threads  int     `yaml:"threads"`
		Rate     float64 `yaml:"rate"`
		Secure   bool    `yaml:"secure"`
		Interval string  `yaml:"interval"`
		Negative int     `yaml:"negative"`
	}
	src := "threads: ${THREADS:-4}\nrate: ${RATE}\nsecure: ${SECURE:-true}\ninterval: ${INTERVAL:-10s}\nnegative: ${NEGATIVE}\n"
	out, err := Expand([]byte(src), env(map[string]string{"RATE": "2.5", "SECURE": "false", "NEGATIVE": "-5"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(out, &d); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if d.Threads != 4 || d.Rate != 2.5 || d.Secure || d.Interval != "10s" || d.Negative != -5 {
		t.Errorf("read back %+v from\n%s", d, out)
	}
}
