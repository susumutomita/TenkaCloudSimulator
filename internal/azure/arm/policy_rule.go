package arm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

// Bounds of one policy rule. The counts are those of Azure or lower, and
// every rule is evaluated within the steps that its caller grants.
const (
	policyDepth       = 16
	policyConditions  = 512
	policyFunctions   = 2048
	policyValueCounts = 10
	policyIterations  = 100
	policyParameters  = 20
	policyFieldLength = 1024
)

// policyRule is a policy definition ready to evaluate. Expression strings in
// its values are replaced by syntax trees.
type policyRule struct {
	all        bool // mode All; Indexed skips types without tags and location
	parameters map[string]policyParameter
	test       *policyTest
	effect     any
	details    any
	// tags reports whether a condition can read a tag.
	tags bool
	// fields holds the field names that the rule spells out.
	fields map[string]policyField
}

// policyTest is one node of the "if" block of a rule.
type policyTest struct {
	kind     string        // allof, anyof, not, field, value or count
	inner    []*policyTest // of a logical operator, or the "where" of a count
	operand  any           // the field name or the value
	array    any           // the array of a value count
	index    string        // the name of a value count
	operator string
	target   any
	source   string // the operand as written
}

// invalidRule reports a definition that Azure would not accept, or one that
// needs a feature the simulator does not have.
func invalidRule(format string, args ...any) *armError {
	return fail(400, "InvalidPolicyRule", "Failed to parse policy rule: "+format, args...)
}

var policyOperators = []string{"equals", "notequals", "like", "notlike", "match", "notmatch", "matchinsensitively", "notmatchinsensitively", "contains", "notcontains",
	"in", "notin", "containskey", "notcontainskey", "less", "lessorequals", "greater", "greaterorequals", "exists"}

// policyHost names the functions that only policy rules have.
var policyHost = []string{"parameters", "field", "current", "resourcegroup", "subscription", "utcnow", "adddays", "requestcontext", "policy", "iprangecontains"}

// policyRefused names the template functions that policy rules exclude.
var policyRefused = []string{"datetimeadd", "datetimefromepoch", "datetimetoepoch", "lambdavariables", "filter", "map", "sort", "reduce", "toobject", "groupby", "mapvalues"}

type policyCompiler struct {
	e          *Engine
	rule       *policyRule
	declared   map[string]policyParameter
	used       map[string]bool
	conditions int
	functions  int
	counts     int
}

// compilePolicy checks a policy definition before anything is stored.
func (e *Engine) compilePolicy(properties map[string]any) (*policyRule, error) {
	rule := &policyRule{fields: map[string]policyField{}}
	switch mode := text(properties, "mode"); strings.ToLower(mode) {
	case "all":
		rule.all = true
	case "", "indexed":
	default:
		return nil, invalidRule("the mode '%s' is not supported by the simulator; use All or Indexed.", mode)
	}
	declared, _ := properties["parameters"].(map[string]any)
	var err error
	if rule.parameters, err = declarePolicyParameters(declared, policyParameters); err != nil {
		return nil, err
	}
	c := &policyCompiler{e: e, rule: rule, declared: rule.parameters, used: map[string]bool{}}
	source, ok := properties["policyRule"].(map[string]any)
	if !ok {
		return nil, invalidRule("the definition needs a policyRule object.")
	}
	parts, err := policyMembers(source, "policyRule", "if", "then")
	if err != nil {
		return nil, err
	}
	if rule.test, err = c.test(parts["if"], 1); err != nil {
		return nil, err
	}
	then, ok := parts["then"].(map[string]any)
	if !ok {
		return nil, invalidRule("the rule needs a 'then' object with an effect.")
	}
	if then, err = policyMembers(then, "then", "effect", "details"); err != nil {
		return nil, err
	}
	if rule.effect, err = c.value(then["effect"]); err != nil {
		return nil, err
	}
	if rule.details, err = c.value(then["details"]); err != nil {
		return nil, err
	}
	switch effect := rule.effect.(type) {
	case string:
		if err := rule.supports(e, effect); err != nil {
			return nil, err
		}
	case *expression.Node:
	default:
		return nil, invalidRule("the effect must be a string.")
	}
	for name, p := range rule.parameters {
		if !c.used[name] {
			return nil, fail(400, "UnusedPolicyParameters", "The policy has defined parameters '%s' which are not used in the policy rule. Please either remove these parameters from the definition or ensure that they are used in the policy rule.", p.name)
		}
	}
	return rule, nil
}

