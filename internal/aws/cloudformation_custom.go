package aws

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cfncallback"
)

// A custom resource is a Lambda function that prepares or removes something for
// a stack. This file holds what a template may declare and what is saved about
// it; cloudformation_custom_run.go carries such a stack on after the request.
const (
	stackCustomResource = "AWS::CloudFormation::CustomResource"
	// stackCustomTimeout is the documented default and maximum of ServiceTimeout.
	stackCustomTimeout = 3600
	// stackReasonBytes bounds a visible reason, a simulator choice.
	stackReasonBytes = 1024
	// stackCustomPropertyBytes keeps a request within the event of a function.
	stackCustomPropertyBytes stackBudget = 192 << 10
)

const (
	customComplete = "COMPLETE" // the function answered SUCCESS to Create
	customFailed   = "FAILED"   // Create failed; its function got it, so it also gets a Delete request
	customGone     = "GONE"     // deleted, retained by request, or its function never got a Create request
)

var stackCustomName = regexp.MustCompile(`^Custom::[A-Za-z0-9_@-]+$`)

func stackCustomKind(kind string) bool {
	return kind == stackCustomResource || len(kind) <= 60 && stackCustomName.MatchString(kind)
}

// stackCustom is the saved progress of one custom resource. Attributes can hold
// values that the function marked NoEcho: they never leave the stack document,
// except to the function of another custom resource that uses them.
type stackCustom struct {
	Declared map[string]any // properties, before references are resolved
	Function string         // ARN of ServiceToken, authorized when the stack was accepted
	Timeout  int            // seconds that one request may take
	State    string         `json:",omitempty"` // "" until Create ended
	// Request is the request in flight. The driver that finds one it did not
	// start itself knows that the simulator stopped in between.
	Request    *cfncallback.Ref  `json:",omitempty"`
	Attributes map[string]string `json:",omitempty"`
	NoEcho     bool              `json:",omitempty"`
}

// stackDeferred keeps what a stack needs to resolve values that depend on a
// custom resource. Every other value was fixed when the stack was accepted.
type stackDeferred struct {
	Known   map[string]string // by reference: a name, or LogicalID.Attribute
	Outputs map[string]any
	Left    stackBudget // for the values that are still to be resolved
}

func hasStackCustom(record StackRecord) bool {
	return slices.ContainsFunc(record.Resources, func(r StackResource) bool { return r.Custom != nil })
}

// know saves the references of a value whose resolution is deferred.
func (record *StackRecord) know(value any, values stackValues) (err error) {
	if record.Deferred == nil {
		record.Deferred = &stackDeferred{Known: map[string]string{"AWS::Region": record.Region}, Outputs: map[string]any{}}
	}
	walkStackReferences(value, func(name string) {
		known, ok := values.refs[name]
		if !ok {
			known, ok = values.attrs[name]
		}
		if _, saved := record.Deferred.Known[name]; !ok || saved || err != nil {
			return
		}
		if err = values.budget.text(name, known); err == nil {
			record.Deferred.Known[name] = known
		}
	})
	return err
}

// checkStackCustomUse refuses the compositions that the simulator cannot order.
// It creates the native resources together, then runs the functions one after the
// other, and starts the instance last.
func checkStackCustomUse(resources map[string]any) error {
	custom := func(key string) bool { return stackCustomKind(stringValue(object(resources[key])["Type"])) }
	keys := slices.Sorted(maps.Keys(resources))
	if !slices.ContainsFunc(keys, custom) {
		return nil
	}
	needs := map[string]map[string]bool{}
	for _, key := range keys {
		var err error
		if needs[key], err = stackDependencies(object(resources[key]), resources); err != nil {
			return err
		}
	}
	seen := map[string]bool{} // resources that do not need the instance
	var needsInstance func(string) bool
	needsInstance = func(key string) bool {
		if seen[key] {
			return false
		}
		seen[key] = true
		for name := range needs[key] {
			kind := object(resources[name])["Type"]
			if kind == "AWS::EC2::Instance" || kind == stackDBInstance || needsInstance(name) {
				return true
			}
		}
		return false
	}
	for _, key := range keys {
		raw := object(resources[key])
		switch {
		case custom(key):
			if needsInstance(key) {
				return fmt.Errorf("The custom resource %s needs the instance or the DB instance that runs in it. In the simulator an AWS::EC2::Instance starts after all custom resources of its stack.", key)
			}
			continue
		case raw["Type"] == "AWS::EC2::Instance":
			if usesStackCustom(raw["Properties"], resources) {
				return fmt.Errorf("%s uses a value of a custom resource. In the simulator an instance can only wait for a custom resource, with DependsOn.", key)
			}
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(needs[key])) {
			if custom(name) {
				return fmt.Errorf("%s depends on the custom resource %s. In the simulator only other custom resources, an instance and Outputs can use a custom resource.", key, name)
			}
		}
	}
	return nil
}

func usesStackCustom(value any, resources map[string]any) (found bool) {
	walkStackReferences(value, func(name string) {
		logical, _, _ := strings.Cut(name, ".")
		found = found || stackCustomKind(stringValue(object(resources[logical])["Type"]))
	})
	return found
}

