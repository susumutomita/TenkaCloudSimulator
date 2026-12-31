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
	conditions map[string]outcome
}

// outcome is the result of a condition. It is unknown until its end is reached.
type outcome struct{ holds, known bool }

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
	return Values{template: t, parameters: parameters, given: given, kept: kept, conditions: map[string]outcome{}}
}

// In adds the account of the stack.
func (v Values) In(account string) Values {
	v.parameters["AWS::AccountId"] = account
	clear(v.conditions) // They can depend on it.
	return v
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
	holds, known := v.condition(name)
	if !known {
		return nil, false
	}
	if holds {
		return arguments[1], true
	}
	return arguments[2], true
}

// condition evaluates a named condition of the template, once. CloudFormation
// refuses a circular condition. It stays unknown here.
func (v Values) condition(name string) (holds, known bool) {
	definition, ok := fields(v.template.document["Conditions"])[name]
	if !ok {
		return false, false
	}
	result, begun := v.conditions[name]
	if !begun {
		v.conditions[name] = result
		result.holds, result.known = v.decide(definition)
		v.conditions[name] = result
	}
	return result.holds, result.known
}

func (v Values) decide(value any) (holds, known bool) {
	call := fields(value)
	if len(call) != 1 {
		return false, false
	}
	if name, ok := call["Condition"].(string); ok {
		return v.condition(name)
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
			holds, known = v.decide(arguments[0])
			return !holds, known
		case "Fn::And", "Fn::Or":
			// One part can decide even if another part is unknown.
			decisive := function == "Fn::Or"
			known = len(arguments) != 0
			for _, argument := range arguments {
				part, ok := v.decide(argument)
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

// FoldStrings reduces the emulator's evaluation work. Only visit property
// values. In particular, never copy request parameters into the stored
// template: UsePreviousTemplate can give them different values later.
func (t *Template) FoldStrings() bool {
	if _, transform := t.document["Transform"]; transform || t.region == "" {
		return false
	}
	changed := false
	var visit func(any) any
	visit = func(value any) any {
		switch v := value.(type) {
		case []any:
			for i, item := range v {
				v[i] = visit(item)
			}
		case map[string]any:
			for key := range v {
				if key == "Ref" || strings.HasPrefix(key, "Fn::") {
					if text, ok := t.fixedString(v); ok && !strings.Contains(text, "{{resolve:") {
						changed = true
						return text
					}
					return value
				}
			}
			for key, item := range v {
				v[key] = visit(item)
			}
		}
		return value
	}
	for _, resource := range t.resources {
		properties := fields(fields(resource)["Properties"])
		for key, item := range properties {
			properties[key] = visit(item)
		}
	}
	return changed
}

// Keep an entire expression intact if any part depends on a resource,
// a parameter, a dynamic reference or an unsupported form.
func (t *Template) fixedString(call map[string]any) (string, bool) {
	if len(call) != 1 {
		return "", false
	}
	if pattern, ok := call["Fn::Sub"].(string); ok {
		if strings.Contains(pattern, "{{resolve:") || strings.Contains(strings.ReplaceAll(pattern, "${AWS::Region}", ""), "${") {
			return "", false
		}
		return t.constant(call)
	}
	args, _ := call["Fn::Join"].([]any)
	if len(args) != 2 {
		return "", false
	}
	sep, ok := args[0].(string)
	parts, _ := args[1].([]any)
	if !ok || len(parts) == 0 || strings.Contains(sep, "{{resolve:") {
		return "", false
	}
	texts := make([]string, len(parts))
	for i, part := range parts {
		text, ok := part.(string)
		if !ok {
			text, ok = t.fixedString(fields(part))
		}
		if !ok || strings.Contains(text, "{{resolve:") {
			return "", false
		}
		texts[i] = text
	}
	return joined(texts, sep)
}
