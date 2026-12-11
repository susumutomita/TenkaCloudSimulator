package catalog

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"math/cmplx"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// The local Braket backend: a state-vector simulator for a bounded subset
// of OpenQASM 3. Qubit 0 is the most significant bit of a basis index, as in
// Braket results, where the first measured qubit is the first bit. Gate
// matrices follow the Amazon Braket default simulator's gate definitions.

const (
	braketMaxQubits     = 12    // simulator limit; SV1 documents 34
	braketMaxOperations = 10000 // simulator limit on gate applications per program
	braketMaxShots      = 50000 // documented: SV1, DM1 and Rigetti allow at most 50,000 shots per task
)

// braketGateArity is the supported gate set: number of qubits and of angle
// parameters per gate name.
var braketGateArity = map[string][2]int{
	"i": {1, 0}, "h": {1, 0}, "x": {1, 0}, "y": {1, 0}, "z": {1, 0},
	"s": {1, 0}, "si": {1, 0}, "t": {1, 0}, "ti": {1, 0}, "v": {1, 0}, "vi": {1, 0},
	"rx": {1, 1}, "ry": {1, 1}, "rz": {1, 1}, "phaseshift": {1, 1},
	"cnot": {2, 0}, "cy": {2, 0}, "cz": {2, 0}, "swap": {2, 0},
}

