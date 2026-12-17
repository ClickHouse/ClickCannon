package engine

import (
	"strconv"
	"strings"
	"testing"

	"clickcannon/internal/otelsim/rnd"
)

func TestTimeLayouts(t *testing.T) {
	r := rnd.New(1)
	c := &Context{Rand: &r, Time: 1797429787123456789} // 2026-12-16T14:03:07.123456789Z
	cases := map[string]string{
		"{time}":        "2026-12-16T14:03:07.123Z",
		"{time:iso}":    "2026-12-16T14:03:07Z",
		"{time:clf}":    "16/Dec/2026:14:03:07 +0000",
		"{time:sql}":    "2026-12-16 14:03:07.123 UTC",
		"{time:syslog}": "Dec 16 14:03:07",
		"{time:date}":   "2026-12-16",
		"u_ex{time:yy}{time:month}{time:day}.log":        "u_ex261216.log",
		"{time:day}-{time:MON}-{time:year}":              "16-DEC-2026",
		"{time:clock}":                                   "14:03:07.123",
		"{time:unix}":                                    "1797429787",
		"{time:year}/{time:month}/{time:day} {time:hms}": "2026/12/16 14:03:07",
		"[{time:weekday} {time:mon} {time:day} {time:hms}.{time:us} {time:year}]": "[Wed Dec 16 14:03:07.123456 2026]",
		"{time:date}T{time:hms},{time:ms}":                                        "2026-12-16T14:03:07,123",
		"{time:ns}":                                                               "123456789",
		"{time:unixms}":                                                           "1797429787123",
		"{time:nope}":                                                             "{time:nope}",
		"{time:0:sql}":                                                            "2026-12-16 14:03:07.123 UTC",
		"[{time:clf}] x":                                                          "[16/Dec/2026:14:03:07 +0000] x",
	}
	for in, want := range cases {
		if got := string(Parse(in).Render(nil, c)); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
	// An offset moves the time back by at most that many seconds.
	got := string(Parse("{time:-60:unix}").Render(nil, c))
	if got > "1797429787" || got < "1797429727" {
		t.Errorf("offset time %s is outside the last minute", got)
	}
}

func TestParseValueNumbers(t *testing.T) {
	r := rnd.New(7)
	c := &Context{Rand: &r}
	for i := 0; i < 2000; i++ {
		v := string(ParseValue("{float:0:3:4}").Render(nil, c))
		if len(v) > 1 && v[len(v)-1] == '0' && containsDot(v) {
			t.Fatalf("number %q has a trailing zero", v)
		}
		if v[len(v)-1] == '.' {
			t.Fatalf("number %q ends with a point", v)
		}
	}
	// Inside text the decimals stay fixed.
	if got := string(Parse("took {float:2:2:3} s").Render(nil, c)); got != "took 2.000 s" {
		t.Errorf("got %q", got)
	}
	if got := string(ParseValue("{float:2:2:3}").Render(nil, c)); got != "2" {
		t.Errorf("got %q, want 2", got)
	}
}

func containsDot(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return true
		}
	}
	return false
}

func TestSavedValues(t *testing.T) {
	r := rnd.New(7)
	c := &Context{Rand: &r, Time: 1_800_000_000_000_000_000}
	body := Parse("GET /orders/{id=int:1000:99999} {status=pick:200|404|500} took {ms=lognorm:40:1:3} ms")
	idAttr := ParseValue("{id}")
	statusAttr := ParseValue("{status=pick:200|404|500}")
	msAttr := ParseValue("{ms}")
	for i := 0; i < 200; i++ {
		c.Saved = c.Saved[:0]
		b := string(body.Render(nil, c))
		id := string(idAttr.Render(nil, c))
		status := string(statusAttr.Render(nil, c))
		ms := string(msAttr.Render(nil, c))
		if !strings.Contains(b, "/orders/"+id+" "+status+" took ") {
			t.Fatalf("body %q does not carry id %q and status %q", b, id, status)
		}
		// The body writes the number with fixed decimals; the attribute, being
		// a number and nothing else, in its shortest form.
		f, err := strconv.ParseFloat(ms, 64)
		if err != nil {
			t.Fatalf("ms attribute %q is not a number", ms)
		}
		if want := strconv.FormatFloat(f, 'f', 3, 64); !strings.Contains(b, "took "+want+" ms") {
			t.Fatalf("body %q does not carry %s", b, want)
		}
		if strings.Contains(ms, ".") && strings.HasSuffix(ms, "0") {
			t.Fatalf("ms attribute %q is not in its shortest form", ms)
		}
	}
	// Without a reset the next record would repeat the last one's values.
	c.Saved = c.Saved[:0]
	first := string(body.Render(nil, c))
	c.Saved = c.Saved[:0]
	if second := string(body.Render(nil, c)); first == second {
		t.Fatalf("two records rendered the same line %q", first)
	}
	// Things that only look like a named value stay literal.
	for _, s := range []string{"{app=frontend}", "{x=seq:two}", "{=int:1:2}", "{a=b=int:1:2}", "{seq:-1}", "{seq:1.5}"} {
		if got := string(Parse(s).Render(nil, c)); got != s {
			t.Errorf("Parse(%q) rendered %q", s, got)
		}
	}
}

// {seq} numbers the records from 1, {seq:n} from n, and either can be kept
// under a name like any other value.
func TestSeq(t *testing.T) {
	r := rnd.New(1)
	c := &Context{Rand: &r}
	line := Parse(`conn{seq:4100} [{id=seq:4100}] accepted #{seq}, {id} of {id}`)
	for seq, want := range map[uint64]string{
		1:  "conn4100 [4100] accepted #1, 4100 of 4100",
		2:  "conn4101 [4101] accepted #2, 4101 of 4101",
		37: "conn4136 [4136] accepted #37, 4136 of 4136",
	} {
		c.Seq, c.Saved = seq, c.Saved[:0]
		if got := string(line.Render(nil, c)); got != want {
			t.Errorf("record %d: %q, want %q", seq, got, want)
		}
	}
	if warn := Malformed("{id=seq} {seq:9} {seq}"); len(warn) != 0 {
		t.Errorf("Malformed complains about good sequences: %q", warn)
	}
	if warn := Malformed("{seq:x}"); len(warn) != 1 || !strings.Contains(warn[0], "{seq:n} needs a whole number to count from") {
		t.Errorf("Malformed(%q) = %q", "{seq:x}", warn)
	}
}
