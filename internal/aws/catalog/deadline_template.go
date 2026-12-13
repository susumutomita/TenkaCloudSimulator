package catalog

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// Open Job Description job templates (specification version
// jobtemplate-2023-09), as far as the simulator turns them into steps and
// tasks. Scripts, environments and host requirements are stored with the job;
// nothing in them is run. Limits come from the AWS Deadline Cloud quotas page
// (steps per job, tasks per step and per job, step dependencies and consumers)
// and the Open Job Description 2023-09 template schema (parameter counts and
// name lengths).
const (
	dlSpecVersion        = "jobtemplate-2023-09"
	dlMaxSteps           = 200
	dlMaxTasksPerStep    = 10000
	dlMaxTasksPerJob     = 10000
	dlMaxDependencies    = 128
	dlMaxConsumers       = 32
	dlMaxJobParameters   = 50
	dlMaxTaskParameters  = 16
	dlMaxRangeListValues = 1024
	dlMaxJobName         = 128
	dlMaxStepName        = 64
	dlMaxParameterName   = 64
	dlMaxDescription     = 2048
)

// dlIdentifier is the Open Job Description identifier rule for parameter names.
var dlIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// dlParamRef matches a reference to a job parameter in a format string.
var dlParamRef = regexp.MustCompile(`\{\{\s*Param\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)

// dlTemplate is a parsed job template.
type dlTemplate struct {
	Name        string
	Description string
	Parameters  []dlJobParameter
	Steps       []dlStep
}

type dlJobParameter struct {
	Name, Type string
	Default    any
	Raw        map[string]any
}

type dlStep struct {
	Name, Description string
	DependsOn         []string
	Parameters        []dlTaskParameter
	// Capabilities is the step's hostRequirements, returned as requiredCapabilities.
	Capabilities map[string]any
}

type dlTaskParameter struct {
	Name, Type string
	Values     []string
}

// dlParseTemplate decodes one JSON or YAML document into a map.
func dlParseTemplate(text, kind string) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, invalid("The job template is empty.")
	}
	var document any
	switch kind {
	case "JSON":
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&document); err != nil {
			return nil, invalid("The job template is not valid JSON: %s", err.Error())
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			return nil, invalid("The job template must be exactly one JSON document.")
		}
	case "YAML":
		decoder := yaml.NewDecoder(strings.NewReader(text))
		if err := decoder.Decode(&document); err != nil {
			return nil, invalid("The job template is not valid YAML: %s", err.Error())
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, invalid("The job template must be exactly one YAML document.")
		}
	default:
		return nil, invalid("templateType must be JSON or YAML.")
	}
	root, ok := document.(map[string]any)
	if !ok {
		return nil, invalid("The job template must be a mapping.")
	}
	return root, nil
}

func dlText(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// dlControl reports a control character, which no stored text may contain.
func dlControl(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r' })
}

func dlName(value any, what string, limit int) (string, error) {
	text, ok := dlText(value)
	if !ok || text == "" || len([]rune(text)) > limit || dlControl(text) || strings.ContainsAny(text, "\n\r\t") {
		return "", invalid("%s must be a single-line string of 1 to %d characters.", what, limit)
	}
	return text, nil
}

func dlOptionalDescription(value any, what string) (string, error) {
	if value == nil {
		return "", nil
	}
	text, ok := dlText(value)
	if !ok || text == "" || len([]rune(text)) > dlMaxDescription || strings.ContainsRune(text, 0) {
		return "", invalid("%s must be a string of 1 to %d characters.", what, dlMaxDescription)
	}
	return text, nil
}

// dlCompile validates a template and resolves its job name and task parameter
// ranges with the job parameter values. values holds the CreateJob parameters
// as given; the result holds every parameter value the job uses.
func dlCompile(root map[string]any, supplied map[string]any) (dlTemplate, map[string]dlValue, error) {
	var t dlTemplate
	for key := range root {
		switch key {
		case "specificationVersion", "name", "description", "parameterDefinitions", "jobEnvironments", "steps", "$schema":
		case "extensions":
			return t, nil, invalid("Template extensions are not supported by the simulator.")
		default:
			return t, nil, invalid("Unknown job template member %q.", key)
		}
	}
	if root["specificationVersion"] != dlSpecVersion {
		return t, nil, invalid("specificationVersion must be %s.", dlSpecVersion)
	}
	if _, ok := root["$schema"]; ok {
		if _, isText := dlText(root["$schema"]); !isText {
			return t, nil, invalid("$schema must be a string.")
		}
	}
	description, err := dlOptionalDescription(root["description"], "The job description")
	if err != nil {
		return t, nil, err
	}
	t.Description = description
	if environments, ok := root["jobEnvironments"]; ok {
		if list, isList := environments.([]any); !isList || len(list) == 0 {
			return t, nil, invalid("jobEnvironments must be a non-empty list.")
		}
	}
	values, err := dlJobParameters(root["parameterDefinitions"], supplied, &t)
	if err != nil {
		return t, nil, err
	}
	rawName, ok := dlText(root["name"])
	if !ok {
		return t, nil, invalid("The job template must have a name.")
	}
	resolved, err := dlResolve(rawName, values)
	if err != nil {
		return t, nil, err
	}
	if t.Name, err = dlName(resolved, "The job name", dlMaxJobName); err != nil {
		return t, nil, err
	}
	steps, ok := root["steps"].([]any)
	if !ok || len(steps) == 0 {
		return t, nil, invalid("The job template must have at least one step.")
	}
	if len(steps) > dlMaxSteps {
		return t, nil, dlQuota(fmt.Sprintf("A job can have at most %d steps.", dlMaxSteps), "step")
	}
	seen := map[string]bool{}
	total := 0
	for i, item := range steps {
		step, err := dlCompileStep(item, i, values)
		if err != nil {
			return t, nil, err
		}
		if seen[step.Name] {
			return t, nil, invalid("Step names must be unique; %q repeats.", step.Name)
		}
		seen[step.Name] = true
		count := dlTaskCount(step)
		if count > dlMaxTasksPerStep {
			return t, nil, dlQuota(fmt.Sprintf("A step can have at most %d tasks.", dlMaxTasksPerStep), "task")
		}
		total += count
		if total > dlMaxTasksPerJob {
			return t, nil, dlQuota(fmt.Sprintf("A job can have at most %d tasks.", dlMaxTasksPerJob), "task")
		}
		t.Steps = append(t.Steps, step)
	}
	consumers := map[string]int{}
	for _, step := range t.Steps {
		for _, dependency := range step.DependsOn {
			if !seen[dependency] || dependency == step.Name {
				return t, nil, invalid("Step %q depends on %q, which is not another step of the job.", step.Name, dependency)
			}
			consumers[dependency]++
			if consumers[dependency] > dlMaxConsumers {
				return t, nil, dlQuota(fmt.Sprintf("At most %d steps can depend on one step.", dlMaxConsumers), "step")
			}
		}
	}
	return t, values, nil
}

func dlCompileStep(item any, index int, values map[string]dlValue) (dlStep, error) {
	var s dlStep
	step, ok := item.(map[string]any)
	if !ok {
		return s, invalid("Step %d must be a mapping.", index+1)
	}
	for key := range step {
		switch key {
		case "name", "description", "script", "parameterSpace", "dependencies", "hostRequirements", "stepEnvironments":
		default:
			return s, invalid("Unknown step member %q.", key)
		}
	}
	name, err := dlName(step["name"], "A step name", dlMaxStepName)
	if err != nil {
		return s, err
	}
	s.Name = name
	if s.Description, err = dlOptionalDescription(step["description"], "A step description"); err != nil {
		return s, err
	}
	script, ok := step["script"].(map[string]any)
	actions, _ := script["actions"].(map[string]any)
	onRun, _ := actions["onRun"].(map[string]any)
	if command, isText := dlText(onRun["command"]); !ok || !isText || command == "" {
		return s, invalid("Step %q must have script.actions.onRun.command.", name)
	}
	if environments, ok := step["stepEnvironments"]; ok {
		if list, isList := environments.([]any); !isList || len(list) == 0 {
			return s, invalid("stepEnvironments of step %q must be a non-empty list.", name)
		}
	}
	if raw, ok := step["dependencies"]; ok {
		list, isList := raw.([]any)
		if !isList || len(list) == 0 {
			return s, invalid("dependencies of step %q must be a non-empty list.", name)
		}
		if len(list) > dlMaxDependencies {
			return s, dlQuota(fmt.Sprintf("A step can depend on at most %d steps.", dlMaxDependencies), "step")
		}
		for _, entry := range list {
			dependency, _ := entry.(map[string]any)
			target, isText := dlText(dependency["dependsOn"])
			if !isText || len(dependency) != 1 {
				return s, invalid("Each dependency of step %q must be {dependsOn: <step name>}.", name)
			}
			for _, earlier := range s.DependsOn {
				if earlier == target {
					return s, invalid("Step %q lists the dependency %q twice.", name, target)
				}
			}
			s.DependsOn = append(s.DependsOn, target)
		}
	}
	if raw, ok := step["hostRequirements"]; ok {
		requirements, isMap := raw.(map[string]any)
		if !isMap {
			return s, invalid("hostRequirements of step %q must be a mapping.", name)
		}
		if s.Capabilities, err = dlCapabilities(requirements, name); err != nil {
			return s, err
		}
	}
	if raw, ok := step["parameterSpace"]; ok {
		space, isMap := raw.(map[string]any)
		if !isMap {
			return s, invalid("parameterSpace of step %q must be a mapping.", name)
		}
		for key := range space {
			if key == "combination" {
				return s, invalid("parameterSpace combination expressions are not supported by the simulator; every combination of the task parameters is used.")
			}
			if key != "taskParameterDefinitions" {
				return s, invalid("Unknown parameterSpace member %q.", key)
			}
		}
		definitions, isList := space["taskParameterDefinitions"].([]any)
		if !isList || len(definitions) == 0 || len(definitions) > dlMaxTaskParameters {
			return s, invalid("taskParameterDefinitions of step %q must list 1 to %d parameters.", name, dlMaxTaskParameters)
		}
		seen := map[string]bool{}
		for _, definition := range definitions {
			parameter, err := dlTaskParameterOf(definition, name, values)
			if err != nil {
				return s, err
			}
			if seen[parameter.Name] {
				return s, invalid("Task parameter %q repeats in step %q.", parameter.Name, name)
			}
			seen[parameter.Name] = true
			s.Parameters = append(s.Parameters, parameter)
		}
	}
	return s, nil
}

// dlCapabilities maps a step's hostRequirements to the StepRequiredCapabilities
// shape: amounts with name, min and max; attributes with name and anyOf or allOf.
func dlCapabilities(requirements map[string]any, step string) (map[string]any, error) {
	out := map[string]any{"amounts": []any{}, "attributes": []any{}}
	for key, raw := range requirements {
		list, isList := raw.([]any)
		if key != "amounts" && key != "attributes" || !isList {
			return nil, invalid("hostRequirements of step %q may only list amounts and attributes.", step)
		}
		for _, item := range list {
			entry, _ := item.(map[string]any)
			name, isText := dlText(entry["name"])
			if !isText || name == "" || len(name) > 100 {
				return nil, invalid("Each host requirement of step %q needs a name of 1 to 100 characters.", step)
			}
			capability := map[string]any{"name": name}
			for member, value := range entry {
				switch {
				case member == "name":
				case key == "amounts" && (member == "min" || member == "max"):
					number, ok := dlNumber(value)
					if !ok || number < 0 {
						return nil, invalid("Host requirement %s of step %q has an invalid %s.", name, step, member)
					}
					capability[member] = number
				case key == "attributes" && (member == "anyOf" || member == "allOf"):
					items, ok := value.([]any)
					if !ok || len(items) == 0 {
						return nil, invalid("Host requirement %s of step %q has an invalid %s.", name, step, member)
					}
					texts := make([]any, 0, len(items))
					for _, v := range items {
						text, isText := dlText(v)
						if !isText || text == "" || len(text) > 100 {
							return nil, invalid("Host requirement %s of step %q has an invalid %s value.", name, step, member)
						}
						texts = append(texts, text)
					}
					capability[member] = texts
				default:
					return nil, invalid("Host requirement %s of step %q has the unsupported member %q.", name, step, member)
				}
			}
			out[key] = append(out[key].([]any), capability)
		}
	}
	return out, nil
}

func dlNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		return f, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
	case int:
		return float64(v), true
	case float64:
		return v, !math.IsInf(v, 0) && !math.IsNaN(v)
	}
	return 0, false
}

// dlTaskParameterOf validates one task parameter definition and expands its range.
func dlTaskParameterOf(definition any, step string, values map[string]dlValue) (dlTaskParameter, error) {
	var p dlTaskParameter
	entry, ok := definition.(map[string]any)
	if !ok {
		return p, invalid("Each task parameter of step %q must be a mapping.", step)
	}
	for key := range entry {
		if key != "name" && key != "type" && key != "range" {
			return p, invalid("Task parameter member %q is not supported.", key)
		}
	}
	name, isText := dlText(entry["name"])
	if !isText || len(name) > dlMaxParameterName || !dlIdentifier.MatchString(name) {
		return p, invalid("Task parameter names of step %q must be identifiers of at most %d characters.", step, dlMaxParameterName)
	}
	p.Name = name
	p.Type, _ = dlText(entry["type"])
	switch p.Type {
	case "INT", "FLOAT", "STRING", "PATH":
	case "CHUNK[INT]":
		return p, invalid("Task chunking (CHUNK[INT]) is not supported by the simulator.")
	default:
		return p, invalid("Task parameter %s of step %q has an unsupported type.", name, step)
	}
	switch raw := entry["range"].(type) {
	case string:
		if p.Type != "INT" {
			return p, invalid("Only INT task parameters take a range expression; %s of step %q needs a list.", name, step)
		}
		resolved, err := dlResolve(raw, values)
		if err != nil {
			return p, err
		}
		if p.Values, err = dlRangeExpression(resolved); err != nil {
			var quota *fault
			if errors.As(err, &quota) {
				return p, quota
			}
			return p, invalid("Task parameter %s of step %q: %s", name, step, err.Error())
		}
	case []any:
		if len(raw) == 0 || len(raw) > dlMaxRangeListValues {
			return p, invalid("The range of task parameter %s of step %q must list 1 to %d values.", name, step, dlMaxRangeListValues)
		}
		seen := make(map[string]bool, len(raw))
		for _, item := range raw {
			value, err := dlListValue(item, p.Type, values)
			if err != nil {
				return p, invalid("Task parameter %s of step %q: %s", name, step, err.Error())
			}
			if seen[value] {
				return p, invalid("The range of task parameter %s of step %q repeats a value.", name, step)
			}
			seen[value] = true
			p.Values = append(p.Values, value)
		}
	default:
		return p, invalid("Task parameter %s of step %q must have a range.", name, step)
	}
	return p, nil
}

// dlListValue normalizes one value of a range list to its canonical text.
func dlListValue(item any, kind string, values map[string]dlValue) (string, error) {
	var text string
	switch v := item.(type) {
	case string:
		resolved, err := dlResolve(v, values)
		if err != nil {
			return "", err
		}
		text = resolved
	case json.Number:
		text = v.String()
	case int:
		text = strconv.Itoa(v)
	case float64:
		text = strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return "", errors.New("range values must be strings or numbers")
	}
	switch kind {
	case "INT":
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return "", fmt.Errorf("%q is not an integer", text)
		}
		return strconv.FormatInt(n, 10), nil
	case "FLOAT":
		f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", fmt.Errorf("%q is not a finite number", text)
		}
		if f == 0 {
			return "0", nil
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	}
	if text == "" || len([]rune(text)) > 1024 || strings.ContainsRune(text, 0) {
		return "", errors.New("string values must have 1 to 1024 characters")
	}
	return text, nil
}

// dlRangeExpression expands an integer range expression: comma-separated
// items, each an integer, a range a-b or a stepped range a-b:s.
func dlRangeExpression(expression string) ([]string, error) {
	var out []string
	seen := map[int64]bool{}
	add := func(n int64) error {
		if seen[n] {
			return fmt.Errorf("the value %d occurs twice", n)
		}
		if len(out) == dlMaxTasksPerStep {
			return dlQuota(fmt.Sprintf("A step can have at most %d tasks.", dlMaxTasksPerStep), "task")
		}
		seen[n] = true
		out = append(out, strconv.FormatInt(n, 10))
		return nil
	}
	for _, item := range strings.Split(expression, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("%q is not a range expression", expression)
		}
		span, stride, stepped := strings.Cut(item, ":")
		first, last, isRange := dlSplitRange(span)
		start, err := strconv.ParseInt(strings.TrimSpace(first), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("%q is not a range expression", expression)
		}
		if !isRange {
			if stepped {
				return nil, fmt.Errorf("%q is not a range expression", expression)
			}
			if err := add(start); err != nil {
				return nil, err
			}
			continue
		}
		end, err := strconv.ParseInt(strings.TrimSpace(last), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("%q is not a range expression", expression)
		}
		step := int64(1)
		if end < start {
			step = -1
		}
		if stepped {
			if step, err = strconv.ParseInt(strings.TrimSpace(stride), 10, 32); err != nil || step == 0 || (end-start)*step < 0 {
				return nil, fmt.Errorf("%q has an invalid step", item)
			}
		}
		for n := start; step > 0 && n <= end || step < 0 && n >= end; n += step {
			if err := add(n); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// dlSplitRange splits "a-b" where a and b may be negative: the separator is
// the first hyphen whose preceding non-space character is a digit.
func dlSplitRange(span string) (string, string, bool) {
	span = strings.TrimSpace(span)
	for i := 1; i < len(span); i++ {
		if span[i] != '-' {
			continue
		}
		before := strings.TrimRight(span[:i], " ")
		if before != "" && before[len(before)-1] >= '0' && before[len(before)-1] <= '9' {
			return span[:i], span[i+1:], true
		}
	}
	return span, "", false
}

func dlTaskCount(step dlStep) int {
	count := 1
	for _, p := range step.Parameters {
		count *= len(p.Values)
		if count > dlMaxTasksPerJob {
			return dlMaxTasksPerJob + 1
		}
	}
	return count
}

// dlTasks lists the parameter values of every task of a step: the
// combination of every task parameter's values, the first parameter varying
// slowest.
func dlTasks(step dlStep) []map[string]any {
	tasks := []map[string]any{{}}
	for _, p := range step.Parameters {
		next := make([]map[string]any, 0, len(tasks)*len(p.Values))
		for _, task := range tasks {
			for _, value := range p.Values {
				copied := map[string]any{}
				for k, v := range task {
					copied[k] = v
				}
				copied[p.Name] = map[string]any{dlUnionKey(p.Type): value}
				next = append(next, copied)
			}
		}
		tasks = next
	}
	return tasks
}

// dlUnionKey is the TaskParameterValue or JobParameter member of a type.
func dlUnionKey(kind string) string {
	return strings.ToLower(kind)
}

// dlValue is one resolved job parameter value.
type dlValue struct {
	Type, Text string
}

// dlJobParameters validates parameterDefinitions and the CreateJob parameters.
func dlJobParameters(raw any, supplied map[string]any, t *dlTemplate) (map[string]dlValue, error) {
	values := map[string]dlValue{}
	var definitions []any
	if raw != nil {
		list, ok := raw.([]any)
		if !ok || len(list) == 0 || len(list) > dlMaxJobParameters {
			return nil, invalid("parameterDefinitions must list 1 to %d parameters.", dlMaxJobParameters)
		}
		definitions = list
	}
	defined := map[string]dlJobParameter{}
	for _, item := range definitions {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, invalid("Each parameter definition must be a mapping.")
		}
		name, _ := dlText(entry["name"])
		if len(name) > dlMaxParameterName || !dlIdentifier.MatchString(name) {
			return nil, invalid("Job parameter names must be identifiers of at most %d characters.", dlMaxParameterName)
		}
		if _, dup := defined[name]; dup {
			return nil, invalid("Job parameter %s is defined twice.", name)
		}
		kind, _ := dlText(entry["type"])
		switch kind {
		case "STRING", "PATH", "INT", "FLOAT":
		default:
			return nil, invalid("Job parameter %s has an unsupported type; the simulator supports STRING, PATH, INT and FLOAT.", name)
		}
		for key := range entry {
			switch key {
			case "name", "type", "default", "description", "userInterface", "minValue", "maxValue", "allowedValues", "minLength", "maxLength", "objectType", "dataFlow":
			default:
				return nil, invalid("Job parameter %s has the unsupported member %q.", name, key)
			}
		}
		p := dlJobParameter{Name: name, Type: kind, Default: entry["default"], Raw: entry}
		defined[name] = p
		t.Parameters = append(t.Parameters, p)
	}
	for name, raw := range supplied {
		p, ok := defined[name]
		if !ok {
			return nil, invalid("The parameter %s is not defined by the job template.", name)
		}
		union, _ := raw.(map[string]any)
		if len(union) != 1 {
			return nil, invalid("The parameter %s must set exactly one value member.", name)
		}
		text, isText := dlText(union[dlUnionKey(p.Type)])
		if !isText {
			return nil, invalid("The parameter %s has type %s and must be sent as %s.", name, p.Type, dlUnionKey(p.Type))
		}
		value, err := dlCheckParameter(p, text)
		if err != nil {
			return nil, err
		}
		values[name] = value
	}
	for _, p := range t.Parameters {
		if _, ok := values[p.Name]; ok {
			continue
		}
		if p.Default == nil {
			return nil, invalid("The parameter %s has no default and must be supplied.", p.Name)
		}
		text, err := dlListValue(p.Default, p.Type, nil)
		if err != nil {
			return nil, invalid("The default of parameter %s is invalid: %s", p.Name, err.Error())
		}
		value, err := dlCheckParameter(p, text)
		if err != nil {
			return nil, err
		}
		values[p.Name] = value
	}
	return values, nil
}

// dlCompareNumbers compares canonical values from dlListValue. Converting
// INT to float64 would lose the difference between adjacent large integers.
func dlCompareNumbers(kind, value, bound string) int {
	if kind == "INT" {
		n, _ := strconv.ParseInt(value, 10, 64)
		limit, _ := strconv.ParseInt(bound, 10, 64)
		return cmp.Compare(n, limit)
	}
	n, _ := strconv.ParseFloat(value, 64)
	limit, _ := strconv.ParseFloat(bound, 64)
	return cmp.Compare(n, limit)
}

// dlCheckParameter applies a parameter definition's constraints to a value.
func dlCheckParameter(p dlJobParameter, text string) (dlValue, error) {
	value := dlValue{Type: p.Type, Text: text}
	if strings.ContainsRune(text, 0) || len([]rune(text)) > 1024 {
		return value, invalid("The value of parameter %s must have at most 1024 characters and no NUL.", p.Name)
	}
	switch p.Type {
	case "INT", "FLOAT":
		canonical, err := dlListValue(text, p.Type, nil)
		if err != nil {
			return value, invalid("The value of parameter %s: %s", p.Name, err.Error())
		}
		value.Text = canonical
		for member, below := range map[string]bool{"minValue": true, "maxValue": false} {
			if bound, ok := p.Raw[member]; ok {
				limit, err := dlListValue(bound, p.Type, nil)
				if err != nil {
					return value, invalid("%s of parameter %s must be a valid %s.", member, p.Name, p.Type)
				}
				order := dlCompareNumbers(p.Type, canonical, limit)
				if below && order < 0 || !below && order > 0 {
					return value, invalid("The value of parameter %s is outside its %s.", p.Name, member)
				}
			}
		}
	default:
		length := len([]rune(text))
		for member, below := range map[string]bool{"minLength": true, "maxLength": false} {
			if bound, ok := p.Raw[member]; ok {
				limit, isNumber := dlNumber(bound)
				if !isNumber {
					return value, invalid("%s of parameter %s must be a number.", member, p.Name)
				}
				if below && float64(length) < limit || !below && float64(length) > limit {
					return value, invalid("The value of parameter %s is outside its %s.", p.Name, member)
				}
			}
		}
	}
	if allowed, ok := p.Raw["allowedValues"]; ok {
		list, isList := allowed.([]any)
		if !isList || len(list) == 0 {
			return value, invalid("allowedValues of parameter %s must be a non-empty list.", p.Name)
		}
		match := false
		for _, item := range list {
			candidate, err := dlListValue(item, p.Type, nil)
			if err == nil && candidate == value.Text {
				match = true
			}
		}
		if !match {
			return value, invalid("The value of parameter %s is not one of its allowedValues.", p.Name)
		}
	}
	return value, nil
}

// dlResolve replaces {{Param.Name}} references; any other expression is refused.
func dlResolve(text string, values map[string]dlValue) (string, error) {
	var failure error
	resolved := dlParamRef.ReplaceAllStringFunc(text, func(match string) string {
		name := dlParamRef.FindStringSubmatch(match)[1]
		value, ok := values[name]
		if !ok {
			failure = invalid("The template refers to the undefined parameter %s.", name)
			return ""
		}
		return value.Text
	})
	if failure != nil {
		return "", failure
	}
	if strings.Contains(resolved, "{{") {
		return "", invalid("Only {{Param.<name>}} references can be resolved in the job name and task parameter ranges.")
	}
	return resolved, nil
}

// dlCycle reports a circular step dependency.
func dlCycle(steps []dlStep) bool {
	depends := map[string][]string{}
	for _, s := range steps {
		depends[s.Name] = s.DependsOn
	}
	state := map[string]int{}
	var visit func(string) bool
	visit = func(name string) bool {
		switch state[name] {
		case 1:
			return true
		case 2:
			return false
		}
		state[name] = 1
		for _, next := range depends[name] {
			if visit(next) {
				return true
			}
		}
		state[name] = 2
		return false
	}
	for _, s := range steps {
		if visit(s.Name) {
			return true
		}
	}
	return false
}
