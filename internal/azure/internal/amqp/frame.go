package amqp

import (
	"encoding/binary"
	"io"
)

// The descriptors of the performatives, the SASL frames and the other types
// that this package reads or writes.
const (
	codeOpen        = 0x10
	codeBegin       = 0x11
	codeAttach      = 0x12
	codeFlow        = 0x13
	codeTransfer    = 0x14
	codeDisposition = 0x15
	codeDetach      = 0x16
	codeEnd         = 0x17
	codeClose       = 0x18
	codeError       = 0x1d
	codeAccepted    = 0x24
	codeRejected    = 0x25
	codeSource      = 0x28
	codeTarget      = 0x29
	codeMechanisms  = 0x40
	codeInit        = 0x41
	codeOutcome     = 0x44
	codeSelector    = 0x468c00000004
)

// SelectorFilter is the name of the filter with a selector in the text form
// that JMS has.
const SelectorFilter Symbol = "apache.org:selector-filter:string"

// symbolic are the names that a client may send for a descriptor.
var symbolic = map[Symbol]uint64{
	"amqp:open:list": codeOpen, "amqp:begin:list": codeBegin, "amqp:attach:list": codeAttach, "amqp:flow:list": codeFlow,
	"amqp:transfer:list": codeTransfer, "amqp:disposition:list": codeDisposition, "amqp:detach:list": codeDetach,
	"amqp:end:list": codeEnd, "amqp:close:list": codeClose, "amqp:source:list": codeSource, "amqp:target:list": codeTarget,
	"amqp:sasl-init:list": codeInit, SelectorFilter: codeSelector, "amqp:header:list": uint64(Header), "amqp:delivery-annotations:map": uint64(DeliveryAnnotations),
	"amqp:message-annotations:map": uint64(Annotations), "amqp:properties:list": uint64(Properties),
	"amqp:application-properties:map": uint64(Application), "amqp:data:binary": uint64(Data),
	"amqp:amqp-sequence:list": uint64(Sequence), "amqp:amqp-value:*": uint64(Value), "amqp:footer:map": uint64(Footer),
}

const (
	frameAMQP = 0
	frameSASL = 1
	// maxFrame is the largest frame that either side sends.
	maxFrame = 64 << 10
	// minMaxFrame is the smallest limit that a peer may set.
	minMaxFrame = 512
)

// Error is an AMQP error: why a delivery, a link, a session or the connection
// is refused.
type Error struct{ Condition, Description string }

func (e *Error) Error() string { return e.Condition + ": " + e.Description }

// value is nil for no error.
func (e *Error) value() any {
	if e == nil {
		return nil
	}
	return Described{codeError, List{Symbol(e.Condition), e.Description}}
}

var errFrame = &Error{"amqp:connection:framing-error", "The frame is not valid."}

// frame is one frame of the client. Without a performative it is empty, which
// only keeps the connection alive.
type frame struct {
	channel uint16
	code    uint64
	fields  fields
	payload []byte
}

// readFrame reads one frame of the kind.
func readFrame(r io.Reader, kind byte) (frame, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return frame{}, err
	}
	size, offset := binary.BigEndian.Uint32(header[:]), int(header[4])*4
	if size < 8 || size > maxFrame || offset < 8 || offset > int(size) || header[5] != kind {
		return frame{}, errFrame
	}
	data := make([]byte, size-8)
	if _, err := io.ReadFull(r, data); err != nil {
		return frame{}, err
	}
	f := frame{channel: binary.BigEndian.Uint16(header[6:])}
	if data = data[offset-8:]; len(data) == 0 {
		return f, nil
	}
	d := newDecoder(data)
	value, err := d.value(0)
	performative, _ := value.(Described)
	list, ok := performative.Value.(List)
	if f.code = performative.Descriptor; err != nil || !ok || f.code == 0 {
		return frame{}, &Error{"amqp:decode-error", "The performative of the frame is not valid."}
	}
	f.fields, f.payload = fields{list: list}, d.data
	return f, nil
}

// appendFrame adds a frame with the performative to b.
func appendFrame(b []byte, kind byte, channel uint16, code uint64, list List, payload []byte) []byte {
	start := len(b)
	b = append(b, 0, 0, 0, 0, 2, kind)
	b = binary.BigEndian.AppendUint16(b, channel)
	if code != 0 {
		for len(list) > 0 && list[len(list)-1] == nil {
			list = list[:len(list)-1]
		}
		b = Append(b, Described{code, list})
	}
	b = append(b, payload...)
	binary.BigEndian.PutUint32(b[start:], uint32(len(b)-start))
	return b
}

// fields reads the fields of a performative or another described list. A field
// that is missing or null has the value for "unset". One of another type sets
// bad.
type fields struct {
	list List
	bad  bool
}

func (f *fields) at(i int) any {
	if i < len(f.list) {
		return f.list[i]
	}
	return nil
}

func field[T any](f *fields, i int, unset T) T {
	value := f.at(i)
	if value == nil {
		return unset
	}
	typed, ok := value.(T)
	if !ok {
		f.bad = true
		return unset
	}
	return typed
}

// has reports whether the field is there.
func (f *fields) has(i int) bool { return f.at(i) != nil }

// text reads a string or a symbol.
func (f *fields) text(i int) string {
	value := f.at(i)
	if value == nil {
		return ""
	}
	text, ok := Text(value)
	f.bad = f.bad || !ok
	return text
}

// inner reads a described list, such as the source of a link. It has no fields
// when it is not there.
func (f *fields) inner(i int, code uint64) *fields {
	value := f.at(i)
	if value == nil {
		return &fields{}
	}
	described, _ := value.(Described)
	list, ok := described.Value.(List)
	if !ok || described.Descriptor != code {
		f.bad = true
	}
	return &fields{list: list}
}
