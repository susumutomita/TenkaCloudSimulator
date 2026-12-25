package mainframe

import (
	"bytes"
	"math/big"
	"strconv"
	"strings"
)

type usage byte

const (
	display usage = iota
	binaryUsage
	packedUsage
)

// item is a data description entry. area is the storage of its level 01.
type item struct {
	name, at  string
	level     int
	parent    *item
	children  []*item
	area      *area
	offset    int
	size      int // of one occurrence
	occurs    int // 0 without OCCURS
	indexed   []string
	redefines *item

	kind          byte // X alphanumeric, 9 numeric, E numeric edited, G group
	digits, scale int
	signed        bool
	separate      byte // T or L: the sign is a character of its own
	usage         usage
	hasUsage      bool // the entry or a group around it names the usage
	edit          string
	value         *operand
}

type area struct {
	size int
	slot int // index of the storage in the machine
}

// conditionName is a level 88 entry.
type conditionName struct {
	name   string
	of     *item
	values [][2]*operand // from, and through or nil
}

func (it *item) numeric() bool { return it.kind == '9' }

// parsePicture sets the category of an elementary item from its picture.
func (it *item) parsePicture(text string) {
	var edit strings.Builder
	digits, scale, point, alphanumeric := 0, 0, false, 0
	numericOnly := true
	for i := 0; i < len(text); i++ {
		c := text[i]
		count := 1
		if i+1 < len(text) && text[i+1] == '(' {
			end := strings.IndexByte(text[i:], ')')
			n, err := strconv.Atoi(text[i+2 : max(i+2, i+end)])
			if end < 0 || err != nil || n < 1 || n > MaxStorage {
				refuse(it.at, "PIC %s is not a picture.", text)
			}
			count, i = n, i+end
		}
		switch c {
		case 'X', 'A':
			alphanumeric += count
			continue
		case 'S':
			if i != 0 || count != 1 {
				refuse(it.at, "PIC %s has an S that is not its first character.", text)
			}
			it.signed = true
			continue
		case 'V', '.':
			if point || count != 1 {
				refuse(it.at, "PIC %s has two decimal points.", text)
			}
			point = true
			numericOnly = numericOnly && c == 'V'
		case '9':
			digits += count
			if point {
				scale += count
			}
		case 'Z', '*', '$', '+', '-', ',', 'B', '0', '/':
			numericOnly = false
		case 'C', 'D':
			if pair := text[i:]; pair != "CR" && pair != "DB" {
				refuse(it.at, "The simulator does not support PIC %s.", text)
			}
			numericOnly = false
			edit.WriteString(text[i:])
			i++
			continue
		default:
			refuse(it.at, "The simulator does not support PIC %s.", text)
		}
		if edit.Len()+count > 100 {
			refuse(it.at, "PIC %s is too long for a number.", text)
		}
		edit.WriteString(strings.Repeat(string(c), count))
	}
	if alphanumeric > 0 {
		if edit.Len() > 0 || it.signed {
			refuse(it.at, "The simulator does not support alphanumeric edited pictures like PIC %s.", text)
		}
		it.kind, it.size = 'X', alphanumeric
		return
	}
	it.kind, it.digits, it.scale = '9', digits, scale
	if !numericOnly {
		if it.signed {
			refuse(it.at, "PIC %s mixes S with editing characters.", text)
		}
		it.kind, it.edit = 'E', edit.String()
		it.digits, it.scale = editedDigits(it.edit)
		it.size = len(it.edit) - strings.Count(it.edit, "V")
	}
	if it.digits < 1 || it.digits > 18 {
		refuse(it.at, "PIC %s has %d digits; the simulator supports 1 to 18.", text, it.digits)
	}
	if it.kind == 'E' {
		if strings.Contains(it.edit, "Z") && strings.Contains(it.edit, "*") || floating(it.edit) != 0 && strings.ContainsAny(it.edit, "Z*") {
			refuse(it.at, "PIC %s mixes two ways to suppress zeros.", text)
		}
	}
}

func editedDigits(edit string) (digits, scale int) {
	float, first, point := floating(edit), true, false
	for i := 0; i < len(edit); i++ {
		c := edit[i]
		switch {
		case c == '.' || c == 'V':
			point = true
			continue
		case c == float && first:
			first = false
			continue
		case c != '9' && c != 'Z' && c != '*' && c != float:
			continue
		}
		digits++
		if point {
			scale++
		}
	}
	return digits, scale
}

