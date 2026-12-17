// Package kv holds the attribute pair type shared by every otelsim package.
package kv

import (
	"sort"

	"github.com/ClickHouse/ch-go/proto"
)

// KV is one attribute. It is the pair type ch-go map columns append directly,
// so attribute sets built at plan time are written without conversion.
type KV = proto.KV[string, string]

// Set is an attribute set.
type Set []KV

// Get returns the value of key and whether it is present.
func (s Set) Get(key string) (string, bool) {
	for i := range s {
		if s[i].Key == key {
			return s[i].Value, true
		}
	}
	return "", false
}

// Value returns the value of key, or "".
func (s Set) Value(key string) string {
	v, _ := s.Get(key)
	return v
}

// With returns a copy of s with key set to value.
func (s Set) With(key, value string) Set {
	out := make(Set, 0, len(s)+1)
	found := false
	for _, e := range s {
		if e.Key == key {
			e.Value = value
			found = true
		}
		out = append(out, e)
	}
	if !found {
		out = append(out, KV{Key: key, Value: value})
	}
	return out
}

// Merge returns the union of the sets. Later sets win on duplicate keys. The
// result is sorted by key.
func Merge(sets ...Set) Set {
	n := 0
	for _, s := range sets {
		n += len(s)
	}
	out := make(Set, 0, n)
	idx := make(map[string]int, n)
	for _, s := range sets {
		for _, e := range s {
			if i, ok := idx[e.Key]; ok {
				out[i].Value = e.Value
				continue
			}
			idx[e.Key] = len(out)
			out = append(out, e)
		}
	}
	out.Sort()
	return out
}

// Sort orders the set by key.
func (s Set) Sort() {
	sort.SliceStable(s, func(i, j int) bool { return s[i].Key < s[j].Key })
}

// Only returns the entries of s whose key is in keep, in s's order.
func (s Set) Only(keep map[string]bool) Set {
	out := make(Set, 0, len(s))
	for _, e := range s {
		if keep[e.Key] {
			out = append(out, e)
		}
	}
	return out
}

// Fingerprint is a stable string identifying the set, for hashing and
// de-duplication. The set must be sorted.
func (s Set) Fingerprint() string {
	n := 0
	for _, e := range s {
		n += len(e.Key) + len(e.Value) + 2
	}
	b := make([]byte, 0, n)
	for _, e := range s {
		b = append(b, e.Key...)
		b = append(b, 0x1f)
		b = append(b, e.Value...)
		b = append(b, 0x1e)
	}
	return string(b)
}
