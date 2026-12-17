package kv

import (
	"math"
	"strconv"
)

var pow10 = [...]float64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9}

// AppendNumber appends v, rounded to at most decimals places (0 to 9), the
// way an OTLP consumer prints a double: the shortest digits that read back
// as the same number, with no trailing zeros, and an exponent only below
// 1e-6 or from 1e21 up. It is how the OpenTelemetry Collector turns a double
// attribute into text, so a number written this way is stored identically
// whether a row reaches ClickHouse directly or by way of OTLP.
func AppendNumber(dst []byte, v float64, decimals int) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(dst, '0')
	}
	if decimals >= 0 && decimals < len(pow10) {
		// Rounding by way of the decimal text keeps the result the nearest
		// number to those digits, which multiplying and dividing does not.
		var b [40]byte
		if r, err := strconv.ParseFloat(string(strconv.AppendFloat(b[:0], v, 'f', decimals, 64)), 64); err == nil {
			v = r
		}
	}
	if v == 0 {
		return append(dst, '0') // also turns -0 into 0
	}
	abs := math.Abs(v)
	if abs >= 1e-6 && abs < 1e21 {
		return strconv.AppendFloat(dst, v, 'f', -1, 64)
	}
	n := len(dst)
	dst = strconv.AppendFloat(dst, v, 'e', -1, 64)
	// e-07 is written e-7.
	if l := len(dst); l-n >= 4 && dst[l-4] == 'e' && dst[l-3] == '-' && dst[l-2] == '0' {
		dst[l-2] = dst[l-1]
		dst = dst[:l-1]
	}
	return dst
}

// Number returns AppendNumber's text as a string.
func Number(v float64, decimals int) string {
	var b [32]byte
	return string(AppendNumber(b[:0], v, decimals))
}