// braketGateNames lists the supported gates in a stable order.
func braketGateNames() []string {
	names := make([]string, 0, len(braketGateArity))
	for name := range braketGateArity {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type braketOp struct {
	gate   string
	qubits []int
	angle  float64
}

type braketCircuit struct {
	qubits   int
	ops      []braketOp
	measured []int // qubits in measurement order; every qubit when the program measures none
}

type braketRegister struct {
	start, size int
	bits        bool
}

// braketParse reads the supported OpenQASM 3 subset. Anything outside it is
// an error that names the construct; nothing is silently ignored.
func braketParse(source string) (*braketCircuit, error) {
	var b strings.Builder
	for _, line := range strings.Split(source, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	text := b.String()
	if strings.Contains(text, "/*") {
		return nil, fmt.Errorf("block comments are not supported")
	}
	statements := strings.Split(text, ";")
	if tail := strings.TrimSpace(statements[len(statements)-1]); tail != "" {
		return nil, fmt.Errorf("the statement %q does not end with a semicolon", braketQuote(tail))
	}
	statements = statements[:len(statements)-1]
	c := &braketCircuit{}
	registers := map[string]braketRegister{}
	bits := 0
	header := false
	measuring := false
	seen := map[int]bool{}
	for _, raw := range statements {
		statement := strings.Join(strings.Fields(raw), " ")
		if statement == "" {
			continue
		}
		if !header {
			if statement != "OPENQASM 3" && statement != "OPENQASM 3.0" {
				return nil, fmt.Errorf("the program must start with OPENQASM 3")
			}
			header = true
			continue
		}
		switch {
		case strings.HasPrefix(statement, "qubit") || strings.HasPrefix(statement, "bit"):
			declared, name, size, err := braketDeclaration(statement)
			if err != nil {
				return nil, err
			}
			if _, taken := registers[name]; taken || braketGateArity[name] != [2]int{} || name == "measure" {
				return nil, fmt.Errorf("the register name %q is already used", braketQuote(name))
			}
			if declared == "qubit" {
				if measuring || len(c.ops) > 0 {
					return nil, fmt.Errorf("qubits must be declared before the first gate or measurement")
				}
				if c.qubits+size > braketMaxQubits {
					return nil, fmt.Errorf("the program declares more than %d qubits, the local simulator's limit", braketMaxQubits)
				}
				registers[name] = braketRegister{start: c.qubits, size: size}
				c.qubits += size
			} else {
				registers[name] = braketRegister{start: bits, size: size, bits: true}
				bits += size
			}
		case braketIsMeasure(statement):
			measuring = true
			qubits, err := braketMeasure(statement, registers)
			if err != nil {
				return nil, err
			}
			for _, q := range qubits {
				if seen[q] {
					return nil, fmt.Errorf("qubit %d is measured twice", q)
				}
				seen[q] = true
				c.measured = append(c.measured, q)
			}
		default:
			if measuring {
				return nil, fmt.Errorf("gates after a measurement are not supported")
			}
			op, err := braketGate(statement, registers)
			if err != nil {
				return nil, err
			}
			if len(c.ops) == braketMaxOperations {
				return nil, fmt.Errorf("the program applies more than %d gates, the local simulator's limit", braketMaxOperations)
			}
			c.ops = append(c.ops, op)
		}
	}
	if !header {
		return nil, fmt.Errorf("the program must start with OPENQASM 3")
	}
	if c.qubits == 0 {
		return nil, fmt.Errorf("the program declares no qubit")
	}
	if len(c.measured) == 0 {
		for q := 0; q < c.qubits; q++ {
			c.measured = append(c.measured, q)
		}
	}
	return c, nil
}

// braketIsMeasure reports "measure ..." or "<bits> = measure ...".
func braketIsMeasure(statement string) bool {
	_, source, assigned := strings.Cut(statement, "=")
	if !assigned {
		source = statement
	}
	return strings.HasPrefix(strings.TrimSpace(source), "measure ")
}

// braketQuote shortens program text quoted in an error.
func braketQuote(text string) string {
	if len(text) > 60 {
		return text[:60] + "..."
	}
	return text
}

func braketIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || r == '_' || i > 0 && unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

// braketDeclaration reads "qubit[n] name", "qubit name", "bit[n] name" or "bit name".
func braketDeclaration(statement string) (string, string, int, error) {
	kind, rest, _ := strings.Cut(statement, " ")
	size := 1
	if open := strings.Index(kind, "["); open >= 0 && strings.HasSuffix(kind, "]") {
		n, err := strconv.Atoi(kind[open+1 : len(kind)-1])
		if err != nil || n < 1 || n > braketMaxQubits*8 {
			return "", "", 0, fmt.Errorf("the declaration %q has an invalid size", braketQuote(statement))
		}
		kind, size = kind[:open], n
	}
	if kind != "qubit" && kind != "bit" || !braketIdentifier(rest) {
		return "", "", 0, fmt.Errorf("the statement %q is not supported by the local simulator", braketQuote(statement))
	}
	return kind, rest, size, nil
}

// braketOperand resolves "reg[i]" or a one-qubit "reg" to a global index.
func braketOperand(text string, registers map[string]braketRegister, bits bool) (int, error) {
	text = strings.TrimSpace(text)
	name, index := text, 0
	if open := strings.Index(text, "["); open >= 0 && strings.HasSuffix(text, "]") {
		n, err := strconv.Atoi(strings.TrimSpace(text[open+1 : len(text)-1]))
		if err != nil {
			return 0, fmt.Errorf("the operand %q has an invalid index", braketQuote(text))
		}
		name, index = strings.TrimSpace(text[:open]), n
	} else if r, ok := registers[text]; ok && r.size != 1 {
		return 0, fmt.Errorf("the operand %q names a whole register; index one qubit", braketQuote(text))
	}
	r, ok := registers[name]
	if !ok || r.bits != bits {
		return 0, fmt.Errorf("the operand %q is not a declared %s", braketQuote(text), map[bool]string{false: "qubit", true: "bit"}[bits])
	}
	if index < 0 || index >= r.size {
		return 0, fmt.Errorf("the operand %q is out of range", braketQuote(text))
	}
	return r.start + index, nil
}

// braketMeasure reads "measure q[i]", "measure q", "b[i] = measure q[i]" and
// "b = measure q" (registers of the same size).
func braketMeasure(statement string, registers map[string]braketRegister) ([]int, error) {
	target, source, assigned := strings.Cut(statement, "=")
	if !assigned {
		source, target = statement, ""
	}
	operand, ok := strings.CutPrefix(strings.TrimSpace(source), "measure ")
	if !ok {
		return nil, fmt.Errorf("the statement %q is not supported by the local simulator", braketQuote(statement))
	}
	operand = strings.TrimSpace(operand)
	target = strings.TrimSpace(target)
	if r, whole := registers[operand]; whole && !r.bits && !strings.Contains(target, "[") {
		if target != "" {
			b, ok := registers[target]
			if !ok || !b.bits || b.size != r.size {
				return nil, fmt.Errorf("the measurement %q needs a bit register of the same size", braketQuote(statement))
			}
		}
		qubits := make([]int, r.size)
		for i := range qubits {
			qubits[i] = r.start + i
		}
		return qubits, nil
	}
	q, err := braketOperand(operand, registers, false)
	if err != nil {
		return nil, err
	}
	if target != "" {
		if _, err := braketOperand(target, registers, true); err != nil {
			return nil, err
		}
	}
	return []int{q}, nil
}

// braketGate reads "name q[i]", "name(angle) q[i]" or "name q[i], q[j]".
func braketGate(statement string, registers map[string]braketRegister) (braketOp, error) {
	head, operands := statement, ""
	if open := strings.Index(statement, "("); open >= 0 {
		close := strings.LastIndex(statement, ")")
		if close < open {
			return braketOp{}, fmt.Errorf("the statement %q is not supported by the local simulator", braketQuote(statement))
		}
		head, operands = statement[:close+1], strings.TrimSpace(statement[close+1:])
	} else {
		head, operands, _ = strings.Cut(statement, " ")
	}
	name, args := strings.TrimSpace(head), ""
	if open := strings.Index(head, "("); open >= 0 {
		name, args = strings.TrimSpace(head[:open]), head[open+1:len(head)-1]
	}
	arity, ok := braketGateArity[name]
	if !ok {
		return braketOp{}, fmt.Errorf("the statement %q uses a gate or construct the local simulator does not support (gates: %s)", braketQuote(statement), strings.Join(braketGateNames(), ", "))
	}
	op := braketOp{gate: name}
	if strings.Contains(head, "(") != (arity[1] == 1) {
		return braketOp{}, fmt.Errorf("the gate %s takes %d angle parameter(s)", name, arity[1])
	}
	if arity[1] == 1 {
		angle, err := braketAngle(args)
		if err != nil {
			return braketOp{}, fmt.Errorf("the angle of %q: %v", braketQuote(statement), err)
		}
		op.angle = angle
	}
	parts := strings.Split(operands, ",")
	if strings.TrimSpace(operands) == "" || len(parts) != arity[0] {
		return braketOp{}, fmt.Errorf("the gate %s acts on %d qubit(s)", name, arity[0])
	}
	for _, part := range parts {
		q, err := braketOperand(part, registers, false)
		if err != nil {
			return braketOp{}, err
		}
		for _, other := range op.qubits {
			if other == q {
				return braketOp{}, fmt.Errorf("the gate %s names qubit %d twice", name, q)
			}
		}
		op.qubits = append(op.qubits, q)
	}
	return op, nil
}

// braketAngle evaluates a constant expression of numbers, pi (or π), unary
// minus, + - * / and parentheses.
func braketAngle(text string) (float64, error) {
	p := &braketExpr{text: strings.ReplaceAll(text, "π", "pi")}
	value, err := p.sum()
	if err == nil {
		p.space()
		if p.at != len(p.text) {
			err = fmt.Errorf("unexpected %q", braketQuote(p.text[p.at:]))
		}
	}
	if err == nil && (math.IsNaN(value) || math.IsInf(value, 0)) {
		err = fmt.Errorf("the value is not finite")
	}
	return value, err
}

type braketExpr struct {
	text  string
	at    int
	depth int
}

func (p *braketExpr) space() {
	for p.at < len(p.text) && p.text[p.at] == ' ' {
		p.at++
	}
}

func (p *braketExpr) sum() (float64, error) {
	left, err := p.product()
	for err == nil {
		p.space()
		if p.at >= len(p.text) || p.text[p.at] != '+' && p.text[p.at] != '-' {
			break
		}
		operator := p.text[p.at]
		p.at++
		var right float64
		if right, err = p.product(); operator == '+' {
			left += right
		} else {
			left -= right
		}
	}
	return left, err
}

func (p *braketExpr) product() (float64, error) {
	left, err := p.unary()
	for err == nil {
		p.space()
		if p.at >= len(p.text) || p.text[p.at] != '*' && p.text[p.at] != '/' {
			break
		}
		operator := p.text[p.at]
		p.at++
		var right float64
		if right, err = p.unary(); operator == '*' {
			left *= right
		} else if right == 0 {
			err = fmt.Errorf("division by zero")
		} else {
			left /= right
		}
	}
	return left, err
}

func (p *braketExpr) unary() (float64, error) {
	p.space()
	if p.at < len(p.text) && (p.text[p.at] == '-' || p.text[p.at] == '+') {
		negative := p.text[p.at] == '-'
		p.at++
		if p.depth++; p.depth > 64 {
			return 0, fmt.Errorf("the expression is nested too deeply")
		}
		value, err := p.unary()
		p.depth--
		if negative {
			value = -value
		}
		return value, err
	}
	if p.at < len(p.text) && p.text[p.at] == '(' {
		p.at++
		if p.depth++; p.depth > 64 {
			return 0, fmt.Errorf("the expression is nested too deeply")
		}
		value, err := p.sum()
		p.depth--
		p.space()
		if err == nil && (p.at >= len(p.text) || p.text[p.at] != ')') {
			err = fmt.Errorf("a parenthesis is not closed")
		}
		p.at++
		return value, err
	}
	if strings.HasPrefix(p.text[p.at:], "pi") {
		p.at += 2
		return math.Pi, nil
	}
	start := p.at
	for p.at < len(p.text) && (p.text[p.at] >= '0' && p.text[p.at] <= '9' || p.text[p.at] == '.' ||
		p.text[p.at] == 'e' || p.text[p.at] == 'E' || (p.text[p.at] == '-' || p.text[p.at] == '+') && p.at > start && (p.text[p.at-1] == 'e' || p.text[p.at-1] == 'E')) {
		p.at++
	}
	value, err := strconv.ParseFloat(p.text[start:p.at], 64)
	if start == p.at || err != nil {
		return 0, fmt.Errorf("expected a number or pi")
	}
	return value, nil
}

// braketMatrix returns the 2x2 or 4x4 unitary of an operation.
func braketMatrix(op braketOp) []complex128 {
	r := 1 / math.Sqrt2
	half := op.angle / 2
	switch op.gate {
	case "i":
		return []complex128{1, 0, 0, 1}
	case "h":
		return []complex128{complex(r, 0), complex(r, 0), complex(r, 0), complex(-r, 0)}
	case "x":
		return []complex128{0, 1, 1, 0}
	case "y":
		return []complex128{0, -1i, 1i, 0}
	case "z":
		return []complex128{1, 0, 0, -1}
	case "s":
		return []complex128{1, 0, 0, 1i}
	case "si":
		return []complex128{1, 0, 0, -1i}
	case "t":
		return []complex128{1, 0, 0, cmplx.Exp(complex(0, math.Pi/4))}
	case "ti":
		return []complex128{1, 0, 0, cmplx.Exp(complex(0, -math.Pi/4))}
	case "v":
		return []complex128{0.5 + 0.5i, 0.5 - 0.5i, 0.5 - 0.5i, 0.5 + 0.5i}
	case "vi":
		return []complex128{0.5 - 0.5i, 0.5 + 0.5i, 0.5 + 0.5i, 0.5 - 0.5i}
	case "rx":
		return []complex128{complex(math.Cos(half), 0), complex(0, -math.Sin(half)), complex(0, -math.Sin(half)), complex(math.Cos(half), 0)}
	case "ry":
		return []complex128{complex(math.Cos(half), 0), complex(-math.Sin(half), 0), complex(math.Sin(half), 0), complex(math.Cos(half), 0)}
	case "rz":
		return []complex128{cmplx.Exp(complex(0, -half)), 0, 0, cmplx.Exp(complex(0, half))}
	case "phaseshift":
		return []complex128{1, 0, 0, cmplx.Exp(complex(0, op.angle))}
	case "cnot":
		return []complex128{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 1, 0, 0, 1, 0}
	case "cy":
		return []complex128{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, -1i, 0, 0, 1i, 0}
	case "cz":
		return []complex128{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, -1}
	case "swap":
		return []complex128{1, 0, 0, 0, 0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 0, 1}
	}
	panic("unknown Braket gate " + op.gate)
}

// probabilities applies every operation to |0...0> and returns the
// probability of each basis state.
func (c *braketCircuit) probabilities() []float64 {
	size := 1 << c.qubits
	state := make([]complex128, size)
	state[0] = 1
	for _, op := range c.ops {
		m := braketMatrix(op)
		if len(op.qubits) == 1 {
			bit := 1 << (c.qubits - 1 - op.qubits[0])
			for i := 0; i < size; i++ {
				if i&bit != 0 {
					continue
				}
				a, b := state[i], state[i|bit]
				state[i], state[i|bit] = m[0]*a+m[1]*b, m[2]*a+m[3]*b
			}
			continue
		}
		high := 1 << (c.qubits - 1 - op.qubits[0]) // the first qubit is the more significant one of the pair
		low := 1 << (c.qubits - 1 - op.qubits[1])
		for i := 0; i < size; i++ {
			if i&high != 0 || i&low != 0 {
				continue
			}
			index := [4]int{i, i | low, i | high, i | high | low}
			var in, out [4]complex128
			for k, at := range index {
				in[k] = state[at]
			}
			for row := 0; row < 4; row++ {
				for col := 0; col < 4; col++ {
					out[row] += m[row*4+col] * in[col]
				}
			}
			for k, at := range index {
				state[at] = out[k]
			}
		}
	}
	probabilities := make([]float64, size)
	for i, amplitude := range state {
		probabilities[i] = real(amplitude)*real(amplitude) + imag(amplitude)*imag(amplitude)
	}
	return probabilities
}

// sample draws shots basis states with a generator seeded from seed, so
// the same task always yields the same measurements, and returns the bits of
// the measured qubits for each shot.
func (c *braketCircuit) sample(shots int, seed string) [][]int {
	probabilities := c.probabilities()
	cumulative := make([]float64, len(probabilities))
	total := 0.0
	for i, p := range probabilities {
		total += p
		cumulative[i] = total
	}
	sum := sha256.Sum256([]byte(seed))
	random := rand.New(rand.NewPCG(binary.BigEndian.Uint64(sum[:8]), binary.BigEndian.Uint64(sum[8:16])))
	out := make([][]int, shots)
	for shot := range out {
		draw := random.Float64() * total
		state := sort.SearchFloat64s(cumulative, draw)
		for state < len(cumulative)-1 && cumulative[state] <= draw {
			state++
		}
		bits := make([]int, len(c.measured))
		for k, q := range c.measured {
			bits[k] = (state >> (c.qubits - 1 - q)) & 1
		}
		out[shot] = bits
	}
	return out
}
