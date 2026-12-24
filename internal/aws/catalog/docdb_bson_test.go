package catalog

import (
	"bytes"
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

// docdbRandom makes values that are often equal across types.
func docdbRandom(r *rand.Rand, depth int) any {
	switch n := r.IntN(17); {
	case n == 0 && depth < 4:
		d := bsonD{}
		for range r.IntN(3) {
			d = append(d, bsonE{[]string{"a", "b", ""}[r.IntN(3)], docdbRandom(r, depth+1)})
		}
		return d
	case n == 1 && depth < 4:
		list := []any{}
		for range r.IntN(3) {
			list = append(list, docdbRandom(r, depth+1))
		}
		return list
	case n < 5:
		return []any{int32(r.IntN(5) - 2), int64(r.IntN(5) - 2), int64(math.MaxInt64), int64(1) << 53}[r.IntN(4)]
	case n < 8:
		return []float64{-0.0, 0.5, 1, 1.5, 0.1, 1 << 53, 1 << 63, 1e300, 5e-324, math.NaN(), math.Inf(-1), math.Inf(1)}[r.IntN(12)]
	case n < 11: // digits and exponent, or an infinity or NaN
		high := uint64(6176+r.IntN(5)-2) << 49
		return []bsonDecimal{{high, uint64(r.IntN(30))}, {high | 1<<63, uint64(r.IntN(30))}, {0x7800 << 48, 0}, {0x7c00 << 48, 0}, {uint64(r.IntN(12287)) << 49, 7}}[r.IntN(5)]
	}
	return []any{nil, "", "a", true, bsonDate(-1), bsonStamp(1 << 63), bsonBinary{0, "x"}, bsonID{1}, bsonRegex{"a", "i"}, bsonMin{}, bsonMax{}}[r.IntN(11)]
}

func TestDocumentDBComparesAndEncodesValuesConsistently(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 30_000 {
		a, b, c := docdbRandom(r, 0), docdbRandom(r, 0), docdbRandom(r, 0)
		order := bsonCompare(a, b)
		if order != -bsonCompare(b, a) || order <= 0 && bsonCompare(b, c) <= 0 && bsonCompare(a, c) > 0 {
			t.Fatalf("no order: %#v %#v %#v", a, b, c)
		}
		if (order == 0) != bytes.Equal(bsonKey(nil, a), bsonKey(nil, b)) {
			t.Fatalf("compare says %d, and the keys do not: %#v %#v", order, a, b)
		}
		raw, err := bsonEncode(bsonD{{"v", a}, {"w", b}}, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		d, err := bsonDecode(raw)
		if again, _ := bsonEncode(d, 1<<20); err != nil || !bytes.Equal(raw, again) {
			t.Fatalf("%v: %x became %x", err, raw, again)
		}
		// Damaged input is refused or read as something else, but never crashes.
		for range 3 {
			raw[r.IntN(len(raw))] = byte(r.Uint32())
		}
		_, err = docdbSections(append([]byte{byte(r.IntN(2))}, raw[:r.IntN(len(raw)+1)]...))
		if d, broken := bsonDecode(raw); broken == nil {
			_ = bsonKey(nil, d)
			_, err = bsonEncode(d, 1<<20)
		}
		if refusal := (*docdbError)(nil); err != nil && !errors.As(err, &refusal) {
			t.Fatal(err)
		}
	}
	deep := bsonD{}
	for range docdbMaxDepth {
		deep = bsonD{{"a", deep}}
	}
	if _, err := bsonEncode(deep, 1<<20); err == nil {
		t.Fatal("a document is nested too deeply")
	}
}
