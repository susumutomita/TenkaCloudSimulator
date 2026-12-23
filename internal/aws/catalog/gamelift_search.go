package catalog

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The filter and sort expressions of SearchGameSessions, as its API reference
// describes them: comparisons bind first, then parentheses, NOT, AND and OR.

// glAttributes maps the searchable game session attributes to the members of
// a glSessions document. gameSessionProperties.KEY is resolved on its own.
var glAttributes = map[string]string{"gameSessionId": "GameSessionId", "gameSessionName": "Name", "maximumSessions": "MaximumPlayerSessionCount",
	"creationTimeMillis": "creationTimeMillis", "playerSessionCount": "CurrentPlayerSessionCount", "hasAvailablePlayerSessions": "hasAvailablePlayerSessions"}

const glPropertyOperand = "gameSessionProperties."

// glLexeme is one token: a parenthesis, a comparator, a quoted string or a word.
var glLexeme = regexp.MustCompile(`(?s)^\s*([()]|<=|>=|<>|[=<>]|'(?:[^'\\]|\\.)*'|[^\s'()<>=]+)`)

// glEscape is an escaped special character inside a quoted string.
var glEscape = regexp.MustCompile(`(?s)\\(.)`)

type glExpression struct{ tokens []string }

func glExpressionError(message string) error {
	return Failure("InvalidRequestException", message)
}

func glTokens(expression string) (*glExpression, error) {
	e := &glExpression{}
	for rest := expression; strings.TrimSpace(rest) != ""; {
		found := glLexeme.FindStringSubmatch(rest)
		if found == nil {
			return nil, glExpressionError("The expression has an unclosed string; string values are enclosed in single quotes.")
		}
		e.tokens, rest = append(e.tokens, found[1]), rest[len(found[0]):]
	}
	return e, nil
}

// next takes the next token, or "" at the end.
func (e *glExpression) next() string {
	if len(e.tokens) == 0 {
		return ""
	}
	token := e.tokens[0]
	e.tokens = e.tokens[1:]
	return token
}

func (e *glExpression) take(token string) bool {
	if len(e.tokens) == 0 || e.tokens[0] != token {
		return false
	}
	e.next()
	return true
}

type glCondition func(session map[string]any) bool

// glFilter compiles a FilterExpression; without one every session matches.
func glFilter(value any) (glCondition, error) {
	text, ok := value.(string)
	if !ok {
		return func(map[string]any) bool { return true }, nil
	}
	e, err := glTokens(text)
	if err != nil {
		return nil, err
	}
	condition, err := e.or()
	if err == nil && len(e.tokens) > 0 {
		err = glExpressionError("FilterExpression has an unexpected " + e.tokens[0] + ".")
	}
	return condition, err
}

func (e *glExpression) or() (glCondition, error) {
	left, err := e.and()
	for err == nil && e.take("OR") {
		var right glCondition
		first := left
		right, err = e.and()
		left = func(s map[string]any) bool { return first(s) || right(s) }
	}
	return left, err
}

func (e *glExpression) and() (glCondition, error) {
	left, err := e.not()
	for err == nil && e.take("AND") {
		var right glCondition
		first := left
		right, err = e.not()
		left = func(s map[string]any) bool { return first(s) && right(s) }
	}
	return left, err
}

func (e *glExpression) not() (glCondition, error) {
	if e.take("NOT") {
		inner, err := e.not()
		return func(s map[string]any) bool { return !inner(s) }, err
	}
	if e.take("(") {
		inner, err := e.or()
		if err == nil && !e.take(")") {
			err = glExpressionError("FilterExpression has an unclosed parenthesis.")
		}
		return inner, err
	}
	return e.comparison()
}

