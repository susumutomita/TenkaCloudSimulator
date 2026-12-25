// Package protowire reads the protocol buffer wire format for the providers that
// take serialized messages in a JSON request. It knows no message types.
// https://protobuf.dev/programming-guides/encoding/
package protowire

import (
	"encoding/binary"
	"errors"
)

var ErrMalformed = errors.New("malformed protocol buffer")

// Element is one field on the wire: a number, or bytes when Data is set.
type Element struct {
	Number uint64
	Wire   uint64
	Value  uint64
	Data   []byte
}

// Each visits the fields of a message in the order of the wire.
func Each(buf []byte, visit func(Element) error) error {
	for len(buf) > 0 {
		key, n := binary.Uvarint(buf)
		if n <= 0 || key>>3 == 0 {
			return ErrMalformed
		}
		buf = buf[n:]
		e := Element{Number: key >> 3, Wire: key & 7}
		size := uint64(0)
		switch e.Wire {
		case 0:
			if e.Value, n = binary.Uvarint(buf); n <= 0 {
				return ErrMalformed
			}
			size = uint64(n)
		case 1:
			size = 8
		case 2:
			if size, n = binary.Uvarint(buf); n <= 0 {
				return ErrMalformed
			}
			buf = buf[n:]
		case 5:
			size = 4
		default:
			return ErrMalformed
		}
		if size > uint64(len(buf)) {
			return ErrMalformed
		}
		e.Data, buf = buf[:size], buf[size:]
		if err := visit(e); err != nil {
			return err
		}
	}
	return nil
}

// Numbers visits the numbers of a field that may be repeated: one, or many when
// they come packed.
func (e Element) Numbers(visit func(uint64) error) error {
	switch e.Wire {
	case 0:
		return visit(e.Value)
	case 2:
		for packed := e.Data; len(packed) > 0; {
			v, n := binary.Uvarint(packed)
			if n <= 0 {
				return ErrMalformed
			}
			if err := visit(v); err != nil {
				return err
			}
			packed = packed[n:]
		}
		return nil
	}
	return ErrMalformed
}