// policyMembers returns an object with lower-case names and refuses others.
func policyMembers(object map[string]any, where string, allowed ...string) (map[string]any, error) {
	out := map[string]any{}
	for _, name := range sortedKeys(object) {
		lower := strings.ToLower(name)
		if _, twice := out[lower]; twice || !slices.Contains(allowed, lower) {
			return nil, invalidRule("the member '%s' of '%s' is not supported or appears twice.", name, where)
		}
		out[lower] = object[name]
	}
	return out, nil
}

// test compiles one condition of the "if" block.
func (c *policyCompiler) test(raw any, depth int) (*policyTest, error) {
	object, ok := raw.(map[string]any)
	c.conditions++
	if !ok || depth > policyDepth || c.conditions > policyConditions {
		return nil, invalidRule("a condition must be an object; the simulator allows %d conditions nested %d levels deep.", policyConditions, policyDepth)
	}
	if len(object) == 1 {
		name := sortedKeys(object)[0]
		t := &policyTest{kind: strings.ToLower(name)}
		var list []any
		switch t.kind {
		case "allof", "anyof":
			list, _ = object[name].([]any)
			if len(list) == 0 {
				return nil, invalidRule("'%s' needs an array of conditions.", name)
			}
		case "not":
			list = []any{object[name]}
		default:
			return nil, invalidRule("the member '%s' is not a logical operator.", name)
		}
		for _, item := range list {
			inner, err := c.test(item, depth+1)
			if err != nil {
				return nil, err
			}
			t.inner = append(t.inner, inner)
		}
		return t, nil
	}
	members, err := policyMembers(object, "condition", append([]string{"field", "value", "count"}, policyOperators...)...)
	if err != nil {
		return nil, err
	}
	t := &policyTest{}
	for name, value := range members {
		if !slices.Contains(policyOperators, name) {
			if t.kind != "" {
				return nil, invalidRule("a condition has either 'field', 'value' or 'count'.")
			}
			t.kind = name
			continue
		}
		if t.operator != "" {
			return nil, invalidRule("a condition has exactly one operator.")
		}
		t.operator = name
		if t.target, err = c.value(value); err != nil {
			return nil, err
		}
	}
	if t.kind == "" || t.operator == "" {
		return nil, invalidRule("a condition needs 'field', 'value' or 'count' and one operator.")
	}
	if err := t.checkTarget(); err != nil {
		return nil, err
	}
	switch t.kind {
	case "field":
		t.operand, t.source, err = c.field(members["field"])
	case "value":
		t.source, _ = members["value"].(string)
		t.operand, err = c.value(members["value"])
	case "count":
		err = c.count(t, members["count"], depth)
	}
	return t, err
}

// checkTarget refuses targets that no evaluation could compare.
func (t *policyTest) checkTarget() error {
	if _, dynamic := t.target.(*expression.Node); dynamic {
		return nil
	}
	pattern, isText := t.target.(string)
	switch strings.TrimPrefix(t.operator, "not") {
	case "in":
		if _, ok := t.target.([]any); !ok {
			return invalidRule("'%s' needs an array.", t.operator)
		}
	case "exists":
		if _, ok := policyTruth(t.target); !ok {
			return invalidRule("'exists' needs true or false.")
		}
	case "like":
		if !isText || strings.Count(pattern, "*") > 1 {
			return invalidRule("'%s' needs a string with at most one '*'.", t.operator)
		}
	case "contains", "match", "matchinsensitively", "containskey":
		if !isText {
			return invalidRule("'%s' needs a string.", t.operator)
		}
	}
	return nil
}

func policyTruth(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		return strings.EqualFold(v, "true"), equalsAny(v, "true", "false")
	}
	return false, false
}