// comparison is OPERAND COMPARATOR VALUE. A session without the attribute, such
// as a game property it does not have, differs from every value.
func (e *glExpression) comparison() (glCondition, error) {
	operand := e.next()
	read, err := glAttribute(operand)
	if err != nil {
		return nil, err
	}
	comparator, text := e.next(), e.next()
	holds := map[string]func(int) bool{"=": func(c int) bool { return c == 0 }, "<>": func(c int) bool { return c != 0 },
		"<": func(c int) bool { return c < 0 }, ">": func(c int) bool { return c > 0 },
		"<=": func(c int) bool { return c <= 0 }, ">=": func(c int) bool { return c >= 0 }}[comparator]
	if holds == nil {
		return nil, glExpressionError("The operand " + operand + " needs one of the comparators =, <>, <, >, <= and >=.")
	}
	var value any
	switch operand {
	case "maximumSessions", "creationTimeMillis", "playerSessionCount":
		number, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, glExpressionError(operand + " is compared with a whole number.")
		}
		value = float64(number)
	default:
		if comparator != "=" && comparator != "<>" {
			return nil, glExpressionError(operand + " can only be compared with = and <>.")
		}
		if operand == "hasAvailablePlayerSessions" {
			if text != "true" && text != "false" {
				return nil, glExpressionError(operand + " is compared with true or false.")
			}
			value = text == "true"
			break
		}
		if !strings.HasPrefix(text, "'") {
			return nil, glExpressionError(operand + " is compared with a string enclosed in single quotes.")
		}
		value = glEscape.ReplaceAllString(text[1:len(text)-1], "$1")
	}
	return func(s map[string]any) bool {
		actual := read(s)
		if actual == nil {
			return comparator == "<>"
		}
		return holds(glCompare(actual, value))
	}, nil
}

// glAttribute returns a reader of one attribute: a string, a float64 or a
// bool, or nil when the session does not have it.
func glAttribute(operand string) (func(session map[string]any) any, error) {
	if key, ok := strings.CutPrefix(operand, glPropertyOperand); ok && key != "" {
		if strings.Contains(key, ".") {
			return nil, glExpressionError("Game property keys that contain a period cannot be searched.")
		}
		return func(s map[string]any) any {
			properties, _ := s["GameProperties"].([]any)
			for _, p := range properties {
				if property := p.(map[string]any); property["Key"] == key {
					return property["Value"]
				}
			}
			return nil
		}, nil
	}
	member, ok := glAttributes[operand]
	if !ok {
		return nil, glExpressionError("The operand " + strconv.Quote(operand) + " is not a searchable game session attribute.")
	}
	return func(s map[string]any) any {
		if number, ok := Number(s[member]); ok {
			return number
		}
		return s[member]
	}, nil
}

// glCompare orders two values of one attribute.
func glCompare(a, b any) int {
	switch a := a.(type) {
	case float64:
		return cmp.Compare(a, b.(float64))
	case string:
		return cmp.Compare(a, b.(string))
	}
	if a == b {
		return 0
	}
	if a == false {
		return -1
	}
	return 1
}

// glOrder compiles a SortExpression, OPERAND ASC or OPERAND DESC. Sessions
// without the attribute come last in both orders. It is nil without one.
func glOrder(value any) (func(a, b row) int, error) {
	text, ok := value.(string)
	if !ok {
		return nil, nil
	}
	e, err := glTokens(text)
	if err != nil {
		return nil, err
	}
	if len(e.tokens) != 2 || !slices.Contains([]string{"ASC", "DESC"}, e.tokens[1]) {
		return nil, glExpressionError("SortExpression must be a game session attribute followed by ASC or DESC.")
	}
	read, err := glAttribute(e.tokens[0])
	if err != nil {
		return nil, err
	}
	return func(a, b row) int {
		left, right := read(a.Document), read(b.Document)
		switch {
		case left == nil && right == nil:
			return 0
		case left == nil:
			return 1
		case right == nil:
			return -1
		case e.tokens[1] == "DESC":
			return glCompare(right, left)
		}
		return glCompare(left, right)
	}, nil
}
