package profiler

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/protowire"
)

// readContent checks that data is a gzip-compressed pprof profile and returns
// the collection time recorded in it, in Unix nanoseconds, or 0.
func readContent(data []byte) (int64, error) {
	if len(data) == 0 || len(data) > maxContent {
		return 0, invalid("profileBytes must hold a gzip-compressed pprof profile of at most 1 MiB.")
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return 0, invalid("profileBytes is not gzip data.")
	}
	raw, err := io.ReadAll(io.LimitReader(zr, maxProfile+1))
	if err != nil {
		return 0, invalid("profileBytes is not complete gzip data.")
	}
	if len(raw) > maxProfile {
		return 0, invalid("The decompressed profile is larger than 8 MiB.")
	}
	recorded, err := readProfile(raw)
	if err != nil {
		return 0, invalid("profileBytes does not hold a pprof profile: " + err.Error() + ".")
	}
	return recorded, nil
}

// Each field of profile.proto either holds a plain number, a value of a
// sample, a string, a message, or refers to an entry of one of the tables.
// https://github.com/google/pprof/blob/main/proto/profile.proto
type kind int

const (
	number kind = iota
	value
	text
	stringIndex
	mappingID
	locationID
	functionID
	message
)

type field struct {
	kind     kind
	repeated bool // numbers that may also come packed
	message  map[uint64]field
}

const (
	sampleTypeField = 1
	sampleField     = 2
	mappingField    = 3
	locationField   = 4
	functionField   = 5
	stringField     = 6
	timeField       = 9
)

var valueType = map[uint64]field{1: {kind: stringIndex}, 2: {kind: stringIndex}}

var profileFields = map[uint64]field{
	sampleTypeField: {kind: message, message: valueType},
	sampleField: {kind: message, message: map[uint64]field{
		1: {kind: locationID, repeated: true}, 2: {kind: value, repeated: true},
		3: {kind: message, message: map[uint64]field{1: {kind: stringIndex}, 2: {kind: stringIndex}, 3: {}, 4: {kind: stringIndex}}}}},
	mappingField: {kind: message, message: map[uint64]field{
		1: {}, 2: {}, 3: {}, 4: {}, 5: {kind: stringIndex}, 6: {kind: stringIndex}, 7: {}, 8: {}, 9: {}, 10: {}}},
	locationField: {kind: message, message: map[uint64]field{
		1: {}, 2: {kind: mappingID}, 3: {},
		4: {kind: message, message: map[uint64]field{1: {kind: functionID}, 2: {}, 3: {}}}, 5: {}}},
	functionField: {kind: message, message: map[uint64]field{
		1: {}, 2: {kind: stringIndex}, 3: {kind: stringIndex}, 4: {kind: stringIndex}, 5: {}}},
	stringField: {kind: text},
	7:           {kind: stringIndex}, 8: {kind: stringIndex}, timeField: {}, 10: {},
	11: {kind: message, message: valueType}, 12: {}, 13: {kind: stringIndex, repeated: true},
	14: {kind: stringIndex}, 15: {kind: stringIndex},
}

var (
	errStrings   = errors.New("the string table must start with an empty string")
	errID        = errors.New("mapping, location and function IDs must be unique and nonzero")
	errReference = errors.New("an entry refers to a missing string, mapping, location or function")
	errValues    = errors.New("a sample does not have one value for each sample type")
)

// tables is what a first pass over the profile finds, so that the second pass
// can check every reference whatever the order of the entries is.
type tables struct {
	types, strings, values int
	ids                    map[kind]map[uint64]struct{}
	recorded               int64
}

func readProfile(raw []byte) (int64, error) {
	t := tables{ids: map[kind]map[uint64]struct{}{mappingID: {}, locationID: {}, functionID: {}}}
	if err := protowire.Each(raw, t.index); err != nil {
		return 0, err
	}
	if t.strings == 0 {
		return 0, errStrings
	}
	return t.recorded, protowire.Each(raw, func(e protowire.Element) error {
		t.values = 0
		if err := t.check(e, profileFields); err != nil {
			return err
		}
		if e.Number == sampleField && t.values != t.types {
			return errValues
		}
		return nil
	})
}

func (t *tables) index(e protowire.Element) error {
	switch e.Number {
	case sampleTypeField:
		t.types++
	case mappingField:
		return t.add(mappingID, e)
	case locationField:
		return t.add(locationID, e)
	case functionField:
		return t.add(functionID, e)
	case stringField:
		if t.strings == 0 && len(e.Data) != 0 {
			return errStrings
		}
		t.strings++
	case timeField:
		t.recorded = int64(e.Value)
	}
	return nil
}

func (t *tables) add(k kind, entry protowire.Element) error {
	var id uint64
	if entry.Wire != 2 {
		return protowire.ErrMalformed
	}
	err := protowire.Each(entry.Data, func(e protowire.Element) error {
		if e.Number == 1 {
			id = e.Value
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, used := t.ids[k][id]; used || id == 0 {
		return errID
	}
	t.ids[k][id] = struct{}{}
	return nil
}

// check skips the fields that a newer profile.proto may add.
func (t *tables) check(e protowire.Element, fields map[uint64]field) error {
	f, known := fields[e.Number]
	switch {
	case !known:
		return nil
	case f.kind == message && e.Wire == 2:
		return protowire.Each(e.Data, func(inner protowire.Element) error { return t.check(inner, f.message) })
	case f.kind == text && e.Wire == 2:
		return nil
	case f.kind == message || f.kind == text:
		return protowire.ErrMalformed
	case e.Wire != 0 && !f.repeated:
		return protowire.ErrMalformed
	}
	return e.Numbers(func(v uint64) error { return t.refer(f.kind, v) })
}

func (t *tables) refer(k kind, v uint64) error {
	switch k {
	case value:
		t.values++
	case stringIndex:
		if v >= uint64(t.strings) {
			return errReference
		}
	case mappingID, locationID, functionID:
		// Only the mapping of a location may be absent.
		if _, found := t.ids[k][v]; !found && !(k == mappingID && v == 0) {
			return errReference
		}
	}
	return nil
}
