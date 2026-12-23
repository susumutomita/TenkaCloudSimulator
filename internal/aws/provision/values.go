package provision

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Values evaluates parts of a template before the stack exists. It knows the
// parameters of the request and their defaults. A value that depends on a
// resource, an import or an earlier version of the stack stays unknown.
type Values struct {
	template   *Template
	parameters map[string]string
	arns       map[string]string // of resources, by logical ID
	given      map[string]string // the texts of the parameters in the request
	kept       []string          // the parameters whose text is unknown
}

// Values returns the values for one request. given holds the parameters whose
// value the request states, and kept those that keep their previous value.
func (t *Template) Values(given map[string]string, kept []string) Values {
	parameters := map[string]string{}
	for name, declaration := range fields(t.document["Parameters"]) {
		// The text of these parameters is not the value that Ref returns.
		kind, _ := fields(declaration)["Type"].(string)
		if slices.Contains(kept, name) || kind == "CommaDelimitedList" || strings.HasPrefix(kind, "List<") || strings.HasPrefix(kind, "AWS::SSM::Parameter::Value<") {
			continue
		}
		if text, ok := given[name]; ok {
			parameters[name] = text
		} else if text, ok := scalar(fields(declaration)["Default"]); ok {
			parameters[name] = text
		}
	}
	return Values{template: t, parameters: parameters, given: given, kept: kept}
}

// scalar returns the text of a constant as CloudFormation compares it.
func scalar(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case bool, json.Number:
		return fmt.Sprint(v), true
	}
	return "", false
}

// text evaluates a value that is a string in the end.
func (v Values) text(value any) (string, bool) {
	if text, ok := scalar(value); ok {
		return text, true
	}
	if text, ok := v.template.constant(value); ok {
		return text, true
	}
	call := fields(value)
	if len(call) != 1 {
		return "", false
	}
	if name, ok := call["Ref"].(string); ok {
		text, ok := v.parameters[name]
		return text, ok
	}
	if branch, ok := v.branch(call); ok {
		return v.text(branch)
	}
	if source, ok := call["Fn::Sub"].(string); ok {
		return v.substitute(source)
	}
	arguments, _ := call["Fn::Join"].([]any)
	if len(arguments) != 2 {
		return "", false
	}
	separator, okSeparator := arguments[0].(string)
	parts, okParts := arguments[1].([]any)
	if !okSeparator || !okParts {
		return "", false
	}
	texts := make([]string, len(parts))
	for i, part := range parts {
		text, ok := v.text(part)
		if !ok {
			return "", false
		}
		texts[i] = text
	}
	return strings.Join(texts, separator), true
}

func (v Values) substitute(source string) (string, bool) {
	var result strings.Builder
	for {
		before, rest, found := strings.Cut(source, "${")
		result.WriteString(before)
		if !found {
			return result.String(), true
		}
		name, after, closed := strings.Cut(rest, "}")
		text, known := v.text(map[string]any{"Ref": name})
		if !closed || !known {
			return "", false
		}
		result.WriteString(text)
		source = after
	}
}

// branch returns the part of an Fn::If that applies.
func (v Values) branch(call map[string]any) (any, bool) {
	arguments, _ := call["Fn::If"].([]any)
	if len(arguments) != 3 {
		return nil, false
	}
	name, _ := arguments[0].(string)
	holds, known := v.condition(name, 0)
	if !known {
		return nil, false
	}
	if holds {
		return arguments[1], true
	}
	return arguments[2], true
}

// condition evaluates a named condition of the template.
func (v Values) condition(name string, depth int) (holds, known bool) {
	definition, ok := fields(v.template.document["Conditions"])[name]
	if !ok || depth > 16 { // CloudFormation refuses a circular condition.
		return false, false
	}
	return v.decide(definition, depth+1)
}

func (v Values) decide(value any, depth int) (holds, known bool) {
	call := fields(value)
	if len(call) != 1 || depth > 64 {
		return false, false
	}
	if name, ok := call["Condition"].(string); ok {
		return v.condition(name, depth)
	}
	for function, raw := range call {
		arguments, _ := raw.([]any)
		switch function {
		case "Fn::Equals":
			if len(arguments) != 2 {
				return false, false
			}
			left, okLeft := v.text(arguments[0])
			right, okRight := v.text(arguments[1])
			return left == right, okLeft && okRight
		case "Fn::Not":
			if len(arguments) != 1 {
				return false, false
			}
			holds, known = v.decide(arguments[0], depth+1)
			return !holds, known
		case "Fn::And", "Fn::Or":
			// One part can decide even if another part is unknown.
			decisive := function == "Fn::Or"
			known = len(arguments) != 0
			for _, argument := range arguments {
				part, ok := v.decide(argument, depth+1)
				if ok && part == decisive {
					return decisive, true
				}
				known = known && ok
			}
			return !decisive, known
		}
	}
	return false, false
}

// fixed returns a value with the results of its functions, as far as they are
// known. The other functions stay.
func (v Values) fixed(value any) any {
	left := func(value any) bool { return fields(value)["Ref"] == noValue }
	switch value := value.(type) {
	case []any:
		result := []any{}
		for _, item := range value {
			if item = v.fixed(item); !left(item) {
				result = append(result, item)
			}
		}
		return result
	case map[string]any:
		if branch, ok := v.branch(value); ok {
			return v.fixed(branch)
		}
		if id, attribute := attributeOf(value); attribute == "Arn" && v.arns[id] != "" {
			return v.arns[id]
		}
		if computed(value) {
			if text, ok := v.text(value); ok {
				return text
			}
			return value
		}
		result := make(map[string]any, len(value))
		for name, item := range value {
			if item = v.fixed(item); !left(item) {
				result[name] = item
			}
		}
		return result
	}
	return value
}
