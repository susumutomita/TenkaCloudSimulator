package arm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

// Bounds of one template. The counts other than resources are the official
// template limits; Azure allows 800 resources.
const (
	maxTemplateParameters = 256
	maxTemplateVariables  = 256
	maxTemplateOutputs    = 64
	maxTemplateResources  = 100
	maxCopyCount          = 800
	maxChildLevels        = 5
	maxTemplateName       = 1024
)

// Everything known before the deployment shares one budget, so a template that
// needs more is refused before the first write. Each resource body that uses
// reference(), and the outputs, then have a budget of their own.
const (
	evaluationTime = 5 * time.Second
	rehearsalTime  = 10 * time.Second // of all rounds, in which every resource may be written again
	templateSteps  = 100000
	templateText   = 4 << 20
	lateSteps      = 20000
	lateText       = 1 << 20
)

// errDeferred reports an expression that needs the state of a resource before
// any resource is deployed.
var errDeferred = errors.New("the expression is evaluated during the deployment")

// errPending reports that a body needs a resource that an earlier step of the
// rehearsed deployment has yet to write.
var errPending = errors.New("the expression is evaluated in a later round")

// deferred stands for such an expression in an evaluated value.
type deferred struct {
	text string
	node *expression.Node
	at   *site
}

func invalidTemplate(format string, args ...any) error {
	return fail(400, "InvalidTemplate", "Deployment template validation failed: '"+format+"'.", args...)
}

// language reports a fault of an expression as a template error and leaves
// errors of the simulator's state unchanged.
func language(err error, format string, args ...any) error {
	var fault *expression.Error
	if errors.As(err, &fault) {
		return fail(400, "InvalidTemplate", "Unable to process template language expressions for %s. '%s'", fmt.Sprintf(format, args...), fault.Message)
	}
	return err
}

type templateParameter struct {
	name   string
	kind   string
	secure bool
	value  any
}

// output shows a parameter or an output as responses do: a secure value is
// never returned or stored.
func (p templateParameter) output() map[string]any {
	if p.secure {
		return map[string]any{"type": p.kind}
	}
	return map[string]any{"type": p.kind, "value": p.value}
}

type userFunction struct {
	parameters []string
	kinds      []string
	output     any
	kind       string
}

// planned is one resource instance of a template.
type planned struct {
	symbol   string // symbolic name in languageVersion 2.0
	loop     string // copy loop name
	index    int
	source   map[string]any
	site     *site
	bound    *bound // the create-or-update operation of its type
	names    []string
	name     string
	id       string
	version  string
	body     map[string]any // may hold deferred expressions
	late     []*deferred    // those expressions
	data     []byte         // the body as its provider receives it
	fault    error          // of a deferred expression
	secret   bool           // the body uses a secure parameter
	after    []int
	skipped  bool // its condition is false
	existing bool
}

// settled reports whether the body needs no more evaluation.
func (p *planned) settled() bool { return p.data != nil || p.fault != nil }

func (p *planned) key() string { return strings.ToLower(p.id) }

// deployment evaluates one template for one resource group. No evaluation may
// run inside a transaction, because the simulator has one database connection.
type deployment struct {
	q          *request
	ctx        context.Context
	name       string
	mode       string
	template   map[string]any
	public     map[string]any // the template without secure values
	hash       string
	symbolic   bool
	level      string // validationLevel
	group      map[string]any
	budget     *expression.Budget
	parameters map[string]templateParameter // by lower-case name
	variables  map[string]*variable
	functions  map[string]*userFunction
	resources  []*planned
	order      []int
	names      map[string][]int // instances by lower-case name, as index says
	loops      map[string][]int // instances by lower-case copy loop name
	outputs    []templateOutput
	results    map[string]any // the outputs as responses show them
	parsed     map[string]*expression.Node

	until     time.Time       // when a rehearsal ends at the latest
	open      []*deferred     // every deferred expression so far
	secret    bool            // a secure parameter was read
	running   bool            // reference() reads resources
	seen      map[string]row  // resources that reference() read for this body
	rehearsed map[string]row  // resources that a rehearsal wrote before this body
	pending   map[string]bool // those that it has yet to write before this body
}

type variable struct {
	value  any
	loop   map[string]any // the copy entry that defines it
	busy   bool
	done   bool
	secret bool
	result any
}

type templateOutput struct {
	name  string
	kind  string
	value any // may hold deferred expressions
}

// site is the place an expression stands in: it decides the loops, parameters
// and functions the expression may use.
type site struct {
	loop     string           // resource loop
	copies   map[string]int64 // current index by lower-case loop name
	static   bool             // reference() is not allowed
	defaults bool             // parameter default value: utcNow and newGuid
	private  map[string]any   // parameters of a user-defined function
}

func (s *site) with(loop string, index int) *site {
	next := *s
	next.copies = map[string]int64{}
	for name, value := range s.copies {
		next.copies[name] = value
	}
	next.copies[strings.ToLower(loop)] = int64(index)
	return &next
}

// fixed is the same place where reference() is not allowed.
func (s *site) fixed() *site {
	next := *s
	next.static = true
	return &next
}

var contentVersion = regexp.MustCompile(`^\d{1,9}(\.\d{1,9}){3}$`)

