package rnd

import (
	"math"
	"regexp"
	"testing"
)

// The values every seed leads to. A change here changes all the telemetry
// otelsim generates for a given spec and seed, which people rely on to be
// the same from one run, and one release, to the next: change these only on
// purpose.
func TestPinnedValues(t *testing.T) {
	r := New(42)
	if a, b, c := r.Uint64(), r.Uint64(), r.Uint64(); a != 0xcf92a15207f51cb2 || b != 0x54c89ac7e8ae28e4 || c != 0xccd1319d6bc5b1b5 {
		t.Errorf("New(42) gives %#x %#x %#x", a, b, c)
	}
	if a, b := Mix(1, 2), Mix(0, 0); a != 0x4c4643967f80e723 || b != 0x3a4223bdad34f317 {
		t.Errorf("Mix gives %#x %#x", a, b)
	}
	if a, b, c := Hash("otelsim"), Hash("a", "b"), Hash(); a != 0xbc386b89790481b || b != 0xd6e7f4739dcb22a1 || c != 0x269a47fa7f68f16d {
		t.Errorf("Hash gives %#x %#x %#x", a, b, c)
	}
	if got := ID(16, "pod", "checkout-service", "0"); got != "59a48330173b0cb2" {
		t.Errorf("ID gives %s", got)
	}
	if got := UUID("node", "1"); got != "2746f383-3b6f-4567-afda-8cd55362e8a2" {
		t.Errorf("UUID gives %s", got)
	}
	r = New(7)
	if got := r.HexString(20); got != "8aee9ad864bc1b840cd9" {
		t.Errorf("HexString gives %s", got)
	}
	if u, g, s := Unit(12345), Gauss(12345), Smooth(99, 3.25); u != 0.80188308092636218 || g != -0.4110605290211094 || s != -0.33527792855422744 {
		t.Errorf("Unit, Gauss and Smooth give %.17g %.17g %.17g", u, g, s)
	}
}

func TestSequences(t *testing.T) {
	a, b, c := New(1), New(1), New(2)
	same, differ := true, false
	for i := 0; i < 1000; i++ {
		x, y, z := a.Uint64(), b.Uint64(), c.Uint64()
		same = same && x == y
		differ = differ || x != z
	}
	if !same || !differ {
		t.Errorf("equal seeds agree: %v; different seeds differ: %v", same, differ)
	}
	// Neighbouring seeds are unrelated streams: their first values share
	// about half their bits.
	bits := 0
	for s := uint64(0); s < 1000; s++ {
		x, y := New(s), New(s+1)
		for v := x.Uint64() ^ y.Uint64(); v != 0; v &= v - 1 {
			bits++
		}
	}
	if avg := float64(bits) / 1000; avg < 30 || avg > 34 {
		t.Errorf("neighbouring seeds differ in %.1f bits of 64 on average", avg)
	}
	// A copy continues from where the original was.
	d := a
	if a.Uint64() != d.Uint64() {
		t.Error("a copy of a generator gives another sequence")
	}
}

// moments returns the mean and variance of n draws.
func moments(n int, draw func() float64) (mean, variance float64) {
	var sum, sq float64
	for i := 0; i < n; i++ {
		v := draw()
		sum += v
		sq += v * v
	}
	mean = sum / float64(n)
	return mean, sq/float64(n) - mean*mean
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s is %.4f; want %.4f within %.4f", what, got, want, tol)
	}
}

