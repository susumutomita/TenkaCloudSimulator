package amqp

// Section is a section of a message.
type Section uint64

// The sections of a message, in their order.
const (
	Header              Section = 0x70
	DeliveryAnnotations Section = 0x71
	Annotations         Section = 0x72
	Properties          Section = 0x73
	Application         Section = 0x74
	Data                Section = 0x75
	Sequence            Section = 0x76
	Value               Section = 0x77
	Footer              Section = 0x78
)

// constructors are the encodings that a section may have: those of a list, of
// a map or of binary data. Value has any.
var constructors = map[Section]string{
	Header: "\x45\xc0\xd0", Properties: "\x45\xc0\xd0", Sequence: "\x45\xc0\xd0",
	DeliveryAnnotations: "\xc1\xd1", Annotations: "\xc1\xd1", Application: "\xc1\xd1", Footer: "\xc1\xd1",
	Data: "\xa0\xb0",
}

// ErrMessage says that a message is not valid.
var ErrMessage = &Error{"amqp:decode-error", "The message is not valid AMQP."}

// Message is a message that was read completely. Its parts are slices of the
// bytes that it was read from.
type Message struct{ parts []part }

type part struct {
	section Section
	whole   []byte
	value   []byte // without the descriptor
}

// Parse checks a message.
func Parse(data []byte) (Message, error) {
	m, last := Message{}, Section(0)
	d := newDecoder(data)
	d.skip = true
	for len(d.data) > 0 {
		whole := d.data
		code, err := d.descriptor()
		if err != nil {
			return Message{}, ErrMessage
		}
		value := d.data
		if _, err = d.value(1); err != nil {
			return Message{}, ErrMessage
		}
		p := part{Section(code), whole[:len(whole)-len(d.data)], value[:len(value)-len(d.data)]}
		if !p.follows(last) {
			return Message{}, ErrMessage
		}
		m.parts, last = append(m.parts, p), p.section
	}
	if last < Data {
		return Message{}, ErrMessage // a message has a body
	}
	return m, nil
}

// follows checks the encoding of a section and its place. A message has one
// kind of body: sections of data, sections with a sequence, or one value.
func (p part) follows(last Section) bool {
	allowed, some := constructors[p.section]
	if p.section < Header || p.section > Footer || some && !containsByte(allowed, p.value[0]) {
		return false
	}
	body := func(s Section) bool { return s >= Data && s <= Value }
	if body(p.section) && body(last) {
		return p.section == last && last != Value
	}
	return p.section > last
}

func containsByte(list string, b byte) bool {
	for i := range len(list) {
		if list[i] == b {
			return true
		}
	}
	return false
}

// find returns the encoded value of a section, or nil.
func (m Message) find(section Section) []byte {
	for _, p := range m.parts {
		if p.section == section {
			return p.value
		}
	}
	return nil
}

// Annotations returns the message annotations. The values stay encoded, so
// that they can be passed on as they are.
func (m Message) Annotations() Map {
	encoded := m.find(Annotations)
	if encoded == nil {
		return nil
	}
	d := newDecoder(encoded)
	width := 1
	if encoded[0] == 0xd1 {
		width = 4
	}
	// Parse has read the same bytes, so nothing fails here.
	_, _ = d.take(1 + width)
	count, _ := d.size(width)
	pairs := make(Map, 0, count/2)
	for range count / 2 {
		d.skip = false
		key, _ := d.value(2)
		value := d.data
		d.skip = true
		_, _ = d.value(2)
		pairs = append(pairs, Pair{key, Raw(value[:len(value)-len(d.data)])})
	}
	return pairs
}

// Bodies returns the content of the sections of data.
func (m Message) Bodies() [][]byte {
	list := [][]byte{}
	for _, p := range m.parts {
		if p.section == Data {
			// The length takes one byte after the constructor, or four.
			start := 2
			if p.value[0] == 0xb0 {
				start = 5
			}
			list = append(list, p.value[start:])
		}
	}
	return list
}

// Decode returns the value of a section, or nil when it is not there.
func (m Message) Decode(section Section) any { return Raw(m.find(section)).Decode() }

// AppendFrom adds the sections from the given one on to b, as they are.
func (m Message) AppendFrom(b []byte, first Section) []byte {
	for _, p := range m.parts {
		if p.section >= first {
			b = append(b, p.whole...)
		}
	}
	return b
}

// Decode returns the value, or nil when it is not valid.
func (r Raw) Decode() any {
	value, err := newDecoder(r).value(0)
	if err != nil {
		return nil
	}
	return value
}

// AppendSection encodes a section of a message.
func AppendSection(b []byte, section Section, value any) []byte {
	return Append(b, Described{uint64(section), value})
}