// distinct refuses two members whose names differ only in case, because the
// language would read either.
func distinct(object map[string]any, where string) error {
	seen := map[string]bool{}
	for _, name := range sortedKeys(object) {
		lower := strings.ToLower(name)
		if seen[lower] {
			return invalidTemplate("The %s has the member '%s' twice, in different case", where, name)
		}
		seen[lower] = true
	}
	return nil
}

// members refuses an object member that the language does not define here or
// the simulator does not support.
func members(object map[string]any, where string, allowed ...string) error {
	if err := distinct(object, where); err != nil {
		return err
	}
	for _, name := range sortedKeys(object) {
		if !equalsAny(name, allowed...) {
			return invalidTemplate("The %s has the member '%s', which is unknown or not supported by the simulator", where, name)
		}
	}
	return nil
}

func section(object map[string]any, name string) (map[string]any, error) {
	value, ok := expression.Property(object, name)
	if !ok || value == nil {
		return map[string]any{}, nil
	}
	out, ok := value.(map[string]any)
	if !ok {
		return nil, invalidTemplate("The template property '%s' must be an object", name)
	}
	return out, distinct(out, "template property '"+name+"'")
}

// load reads the declarations of the template and the supplied parameters.
func (d *deployment) load(supplied map[string]any) error {
	t := d.template
	if err := members(t, "template", "$schema", "contentVersion", "languageVersion", "metadata", "parameters", "variables", "functions", "resources", "outputs"); err != nil {
		return err
	}
	schema, _ := expression.Property(t, "$schema")
	address, _ := schema.(string)
	if !strings.Contains(strings.ToLower(address), "/deploymenttemplate.json") {
		return invalidTemplate("The template $schema '%s' is not a resource group deployment template schema", sourceText(address))
	}
	version, _ := expression.Property(t, "contentVersion")
	if text, _ := version.(string); !contentVersion.MatchString(text) {
		return invalidTemplate("The template contentVersion must have the form 1.0.0.0")
	}
	if value, ok := expression.Property(t, "languageVersion"); ok && value != "1.0" && value != "2.0" {
		return invalidTemplate("The template languageVersion '%s' is not supported by the simulator", sourceText(value))
	}
	if err := d.loadFunctions(); err != nil {
		return err
	}
	if err := d.loadVariables(); err != nil {
		return err
	}
	return d.loadParameters(supplied)
}

func (d *deployment) loadFunctions() error {
	d.functions = map[string]*userFunction{}
	value, _ := expression.Property(d.template, "functions")
	if value == nil {
		return nil
	}
	namespaces, ok := value.([]any)
	if !ok {
		return invalidTemplate("The template property 'functions' must be an array")
	}
	for _, entry := range namespaces {
		namespace, ok := entry.(map[string]any)
		if !ok {
			return invalidTemplate("Every entry of the template property 'functions' must be an object")
		}
		prefix, _ := expression.Property(namespace, "namespace")
		list, err := section(namespace, "members")
		if err != nil {
			return err
		}
		for _, name := range sortedKeys(list) {
			definition, _ := list[name].(map[string]any)
			output, err := section(definition, "output")
			if err != nil {
				return err
			}
			kind, _ := expression.Property(output, "type")
			f := &userFunction{output: output["value"]}
			if f.kind, ok = templateKind(kind); !ok || prefix == nil {
				return invalidTemplate("The user-defined function '%s' needs a namespace and an output type", name)
			}
			parameters, _ := expression.Property(definition, "parameters")
			declared, _ := parameters.([]any)
			for _, item := range declared {
				parameter, _ := item.(map[string]any)
				label, _ := parameter["name"].(string)
				kind, known := templateKind(parameter["type"])
				if label == "" || !known {
					return invalidTemplate("The user-defined function '%s' has a parameter without a name or type", name)
				}
				f.parameters, f.kinds = append(f.parameters, label), append(f.kinds, kind)
			}
			d.functions[strings.ToLower(fmt.Sprint(prefix)+"."+name)] = f
		}
	}
	return nil
}

func (d *deployment) loadVariables() error {
	d.variables = map[string]*variable{}
	declared, err := section(d.template, "variables")
	if err != nil {
		return err
	}
	for name, value := range declared {
		if strings.EqualFold(name, "copy") {
			loops, ok := value.([]any)
			if !ok {
				return invalidTemplate("The variable 'copy' must be an array of loops")
			}
			for _, item := range loops {
				loop, _ := item.(map[string]any)
				label, _ := member(loop, "name").(string)
				if label == "" {
					return invalidTemplate("A copy loop of the template variables has no name")
				}
				if err := d.declareVariable(label, &variable{loop: loop}); err != nil {
					return err
				}
			}
			continue
		}
		if err := d.declareVariable(name, &variable{value: value}); err != nil {
			return err
		}
	}
	if len(d.variables) > maxTemplateVariables {
		return invalidTemplate("The number of template variables limit exceeded. Limit: %d and actual: %d", maxTemplateVariables, len(d.variables))
	}
	return nil
}

func (d *deployment) declareVariable(name string, v *variable) error {
	lower := strings.ToLower(name)
	if d.variables[lower] != nil {
		return invalidTemplate("The template variable '%s' is defined twice", name)
	}
	d.variables[lower] = v
	return nil
}

var templateKinds = map[string]string{"string": "String", "securestring": "SecureString", "int": "Int", "bool": "Bool", "object": "Object", "secureobject": "SecureObject", "array": "Array"}