// layout gives the item and its children their sizes and offsets, and returns
// the bytes that all occurrences take.
func (it *item) layout(offset int) int {
	it.offset = offset
	if len(it.children) > 0 {
		next := offset
		it.kind, it.size = 'G', 0
		for _, child := range it.children {
			child.area = it.area
			at := next
			if child.redefines != nil {
				at = child.redefines.offset
			}
			end := at + child.layout(at)
			if child.redefines != nil && child.redefines.level != 1 && end > next {
				refuse(child.at, "%s is larger than %s, which it redefines.", child.name, child.redefines.name)
			}
			next = max(next, end)
			it.size = next - offset
		}
	} else {
		switch {
		case it.kind == 0:
			refuse(it.at, "%s has neither a picture nor items below it.", it.name)
		case it.kind == '9' && it.usage == binaryUsage:
			it.size = map[bool]int{true: 2, false: 4}[it.digits <= 4]
			if it.digits > 9 {
				it.size = 8
			}
		case it.kind == '9' && it.usage == packedUsage:
			it.size = it.digits/2 + 1
		case it.kind == '9':
			it.size = it.digits
			if it.separate != 0 {
				it.size++
			}
		case it.usage != display:
			refuse(it.at, "Only a numeric item can have the USAGE of %s.", it.name)
		}
	}
	if it.value != nil && !it.holds(it.value.literal) {
		refuse(it.at, "The VALUE of %s does not fit into it without a loss (an edited item takes a number, a group a text).", it.name)
	}
	total := it.size * max(it.occurs, 1)
	if total > MaxStorage {
		refuse(it.at, "%s takes more than %d bytes.", it.name, MaxStorage)
	}
	return total
}

// holds reports whether the item can start with the literal v as it is written.
func (it *item) holds(v value) bool {
	switch {
	case it.kind != '9' && it.kind != 'E':
		return v.fill != nil || v.number == nil && len(v.data) <= it.size
	case v.number == nil:
		return false
	}
	n, _ := fit(v.number, it.digits, it.scale, false)
	return scaled(n, it.scale).Cmp(v.number) == 0 && (v.number.Sign() >= 0 || it.signed)
}

// initial writes the starting contents of the item: VALUE, or blanks and zeros.
func (it *item) initial(m *meter, data []byte) {
	for i := range max(it.occurs, 1) {
		m.spend(1)
		one := data[i*it.size:][:it.size]
		if it.value != nil {
			store(it, one, it.value.literal, false)
			continue
		}
		if len(it.children) == 0 {
			if it.kind == '9' {
				it.put(one, new(big.Int))
			} else {
				copy(one, bytes.Repeat([]byte{' '}, len(one)))
			}
			continue
		}
		for _, child := range it.children {
			if child.redefines == nil {
				child.initial(m, one[child.offset-it.offset:])
			}
		}
	}
}

// load reads a numeric item.
func (it *item) load(data []byte) *big.Rat {
	var value *big.Rat
	switch it.usage {
	case binaryUsage:
		return binaryValue(data, it.scale, it.signed)
	case packedUsage:
		value = packed(data, it.scale)
	default:
		sign := byte('+')
		switch it.separate {
		case 'L':
			sign, data = data[0], data[1:]
		case 'T':
			sign, data = data[len(data)-1], data[:len(data)-1]
		}
		if value = zoned(data, it.scale); value != nil && sign == '-' {
			value.Neg(value)
		} else if sign != '+' && sign != '-' {
			value = nil
		}
	}
	if value == nil {
		raise("S0C7", "%s does not hold a number.", it.name)
	}
	return value
}

// put writes the digits n, which fit the picture.
func (it *item) put(data []byte, n *big.Int) {
	if !it.signed && n.Sign() < 0 {
		n = new(big.Int).Abs(n)
	}
	switch it.usage {
	case binaryUsage:
		putBinary(data, n)
	case packedUsage:
		putPacked(data, n, it.signed)
	default:
		sign := byte('+')
		if n.Sign() < 0 {
			sign = '-'
		}
		switch it.separate {
		case 'L':
			data[0] = sign
			putZoned(data[1:], n, false)
		case 'T':
			data[len(data)-1] = sign
			putZoned(data[:len(data)-1], n, false)
		default:
			putZoned(data, n, it.signed)
		}
	}
}

// value is what an operand holds: a number, or bytes. fill repeats to the
// length of the other side, as figurative constants do.
type value struct {
	number  *big.Rat
	data    []byte
	fill    []byte
	digits  int    // of a number: as many as its picture or its literal has
	scale   int    // how many of them are decimals
	written string // a numeric literal as the program has it
	group   bool   // of a group item, whose bytes move without a conversion
}

// text is the value as characters, for length bytes when it is figurative.
func (v value) text(length int) []byte {
	switch {
	case v.fill != nil:
		return bytes.Repeat(v.fill, length/len(v.fill)+1)[:length]
	case v.number != nil:
		digits := new(big.Int).Abs(v.number.Num()).String()
		return []byte(strings.Repeat("0", max(0, v.digits-len(digits))) + digits)
	}
	return v.data
}

// store moves a value to an item by the rules of MOVE. It reports whether a
// number lost digits on the left.
func store(it *item, data []byte, v value, rounded bool) bool {
	if v.group || it.kind != '9' && it.kind != 'E' {
		text := v.text(len(data))
		for i := copy(data, text); i < len(data); i++ {
			data[i] = ' '
		}
		return false
	}
	number := v.number
	if number == nil {
		text := v.text(it.digits)
		if len(text) <= 40 {
			number = zoned(text, 0)
		}
		if number == nil {
			raise("S0C7", "Text that is not a number was moved to %s.", it.name)
		}
	}
	n, lost := fit(number, it.digits, it.scale, rounded)
	if it.kind == 'E' {
		copy(data, edited(it.edit, n, it.digits))
	} else {
		it.put(data, n)
	}
	return lost
}
