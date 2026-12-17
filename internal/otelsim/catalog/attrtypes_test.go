package catalog

import (
	"reflect"
	"testing"
)

func TestAttrTypes(t *testing.T) {
	c := &Catalog{Groups: []*Group{
		// A receiver, listed first, is still read after the conventions.
		{ID: "receiver/widget", Kind: KindReceiver,
			ResourceAttributes: []Attribute{{Name: "widget.shard", Type: "int"}, {Name: "widget.port", Type: "string"}},
			Attributes: []Attribute{
				{Key: "widget_active", Name: "active", Type: "bool"}, // by the name it is emitted under
				{Name: "widget.ratio", Type: "double"},
				{Name: "widget.name", Type: "int"},    // the convention says string
				{Name: "widget.port", Type: "int"},    // the resource attribute came first
				{Name: "widget.size", Type: "string"}, // the convention says int
				{Name: "widget.tree", Type: "map"},    // nothing a plain value holds
			}},
		{ID: "semconv/widget", Kind: KindSemconv, Attributes: []Attribute{
			{Name: "widget.name", Type: "string"},
			{Name: "widget.size", Type: "int"},
			{Name: "widget.fragile", Type: "boolean"},
			{Name: "widget.tags", Type: "string[]"},
			{Name: "widget.sizes", Type: "int[]"},
			{Name: "widget.ratios", Type: "double[]"},
			{Name: "widget.flags", Type: "boolean[]"},
			{Name: "widget.note", Type: ""},
			{Name: "widget.any", Type: "any"},
		}},
	}}
	want := map[string]string{
		"widget.size": TypeInt, "widget.fragile": TypeBool, "widget.tags": TypeStringArray, "widget.sizes": TypeIntArray,
		"widget.ratios": TypeDoubleArray, "widget.flags": TypeBoolArray,
		"widget.shard": TypeInt, "active": TypeBool, "widget.ratio": TypeDouble,
	}
	if got := c.AttrTypes(); !reflect.DeepEqual(got, want) {
		t.Errorf("the types are\n %v\nwant\n %v", got, want)
	}

	// The shipped catalog: types the generator and the exporter depend on.
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	types := c.AttrTypes()
	for name, want := range map[string]string{
		"http.response.status_code": TypeInt, "server.port": TypeInt, "db.response.returned_rows": TypeInt,
		"messaging.destination.temporary": TypeBool, "http.request.resend_count": TypeInt,
		"gen_ai.request.temperature": TypeDouble, "gen_ai.response.finish_reasons": TypeStringArray,
		"process.command_args": TypeStringArray, "process.pid": TypeInt,
		"service.name": "", "http.request.method": "", "db.system.name": "", "k8s.pod.name": "",
	} {
		if types[name] != want {
			t.Errorf("%s is of type %q; want %q", name, types[name], want)
		}
	}
	counts := map[string]int{}
	for name, typ := range types {
		counts[typ]++
		if _, ok := Canonical(typ, "x"); typ == "" || ok {
			t.Errorf("%s has the type %q, which is not one a value is checked against", name, typ)
		}
	}
	if counts[TypeInt] < 100 || counts[TypeDouble] < 20 || counts[TypeBool] < 20 || counts[TypeStringArray] < 20 {
		t.Errorf("the catalog's typed attributes: %v", counts)
	}
	t.Logf("typed attributes: %v", counts)
}

func TestCanonical(t *testing.T) {
	for _, tc := range []struct {
		typ, in, want string
		ok            bool
	}{
		// A string is whatever it is.
		{"", "anything at all", "anything at all", true},
		{"", "", "", true},

		{TypeInt, "0", "0", true},
		{TypeInt, "42", "42", true},
		{TypeInt, "-7", "-7", true},
		{TypeInt, "+7", "7", true},
		{TypeInt, "007", "7", true},
		{TypeInt, "-0", "0", true},
		{TypeInt, "9223372036854775807", "9223372036854775807", true},
		{TypeInt, "9223372036854775808", "", false},
		{TypeInt, "1.0", "", false},
		{TypeInt, "1e3", "", false},
		{TypeInt, "0x10", "", false},
		{TypeInt, " 1", "", false},
		{TypeInt, "id-2", "", false},
		{TypeInt, "", "", false},

		// A double is written as JSON writes it, which is how the Collector
		// writes one.
		{TypeDouble, "0.5", "0.5", true},
		{TypeDouble, "1", "1", true},
		{TypeDouble, "1.0", "1", true},
		{TypeDouble, "1.50", "1.5", true},
		{TypeDouble, ".5", "0.5", true},
		{TypeDouble, "-2.25", "-2.25", true},
		{TypeDouble, "1e3", "1000", true},
		{TypeDouble, "100000000000000000000", "100000000000000000000", true},
		{TypeDouble, "1e21", "1e+21", true},
		{TypeDouble, "0.000001", "0.000001", true},
		{TypeDouble, "0.0000001", "1e-7", true},
		{TypeDouble, "1.17.3", "", false},
		{TypeDouble, "NaN", "", false},
		{TypeDouble, "Inf", "", false},
		{TypeDouble, "-Inf", "", false},
		{TypeDouble, "1e999", "", false},
		{TypeDouble, "high", "", false},
		{TypeDouble, "", "", false},

		{TypeBool, "true", "true", true},
		{TypeBool, "false", "false", true},
		{TypeBool, "True", "true", true},
		{TypeBool, "FALSE", "false", true},
		{TypeBool, "1", "", false},
		{TypeBool, "yes", "", false},
		{TypeBool, "t", "", false},
		{TypeBool, "active-2", "", false},
		{TypeBool, "", "", false},

		// Arrays are compact JSON.
		{TypeStringArray, `["a","b"]`, `["a","b"]`, true},
		{TypeStringArray, `[ "a", "b" ]`, `["a","b"]`, true},
		{TypeStringArray, `[]`, `[]`, true},
		// The Collector leaves "<", ">" and "&" as they are.
		{TypeStringArray, `["a<b", "c>d&e"]`, `["a<b","c>d&e"]`, true},
		{TypeStringArray, `["say \"hi\"", "tab\there"]`, `["say \"hi\"","tab\there"]`, true},
		{TypeStringArray, `a,b`, "", false},
		{TypeStringArray, `[1,2]`, "", false},
		{TypeStringArray, `"a"`, "", false},
		{TypeStringArray, `null`, "", false},
		{TypeStringArray, ``, "", false},
		{TypeIntArray, `[1, 2,3]`, `[1,2,3]`, true},
		{TypeIntArray, `[1.5]`, "", false},
		{TypeIntArray, `["1"]`, "", false},
		{TypeDoubleArray, `[1.50, 2]`, `[1.5,2]`, true},
		{TypeDoubleArray, `[true]`, "", false},
		{TypeBoolArray, `[true, false]`, `[true,false]`, true},
		{TypeBoolArray, `["true"]`, "", false},

		{"map", "{}", "", false},
		{"no such type", "1", "", false},
	} {
		got, ok := Canonical(tc.typ, tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Canonical(%q, %q) = %q, %v; want %q, %v", tc.typ, tc.in, got, ok, tc.want, tc.ok)
			continue
		}
		// A canonical value is its own canonical form.
		if ok {
			if again, ok := Canonical(tc.typ, got); !ok || again != got {
				t.Errorf("Canonical(%q, %q) = %q, %v: the canonical form is not stable", tc.typ, got, again, ok)
			}
		}
	}
}