func templateKind(value any) (string, bool) {
	text, _ := value.(string)
	kind, ok := templateKinds[strings.ToLower(text)]
	return kind, ok
}

// matches reports whether a value has a declared template type.
func matches(kind string, value any) bool {
	switch value.(type) {
	case string:
		return kind == "String" || kind == "SecureString"
	case int64:
		return kind == "Int"
	case bool:
		return kind == "Bool"
	case map[string]any:
		return kind == "Object" || kind == "SecureObject"
	case []any:
		return kind == "Array"
	}
	return false
}

func (d *deployment) loadParameters(supplied map[string]any) error {
	d.parameters = map[string]templateParameter{}
	declared, err := section(d.template, "parameters")
	if err != nil {
		return err
	}
	names := sortedKeys(declared)
	if len(names) > maxTemplateParameters {
		return invalidTemplate("The number of template parameters limit exceeded. Limit: %d and actual: %d", maxTemplateParameters, len(names))
	}
	if err := distinct(supplied, "deployment parameters"); err != nil {
		return err
	}
	d.public = withoutSecrets(d.template, declared)
	var unknown []string
	for _, name := range sortedKeys(supplied) {
		if _, ok := expression.Property(declared, name); !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return invalidTemplate("The template parameters '%s' in the parameters file are not valid; they are not present in the original template and can therefore not be provided at deployment time. The only supported parameters for this template are '%s'. Please see https://aka.ms/arm-pass-parameter-values for usage details.",
			strings.Join(unknown, ", "), strings.Join(names, ", "))
	}
	// A default value may use other parameters, so supplied values come first
	// and defaults are evaluated until no more can be.
	pending := []string{}
	for _, name := range names {
		declaration, ok := declared[name].(map[string]any)
		if !ok {
			return invalidTemplate("The template parameter '%s' must be an object", name)
		}
		if err := members(declaration, "template parameter '"+name+"'", "type", "defaultValue", "allowedValues", "minValue", "maxValue", "minLength", "maxLength", "metadata", "nullable"); err != nil {
			return err
		}
		if _, ok := templateKind(declaration["type"]); !ok {
			return invalidTemplate("The template parameter '%s' has the unsupported type '%s'", name, sourceText(declaration["type"]))
		}
		entry, given := expression.Property(supplied, name)
		if !given {
			pending = append(pending, name)
			continue
		}
		argument, _ := entry.(map[string]any)
		value, ok := argument["value"]
		if !ok || len(argument) != 1 {
			return invalidTemplate("The template parameter '%s' must have exactly a 'value'; Key Vault references and parameter expressions are not supported by the simulator", name)
		}
		if err := d.setParameter(name, declaration, value); err != nil {
			return err
		}
	}
	for len(pending) > 0 {
		var waiting []string
		var failure error
		for _, name := range pending {
			declaration := declared[name].(map[string]any)
			value, ok := expression.Property(declaration, "defaultValue")
			if !ok {
				if declaration["nullable"] == true {
					kind, _ := templateKind(declaration["type"])
					d.parameters[strings.ToLower(name)] = templateParameter{name: name, kind: kind}
					continue
				}
				return invalidTemplate("The value for the template parameter '%s' at line '1' and column '1' is not provided. Please see https://aka.ms/arm-create-parameter-file for usage details.", name)
			}
			value, err := d.evaluate(value, &site{defaults: true, static: true})
			var fault *expression.Error
			if errors.As(err, &fault) {
				waiting, failure = append(waiting, name), language(err, "the default value of the template parameter '%s'", name)
				continue
			}
			if err != nil {
				return err
			}
			if err := d.setParameter(name, declaration, value); err != nil {
				return err
			}
		}
		if len(waiting) == len(pending) {
			return failure
		}
		pending = waiting
	}
	return nil
}

// setParameter checks a value against its declaration.
func (d *deployment) setParameter(name string, declaration map[string]any, value any) error {
	kind, _ := templateKind(declaration["type"])
	p := templateParameter{name: name, kind: kind, secure: strings.HasPrefix(kind, "Secure"), value: value}
	refused := func(reason string, args ...any) error {
		return invalidTemplate("The provided value for the template parameter '%s' is not valid. %s Please see https://aka.ms/arm-parameter-file for usage details.", name, fmt.Sprintf(reason, args...))
	}
	// A value can share members and be far larger than its expression, and
	// responses and records write it out.
	if err := d.budget.Measure(value); err != nil {
		return language(err, "the template parameter '%s'", name)
	}
	if value == nil && declaration["nullable"] == true {
		d.parameters[strings.ToLower(name)] = p
		return nil
	}
	if !matches(kind, value) {
		return refused("Expected a value of type '%s'.", kind)
	}
	if allowed, ok := expression.Property(declaration, "allowedValues"); ok {
		list, _ := allowed.([]any)
		candidates := []any{value}
		if items, ok := value.([]any); ok {
			candidates = items
		}
		for _, candidate := range candidates {
			found := false
			for _, item := range list {
				same, err := d.budget.Equal(item, candidate)
				if err != nil {
					return language(err, "the template parameter '%s'", name)
				}
				if found = same; found {
					break
				}
			}
			if !found {
				return refused("The parameter value is not part of the allowed value(s).")
			}
		}
	}
	size, sized := int64(0), true
	switch v := value.(type) {
	case string:
		size = int64(utf8.RuneCountInString(v))
	case []any:
		size = int64(len(v))
	default:
		sized = false
	}
	number, isNumber := value.(int64)
	for _, bound := range []struct {
		member  string
		applies bool
		actual  int64
		low     bool
	}{{"minValue", isNumber, number, true}, {"maxValue", isNumber, number, false}, {"minLength", sized, size, true}, {"maxLength", sized, size, false}} {
		limit, ok := expression.Property(declaration, bound.member)
		if !ok {
			continue
		}
		n, isInteger := limit.(int64)
		if !isInteger || !bound.applies {
			return invalidTemplate("The template parameter '%s' has an invalid %s", name, bound.member)
		}
		if bound.low && bound.actual < n || !bound.low && bound.actual > n {
			return refused("The parameter violates %s '%d'.", bound.member, n)
		}
	}
	d.parameters[strings.ToLower(name)] = p
	return nil
}

