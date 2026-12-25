package mainframe

import (
	"encoding/binary"
	"math/big"
	"strings"
)

// powers of ten up to the digits of an intermediate result with its decimals.
var powers = func() (list [2*maxDigits + 1]*big.Int) {
	list[0] = big.NewInt(1)
	for i := range len(list) - 1 {
		list[i+1] = new(big.Int).Mul(list[i], big.NewInt(10))
	}
	return list
}()

// tenTo returns a number that nobody may change.
func tenTo(n int) *big.Int { return powers[n] }

func whole(n int64) *big.Rat { return new(big.Rat).SetInt64(n) }

func scaled(n *big.Int, scale int) *big.Rat { return new(big.Rat).SetFrac(n, tenTo(scale)) }

// constant reads a number of a program: a sign, up to 18 digits and a decimal
// point. big.Rat.SetString would also take exponents, whose value has no bound.
func constant(text string) (value, bool) {
	unsigned := strings.TrimLeft(text, "+-")
	before, after, _ := strings.Cut(unsigned, ".")
	digits := before + after
	if len(text)-len(unsigned) > 1 || digits == "" || len(digits) > 18 || strings.Trim(digits, "0123456789") != "" {
		return value{}, false
	}
	number := zoned([]byte(digits), len(after))
	if text[0] == '-' {
		number.Neg(number)
	}
	return value{number: number, digits: len(digits), scale: len(after), written: text}, true
}

// fit turns a value into the digits of an item with scale decimals. It reports
// whether the value has more than digits digits, which are then cut on the left.
func fit(value *big.Rat, digits, scale int, rounded bool) (*big.Int, bool) {
	n := new(big.Int).Mul(value.Num(), tenTo(scale))
	if rounded { // half away from zero
		half := new(big.Int).Set(value.Denom())
		if n.Sign() < 0 {
			half.Neg(half)
		}
		n.Lsh(n, 1).Add(n, half)
		n.Quo(n, new(big.Int).Lsh(value.Denom(), 1))
	} else {
		n.Quo(n, value.Denom())
	}
	limit := tenTo(digits)
	if new(big.Int).Abs(n).Cmp(limit) < 0 {
		return n, false
	}
	return n.Rem(n, limit), true
}

// zoned reads digits in ASCII. The sign of a negative number is bit 0x40 of its
// last digit, the ASCII convention of Rocket Software COBOL.
func zoned(data []byte, scale int) *big.Rat {
	n, negative := new(big.Int), false
	for i, b := range data {
		if i == len(data)-1 && b >= 'p' && b <= 'y' {
			b, negative = b-0x40, true
		}
		if b < '0' || b > '9' {
			return nil
		}
		n.Mul(n, big.NewInt(10)).Add(n, big.NewInt(int64(b-'0')))
	}
	if negative {
		n.Neg(n)
	}
	return scaled(n, scale)
}

func putZoned(data []byte, n *big.Int, signed bool) {
	digits := new(big.Int).Abs(n).String()
	copy(data, strings.Repeat("0", len(data)))
	copy(data[len(data)-len(digits):], digits)
	if signed && n.Sign() < 0 {
		data[len(data)-1] |= 0x40
	}
}

// packed reads COMP-3: two digits a byte and the sign in the last half byte.
func packed(data []byte, scale int) *big.Rat {
	n := new(big.Int)
	for i, b := range data {
		high, low := b>>4, b&15
		if high > 9 || i < len(data)-1 && low > 9 || i == len(data)-1 && low < 10 {
			return nil
		}
		n.Mul(n, big.NewInt(10)).Add(n, big.NewInt(int64(high)))
		if i < len(data)-1 {
			n.Mul(n, big.NewInt(10)).Add(n, big.NewInt(int64(low)))
		} else if low == 0xB || low == 0xD {
			n.Neg(n)
		}
	}
	return scaled(n, scale)
}

func putPacked(data []byte, n *big.Int, signed bool) {
	sign := byte(0xF)
	if signed {
		sign = 0xC
		if n.Sign() < 0 {
			sign = 0xD
		}
	}
	digits := new(big.Int).Abs(n).String()
	digits = strings.Repeat("0", 2*len(data)-1-len(digits)) + digits
	for i := range data {
		low := sign
		if 2*i+1 < len(digits) {
			low = digits[2*i+1] - '0'
		}
		data[i] = (digits[2*i]-'0')<<4 | low
	}
}

func binaryValue(data []byte, scale int, signed bool) *big.Rat {
	var wide [8]byte
	if signed && data[0]&0x80 != 0 {
		wide = [8]byte{255, 255, 255, 255, 255, 255, 255, 255}
	}
	copy(wide[8-len(data):], data)
	bits := binary.BigEndian.Uint64(wide[:])
	n := new(big.Int).SetUint64(bits)
	if signed {
		n.SetInt64(int64(bits))
	}
	return scaled(n, scale)
}

func putBinary(data []byte, n *big.Int) {
	bits := new(big.Int).Abs(n).Uint64()
	if n.Sign() < 0 {
		bits = -bits
	}
	var wide [8]byte
	binary.BigEndian.PutUint64(wide[:], bits)
	copy(data, wide[8-len(data):])
}

// edited lays out the digits of n by an edited picture.
func edited(edit string, n *big.Int, digits int) []byte {
	text := new(big.Int).Abs(n).String()
	text = strings.Repeat("0", max(0, digits-len(text))) + text
	negative := n.Sign() < 0
	symbol := func(c byte) byte {
		switch {
		case c == '+' && negative, c == '-' && negative:
			return '-'
		case c == '-':
			return ' '
		}
		return c
	}
	float := floating(edit)
	fill := byte(' ')
	if strings.Contains(edit, "*") {
		fill = '*'
	}
	var out []byte
	significant, placed, first := false, float == 0, true
	begin := func() {
		if !significant && !placed && len(out) > 0 {
			out[len(out)-1] = symbol(float)
		}
		significant, placed = true, true
	}
	digit := func(suppressed bool) {
		d := text[0]
		text = text[1:]
		if suppressed && !significant && d == '0' {
			out = append(out, fill)
			return
		}
		begin()
		out = append(out, d)
	}
	for i := 0; i < len(edit); i++ {
		switch c := edit[i]; {
		case c == '9':
			digit(false)
		case c == 'Z' || c == '*':
			digit(true)
		case c == float && first:
			first = false
			out = append(out, ' ')
		case c == float:
			digit(true)
		case c == '.' || c == 'V':
			begin()
			if c == '.' {
				out = append(out, '.')
			}
		case c == ',' || c == '0' || c == '/' || c == 'B':
			switch {
			case !significant && strings.ContainsAny(edit[:i], "Z*") || !significant && float != 0:
				out = append(out, fill)
			case c == 'B':
				out = append(out, ' ')
			default:
				out = append(out, c)
			}
		case c == 'C' || c == 'D': // CR or DB
			if negative {
				out = append(out, edit[i:i+2]...)
			} else {
				out = append(out, ' ', ' ')
			}
			i++
		default:
			out = append(out, symbol(c))
		}
	}
	if n.Sign() == 0 && !strings.Contains(edit, "9") {
		for i := range out {
			if fill == ' ' || out[i] != '.' {
				out[i] = fill
			}
		}
	}
	return out
}

// floating returns the symbol that an edited picture repeats before its digits.
func floating(edit string) byte {
	for _, c := range []byte("$+-") {
		if strings.Count(edit, string(c)) > 1 {
			return c
		}
	}
	return 0
}
