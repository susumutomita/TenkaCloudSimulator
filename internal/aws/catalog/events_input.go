package catalog

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Target input: Input, InputPath and InputTransformer are applied for real
// when an event is delivered. Supported subset:
//   - InputPath and the paths of an InputPathsMap use "$" followed by dot
//     segments of letters, digits, "_", "-" and "/", each optionally followed
//     by array indexes such as [0]. Bracket notation for names and wildcards
//     are refused.
//   - An InputTemplate must be a JSON object or array whose placeholders <name>
//     name a map key or a reserved variable. A placeholder outside a string
//     becomes the JSON encoding of the value; inside a string it becomes the
//     string itself (other values as JSON text without double quotes), and
//     the result must be valid JSON or the delivery fails.
//   - Reserved variables: aws.events.rule-arn, aws.events.rule-name,
//     aws.events.event.ingestion-time, aws.events.event (the event without
//     detail) and aws.events.event.json (the whole event). The last two are
//     accepted outside strings only.
const (
	eventsMaxPathVariables = 100 // "You can define up to 100 variables."
)

var (
	eventsInputPath    = regexp.MustCompile(`^\$((\.[A-Za-z0-9_/-]+(\[[0-9]{1,6}\])*)*)$`)
	eventsPathSegment  = regexp.MustCompile(`^([A-Za-z0-9_/-]+)((?:\[[0-9]{1,6}\])*)$`)
	eventsIndex        = regexp.MustCompile(`\[([0-9]+)\]`)
	eventsPlaceholder  = regexp.MustCompile(`^<([A-Za-z0-9_.-]+)>`)
	eventsVariableName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

var eventsReserved = map[string]bool{
	"aws.events.rule-arn": true, "aws.events.rule-name": true, "aws.events.event.ingestion-time": true,
	"aws.events.event": true, "aws.events.event.json": true,
}

// eventsTemplateScan calls replace for every placeholder, which the expression
// recognizes at its start, and reports whether it stands inside a JSON string
// of the template.
func eventsTemplateScan(template string, placeholder *regexp.Regexp, replace func(name string, inString bool) (string, error)) (string, error) {
	var out strings.Builder
	inString := false
	for i := 0; i < len(template); i++ {
		c := template[i]
		switch {
		case inString && c == '\\' && i+1 < len(template):
			out.WriteByte(c)
			i++
			out.WriteByte(template[i])
		case c == '"':
			inString = !inString
			out.WriteByte(c)
		case c == '<':
			match := placeholder.FindStringSubmatch(template[i:])
			if match == nil {
				out.WriteByte(c)
				continue
			}
			text, err := replace(match[1], inString)
			if err != nil {
				return "", err
			}
			out.WriteString(text)
			i += len(match[0]) - 1
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), nil
}

// eventsTemplateText is what a placeholder becomes: the JSON encoding of the
// value; inside a string, the string itself or the JSON text without quotes.
func eventsTemplateText(value any, inString bool) string {
	if text, isString := value.(string); isString && inString {
		return text
	}
	encoded := string(eventJSON(value))
	if inString {
		encoded = strings.ReplaceAll(encoded, `"`, "")
	}
	return encoded
}

// eventsCheckInput validates the input members of a target at PutTargets.
func eventsCheckInput(target map[string]any) error {
	set := 0
	for _, member := range []string{"Input", "InputPath", "InputTransformer"} {
		if _, ok := target[member]; ok {
			set++
		}
	}
	if set > 1 {
		return invalid("Input, InputPath and InputTransformer are mutually exclusive.")
	}
	if text, ok := target["Input"].(string); ok && !json.Valid([]byte(text)) {
		return invalid("Input must be valid JSON text.")
	}
	if path, ok := target["InputPath"].(string); ok && !eventsInputPath.MatchString(path) {
		return invalid("InputPath must use JSON dot notation such as $.detail; bracket names and wildcards are not supported by the simulator.")
	}
	transformer, ok := target["InputTransformer"].(map[string]any)
	if !ok {
		return nil
	}
	paths, _ := transformer["InputPathsMap"].(map[string]any)
	if len(paths) > eventsMaxPathVariables {
		return invalid("InputPathsMap holds at most %d variables.", eventsMaxPathVariables)
	}
	for name, value := range paths {
		path, _ := value.(string)
		if !eventsVariableName.MatchString(name) || strings.HasPrefix(strings.ToLower(name), "aws.") {
			return invalid("InputPathsMap key %q is not a valid variable name.", name)
		}
		if !eventsInputPath.MatchString(path) {
			return invalid("InputPathsMap path %q must use JSON dot notation.", path)
		}
	}
	template, _ := transformer["InputTemplate"].(string)
	trimmed := strings.TrimSpace(template)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return invalid("InputTemplate must be a JSON object or array; plain text templates are not supported by the simulator.")
	}
	probe, err := eventsTemplateScan(template, eventsPlaceholder, func(name string, inString bool) (string, error) {
		_, mapped := paths[name]
		switch {
		case !mapped && !eventsReserved[name]:
			return "", invalid("InputTemplate refers to <%s>, which InputPathsMap does not define.", name)
		case inString && (name == "aws.events.event" || name == "aws.events.event.json"):
			return "", invalid("<%s> can only be used as a JSON value, not inside a string.", name)
		case inString:
			return "x", nil
		}
		return "null", nil
	})
	if err != nil {
		return err
	}
	if !json.Valid([]byte(probe)) {
		return invalid("InputTemplate is not a valid JSON template.")
	}
	return nil
}

// eventsResolve reads a validated path from the event.
func eventsResolve(event map[string]any, path string) (any, bool) {
	var current any = event
	if path == "$" {
		return current, true
	}
	for _, segment := range strings.Split(path[2:], ".") {
		match := eventsPathSegment.FindStringSubmatch(segment)
		if match == nil {
			return nil, false
		}
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		if current, ok = object[match[1]]; !ok {
			return nil, false
		}
		for _, index := range eventsIndex.FindAllStringSubmatch(match[2], -1) {
			position, _ := strconv.Atoi(index[1])
			list, ok := current.([]any)
			if !ok || position >= len(list) {
				return nil, false
			}
			current = list[position]
		}
	}
	return current, true
}

type eventsInputContext struct {
	event     map[string]any
	ruleARN   string
	ruleName  string
	ingestion string
}

// eventsTargetBody is what the target receives for one matched event.
func eventsTargetBody(target map[string]any, c eventsInputContext) ([]byte, error) {
	if text, ok := target["Input"].(string); ok {
		return []byte(text), nil
	}
	if path, ok := target["InputPath"].(string); ok {
		value, found := eventsResolve(c.event, path)
		if !found {
			return nil, fmt.Errorf("InputPath %s does not resolve in the event", path)
		}
		return eventJSON(value), nil
	}
	transformer, ok := target["InputTransformer"].(map[string]any)
	if !ok {
		return eventJSON(c.event), nil
	}
	paths, _ := transformer["InputPathsMap"].(map[string]any)
	template, _ := transformer["InputTemplate"].(string)
	body, err := eventsTemplateScan(template, eventsPlaceholder, func(name string, inString bool) (string, error) {
		var value any
		switch name {
		case "aws.events.rule-arn":
			value = c.ruleARN
		case "aws.events.rule-name":
			value = c.ruleName
		case "aws.events.event.ingestion-time":
			value = c.ingestion
		case "aws.events.event.json":
			value = c.event
		case "aws.events.event":
			without := map[string]any{}
			for key, member := range c.event {
				if key != "detail" {
					without[key] = member
				}
			}
			value = without
		default:
			path, _ := paths[name].(string)
			var found bool
			// A variable whose path does not exist "isn't created and won't
			// appear in the output": the placeholder becomes empty text, and the
			// delivery fails below if that leaves the template invalid JSON.
			if value, found = eventsResolve(c.event, path); !found {
				return "", nil
			}
		}
		return eventsTemplateText(value, inString), nil
	})
	if err != nil {
		return nil, err
	}
	if !json.Valid([]byte(body)) {
		return nil, fmt.Errorf("the transformed input is not valid JSON")
	}
	return []byte(body), nil
}