func compileStackCustom(region string, properties map[string]any, values stackValues) (*stackCustom, error) {
	if properties["ServiceToken"] == nil {
		return nil, errors.New("A custom resource requires ServiceToken.")
	}
	fixed := func(name string) (any, error) {
		value, err := values.resolve(properties[name])
		if err != nil && !errors.Is(err, errStackValues) {
			err = errors.New(name + " cannot come from another custom resource.")
		}
		return value, err
	}
	token, err := fixed("ServiceToken")
	if err != nil {
		return nil, err
	}
	function := stringValue(token)
	if name, ok := strings.CutPrefix(function, lambdaARN(region, "")); !ok || !lambdaName.MatchString(name) {
		return nil, errors.New("ServiceToken must be the ARN of a Lambda function in the Region of the stack, without a version or alias. The simulator does not support an Amazon SNS topic here.")
	}
	declared, err := stackCustomScalars(properties)
	if err != nil {
		return nil, err
	}
	custom := &stackCustom{Declared: object(declared), Function: function, Timeout: stackCustomTimeout}
	if _, ok := properties["ServiceTimeout"]; ok {
		value, err := fixed("ServiceTimeout")
		if err != nil {
			return nil, err
		}
		seconds, err := strconv.Atoi(stringValue(value))
		if err != nil || seconds < 1 || seconds > stackCustomTimeout {
			return nil, errors.New("ServiceTimeout must be from 1 to 3600 seconds.")
		}
		custom.Timeout = seconds
	}
	return custom, nil
}

// stackMasked stands for a value that a function answered with NoEcho.
const stackMasked = "*****"

// resolveDeferred resolves a value with the answers that the functions gave so
// far. mask hides NoEcho values, for everything that a caller can read. limit
// bounds this value within what is left for the stack.
func (record *StackRecord) resolveDeferred(value any, mask bool, limit stackBudget) (any, error) {
	refs, attrs := map[string]string{}, map[string]string{}
	for name, known := range record.Deferred.Known {
		if strings.Contains(name, ".") {
			attrs[name] = known
		} else {
			refs[name] = known
		}
	}
	for _, r := range record.Resources {
		if r.Custom == nil || r.Custom.State != customComplete {
			continue
		}
		refs[r.LogicalID] = r.PhysicalID
		for name, text := range r.Custom.Attributes {
			if mask && r.Custom.NoEcho {
				text = stackMasked
			}
			attrs[r.LogicalID+"."+name] = text
		}
	}
	limit = min(limit, record.Deferred.Left)
	left := limit
	resolved, err := stackValues{refs, attrs, &left}.resolve(value)
	record.Deferred.Left -= limit - left
	return resolved, err
}

// stackCustomScalars writes every scalar as text, as AWS passes it to the
// function. It runs before the value is saved, which would lose a json.Number.
func stackCustomScalars(value any) (any, error) {
	switch v := value.(type) {
	case nil:
		return nil, errors.New("null is not allowed in the properties of a custom resource.")
	case bool:
		return strconv.FormatBool(v), nil
	case json.Number:
		return v.String(), nil
	case []any:
		list := make([]any, len(v))
		for i := range v {
			var err error
			if list[i], err = stackCustomScalars(v[i]); err != nil {
				return nil, err
			}
		}
		return list, nil
	case map[string]any:
		fields := make(map[string]any, len(v))
		for key := range v {
			var err error
			if fields[key], err = stackCustomScalars(v[key]); err != nil {
				return nil, err
			}
		}
		return fields, nil
	}
	return value, nil
}

// finishOutputs resolves the outputs that waited for a custom resource. Text was
// resolved, and counted, when the stack was accepted.
func (record *StackRecord) finishOutputs() error {
	for _, key := range slices.Sorted(maps.Keys(record.Deferred.Outputs)) {
		value := record.Deferred.Outputs[key]
		if _, known := value.(string); !known {
			var err error
			waiting := value
			if value, err = record.resolveDeferred(waiting, true, stackValuesBytes); err != nil {
				// Fn::Split finds no parts in a masked value. Mask the whole output then.
				if _, err = record.resolveDeferred(waiting, false, stackValuesBytes); err != nil {
					return fmt.Errorf("Output %s: %w", key, err)
				}
				value = stackMasked
			}
		}
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("Output %s must resolve to a string", key)
		}
		record.Outputs[key] = text
	}
	return nil
}

// customAnswer is the part of an accepted response that the stack uses.
type customAnswer struct {
	Reason, PhysicalResourceId string
	NoEcho                     bool
	Data                       map[string]any
}

func readCustomAnswer(body []byte) (customAnswer, map[string]string) {
	var answer customAnswer
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	// cfncallback has already checked the shape of what it stored.
	_ = decoder.Decode(&answer)
	attributes := map[string]string{}
	for name, value := range answer.Data {
		// Fn::GetAtt gives text here, so a list or an object is not an attribute.
		if truth, ok := value.(bool); ok {
			attributes[name] = strconv.FormatBool(truth)
		} else if text, ok := stackScalarText(value); ok {
			attributes[name] = text
		}
	}
	return answer, attributes
}

// stackReason makes a reason safe to store and to return as XML text.
func stackReason(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, " "))
	if len(text) > stackReasonBytes {
		text = strings.ToValidUTF8(text[:stackReasonBytes-3], "") + "..."
	}
	return text
}

func stackReasonXML(record StackRecord) string {
	if record.StatusReason == "" {
		return ""
	}
	return "<StackStatusReason>" + xmlText(record.StatusReason) + "</StackStatusReason>"
}