func TestDistributions(t *testing.T) {
	const n = 200000
	r := New(3)

	lo, hi := 1.0, 0.0
	mean, variance := moments(n, func() float64 {
		v := r.Float64()
		lo, hi = math.Min(lo, v), math.Max(hi, v)
		return v
	})
	if lo < 0 || hi >= 1 {
		t.Errorf("Float64 ranges over [%g, %g]", lo, hi)
	}
	near(t, "the mean of Float64", mean, 0.5, 0.005)
	near(t, "the variance of Float64", variance, 1.0/12, 0.002)

	mean, variance = moments(n, r.Norm)
	near(t, "the mean of Norm", mean, 0, 0.01)
	near(t, "the variance of Norm", variance, 1, 0.02)

	mean, variance = moments(n, func() float64 { return r.Exp(4) })
	near(t, "the mean of Exp(4)", mean, 4, 0.05)
	near(t, "the variance of Exp(4)", variance, 16, 0.5)

	// The median of a log-normal is the median asked for, whatever the shape.
	below := 0
	for i := 0; i < n; i++ {
		v := r.LogNorm(120, 0.8)
		if v <= 0 {
			t.Fatalf("LogNorm gave %g", v)
		}
		if v < 120 {
			below++
		}
	}
	near(t, "the share of LogNorm(120) below 120", float64(below)/n, 0.5, 0.005)
	mean, _ = moments(n, func() float64 { return math.Log(r.LogNorm(120, 0.8)) })
	near(t, "the mean log of LogNorm(120, 0.8)", mean, math.Log(120), 0.01)

	// Poisson: mean and variance are both lambda, on either side of the
	// switch between the two methods.
	for _, lambda := range []float64{0.2, 3, 29.5, 30, 250} {
		mean, variance = moments(n, func() float64 {
			v := r.Poisson(lambda)
			if v < 0 {
				t.Fatalf("Poisson(%g) gave %d", lambda, v)
			}
			return float64(v)
		})
		near(t, "the mean of Poisson", mean, lambda, 0.02+lambda*0.005)
		near(t, "the variance of Poisson", variance, lambda, 0.02+lambda*0.03)
	}
	if r.Poisson(0) != 0 || r.Poisson(-3) != 0 {
		t.Error("Poisson of nothing is not 0")
	}

	hits := 0
	for i := 0; i < n; i++ {
		if r.Bool(0.3) {
			hits++
		}
		if r.Bool(0) || r.Bool(-1) || !r.Bool(1) || !r.Bool(2) {
			t.Fatal("Bool does not hold at the ends of its range")
		}
	}
	near(t, "the rate of Bool(0.3)", float64(hits)/n, 0.3, 0.005)

	counts := make([]int, 7)
	for i := 0; i < n; i++ {
		v := r.Intn(7)
		if v < 0 || v >= 7 {
			t.Fatalf("Intn(7) gave %d", v)
		}
		counts[v]++
	}
	for v, c := range counts {
		near(t, "the share of one value of Intn(7)", float64(c)/n, 1.0/7, 0.004)
		_ = v
	}
	if r.Intn(1) != 0 || r.Intn(0) != 0 || r.Intn(-5) != 0 {
		t.Error("Intn of one value or fewer is not 0")
	}
}

func TestPick(t *testing.T) {
	r := New(5)
	// Weights 1, 0, 3, 0, 4 as cumulative sums; the weightless are never
	// picked.
	cum := []float64{1, 1, 4, 4, 8}
	counts := make([]int, len(cum))
	const n = 160000
	for i := 0; i < n; i++ {
		counts[r.Pick(cum)]++
	}
	for i, want := range []float64{1.0 / 8, 0, 3.0 / 8, 0, 4.0 / 8} {
		if want == 0 && counts[i] != 0 {
			t.Errorf("index %d has no weight and was picked %d times", i, counts[i])
		}
		near(t, "the share of a pick", float64(counts[i])/n, want, 0.005)
	}
	// A weightless first entry.
	for i := 0; i < 1000; i++ {
		if got := r.Pick([]float64{0, 2, 2}); got != 1 {
			t.Fatalf("Pick([0 2 2]) gave %d", got)
		}
	}
	if r.Pick(nil) != 0 || r.Pick([]float64{5}) != 0 {
		t.Error("a pick among nothing, or among one, is not 0")
	}
}

func TestHex(t *testing.T) {
	r := New(9)
	hex := regexp.MustCompile(`^[0-9a-f]*$`)
	seen := map[byte]bool{}
	for _, n := range []int{0, 1, 15, 16, 17, 32, 100} {
		s := r.HexString(n)
		if len(s) != n || !hex.MatchString(s) {
			t.Errorf("HexString(%d) gave %q", n, s)
		}
		for i := 0; i < len(s); i++ {
			seen[s[i]] = true
		}
	}
	if len(seen) != 16 {
		t.Errorf("only %d of the 16 digits appear", len(seen))
	}
	// Hex leaves what is outside the slice alone.
	buf := []byte("xxxxxxxx")
	r.Hex(buf[2:6])
	if buf[0] != 'x' || buf[1] != 'x' || buf[6] != 'x' || buf[7] != 'x' || !hex.Match(buf[2:6]) {
		t.Errorf("Hex wrote %q", buf)
	}
}

func TestHash(t *testing.T) {
	// Where one part ends and the next begins matters, as does the order and
	// an empty part.
	distinct := map[uint64]string{}
	for name, h := range map[string]uint64{
		`"ab","c"`: Hash("ab", "c"), `"a","bc"`: Hash("a", "bc"), `"abc"`: Hash("abc"), `"c","ab"`: Hash("c", "ab"),
		`"abc",""`: Hash("abc", ""), `"","abc"`: Hash("", "abc"), `""`: Hash(""), `nothing`: Hash(),
	} {
		if other, dup := distinct[h]; dup {
			t.Errorf("Hash(%s) equals Hash(%s)", name, other)
		}
		distinct[h] = name
	}
	if Hash("a", "b") != Hash("a", "b") {
		t.Error("Hash is not stable")
	}
	if Mix(1, 2) == Mix(2, 1) || Mix(1, 2) != Mix(1, 2) {
		t.Error("Mix is symmetric or not stable")
	}

	// Hashes of consecutive names spread evenly over [0, 1) and make a
	// standard normal.
	const n = 100000
	i := 0
	next := func() uint64 { i++; return Mix(0xabcdef, uint64(i)) }
	buckets := make([]int, 10)
	mean, variance := moments(n, func() float64 {
		u := Unit(next())
		if u < 0 || u >= 1 {
			t.Fatalf("Unit gave %g", u)
		}
		buckets[int(u*10)]++
		return u
	})
	near(t, "the mean of Unit", mean, 0.5, 0.005)
	near(t, "the variance of Unit", variance, 1.0/12, 0.002)
	for _, c := range buckets {
		near(t, "the share of a tenth of Unit's range", float64(c)/n, 0.1, 0.005)
	}
	mean, variance = moments(n, func() float64 { return Gauss(next()) })
	near(t, "the mean of Gauss", mean, 0, 0.01)
	near(t, "the variance of Gauss", variance, 1, 0.02)
}

