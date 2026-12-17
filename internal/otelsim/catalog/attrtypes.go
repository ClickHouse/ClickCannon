package catalog

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// Attribute value types other than string, as AttrTypes names them.
const (
	TypeInt         = "int"
	TypeDouble      = "double"
	TypeBool        = "bool"
	TypeStringArray = "string[]"
	TypeIntArray    = "int[]"
	TypeDoubleArray = "double[]"
	TypeBoolArray   = "bool[]"
)

// valueType reduces an attribute's declared type to one of the Type
// constants, or "" for a string and for anything a plain value cannot hold.
func valueType(typ string) string {
	switch typ {
	case "int":
		return TypeInt
	case "double":
		return TypeDouble
	case "bool", "boolean":
		return TypeBool
	case "string[]":
		return TypeStringArray
	case "int[]":
		return TypeIntArray
	case "double[]":
		return TypeDoubleArray
	case "bool[]", "boolean[]":
		return TypeBoolArray
	}
	return ""
}

// AttrTypes returns the type of every attribute whose values are not
// strings, by the name the attribute is emitted under. The semantic
// conventions are read before the receivers, so where two definitions of a
// name disagree the convention's stands; an attribute first defined as a
// string stays one.
func (c *Catalog) AttrTypes() map[string]string {
	out := map[string]string{}
	seen := map[string]bool{}
	add := func(list []Attribute) {
		for i := range list {
			a := &list[i]
			if seen[a.Name] {
				continue
			}
			seen[a.Name] = true
			if t := valueType(a.Type); t != "" {
				out[a.Name] = t
			}
		}
	}
	for _, receivers := range []bool{false, true} {
		for _, g := range c.Groups {
			if (g.Kind == KindReceiver) != receivers {
				continue
			}
			add(g.ResourceAttributes)
			add(g.Attributes)
		}
	}
	return out
}

// Canonical returns a value of the given type (one of the Type constants)
// written the way it comes back from an OTLP round trip, where it travels as
// its type and is made a string again on the far side: an integer without a
// plus sign or leading zeros, a double as JSON writes one, an array as
// compact JSON. It reports false when the value is not of the type. A value
// that is already canonical is returned as it is; with a type of "" every
// value is.
//
// Telemetry stores attribute values as strings. Writing typed values in
// their canonical form is what makes rows written straight to ClickHouse
// equal to the same rows sent through an OpenTelemetry Collector.
func Canonical(typ, s string) (string, bool) {
	switch typ {
	case "":
		return s, true
	case TypeInt:
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return "", false
		}
		return strconv.FormatInt(v, 10), true
	case TypeDouble:
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return "", false
		}
		// The Collector writes a double the way JSON does.
		out, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		return string(out), true
	case TypeBool:
		switch s {
		case "true", "True", "TRUE":
			return "true", true
		case "false", "False", "FALSE":
			return "false", true
		}
		return "", false
	case TypeStringArray:
		var v []string
		return rejson(s, &v)
	case TypeIntArray:
		var v []int64
		return rejson(s, &v)
	case TypeDoubleArray:
		var v []float64
		return rejson(s, &v)
	case TypeBoolArray:
		var v []bool
		return rejson(s, &v)
	}
	return "", false
}

// rejson reads s as JSON of v's type and writes it out again the way the
// Collector writes an array: compactly, and with "<", ">" and "&" left as
// they are.
func rejson(s string, v any) (string, bool) {
	if err := json.Unmarshal([]byte(s), v); err != nil {
		return "", false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", false
	}
	out := strings.TrimRight(buf.String(), "\n")
	if out == "null" {
		return "", false
	}
	return out, true
}