// field compiles a field name. A literal name is resolved now, so a wrong
// alias is refused with the definition.
func (c *policyCompiler) field(raw any) (any, string, error) {
	name, ok := raw.(string)
	if !ok {
		return nil, "", invalidRule("'field' needs a string.")
	}
	compiled, err := c.value(name)
	if err != nil {
		return nil, "", err
	}
	if literal, ok := compiled.(string); ok {
		return compiled, name, c.known(literal)
	}
	c.rule.tags = true
	return compiled, name, nil
}

// known resolves a field name that the rule spells out.
func (c *policyCompiler) known(name string) error {
	field, err := c.e.policyField(name)
	c.rule.fields[name] = field
	c.rule.tags = c.rule.tags || readsTags(name)
	return err
}

func readsTags(field string) bool {
	return len(field) >= 4 && strings.EqualFold(field[:4], "tags")
}

func (c *policyCompiler) count(t *policyTest, raw any, depth int) error {
	object, ok := raw.(map[string]any)
	if !ok {
		return invalidRule("'count' needs an object.")
	}
	members, err := policyMembers(object, "count", "field", "value", "name", "where")
	if err != nil {
		return err
	}
	_, byField := members["field"]
	_, byValue := members["value"]
	if byField == byValue || byField && members["name"] != nil {
		return invalidRule("'count' needs either 'field', or 'value' with an optional 'name'.")
	}
	if byField {
		if t.operand, t.source, err = c.field(members["field"]); err != nil {
			return err
		}
		if !strings.HasSuffix(t.source, "[*]") && !isExpression(t.source) {
			return invalidRule("'count.field' must name an array alias that ends with '[*]'.")
		}
	} else {
		if c.counts++; c.counts > policyValueCounts {
			return invalidRule("a rule has at most %d value counts.", policyValueCounts)
		}
		t.index = "default"
		if name := members["name"]; name != nil {
			index, ok := name.(string)
			if !ok || index == "" || len(index) > 128 || strings.Trim(index, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
				return invalidRule("'count.name' must consist of letters and digits.")
			}
			t.index = index
		}
		if t.array, err = c.value(members["value"]); err != nil {
			return err
		}
	}
	if where, ok := members["where"]; ok {
		inner, err := c.test(where, depth+1)
		if err != nil {
			return err
		}
		t.inner = []*policyTest{inner}
	}
	return nil
}

