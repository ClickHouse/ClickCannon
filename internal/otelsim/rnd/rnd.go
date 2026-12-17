// Package rnd holds the deterministic randomness otelsim is built on: a small
// seedable generator, string hashing, and stateless noise functions.
//
// Everything otelsim emits is a pure function of the seed and of simulated
// time, never of the wall clock or of goroutine scheduling, so the same spec
// and seed always produce the same telemetry.
package rnd

import "math"

// Rand is a splitmix64 generator. It is eight bytes, so every metric series
// and every trace shard can own one.
type Rand uint64

// New returns a generator seeded with seed.
func New(seed uint64) Rand { return Rand(Mix(seed, 0x6f74656c73696d)) }

// Uint64 returns the next 64 random bits.
func (r *Rand) Uint64() uint64 {
	*r += 0x9e3779b97f4a7c15
	z := uint64(*r)
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// Float64 returns a uniform value in [0, 1).
func (r *Rand) Float64() float64 { return float64(r.Uint64()>>11) / (1 << 53) }

// Intn returns a uniform value in [0, n). It returns 0 when n <= 1.
func (r *Rand) Intn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.Uint64() % uint64(n))
}

// Bool reports true with probability p.
func (r *Rand) Bool(p float64) bool { return p > 0 && r.Float64() < p }

// Norm returns a standard normal value.
func (r *Rand) Norm() float64 {
	u := r.Float64()
	if u < 1e-300 {
		u = 1e-300
	}
	return math.Sqrt(-2*math.Log(u)) * math.Cos(2*math.Pi*r.Float64())
}

// LogNorm returns a log-normal value with the given median and shape.
func (r *Rand) LogNorm(median, sigma float64) float64 {
	return median * math.Exp(sigma*r.Norm())
}

// Exp returns an exponential value with the given mean.
func (r *Rand) Exp(mean float64) float64 {
	u := r.Float64()
	if u < 1e-300 {
		u = 1e-300
	}
	return -mean * math.Log(u)
}

// Poisson returns a Poisson-distributed count with mean lambda.
func (r *Rand) Poisson(lambda float64) int64 {
	switch {
	case lambda <= 0:
		return 0
	case lambda < 30:
		// Knuth's multiplication method.
		l := math.Exp(-lambda)
		var k int64
		p := r.Float64()
		for p > l {
			k++
			p *= r.Float64()
		}
		return k
	default:
		// Normal approximation; exact enough once the mean is large.
		v := lambda + math.Sqrt(lambda)*r.Norm() + 0.5
		if v < 0 {
			return 0
		}
		return int64(v)
	}
}

// Pick returns an index chosen by the cumulative weights cum, which must be
// non-decreasing with a positive last element.
func (r *Rand) Pick(cum []float64) int {
	if len(cum) == 0 {
		return 0
	}
	x := r.Float64() * cum[len(cum)-1]
	lo, hi := 0, len(cum)-1
	for lo < hi {
		mid := (lo + hi) / 2
		if x < cum[mid] {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

const hexDigits = "0123456789abcdef"

// Hex fills dst with random lowercase hex digits.
func (r *Rand) Hex(dst []byte) {
	for i := 0; i < len(dst); {
		v := r.Uint64()
		for j := 0; j < 16 && i < len(dst); j++ {
			dst[i] = hexDigits[v&0xf]
			v >>= 4
			i++
		}
	}
}

// HexString returns n random lowercase hex digits.
func (r *Rand) HexString(n int) string {
	b := make([]byte, n)
	r.Hex(b)
	return string(b)
}

// Mix combines two values into a well-distributed 64-bit hash.
func Mix(a, b uint64) uint64 {
	z := a ^ (b+0x9e3779b97f4a7c15)*0xff51afd7ed558ccd
	z = (z ^ (z >> 33)) * 0xc4ceb9fe1a85ec53
	z = (z ^ (z >> 29)) * 0xbf58476d1ce4e5b9
	return z ^ (z >> 32)
}

// Hash returns a 64-bit hash of the parts. Part boundaries are significant:
// Hash("ab", "c") differs from Hash("a", "bc").
func Hash(parts ...string) uint64 {
	h := uint64(14695981039346656037)
	for _, p := range parts {
		for i := 0; i < len(p); i++ {
			h ^= uint64(p[i])
			h *= 1099511628211
		}
		h ^= 0xff
		h *= 1099511628211
	}
	return Mix(h, 0)
}

// Unit maps a hash to a uniform value in [0, 1).
func Unit(h uint64) float64 { return float64(Mix(h, 1)>>11) / (1 << 53) }

// Gauss maps a hash to a standard normal value.
func Gauss(h uint64) float64 {
	u := Unit(h)
	if u < 1e-300 {
		u = 1e-300
	}
	return math.Sqrt(-2*math.Log(u)) * math.Cos(2*math.Pi*Unit(Mix(h, 2)))
}

// Spread maps a hash to a log-normal factor with median 1: a stable
// per-series weight that makes sibling series differ in size.
func Spread(h uint64, sigma float64) float64 {
	if sigma <= 0 {
		return 1
	}
	g := Gauss(h)
	// Clamp the tails so one series never dwarfs its siblings.
	if g > 2.5 {
		g = 2.5
	} else if g < -2.5 {
		g = -2.5
	}
	return math.Exp(sigma * g)
}

// Smooth is stateless value noise in [-1, 1]: random knots one unit of x
// apart, joined by cosine interpolation. Scale x to choose the wavelength.
func Smooth(seed uint64, x float64) float64 {
	i := math.Floor(x)
	f := x - i
	a := Unit(Mix(seed, uint64(int64(i))))*2 - 1
	b := Unit(Mix(seed, uint64(int64(i)+1)))*2 - 1
	w := (1 - math.Cos(f*math.Pi)) / 2
	return a + (b-a)*w
}

// ID returns n lowercase hex digits derived from the parts: a stable
// identifier (a UID, a container id) for a named thing.
func ID(n int, parts ...string) string {
	r := Rand(Hash(parts...))
	return r.HexString(n)
}

// UUID returns a stable RFC 4122 style identifier derived from the parts.
func UUID(parts ...string) string {
	h := ID(32, parts...)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}