// isExpression reports whether a template string is an expression. "[[" at
// the start stands for a literal "[".
func isExpression(text string) bool {
	return strings.HasPrefix(text, "[") && strings.HasSuffix(text, "]") && !strings.HasPrefix(text, "[[")
}

// parse returns the syntax tree of an expression string, kept for repeated
// evaluation in loops and during the deployment.
func (d *deployment) parse(text string) (*expression.Node, error) {
	if node := d.parsed[text]; node != nil {
		return node, nil
	}
	node, err := expression.Parse(text[1:len(text)-1], expression.Template)
	if err == nil {
		d.parsed[text] = node
	}
	return node, err
}

func (d *deployment) scope(at *site) *expression.Scope {
	return &expression.Scope{Budget: d.budget, Library: expression.TemplateLibrary, Host: func(name string) *expression.Function { return d.function(name, at) }}
}

// text evaluates a template string.
func (d *deployment) text(text string, at *site) (any, error) {
	if !isExpression(text) {
		if strings.HasPrefix(text, "[[") {
			text = text[1:]
		}
		return text, nil
	}
	node, err := d.parse(text)
	if err != nil {
		return nil, err
	}
	value, err := d.scope(at).Eval(node)
	if errors.Is(err, errDeferred) {
		// What-if shows the text in place of each value that is not known yet.
		if err := d.budget.Grow(len(text)); err != nil {
			return nil, err
		}
		late := &deferred{text, node, at}
		d.open = append(d.open, late)
		return late, nil
	}
	return value, err
}

