package busrule

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

// maxText bounds the text that an expression can build, which is the
// documented limit of one property.
const maxText = 32 << 10

// ErrTooMuchWork says that the rules needed more work than the Budget of the
// request.
var ErrTooMuchWork = errors.New("the rules of the topic have too much work for one request")

// Budget is the work that the rules can still do for one request, about one
// for each part of an expression and each compared character.
type Budget int

func (b *Budget) spend(work int) error {
	if *b -= Budget(work); *b < 0 {
		return ErrTooMuchWork
	}
	return nil
}

// Rule is a compiled rule.
type Rule struct {
	Name        string
	filter      *node
	correlation []condition
	action      []statement
}

type condition struct {
	system, user, value string
}

// Compile reads the properties of a rule resource.
func Compile(name string, properties map[string]any) (*Rule, error) {
	r := &Rule{Name: name}
	section := func(key string) map[string]any { m, _ := properties[key].(map[string]any); return m }
	if properties["filterType"] == "CorrelationFilter" {
		filter := section("correlationFilter")
		for member, system := range map[string]string{"contentType": ContentType, "correlationId": CorrelationID, "label": Label, "messageId": MessageID,
			"replyTo": ReplyTo, "replyToSessionId": ReplyToSessionID, "sessionId": SessionID, "to": To} {
			if value, _ := filter[member].(string); value != "" {
				r.correlation = append(r.correlation, condition{system: system, value: value})
			}
		}
		custom, _ := filter["properties"].(map[string]any)
		for name, value := range custom {
			text, ok := value.(string)
			if !ok {
				return nil, errors.New("a correlation filter compares text")
			}
			r.correlation = append(r.correlation, condition{user: name, value: text})
		}
		if len(r.correlation) == 0 {
			return nil, errors.New("a correlation filter needs a condition")
		}
	} else {
		text, _ := section("sqlFilter")["sqlExpression"].(string)
		if text == "" {
			text = "1=1"
		}
		var err error
		if r.filter, err = parseFilter(text); err != nil {
			return nil, err
		}
	}
	if text, _ := section("action")["sqlExpression"].(string); text != "" {
		var err error
		if r.action, err = parseAction(text); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Changes reports whether the rule has an action. Such a rule makes a copy of
// the message of its own.
func (r *Rule) Changes() bool { return len(r.action) > 0 }

// Match reports whether the rule selects the message. An error says that the
// filter cannot be evaluated for this message.
func (r *Rule) Match(m Message, budget *Budget) (bool, error) {
	if r.filter == nil {
		for _, c := range r.correlation {
			var got any
			if c.system != "" {
				if text, ok := m.Text[c.system]; ok {
					got = text
				}
			} else {
				got = m.user(c.user)
			}
			if got != any(c.value) {
				return false, nil
			}
		}
		return true, nil
	}
	e := evaluation{m, budget}
	result, err := e.test(r.filter)
	return result == yes, err
}

// Apply returns the message that the rule puts into its subscription: a copy
// with the property RuleName, changed by the action.
func (r *Rule) Apply(m Message, budget *Budget) (Message, error) {
	m = m.Copy()
	m.User["rulename"] = Property{"RuleName", r.Name}
	for _, s := range r.action {
		key := strings.ToLower(s.property.name)
		if s.value == nil {
			delete(m.User, key)
			continue
		}
		value, err := evaluation{m, budget}.value(s.value)
		if err != nil {
			return m, err
		}
		if s.property.op == "sys" {
			text, ok := value.(string)
			if !ok {
				return m, fmt.Errorf("the system property %s holds text", textName(s.property.name))
			}
			m.Text[textName(s.property.name)] = text
			continue
		}
		before, exists := m.User[key]
		if text, ok := value.(string); ok && exists {
			// Text is converted to the type that the property has.
			if _, date := before.Value.(time.Time); date {
				at, err := time.Parse(time.RFC1123, text)
				if err != nil {
					return m, fmt.Errorf("the property %s holds a date", before.Name)
				}
				value = at.UTC()
			}
		}
		if value == nil {
			delete(m.User, key) // an unknown value is an absent property
			continue
		}
		if _, span := value.(time.Duration); span {
			return m, errors.New("a duration cannot be stored in a user property")
		}
		if !exists {
			before.Name = s.property.name
		}
		m.User[key] = Property{before.Name, value}
	}
	return m, nil
}

// A condition is true, false or unknown.
type truth int8

const (
	no      truth = -1
	unknown truth = 0
	yes     truth = 1
)

func truthOf(b bool) truth {
	if b {
		return yes
	}
	return no
}

type evaluation struct {
	message Message
	budget  *Budget
}

func (e evaluation) test(n *node) (truth, error) {
	switch n.op {
	case "NOT":
		result, err := e.test(n.args[0])
		return -result, err
	case "AND", "OR":
		stop := no
		if n.op == "OR" {
			stop = yes
		}
		left, err := e.test(n.args[0])
		if err != nil || left == stop {
			return left, err
		}
		right, err := e.test(n.args[1])
		if err != nil || right == stop {
			return right, err
		}
		if left == unknown {
			return unknown, nil
		}
		return right, nil
	case "EXISTS", "NULL":
		value, err := e.value(n.args[0])
		return truthOf((value != nil) == (n.op == "EXISTS" || n.negated)), err
	}
	values := make([]any, len(n.args))
	for i, arg := range n.args {
		value, err := e.value(arg)
		if err != nil {
			return unknown, err
		}
		values[i] = value
	}
	if values[0] == nil {
		return unknown, nil
	}
	result := unknown
	var err error
	switch n.op {
	case "IN":
		result = no
		for _, item := range values[1:] {
			var same truth
			if same, err = compare("=", values[0], item); err != nil || same == yes {
				result = same
				break
			}
			if same == unknown {
				result = unknown
			}
		}
	case "LIKE":
		result, err = e.like(values)
	default:
		return compare(n.op, values[0], values[1])
	}
	if n.negated {
		result = -result
	}
	return result, err
}

func (e evaluation) value(n *node) (any, error) {
	value, err := e.calculate(n)
	work := 1
	if text, ok := value.(string); ok {
		work += len(text) / 32
	}
	return value, errors.Join(err, e.budget.spend(work))
}

func (e evaluation) calculate(n *node) (any, error) {
	switch n.op {
	case "value":
		return n.value, nil
	case "sys":
		return e.message.system(n.name)
	case "user":
		return e.message.user(n.name), nil
	case "newid":
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
	}
	left, err := e.value(n.args[0])
	if err != nil || left == nil {
		return nil, err
	}
	switch n.op {
	case "property":
		name, ok := left.(string)
		if !ok {
			return nil, errors.New("the name of a property is text")
		}
		return e.message.user(name), nil
	case "neg", "pos":
		switch v := left.(type) {
		case int64:
			if n.op == "pos" {
				return v, nil
			}
			return arithmetic("-", int64(0), v)
		case float64:
			if n.op == "pos" {
				return v, nil
			}
			return -v, nil
		}
		return nil, errTypes
	}
	right, err := e.value(n.args[1])
	if err != nil || right == nil {
		return nil, err
	}
	return arithmetic(n.op, left, right)
}

var (
	errTypes    = errors.New("the types of the operands do not fit the operator")
	errOverflow = errors.New("the calculation has no result")
	errLongText = errors.New("the expression builds more than 32 KB of text")
)

// numbers converts two numbers to one type, as C# does.
func numbers(left, right any) (a, b float64, whole bool, ok bool) {
	convert := func(v any) (float64, bool, bool) {
		switch n := v.(type) {
		case int64:
			return float64(n), true, true
		case float64:
			return n, false, true
		}
		return 0, false, false
	}
	a, firstWhole, firstOK := convert(left)
	b, secondWhole, secondOK := convert(right)
	return a, b, firstWhole && secondWhole, firstOK && secondOK
}

func arithmetic(op string, left, right any) (any, error) {
	if a, ok := left.(string); ok {
		b, ok := right.(string)
		switch {
		case !ok || op != "+":
			return nil, errTypes
		case len(a)+len(b) > maxText:
			return nil, errLongText
		}
		return a + b, nil
	}
	x, y, whole, ok := numbers(left, right)
	if !ok {
		return nil, errTypes
	}
	if !whole {
		switch op {
		case "+":
			return x + y, nil
		case "-":
			return x - y, nil
		case "*":
			return x * y, nil
		case "/":
			return x / y, nil
		}
		return math.Mod(x, y), nil
	}
	a, b := left.(int64), right.(int64)
	switch op {
	case "+":
		if c := a + b; (c > a) == (b > 0) {
			return c, nil
		}
	case "-":
		if c := a - b; (c < a) == (b > 0) {
			return c, nil
		}
	case "*":
		if a == 0 || b == 0 {
			return int64(0), nil
		}
		if c := a * b; c/b == a && !(a == -1 && b == math.MinInt64) && !(b == -1 && a == math.MinInt64) {
			return c, nil
		}
	default:
		if b == 0 || b == -1 && a == math.MinInt64 {
			break
		}
		if op == "/" {
			return a / b, nil
		}
		return a % b, nil
	}
	return nil, errOverflow
}

// compare follows the C# operators: numbers compare with numbers, and other
// values only with values of their own type. Text and truth values have no
// order.
func compare(op string, left, right any) (truth, error) {
	if left == nil || right == nil {
		return unknown, nil
	}
	order := 0 // the sign of left - right
	ordered := true
	if x, y, whole, ok := numbers(left, right); ok {
		if whole {
			a, b := left.(int64), right.(int64)
			order = cmp(a < b, a > b)
		} else if x != x || y != y {
			return truthOf(op == "!="), nil // no order with NaN
		} else {
			order = cmp(x < y, x > y)
		}
	} else {
		switch a := left.(type) {
		case string:
			b, same := right.(string)
			if !same {
				return unknown, errTypes
			}
			order, ordered = cmp(a != b, false), false
		case bool:
			b, same := right.(bool)
			if !same {
				return unknown, errTypes
			}
			order, ordered = cmp(a != b, false), false
		case time.Time:
			b, same := right.(time.Time)
			if !same {
				return unknown, errTypes
			}
			order = a.Compare(b)
		case time.Duration:
			b, same := right.(time.Duration)
			if !same {
				return unknown, errTypes
			}
			order = cmp(a < b, a > b)
		default:
			return unknown, errTypes
		}
	}
	switch op {
	case "=":
		return truthOf(order == 0), nil
	case "!=":
		return truthOf(order != 0), nil
	}
	if !ordered {
		return unknown, errTypes
	}
	switch op {
	case ">":
		return truthOf(order > 0), nil
	case ">=":
		return truthOf(order >= 0), nil
	case "<":
		return truthOf(order < 0), nil
	}
	return truthOf(order <= 0), nil
}

func cmp(less, greater bool) int {
	switch {
	case less:
		return -1
	case greater:
		return 1
	}
	return 0
}

// like matches text with a pattern in which % is any text and _ one
// character. It goes back at most to the last %, so its cost is at most the
// product of the two lengths, which the budget bounds.
func (e evaluation) like(values []any) (truth, error) {
	var texts [3]string
	for i, value := range values {
		if value == nil {
			return unknown, nil
		}
		text, ok := value.(string)
		if !ok {
			return unknown, errTypes
		}
		texts[i] = text
	}
	if err := e.budget.spend(len(texts[0]) + len(texts[1])); err != nil {
		return unknown, err
	}
	escape := rune(-1)
	if len(values) == 3 {
		c, size := utf8.DecodeRuneInString(texts[2])
		if size == 0 || size != len(texts[2]) {
			return unknown, errors.New("ESCAPE needs one character")
		}
		escape = c
	}
	const anyText, anyOne = -2, -3
	var pattern []rune
	escaped := false
	for _, c := range texts[1] {
		switch {
		case !escaped && c == escape:
			escaped = true
			continue
		case escaped:
		case c == '%':
			c = anyText
		case c == '_':
			c = anyOne
		}
		escaped = false
		pattern = append(pattern, c)
	}
	if escaped {
		return unknown, errors.New("the pattern ends with its escape character")
	}
	text := []rune(texts[0])
	i, j, star, mark := 0, 0, -1, 0
	for i < len(text) {
		if err := e.budget.spend(1); err != nil {
			return unknown, err
		}
		switch {
		case j < len(pattern) && pattern[j] == anyText:
			star, mark = j, i
			j++
		case j < len(pattern) && (pattern[j] == anyOne || pattern[j] == text[i]):
			i++
			j++
		case star >= 0:
			mark++
			i, j = mark, star+1
		default:
			return no, nil
		}
	}
	for j < len(pattern) && pattern[j] == anyText {
		j++
	}
	return truthOf(j == len(pattern)), nil
}