func TestSpread(t *testing.T) {
	if Spread(123, 0) != 1 || Spread(123, -1) != 1 {
		t.Error("a spread of no width is not 1")
	}
	const n, sigma = 100000, 0.6
	below := 0
	lo, hi := math.Inf(1), 0.0
	for i := 0; i < n; i++ {
		v := Spread(Mix(77, uint64(i)), sigma)
		lo, hi = math.Min(lo, v), math.Max(hi, v)
		if v < 1 {
			below++
		}
		if v != Spread(Mix(77, uint64(i)), sigma) {
			t.Fatal("Spread is not stable")
		}
	}
	near(t, "the share of spreads below 1", float64(below)/n, 0.5, 0.006)
	// The tails are cut at two and a half deviations, and reached.
	if max := math.Exp(2.5 * sigma); hi > max*(1+1e-12) || lo < 1/max*(1-1e-12) || hi < max*0.9 || lo > 1/max/0.9 {
		t.Errorf("spreads range over [%g, %g]; the limits are [%g, %g]", lo, hi, 1/max, max)
	}
}

func TestSmooth(t *testing.T) {
	const seed = 4242
	var prev float64
	lo, hi := 1.0, -1.0
	for i := -20000; i <= 20000; i++ {
		x := float64(i) / 100
		v := Smooth(seed, x)
		if v < -1 || v > 1 {
			t.Fatalf("Smooth(%g) = %g", x, v)
		}
		lo, hi = math.Min(lo, v), math.Max(hi, v)
		// No jumps, across the knots and across zero included: a hundredth
		// of a unit moves the value by no more than a cosine ramp over the
		// whole range can.
		if i > -20000 && math.Abs(v-prev) > 2*math.Pi/2/100*1.01 {
			t.Fatalf("Smooth jumps by %g between %g and %g", v-prev, x-0.01, x)
		}
		prev = v
	}
	if lo > -0.9 || hi < 0.9 {
		t.Errorf("over 400 knots the noise only ranges over [%g, %g]", lo, hi)
	}
	// At a knot the value is the knot's, from either side.
	for _, k := range []float64{-3, 0, 5} {
		at := Smooth(seed, k)
		if math.Abs(Smooth(seed, k-1e-9)-at) > 1e-6 || math.Abs(Smooth(seed, k+1e-9)-at) > 1e-6 {
			t.Errorf("Smooth is not continuous at %g", k)
		}
	}
	if Smooth(seed, 1.5) != Smooth(seed, 1.5) || Smooth(seed, 1.5) == Smooth(seed+1, 1.5) {
		t.Error("Smooth is not a function of its seed and position")
	}
	// Halfway between two knots it is their mean.
	if got, want := Smooth(seed, 7.5), (Smooth(seed, 7)+Smooth(seed, 8))/2; math.Abs(got-want) > 1e-12 {
		t.Errorf("halfway between knots: %g; want %g", got, want)
	}
}

func TestIDs(t *testing.T) {
	hex := regexp.MustCompile(`^[0-9a-f]+$`)
	for _, n := range []int{8, 12, 16, 32, 64} {
		id := ID(n, "container", "a")
		if len(id) != n || !hex.MatchString(id) {
			t.Errorf("ID(%d) gave %q", n, id)
		}
	}
	if ID(12, "a", "b") != ID(12, "a", "b") || ID(12, "a", "b") == ID(12, "a", "c") || ID(12, "ab") == ID(12, "a", "b") {
		t.Error("ID is not a function of its parts")
	}
	// A longer id of the same thing starts with the shorter one.
	if long, short := ID(32, "x"), ID(8, "x"); long[:8] != short {
		t.Errorf("ID(32) %s does not start with ID(8) %s", long, short)
	}
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-a[0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		u := UUID("pod", name)
		if !uuid.MatchString(u) {
			t.Errorf("UUID gave %q", u)
		}
		if u != UUID("pod", name) || seen[u] {
			t.Errorf("UUID(%q) is not stable or not its own", name)
		}
		seen[u] = true
	}
}