// evaluate replaces every expression inside a template value and expands the
// copy loops of its objects.
func (d *deployment) evaluate(value any, at *site) (any, error) {
	if err := d.budget.Step(1); err != nil {
		return nil, err
	}
	switch v := value.(type) {
	case string:
		return d.text(v, at)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			evaluated, err := d.evaluate(item, at)
			if err != nil {
				return nil, err
			}
			out[i] = evaluated
		}
		return out, nil
	case map[string]any:
		out := map[string]any{}
		for _, key := range sortedKeys(v) {
			if loops, ok := v[key].([]any); ok && strings.EqualFold(key, "copy") {
				for _, item := range loops {
					loop, ok := item.(map[string]any)
					label, _ := member(loop, "name").(string)
					if !ok || label == "" {
						return nil, expression.Errorf("A copy loop of a property has no name.")
					}
					list, err := d.loop(label, loop, at)
					if err != nil {
						return nil, err
					}
					out[label] = list
				}
				continue
			}
			name, err := d.text(key, at)
			if err != nil {
				return nil, err
			}
			label, ok := name.(string)
			if !ok {
				return nil, expression.Errorf("The property name '%s' must evaluate to a string before the deployment.", key)
			}
			if out[label], err = d.evaluate(v[key], at); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return value, nil
}

// iterations evaluates the count of a copy loop.
func (d *deployment) iterations(label string, count any, at *site) (int, error) {
	value, err := d.evaluate(count, at.fixed())
	if err != nil {
		return 0, err
	}
	n, ok := value.(int64)
	if !ok || n < 0 || n > maxCopyCount {
		return 0, expression.Errorf("The count of the copy loop '%s' must be an integer from 0 to %d.", label, maxCopyCount)
	}
	return int(n), nil
}

// loop evaluates the input of a copy loop once for each iteration.
func (d *deployment) loop(label string, loop map[string]any, at *site) ([]any, error) {
	if err := members(loop, "copy loop '"+label+"'", "name", "count", "input"); err != nil {
		return nil, err
	}
	n, err := d.iterations(label, member(loop, "count"), at)
	if err != nil {
		return nil, err
	}
	out := make([]any, n)
	for i := range out {
		if out[i], err = d.evaluate(loop["input"], at.with(label, i)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// known evaluates a value that must be known before the deployment starts.
func (d *deployment) known(what string, value any, at *site) (any, error) {
	out, err := d.evaluate(value, at.fixed())
	return out, language(err, "%s", what)
}

// sourceText is the text of the template that stands for a value, which errors
// repeat in place of the value, because a value can hold a secret.
func sourceText(value any) string {
	text, ok := value.(string)
	if !ok {
		return "(not a string)"
	}
	if len(text) > 256 {
		text = strings.ToValidUTF8(text[:256], "") + "..."
	}
	return text
}

// templateMembers are the members of a resource that ARM itself consumes.
var templateMembers = []string{"type", "apiVersion", "name", "dependsOn", "condition", "copy", "comments", "metadata", "resources", "existing"}

func member(resource map[string]any, name string) any {
	value, _ := expression.Property(resource, name)
	return value
}

// expand turns the declared resources into instances in a deployable order.
func (d *deployment) expand() error {
	value, _ := expression.Property(d.template, "resources")
	switch declared := value.(type) {
	case []any:
		for _, item := range declared {
			if err := d.declare(item, "", nil, 0, &site{}); err != nil {
				return err
			}
		}
	case map[string]any:
		if version, _ := expression.Property(d.template, "languageVersion"); version != "2.0" {
			return invalidTemplate("Resources with symbolic names need languageVersion 2.0")
		}
		d.symbolic = true
		for _, symbol := range sortedKeys(declared) {
			if err := d.declare(declared[symbol], symbol, nil, 0, &site{}); err != nil {
				return err
			}
		}
	default:
		return invalidTemplate("The template property 'resources' is required")
	}
	seen := map[string]bool{}
	for _, p := range d.resources {
		if p.skipped || p.existing {
			continue
		}
		if seen[p.key()] {
			return invalidTemplate("The resource '%s' at line '1' and column '1' is defined multiple times in a template. Please see https://aka.ms/arm-syntax-resources for usage details.", p.id)
		}
		seen[p.key()] = true
	}
	d.index()
	for i, p := range d.resources {
		if err := d.dependencies(i, p); err != nil {
			return err
		}
	}
	return d.sort()
}

// declare adds the instances of one declared resource and of its children.
func (d *deployment) declare(item any, symbol string, parent *planned, level int, at *site) error {
	resource, ok := item.(map[string]any)
	if !ok || level >= maxChildLevels {
		return invalidTemplate("Every template resource must be an object, and child resources nest at most %d levels", maxChildLevels)
	}
	declared := member(resource, "copy")
	if declared == nil {
		return d.instance(resource, symbol, "", 0, parent, level, at)
	}
	loop, ok := declared.(map[string]any)
	if !ok {
		return invalidTemplate("The copy loop of a resource must be an object")
	}
	if parent != nil {
		return invalidTemplate("A copy loop is not supported for a child resource inside its parent")
	}
	if err := members(loop, "resource copy loop", "name", "count", "mode", "batchSize"); err != nil {
		return err
	}
	label, _ := member(loop, "name").(string)
	if label == "" {
		return invalidTemplate("A resource copy loop has no name")
	}
	n, err := d.iterations(label, member(loop, "count"), at)
	if err != nil {
		return language(err, "the copy loop '%s'", label)
	}
	mode, isText := member(loop, "mode").(string)
	size, isNumber := member(loop, "batchSize").(int64)
	switch {
	case member(loop, "mode") != nil && !(isText && equalsAny(mode, "serial", "parallel")):
		return invalidTemplate("The mode of the copy loop '%s' must be serial or parallel", label)
	case member(loop, "batchSize") != nil && !isNumber:
		return invalidTemplate("The batchSize of the copy loop '%s' must be an integer", label)
	}
	batch := n
	if strings.EqualFold(mode, "serial") {
		batch = 1
		if isNumber {
			batch = int(size)
		}
		if batch < 1 || batch > max(n, 1) {
			return invalidTemplate("The batchSize of the copy loop '%s' must be from 1 to its count", label)
		}
	}
	first := len(d.resources)
	for i := 0; i < n; i++ {
		inner := at.with(label, i)
		inner.loop = strings.ToLower(label)
		start := len(d.resources)
		if err := d.instance(resource, symbol, label, i, nil, level, inner); err != nil {
			return err
		}
		if i >= batch {
			// A batch waits for every resource of the batches before it.
			for before := first; before < start && d.resources[before].index < i/batch*batch; before++ {
				d.resources[start].after = append(d.resources[start].after, before)
			}
		}
	}
	return nil
}

func (d *deployment) instance(resource map[string]any, symbol, loop string, index int, parent *planned, level int, at *site) error {
	if len(d.resources) >= maxTemplateResources {
		return invalidTemplate("The template has more than the %d resources the simulator allows", maxTemplateResources)
	}
	if err := distinct(resource, "template resource"); err != nil {
		return err
	}
	if member(resource, "scope") != nil {
		return invalidTemplate("The simulator does not support the member scope of a template resource")
	}
	existing, isBool := member(resource, "existing").(bool)
	if member(resource, "existing") != nil && !(isBool && d.symbolic) {
		return invalidTemplate("The member existing of a template resource must be a boolean and needs languageVersion 2.0")
	}
	p := &planned{symbol: symbol, loop: loop, index: index, source: resource, site: at}
	kind, okKind := member(resource, "type").(string)
	version, okVersion := member(resource, "apiVersion").(string)
	if !okKind || !okVersion || isExpression(kind) || isExpression(version) {
		return invalidTemplate("Every template resource needs a literal type and apiVersion")
	}
	name, err := d.known("the resource name of type '"+kind+"'", member(resource, "name"), at)
	if err != nil {
		return err
	}
	p.name, _ = name.(string)
	if parent != nil {
		kind, p.name = parent.bound.rt.full+"/"+kind, parent.name+"/"+p.name
	}
	if err := d.address(p, kind, version); err != nil {
		return err
	}
	condition, err := d.known("the condition of the resource '"+p.id+"'", member(resource, "condition"), at)
	if err != nil {
		return err
	}
	switch condition {
	case nil, true, "true", "True":
	case false, "false", "False":
		p.skipped = true
	default:
		return invalidTemplate("The condition of the resource '%s' must be a boolean", p.id)
	}
	p.existing = existing
	if !p.skipped {
		if err := d.accepted(p); err != nil {
			return err
		}
	}
	if !p.skipped && !p.existing {
		if err := d.content(p); err != nil {
			return err
		}
	}
	d.resources = append(d.resources, p)
	children := member(resource, "resources")
	if children == nil {
		return nil
	}
	list, ok := children.([]any)
	if !ok {
		return invalidTemplate("The child resources of '%s' must be an array", p.id)
	}
	for _, child := range list {
		if err := d.declare(child, "", p, level+1, at); err != nil {
			return err
		}
	}
	return nil
}

// content evaluates the members of a resource that its provider receives. As
// in Azure, only its properties may use reference().
func (d *deployment) content(p *planned) error {
	open := len(d.open)
	d.secret = false
	p.body = map[string]any{}
	for _, name := range sortedKeys(p.source) {
		if equalsAny(name, templateMembers...) {
			continue
		}
		at := p.site
		if !strings.EqualFold(name, "properties") {
			at = at.fixed()
		}
		value, err := d.evaluate(p.source[name], at)
		if err != nil {
			return language(err, "the resource '%s'", p.id)
		}
		p.body[name] = value
	}
	p.secret = d.secret
	if p.late = d.open[open:]; len(p.late) > 0 {
		return language(d.budget.Measure(p.body), "the resource '%s'", p.id)
	}
	var err error
	p.data, err = d.encode(p, p.body)
	return err
}

// encode writes a body as the request of its provider.
func (d *deployment) encode(p *planned, body any) ([]byte, error) {
	if err := d.budget.Measure(body); err != nil {
		return nil, language(err, "the resource '%s'", p.id)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if len(data) > maxRequestBytes {
		return nil, fail(413, "RequestEntityTooLarge", "The resource '%s' exceeds the request limit of %d KiB.", p.id, maxRequestBytes>>10)
	}
	return data, nil
}

// late begins the evaluation of one resource body or of the outputs while the
// resources are deployed.
func (d *deployment) late() {
	d.budget = expression.NewBudget(d.ctx, evaluationTime, lateSteps, lateText)
	d.running, d.seen = true, map[string]row{}
}

// settle evaluates the deferred expressions of a body. A fault belongs to the
// resource; any other error ends the deployment.
func (d *deployment) settle(p *planned) error {
	d.late()
	d.secret = p.secret
	body, err := d.settled(p.body)
	p.secret = d.secret
	if err == nil {
		p.data, err = d.encode(p, body)
	}
	var fault *armError
	if err = language(err, "the resource '%s'", p.id); errors.As(err, &fault) {
		p.fault, err = fault, nil
	}
	return err
}

// settled replaces the deferred expressions inside a value by their results.
func (d *deployment) settled(value any) (any, error) {
	if err := d.budget.Step(1); err != nil {
		return nil, err
	}
	var err error
	switch v := value.(type) {
	case *deferred:
		return d.scope(v.at).Eval(v.node)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			if out[i], err = d.settled(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, item := range v {
			if out[name], err = d.settled(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return value, nil
}

// refused reports resources that the whole deployment cannot use.
func (d *deployment) refused(details ...*armError) error {
	out := fail(400, "InvalidTemplateDeployment", "The template deployment '%s' is not valid according to the validation procedure. The tracking id is '%s'. See inner errors for details.", d.name, newUUID())
	out.details = details
	return out
}

// address resolves a type, api-version and name to a create operation of the
// catalog and to a resource ID.
func (d *deployment) address(p *planned, kind, version string) error {
	if p.name == "" || len(p.name) > maxTemplateName {
		return invalidTemplate("The resource name '%s' of type '%s' must be a string of 1 to %d characters", sourceText(member(p.source, "name")), kind, maxTemplateName)
	}
	namespace, path, _ := strings.Cut(kind, "/")
	rt := d.q.e.types[strings.ToLower(kind)]
	switch {
	case d.q.e.providers[strings.ToLower(namespace)] == nil:
		return d.refused(fail(400, "InvalidResourceNamespace", "The resource namespace '%s' of the type '%s' is invalid or not served by the simulator.", namespace, kind))
	case rt == nil || rt.group:
		return d.refused(fail(400, "InvalidResourceType", "The resource type '%s' could not be found in the namespace '%s' for the templates the simulator deploys.", path, namespace))
	case rt.provider.spec.APIVersion != version:
		return d.refused(fail(400, "NoRegisteredProviderFound", "No registered resource provider found for API version '%s' for type '%s'. The supported api-versions are '%s'. The supported locations are '%s'.",
			version, path, rt.provider.spec.APIVersion, strings.Join(d.q.e.cfg.Locations, ", ")))
	}
	if len(rt.kinds[Put]) == 0 {
		return d.refused(fail(400, "InvalidResourceType", "The resource type '%s' of the namespace '%s' has no operation that creates a resource.", path, namespace))
	}
	p.bound, p.version, p.names = rt.kinds[Put][0], version, strings.Split(p.name, "/")
	if len(p.names) != strings.Count(rt.spec.Name, "/")+1 || slices.Contains(p.names, "") {
		return invalidTemplate("The template resource '%s' for type '%s' at line '1' and column '1' has incorrect segment lengths. A nested resource type must have identical number of segments as its resource name. A root resource type must have segment length one greater than its resource name. Please see https://aka.ms/arm-syntax-resources for usage details.", sourceText(member(p.source, "name")), rt.full)
	}
	for i, name := range p.bound.names {
		// The name of a type with one resource is part of the official path.
		if literal, fixed := strings.CutPrefix(name, "="); fixed && strings.EqualFold(p.names[i], literal) {
			p.names[i] = literal
		} else if fixed {
			return d.refused(fail(400, "InvalidResourceName", "The resource name '%s' is not valid for the type '%s': segment %d must be '%s'.", sourceText(member(p.source, "name")), rt.full, i+1, literal))
		}
	}
	id := fmt.Sprint(d.group["id"]) + "/providers/" + rt.provider.spec.Namespace
	for i, segment := range strings.Split(rt.spec.Name, "/") {
		id += "/" + segment + "/" + p.names[i]
	}
	p.id = id
	return nil
}

// accepted checks the names that the provider would refuse, so that a bad name
// writes nothing.
func (d *deployment) accepted(p *planned) error {
	valid := true
	for _, parameter := range p.bound.op.Parameters {
		if i := slices.Index(p.bound.names, parameter.Name); i >= 0 {
			_, err := parameterValue(parameter, p.names[i])
			valid = valid && err == nil
		}
	}
	for i, rt := len(p.names)-1, p.bound.rt; i >= 0 && rt != nil; i, rt = i-1, rt.parent {
		valid = valid && rt.spec.admits(p.names[i]) == nil
	}
	if !valid {
		return d.refused(fail(400, "InvalidResourceName", "The resource name '%s' is not valid for the type '%s'.", sourceText(member(p.source, "name")), p.bound.rt.full))
	}
	return nil
}

// index maps each name that the template can call a resource to its instances:
// a symbolic name, a resource name, "type/name" in both official orders or a
// resource ID. A search then costs one lookup.
func (d *deployment) index() {
	d.names, d.loops = map[string][]int{}, map[string][]int{}
	scope := strings.ToLower(fmt.Sprint(d.group["id"]) + "/providers/")
	for i, p := range d.resources {
		names := map[string]bool{p.key(): true, strings.TrimPrefix(p.key(), scope): true, strings.ToLower(p.name): true, strings.ToLower(p.bound.rt.full + "/" + p.name): true}
		if p.symbol != "" {
			names[strings.ToLower(p.symbol)] = true
		}
		for name := range names {
			d.names[name] = append(d.names[name], i)
		}
		if p.loop != "" {
			loop := strings.ToLower(p.loop)
			d.loops[loop] = append(d.loops[loop], i)
		}
	}
}

// named finds the instances that a name stands for, charging for the search.
func (d *deployment) named(name string) ([]int, error) {
	if err := d.budget.Grow(len(name)); err != nil {
		return nil, err
	}
	found := d.names[strings.ToLower(name)]
	return found, d.budget.Step(1 + len(found))
}

// dependencies resolves dependsOn and the implicit dependencies of
// reference() calls that name a resource of the template.
func (d *deployment) dependencies(at int, p *planned) error {
	declared := member(p.source, "dependsOn")
	value, err := d.known("the dependencies of the resource '"+p.id+"'", declared, p.site)
	if err != nil {
		return err
	}
	list, ok := value.([]any)
	if value != nil && !ok {
		return invalidTemplate("The dependsOn of the resource '%s' must be an array", p.id)
	}
	for i, item := range list {
		name, _ := item.(string)
		found, err := d.named(name)
		if err != nil {
			return language(err, "the dependencies of the resource '%s'", p.id)
		}
		loop := d.loops[strings.ToLower(name)]
		if err := d.budget.Step(len(loop)); err != nil {
			return language(err, "the dependencies of the resource '%s'", p.id)
		}
		if len(found)+len(loop) == 0 {
			shown := declared
			if entries, ok := declared.([]any); ok {
				shown = entries[i]
			}
			return invalidTemplate("The resource '%s' is not defined in the template. Please see https://aka.ms/arm-syntax-resources for usage details.", sourceText(shown))
		}
		p.after = append(append(p.after, found...), loop...)
	}
	for _, late := range p.late {
		if err := d.implicit(p, late); err != nil {
			return language(err, "the resource '%s'", p.id)
		}
	}
	seen := make([]bool, len(d.resources))
	kept := []int{}
	for _, i := range p.after {
		// The dependency on a resource that is not deployed is dropped.
		if i != at && !d.resources[i].skipped && !d.resources[i].existing && !seen[i] {
			seen[i], kept = true, append(kept, i)
		}
	}
	p.after = kept
	return nil
}

// implicit adds the resources of the template that an expression refers to by
// name.
func (d *deployment) implicit(p *planned, late *deferred) error {
	var failure error
	late.node.Visit(func(n *expression.Node) {
		if n.Name != "reference" && n.Name != "references" || len(n.Args) == 0 || failure != nil {
			return
		}
		name, err := d.scope(late.at).Eval(n.Args[0])
		var fault *expression.Error
		if failure = d.budget.Spent(); failure != nil || errors.As(err, &fault) || errors.Is(err, errDeferred) {
			// A branch that is not taken may name nothing.
			return
		}
		failure = err
		if text, ok := name.(string); ok && !strings.HasPrefix(text, "/") {
			var found []int
			found, failure = d.named(text)
			p.after = append(p.after, found...)
		}
	})
	return failure
}

// sort orders the resources so that each follows its dependencies, keeping
// the template order otherwise.
func (d *deployment) sort() error {
	waiting := make([]int, len(d.resources))
	followers := make([][]int, len(d.resources))
	for i, p := range d.resources {
		waiting[i] = len(p.after)
		for _, before := range p.after {
			followers[before] = append(followers[before], i)
		}
	}
	d.order = d.order[:0]
	ready := []int{}
	for i, n := range waiting {
		if n == 0 {
			ready = append(ready, i)
		}
	}
	for len(ready) > 0 {
		next := ready[0]
		ready = ready[1:]
		d.order = append(d.order, next)
		for _, i := range followers[next] {
			if waiting[i]--; waiting[i] == 0 {
				at, _ := slices.BinarySearch(ready, i)
				ready = slices.Insert(ready, at, i)
			}
		}
	}
	for i, n := range waiting {
		if n > 0 {
			return invalidTemplate("Circular dependency detected on resource: '%s'. Please see https://aka.ms/arm-syntax-resources for usage details.", d.resources[i].id)
		}
	}
	return nil
}

// declareOutputs checks the outputs and evaluates what is known before the
// deployment.
func (d *deployment) declareOutputs() error {
	declared, err := section(d.template, "outputs")
	if err != nil {
		return err
	}
	if len(declared) > maxTemplateOutputs {
		return invalidTemplate("The number of template outputs limit exceeded. Limit: %d and actual: %d", maxTemplateOutputs, len(declared))
	}
	open := len(d.open)
	for _, name := range sortedKeys(declared) {
		definition, _ := declared[name].(map[string]any)
		out := templateOutput{name: name}
		var ok bool
		if out.kind, ok = templateKind(definition["type"]); !ok {
			return invalidTemplate("The template output '%s' needs a supported type", name)
		}
		if err := members(definition, "template output '"+name+"'", "type", "value", "condition", "copy", "metadata", "nullable"); err != nil {
			return err
		}
		condition, err := d.known("the condition of the output '"+name+"'", definition["condition"], &site{})
		if err != nil {
			return err
		}
		if condition == false {
			continue
		}
		if loop, ok := definition["copy"].(map[string]any); ok {
			out.value, err = d.outputLoop(name, loop, &site{})
		} else {
			out.value, err = d.evaluate(definition["value"], &site{})
		}
		if err == nil {
			err = d.budget.Measure(out.value)
		}
		if err != nil {
			return language(err, "the output '%s'", name)
		}
		d.outputs = append(d.outputs, out)
	}
	if len(d.open) == open {
		d.results, err = d.settledOutputs()
	}
	return err
}

// settledOutputs completes the outputs with the state of the resources.
func (d *deployment) settledOutputs() (map[string]any, error) {
	out := map[string]any{}
	for _, o := range d.outputs {
		value, err := d.settled(o.value)
		if err == nil {
			err = d.budget.Measure(value)
		}
		if err != nil {
			return nil, language(err, "the output '%s'", o.name)
		}
		if !matches(o.kind, value) && value != nil {
			return nil, fail(400, "InvalidTemplate", "The template output '%s' is not valid: The language expression evaluates to a value that is not of type '%s'.", o.name, o.kind)
		}
		out[o.name] = templateParameter{kind: o.kind, secure: strings.HasPrefix(o.kind, "Secure"), value: value}.output()
	}
	if data, err := compact(out); err != nil || len(data) > maxDeploymentOutputs {
		return nil, fail(400, "InvalidTemplate", "The template outputs exceed the simulator's %d KiB limit.", maxDeploymentOutputs>>10)
	}
	return out, nil
}

// outputLoop evaluates an output copy, whose copyIndex() needs no loop name.
func (d *deployment) outputLoop(name string, loop map[string]any, at *site) (any, error) {
	if err := members(loop, "output copy loop", "count", "input"); err != nil {
		return nil, err
	}
	n, err := d.iterations(name, loop["count"], at)
	if err != nil {
		return nil, err
	}
	out := make([]any, n)
	for i := range out {
		inner := at.with(name, i)
		inner.loop = strings.ToLower(name)
		if out[i], err = d.evaluate(loop["input"], inner); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// withoutSecrets is the template without the values of secure parameters,
// which are never stored.
func withoutSecrets(template, declared map[string]any) map[string]any {
	kept := map[string]any{}
	for name, value := range declared {
		declaration, _ := value.(map[string]any)
		if kind, _ := templateKind(declaration["type"]); strings.HasPrefix(kind, "Secure") {
			copied := map[string]any{}
			for member, item := range declaration {
				if !equalsAny(member, "defaultValue", "allowedValues") {
					copied[member] = item
				}
			}
			value = copied
		}
		kept[name] = value
	}
	out := map[string]any{}
	for name, value := range template {
		out[name] = value
		if strings.EqualFold(name, "parameters") {
			out[name] = kept
		}
	}
	return out
}
