package provision

import "strconv"

// Word is a part of a public text. A constant becomes a Word by itself. A
// string that the program received needs a conversion, which stands out.
type Word string

// Fault is a failure whose text is public: whoever may read the events of a
// stack can read it. It names the operation, the field and the kind of error.
// It holds no value of a request and no text of another service.
type Fault struct{ operation, field, kind Word }

// NewFault describes a failure. field can be empty.
func NewFault(operation, field, kind Word) Fault { return Fault{operation, field, kind} }

// StatusFault describes an answer with an unexpected status.
func StatusFault(operation, field Word, status int) Fault {
	return Fault{operation, field, Word("HTTP " + strconv.Itoa(status))}
}

func (f Fault) Error() string {
	text := f.operation + " failed: "
	if f.field != "" {
		text += f.field + ": "
	}
	return string(text + f.kind)
}
