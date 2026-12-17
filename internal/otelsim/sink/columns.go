package sink

import (
	"encoding/hex"
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/otelsim/kv"

	"github.com/ClickHouse/ch-go/proto"
)

// timeColumn is a time column whose ClickHouse type follows the table:
// DateTime or DateTime64 of some precision. Times go in and come out as Unix
// nanoseconds.
type timeColumn struct {
	typ  TimeType
	div  int64 // nanoseconds per stored unit
	secs proto.ColDateTime
	frac proto.ColDateTime64
}

func (t *timeColumn) init(typ TimeType) {
	t.typ = typ
	if typ.Precision < 0 {
		t.div = 1e9
		return
	}
	t.div = 1
	for i := typ.Precision; i < 9; i++ {
		t.div *= 10
	}
	t.frac.WithPrecision(proto.Precision(typ.Precision))
}

func (t *timeColumn) column() proto.Column {
	if t.typ.Precision < 0 {
		return &t.secs
	}
	return &t.frac
}

func (t *timeColumn) append(ns int64) {
	if t.typ.Precision < 0 {
		if ns < 0 {
			ns = 0
		}
		t.secs.Data = append(t.secs.Data, proto.DateTime(ns/1e9))
		return
	}
	t.frac.Data = append(t.frac.Data, proto.DateTime64(ns/t.div))
}

func (t *timeColumn) rows() int {
	if t.typ.Precision < 0 {
		return len(t.secs.Data)
	}
	return len(t.frac.Data)
}

// nanos returns row i as Unix nanoseconds.
func (t *timeColumn) nanos(i int) int64 {
	if t.typ.Precision < 0 {
		return int64(t.secs.Data[i]) * 1e9
	}
	return int64(t.frac.Data[i]) * t.div
}

func (t *timeColumn) time(i int) time.Time {
	if i < 0 || i >= t.rows() {
		return time.Time{}
	}
	return time.Unix(0, t.nanos(i)).UTC()
}

// attrColumn is a Map(LowCardinality(String), String) column, with its parts
// to hand so that attributes are appended without building a map.
type attrColumn struct {
	col  *proto.ColMap[string, string]
	keys *proto.ColLowCardinality[string]
	vals *proto.ColStr
}

func newAttrColumn() attrColumn {
	keys := proto.NewLowCardinality[string](new(proto.ColStr))
	vals := new(proto.ColStr)
	return attrColumn{col: proto.NewMap[string, string](keys, vals), keys: keys, vals: vals}
}

// append adds one row holding the attributes of s.
func (a *attrColumn) append(s kv.Set) {
	for i := range s {
		a.keys.Values = append(a.keys.Values, s[i].Key)
		a.vals.Append(s[i].Value)
	}
	a.col.Offsets = append(a.col.Offsets, uint64(len(a.keys.Values)))
}

// attrArray is an Array(Map(LowCardinality(String), String)) column: the
// attributes of a span's events or links.
type attrArray struct {
	col   *proto.ColArr[map[string]string]
	attrs attrColumn
}

func newAttrArray() attrArray {
	attrs := newAttrColumn()
	return attrArray{col: proto.NewArray[map[string]string](attrs.col), attrs: attrs}
}

// end closes the array of the current row.
func (a *attrArray) end() {
	a.col.Offsets = append(a.col.Offsets, uint64(len(a.attrs.col.Offsets)))
}

func lowCardinality() *proto.ColLowCardinality[string] {
	return proto.NewLowCardinality[string](new(proto.ColStr))
}

// appendHex appends the hexadecimal form of id to a string column.
func appendHex(col *proto.ColStr, id []byte) {
	var buf [32]byte
	n := hex.Encode(buf[:], id)
	col.AppendBytes(buf[:n])
}

// appendKV appends s to dst as neutral attribute pairs.
func appendKV(dst []block.KV, s kv.Set) []block.KV {
	for i := range s {
		dst = append(dst, block.KV{Key: s[i].Key, Value: s[i].Value})
	}
	return dst
}

// base is the part of a block every table shares: its columns and what
// block.SharedColumns asks of them.
type base struct {
	cols  []proto.Column
	input proto.Input
}

func (b *base) setColumns(names []column, cols []proto.Column) {
	if len(names) != len(cols) {
		panic("sink: a block's columns do not match its table's")
	}
	b.cols = cols
	b.input = make(proto.Input, len(cols))
	for i := range cols {
		if got := normalType(string(cols[i].Type())); got != normalType(names[i].typ) {
			panic("sink: column " + names[i].name + " is built as " + got + ", declared as " + names[i].typ)
		}
		b.input[i] = proto.InputColumn{Name: names[i].name, Data: cols[i]}
	}
}

// Reset empties the block.
func (b *base) Reset() {
	for _, c := range b.cols {
		c.Reset()
	}
}

// Results is not used: these blocks are only written.
func (b *base) Results() proto.Results { return nil }

// Input returns the block as the input of an INSERT.
func (b *base) Input() proto.Input { return b.input }

// The time-shifting methods of block.SharedColumns are for replayed data;
// generated rows already carry the times they should.

func (b *base) UpdateDate()                               {}
func (b *base) ShiftTimestamp(_ block.ReplayTimeSnapshot) {}
func (b *base) UpdateTimestampNow()                       {}
func (b *base) UpdateTimestampMinute()                    {}
func (b *base) MutateIDs(_ int)                           {}
