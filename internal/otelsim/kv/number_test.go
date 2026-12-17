package kv

import (
	"encoding/json"
	"math"
	"math/rand"
	"strconv"
	"testing"
)

func TestNumber(t *testing.T) {
	cases := []struct {
		v    float64
		d    int
		want string
	}{
		{0.1410, 4, "0.141"},
		{2.560, 3, "2.56"},
		{1.0, 1, "1"},
		{0, 3, "0"},
		{math.Copysign(0, -1), 3, "0"},
		{-0.0001, 2, "0"},
		{0.218, 3, "0.218"},
		{1234.5678, 2, "1234.57"},
		{1234.5678, 0, "1235"},
		{0.00000012, 9, "1.2e-7"},
		{0.000001, 9, "0.000001"},
		{-3.25, 2, "-3.25"},
		{2.5e21, 2, "2.5e+21"},
		{math.NaN(), 2, "0"},
		{math.Inf(1), 2, "0"},
		{0.1 + 0.2, 9, "0.3"},
	}
	for _, c := range cases {
		if got := Number(c.v, c.d); got != c.want {
			t.Errorf("Number(%v, %d) = %q, want %q", c.v, c.d, got, c.want)
		}
	}
}

// A number written by AppendNumber must come back unchanged from the journey
// a typed attribute makes over OTLP: parsed as a double, then printed the way
// the collector prints doubles, which is the way encoding/json does.
func TestNumberSurvivesOTLP(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		v := math.Exp(r.NormFloat64()*6) * float64(1-2*(i%2))
		d := r.Intn(10)
		s := Number(v, d)
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("%q does not parse: %v", s, err)
		}
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != s {
			t.Fatalf("Number(%v, %d) = %q, but a consumer prints it as %q", v, d, s, b)
		}
	}
}