// value compiles a JSON value whose strings may be expressions.
func (c *policyCompiler) value(raw any) (any, error) {
	switch v := raw.(type) {
	case string:
		if !isExpression(v) {
			if rest, escaped := strings.CutPrefix(v, "[["); escaped {
				return "[" + rest, nil
			}
			return v, nil
		}
		node, err := expression.Parse(v[1:len(v)-1], expression.Template)
		if err != nil {
			return nil, invalidRule("%s", err.Error())
		}
		var failure error
		node.Visit(func(n *expression.Node) {
			if err := c.call(n); failure == nil {
				failure = err
			}
		})
		return node, failure
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			var err error
			if out[i], err = c.value(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := map[string]any{}
		for name, item := range v {
			var err error
			if out[name], err = c.value(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return raw, nil
}

// call checks one function call of an expression.
func (c *policyCompiler) call(n *expression.Node) error {
	if n.Name == "" {
		return nil
	}
	if c.functions++; c.functions > policyFunctions {
		return invalidRule("a rule has at most %d policy functions.", policyFunctions)
	}
	own := slices.Contains(policyHost, n.Name)
	if !own && (expression.TemplateLibrary[n.Name] == nil || slices.Contains(policyRefused, n.Name)) || c.rule == nil && own && n.Name != "parameters" {
		return invalidRule("the function '%s' is not available in this policy expression.", n.Name)
	}
	argument := ""
	if len(n.Args) > 0 {
		argument, _ = n.Args[0].Literal.(string)
	}
	switch n.Name {
	case "parameters":
		if argument == "" {
			return nil
		}
		name := strings.ToLower(argument)
		if _, ok := c.declared[name]; !ok {
			return fail(400, "UndefinedPolicyParameter", "The policy rule refers to the parameter '%s', which the definition does not declare.", argument)
		}
		c.used[name] = true
	case "field":
		if argument == "" {
			c.rule.tags = true
			return nil
		}
		return c.known(argument)
	case "requestcontext":
		if len(n.Path) == 0 || !strings.EqualFold(keyText(n.Path[0]), "apiVersion") {
			return invalidRule("the simulator supports only requestContext().apiVersion.")
		}
	}
	return nil
}

func keyText(access expression.Access) string {
	if access.Key == nil {
		return ""
	}
	key, _ := access.Key.Literal.(string)
	return key
}

// policyParameter is a declared parameter of a definition or initiative.
type policyParameter struct {
	name     string
	kind     string
	allowed  map[string]bool // the encoded allowedValues, nil without them
	fallback any
	optional bool
}

func declarePolicyParameters(raw map[string]any, limit int) (map[string]policyParameter, error) {
	if len(raw) > limit {
		return nil, fail(400, "InvalidPolicyParameters", "The simulator allows at most %d parameters here.", limit)
	}
	out := map[string]policyParameter{}
	for _, name := range sortedKeys(raw) {
		lower := strings.ToLower(name)
		declaration, ok := raw[name].(map[string]any)
		if _, twice := out[lower]; twice || !ok {
			return nil, fail(400, "InvalidPolicyParameters", "The parameter '%s' is not an object or appears twice.", name)
		}
		if err := supported(declaration, "parameters."+name+".", "type", "allowedValues", "defaultValue", "metadata"); err != nil {
			return nil, err
		}
		p := policyParameter{name: name, kind: strings.ToLower(text(declaration, "type"))}
		if !slices.Contains([]string{"string", "array", "object", "boolean", "integer", "float", "datetime"}, p.kind) {
			return nil, fail(400, "InvalidPolicyParameters", "The parameter '%s' has the unknown type '%s'.", name, text(declaration, "type"))
		}
		if list, ok := declaration["allowedValues"].([]any); ok {
			p.allowed = map[string]bool{}
			for _, item := range list {
				data, _ := json.Marshal(item)
				p.allowed[string(data)] = true
			}
		}
		if p.fallback, p.optional = declaration["defaultValue"]; p.optional {
			if err := p.accepts(p.fallback); err != nil {
				return nil, err
			}
		}
		out[lower] = p
	}
	return out, nil
}

// accepts checks the type and the allowed values of a parameter value.
func (p policyParameter) accepts(value any) error {
	ok := false
	switch p.kind {
	case "string":
		_, ok = value.(string)
	case "array":
		_, ok = value.([]any)
	case "object":
		_, ok = value.(map[string]any)
	case "boolean":
		_, ok = value.(bool)
	case "integer":
		_, ok = value.(int64)
	case "float":
		_, ok = policyNumber(value)
	case "datetime":
		stamp, _ := value.(string)
		_, err := expression.ParseDate(stamp)
		ok = err == nil
	}
	if !ok {
		return fail(400, "InvalidPolicyParameters", "The value of the parameter '%s' is not of the type '%s'.", p.name, p.kind)
	}
	if p.allowed == nil {
		return nil
	}
	values := []any{value}
	if p.kind == "array" {
		values = value.([]any)
	}
	for _, item := range values {
		if data, _ := json.Marshal(item); !p.allowed[string(data)] {
			return fail(400, "PolicyParameterValueNotAllowed", "The value of the parameter '%s' is not among its allowed values.", p.name)
		}
	}
	return nil
}

func policyNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// bindPolicyParameters pairs declared parameters with "name": {"value": …}
// members. evaluate resolves a supplied value; without it, a value that is an
// expression is only checked later.
func bindPolicyParameters(declared map[string]policyParameter, supplied map[string]any, owner string, evaluate func(any) (any, error)) (map[string]any, error) {
	out := map[string]any{}
	for _, name := range sortedKeys(supplied) {
		lower := strings.ToLower(name)
		p, ok := declared[lower]
		if _, twice := out[lower]; twice || !ok {
			return nil, fail(400, "UndefinedPolicyParameter", "The policy '%s' does not declare the parameter '%s', or it is given twice.", owner, name)
		}
		entry, _ := supplied[name].(map[string]any)
		value, ok := entry["value"]
		if !ok {
			return nil, fail(400, "InvalidPolicyParameters", "The parameter '%s' of the policy '%s' has no value.", name, owner)
		}
		if evaluate != nil {
			var err error
			if value, err = evaluate(value); err != nil {
				return nil, err
			}
		} else if hasExpression(value) {
			out[lower] = value
			continue
		}
		if err := p.accepts(value); err != nil {
			return nil, err
		}
		out[lower] = value
	}
	for _, lower := range sortedKeys(declared) {
		p := declared[lower]
		if _, ok := out[lower]; ok {
			continue
		}
		if !p.optional {
			return nil, fail(400, "MissingPolicyParameter", "The policy '%s' needs a value for the parameter '%s'.", owner, p.name)
		}
		out[lower] = p.fallback
	}
	return out, nil
}

func hasExpression(value any) bool {
	switch v := value.(type) {
	case string:
		return isExpression(v)
	case []any:
		return slices.ContainsFunc(v, hasExpression)
	case map[string]any:
		for _, item := range v {
			if hasExpression(item) {
				return true
			}
		}
	}
	return false
}

// policySubject is the resource that rules are evaluated against.
type policySubject struct {
	content    map[string]any // the request, with id, name and type
	bt         *boundType
	key        string
	fullName   string
	group      map[string]any
	apiVersion string
	now        time.Time
}

// policyFrame is one enclosing count of a "where" condition.
type policyFrame struct {
	name  string
	value any
}

// policyCase evaluates one rule against one resource.
type policyCase struct {
	e          *Engine
	budget     *expression.Budget
	subject    *policySubject
	parameters map[string]any
	fields     map[string]policyField // of the rule
	identity   map[string]any         // the value of policy()
	frames     []policyFrame
	// pins fixes the member of an array that a field count is at, by path.
	pins  map[string]int
	loops int
	trace []any
}

func (c *policyCase) scope() *expression.Scope {
	return &expression.Scope{Budget: c.budget, Library: expression.TemplateLibrary, Host: c.function}
}

// resolve evaluates the expressions inside a compiled value.
func (c *policyCase) resolve(value any) (any, error) {
	if err := c.budget.Step(1); err != nil {
		return nil, err
	}
	switch v := value.(type) {
	case *expression.Node:
		return c.scope().Eval(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			var err error
			if out[i], err = c.resolve(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := map[string]any{}
		for _, name := range sortedKeys(v) {
			var err error
			if out[name], err = c.resolve(v[name]); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return value, nil
}

// holds evaluates a condition and stops as soon as its result is known.
func (c *policyCase) holds(t *policyTest) (bool, error) {
	if err := c.budget.Step(1); err != nil {
		return false, err
	}
	switch t.kind {
	case "not":
		inner, err := c.holds(t.inner[0])
		return !inner, err
	case "allof", "anyof":
		for _, inner := range t.inner {
			result, err := c.holds(inner)
			if err != nil || result == (t.kind == "anyof") {
				return result, err
			}
		}
		return t.kind == "allof", nil
	}
	target, err := c.resolve(t.target)
	if err != nil {
		return false, err
	}
	var actual any
	result := true
	switch t.kind {
	case "field":
		field, err := c.named(t.operand)
		if err != nil {
			return false, err
		}
		values, err := c.values(field)
		if err != nil {
			return false, err
		}
		if field.location {
			if target, err = c.locations(target); err != nil {
				return false, err
			}
		}
		// A field that selects several values must satisfy the condition
		// with each of them.
		for _, value := range values {
			actual = value
			if result, err = c.compare(t.operator, value, target); err != nil || !result {
				return false, err
			}
		}
	case "value":
		if actual, err = c.resolve(t.operand); err == nil {
			result, err = c.compare(t.operator, actual, target)
		}
	case "count":
		var n int64
		if n, err = c.counted(t); err == nil {
			actual = n
			result, err = c.compare(t.operator, n, target)
		}
	}
	if err == nil && result {
		c.record(t, actual, target)
	}
	return result, err
}

// record keeps the conditions that held, as evaluation details show them.
func (c *policyCase) record(t *policyTest, actual, target any) {
	if len(c.frames) > 0 || len(c.trace) >= 8 {
		return
	}
	source := strings.ToValidUTF8(t.source[:min(len(t.source), policyFieldLength)], "")
	entry := map[string]any{"result": "True", "expressionKind": strings.ToUpper(t.kind[:1]) + t.kind[1:], "expression": source, "operator": t.operator}
	if t.kind == "field" {
		entry["path"] = source
	}
	for name, value := range map[string]any{"expressionValue": actual, "targetValue": target} {
		budget := expression.NewBudget(context.Background(), time.Second, 64, 256)
		if budget.Measure(value) == nil {
			entry[name] = value
		}
	}
	c.trace = append(c.trace, entry)
}

// locations normalizes the strings that a location is compared with.
func (c *policyCase) locations(target any) (any, error) {
	if err := c.budget.Step(1); err != nil {
		return nil, err
	}
	switch v := target.(type) {
	case string:
		return normalizeLocation(v), nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			var err error
			if out[i], err = c.locations(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return target, nil
}

// compare applies one operator. A missing value equals nothing.
func (c *policyCase) compare(operator string, actual, target any) (bool, error) {
	if positive, negated := strings.CutPrefix(operator, "not"); negated {
		result, err := c.compare(positive, actual, target)
		return !result, err
	}
	if err := c.budget.Step(1); err != nil {
		return false, err
	}
	switch operator {
	case "equals":
		return c.same(actual, target)
	case "in":
		list, ok := target.([]any)
		if !ok {
			return false, expression.Errorf("The 'in' condition needs an array.")
		}
		return c.among(actual, list)
	case "exists":
		want, ok := policyTruth(target)
		if !ok {
			return false, expression.Errorf("The 'exists' condition needs true or false.")
		}
		return want == (actual != nil), nil
	case "containskey":
		key, err := c.budget.String(target)
		if err != nil {
			return false, err
		}
		object, _ := actual.(map[string]any)
		if err := c.budget.Step(len(object) / 32); err != nil {
			return false, err
		}
		_, found := expression.Property(object, key)
		return found, nil
	case "less", "lessorequals", "greater", "greaterorequals":
		return c.ordered(operator, actual, target)
	}
	if list, ok := actual.([]any); ok && operator == "contains" {
		return c.among(target, list)
	}
	if actual == nil {
		return false, nil
	}
	have, err := c.budget.String(actual)
	if err != nil {
		return false, err
	}
	want, err := c.budget.String(target)
	if err != nil {
		return false, err
	}
	if err := c.budget.Step((len(have) + len(want)) / 64); err != nil {
		return false, err
	}
	switch operator {
	case "contains":
		return c.budget.Contains(strings.ToLower(have), strings.ToLower(want))
	case "like":
		if strings.Count(want, "*") > 1 {
			return false, expression.Errorf("The 'like' condition allows one '*'.")
		}
		return c.budget.Like(have, want, false)
	case "matchinsensitively":
		have, want = strings.ToLower(have), strings.ToLower(want)
	}
	return matchesPattern([]rune(have), []rune(want)), nil
}

// matchesPattern compares with "#" for a digit, "?" for a letter and "." for
// any character.
func matchesPattern(text, pattern []rune) bool {
	if len(text) != len(pattern) {
		return false
	}
	for i, p := range pattern {
		r := text[i]
		letter := r|0x20 >= 'a' && r|0x20 <= 'z'
		if !(p == '.' || p == '#' && r >= '0' && r <= '9' || p == '?' && letter || p != '#' && p != '?' && p == r) {
			return false
		}
	}
	return true
}

func scalar(value any) bool {
	switch value.(type) {
	case nil, []any, map[string]any:
		return false
	}
	return true
}

// same compares scalars by their text without case, as "true" and true.
func (c *policyCase) same(x, y any) (bool, error) {
	if !scalar(x) || !scalar(y) {
		return c.budget.Equal(x, y)
	}
	a, err := c.budget.String(x)
	if err != nil {
		return false, err
	}
	b, err := c.budget.String(y)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(a, b), c.budget.Step(min(len(a), len(b)) / 64)
}

func (c *policyCase) among(value any, list []any) (bool, error) {
	for _, item := range list {
		if err := c.budget.Step(1); err != nil {
			return false, err
		}
		if same, err := c.same(value, item); err != nil || same {
			return same, err
		}
	}
	return false, nil
}

func (c *policyCase) ordered(operator string, actual, target any) (bool, error) {
	if actual == nil {
		return false, nil
	}
	order := 0
	x, xNumber := policyNumber(actual)
	y, yNumber := policyNumber(target)
	a, aText := actual.(string)
	b, bText := target.(string)
	switch {
	case xNumber && yNumber:
		order = int(math.Copysign(1, x-y))
		if x == y {
			order = 0
		}
	case aText && bText:
		if err := c.budget.Step(min(len(a), len(b)) / 64); err != nil {
			return false, err
		}
		from, first := expression.ParseDate(a)
		to, second := expression.ParseDate(b)
		if order = from.Compare(to); first != nil || second != nil {
			order = strings.Compare(strings.ToLower(a), strings.ToLower(b))
		}
	default:
		return false, expression.Errorf("The condition '%s' compares values of different types.", operator)
	}
	switch operator {
	case "less":
		return order < 0, nil
	case "lessorequals":
		return order <= 0, nil
	case "greater":
		return order > 0, nil
	}
	return order >= 0, nil
}

// counted evaluates a count expression.
func (c *policyCase) counted(t *policyTest) (int64, error) {
	var n int64
	once := func(frame policyFrame) error {
		if len(t.inner) == 0 {
			n++
			return c.budget.Step(1)
		}
		c.frames = append(c.frames, frame)
		held, err := c.holds(t.inner[0])
		c.frames = c.frames[:len(c.frames)-1]
		if held {
			n++
		}
		return err
	}
	if t.index != "" {
		value, err := c.resolve(t.array)
		if err != nil {
			return 0, err
		}
		list, ok := value.([]any)
		outer := max(c.loops, 1)
		if !ok || outer*len(list) > policyIterations {
			return 0, expression.Errorf("A value count needs an array and at most %d iterations.", policyIterations)
		}
		defer func(before int) { c.loops = before }(c.loops)
		c.loops = outer * len(list)
		for _, item := range list {
			if err := once(policyFrame{t.index, item}); err != nil {
				return 0, err
			}
		}
		return n, nil
	}
	field, err := c.named(t.operand)
	if err != nil {
		return 0, err
	}
	picks, err := c.choose(field)
	if err != nil {
		return 0, err
	}
	defer func(before map[string]int) { c.pins = before }(c.pins)
	outer := c.pins
	for _, p := range picks {
		c.pins = map[string]int{}
		for path, at := range outer {
			c.pins[path] = at
		}
		for path, at := range p.at {
			c.pins[path] = at
		}
		if err := once(policyFrame{field.name, p.value}); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// function returns the functions that only policy rules have.
func (c *policyCase) function(name string) *expression.Function {
	switch name {
	case "parameters":
		return hostFunction(1, 1, func(args []any) (any, error) {
			name, err := argument(args[0], "parameter name")
			if err != nil {
				return nil, err
			}
			if err := c.budget.Grow(len(name)); err != nil {
				return nil, err
			}
			value, ok := c.parameters[strings.ToLower(name)]
			if !ok {
				return nil, expression.Errorf("The named policy parameter is not declared.")
			}
			return value, nil
		})
	case "field":
		return hostFunction(1, 1, func(args []any) (any, error) {
			field, err := c.named(args[0])
			if err != nil {
				return nil, err
			}
			return c.fieldValue(field)
		})
	case "current":
		return hostFunction(0, 1, c.current)
	case "resourcegroup":
		return hostFunction(0, 0, func([]any) (any, error) { return c.subject.group, nil })
	case "subscription":
		return hostFunction(0, 0, func([]any) (any, error) { return c.e.subscriptionValue(), nil })
	case "utcnow":
		return hostFunction(0, 1, func(args []any) (any, error) {
			format := "yyyy-MM-ddTHH:mm:ss.fffffffZ"
			if len(args) == 1 {
				format, _ = args[0].(string)
			}
			return expression.FormatDate(c.subject.now, format)
		})
	case "adddays":
		return hostFunction(2, 2, func(args []any) (any, error) {
			stamp, err := argument(args[0], "date")
			if err != nil {
				return nil, err
			}
			from, err := expression.ParseDate(stamp)
			if err != nil {
				return nil, err
			}
			days, ok := args[1].(int64)
			if !ok || days < -3650000 || days > 3650000 {
				return nil, expression.Errorf("The number of days must be an integer within 3,650,000 days.")
			}
			return expression.FormatDate(from.UTC().AddDate(0, 0, int(days)), "yyyy-MM-ddTHH:mm:ss.fffffffZ")
		})
	case "requestcontext":
		return hostFunction(0, 0, func([]any) (any, error) { return map[string]any{"apiVersion": c.subject.apiVersion}, nil })
	case "policy":
		return hostFunction(0, 0, func([]any) (any, error) { return c.identity, nil })
	case "iprangecontains":
		return hostFunction(2, 2, func(args []any) (any, error) {
			low, high, err := addressRange(args[0])
			if err != nil {
				return nil, err
			}
			from, to, err := addressRange(args[1])
			if err != nil {
				return nil, err
			}
			if low.BitLen() != from.BitLen() {
				return nil, expression.Errorf("The IP ranges belong to different address families.")
			}
			return low.Compare(from) <= 0 && to.Compare(high) <= 0, nil
		})
	}
	return nil
}

// addressRange reads an address, a CIDR range or "first-last".
func addressRange(value any) (netip.Addr, netip.Addr, error) {
	text, err := argument(value, "IP range")
	if err == nil && len(text) > 100 {
		err = expression.Errorf("The IP range is too long.")
	}
	if err != nil {
		return netip.Addr{}, netip.Addr{}, err
	}
	if prefix, err := netip.ParsePrefix(text); err == nil {
		raw := prefix.Masked().Addr().AsSlice()
		for i := prefix.Bits(); i < len(raw)*8; i++ {
			raw[i/8] |= 0x80 >> (i % 8)
		}
		last, _ := netip.AddrFromSlice(raw)
		return prefix.Masked().Addr(), last, nil
	}
	from, to, isRange := strings.Cut(text, "-")
	if !isRange {
		to = from
	}
	first, failure := netip.ParseAddr(strings.TrimSpace(from))
	last, other := netip.ParseAddr(strings.TrimSpace(to))
	if errors.Join(failure, other) != nil || first.BitLen() != last.BitLen() || last.Less(first) {
		return first, last, expression.Errorf("The value is not an IP address or a range of them.")
	}
	return first, last, nil
}

// current returns the member that an enclosing count is at.
func (c *policyCase) current(args []any) (any, error) {
	if len(c.frames) == 0 || len(args) == 0 && len(c.frames) > 1 {
		return nil, expression.Errorf("The function 'current' needs a count around it, and a name when counts are nested.")
	}
	if len(args) == 0 {
		return c.frames[0].value, nil
	}
	name, err := argument(args[0], "index name")
	if err != nil {
		return nil, err
	}
	for i := len(c.frames) - 1; i >= 0; i-- {
		if strings.EqualFold(c.frames[i].name, name) {
			return c.frames[i].value, nil
		}
	}
	if !strings.Contains(name, "[*]") {
		return nil, expression.Errorf("No enclosing count has that name.")
	}
	field, err := c.named(name)
	if err != nil {
		return nil, err
	}
	picks, err := c.choose(field)
	if err != nil {
		return nil, err
	}
	// Without a free array left in the path, the member is a single value.
	free := false
	path := ""
	for _, step := range field.steps {
		path += "." + strings.ToLower(step.name)
		if step.each {
			path += "[*]"
			_, pinned := c.pins[path]
			free = free || !pinned
		}
	}
	if free || len(picks) != 1 {
		return listed(picks), nil
	}
	return picks[0].value, nil
}
