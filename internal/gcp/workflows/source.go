package workflows

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	maxSource      = 128 << 10
	maxNesting     = 100   // of lists and maps in the source
	maxParams      = 50    // of a subworkflow
	maxNodes       = 50000 // of the source: fewer than a source of maxSource can have
	maxAssignments = 50
	maxConditions  = 50
	maxBranches    = 10
	maxLevels      = 2 // of parallel steps in one another
)

// program is a workflow that can run.
type program struct {
	routines map[string]*routine
	main     *routine
}

type routine struct {
	name   string
	params []param
	body   *block
	scope  *scope
	// It waits or writes, or it calls one that does. No expression may call it.
	blocks  bool
	callers map[*routine]bool
}

type param struct {
	name     string
	fallback *template // nil for a required one
}

// block is a list of steps. A jump goes to a step of its own block or of one
// around it, but never out of a loop or a branch.
type block struct {
	steps  []*step
	labels map[string]int
	outer  *block
}

type step struct {
	name, entry string // entry is the name in the history
	kind        string // a StepType, empty for a step that only holds others
	line        int
	next        string

	assign     []assignment
	call       *call
	result     *variable
	conditions []condition
	body       *block // of try, except and a branch
	loop       *loop
	branches   []*step
	limit      *template // of the branches or iterations that run at once
	retry      *retry
	except     *step
	caught     *variable
	scope      *scope // of body
	value      *template
}

type assignment struct {
	target *variable
	path   []*node // from the variable to the element that changes
	value  *template
}

type call struct {
	name     string
	function *function
	routine  *routine
	args     *template
}

type condition struct {
	when   *template
	action *step
}

type loop struct {
	value, index *variable
	in, span     *template
	body         *block
	scope        *scope
}

type retry struct {
	predicate, limit, delay, most, factor *template
	function                              *function
	routine                               *routine
}

// scope is where a variable lives: a routine, a loop, a branch or an except.
type scope struct {
	outer    *scope
	assigned map[string]bool
	parallel bool
	shared   []string
}

// variable is a use of a variable. resolve sets how many scopes outside of its
// own the variable lives.
type variable struct {
	name  string
	scope *scope
	hops  int
}

// owner returns the outermost scope that assigns name: a variable of a scope
// is the same one in every scope inside.
func (s *scope) owner(name string) (hops int, found bool) {
	for depth := 0; s != nil; depth, s = depth+1, s.outer {
		if s.assigned[name] {
			hops, found = depth, true
		}
	}
	return hops, found
}

// template is a value in the source: a constant, an expression, or a list or a
// map with an expression somewhere in it.
type template struct {
	at       place
	constant value
	expr     *node
	items    []*template
	keys     []*template // of a map, whose values are items
	fixed    bool
}

// buildError is why a source is not a workflow.
type buildError struct{ step, text string }

func (e *buildError) Error() string {
	if e.step == "" {
		return "failed to build: " + e.text
	}
	return "failed to build: error in step " + e.step + ": " + e.text
}

type builder struct {
	program *program
	nodes   int
	now     string // the step being built
	current *routine
	names   map[string]bool
	checks  []func() error // that need all variables, steps and routines
}

// at is where a step stands.
type at struct {
	scope  *scope
	block  *block
	loop   string // the innermost one, "for" or "parallel"
	levels int    // of parallel steps around it
}

func (b *builder) refuse(format string, args ...any) error {
	return &buildError{b.now, fmt.Sprintf(format, args...)}
}

// build compiles the source of a workflow. Its limits are checked on the way:
// the bytes first, then the nodes and their depth, and then each expression.
func build(source string) (*program, error) {
	if len(source) > maxSource {
		return nil, &buildError{text: fmt.Sprintf("the source is larger than %d bytes", maxSource)}
	}
	if !utf8.ValidString(source) {
		return nil, &buildError{text: "the source is not valid UTF-8"}
	}
	d := yaml.NewDecoder(bytes.NewReader([]byte(source)))
	var document, second yaml.Node
	if err := d.Decode(&document); errors.Is(err, io.EOF) || err == nil && len(document.Content) != 1 {
		return nil, &buildError{text: "the source is empty"}
	} else if err != nil {
		return nil, &buildError{text: strings.TrimPrefix(err.Error(), "yaml: ")}
	}
	if err := d.Decode(&second); !errors.Is(err, io.EOF) {
		return nil, &buildError{text: "the source has more than one YAML document"}
	}
	b := &builder{program: &program{routines: map[string]*routine{}}}
	if err := b.count(document.Content[0], 0); err != nil {
		return nil, err
	}
	if err := b.file(document.Content[0]); err != nil {
		return nil, err
	}
	// Whether a routine waits is known when all of them are built.
	for _, r := range b.program.routines {
		if r.blocks {
			r.spread()
		}
	}
	for _, check := range b.checks {
		if err := check(); err != nil {
			return nil, err
		}
	}
	return b.program, nil
}

// count bounds what the rest of the build walks. An alias would let a short
// source stand for a very large one.
func (b *builder) count(n *yaml.Node, depth int) error {
	if b.nodes++; b.nodes > maxNodes {
		return b.refuse("the simulator reads at most %d values of a source", maxNodes)
	}
	if depth > maxNesting {
		return b.refuse("the simulator reads at most %d lists and maps in one another", maxNesting)
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return b.refuse("line %d: the simulator does not read YAML anchors and aliases", n.Line)
	}
	if n.Kind == yaml.MappingNode {
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode {
				return b.refuse("line %d: the key of a map must be a text", key.Line)
			}
			if seen[key.Value] {
				return b.refuse("line %d: the key %.64q is there twice", key.Line, key.Value)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range n.Content {
		if err := b.count(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// members returns the members of a map, all of which known must name.
func (b *builder) members(n *yaml.Node, what string, known ...string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode {
		return nil, b.refuse("line %d: %s must be a map", n.Line, what)
	}
	found := map[string]*yaml.Node{}
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		if !slices.Contains(known, key.Value) {
			return nil, b.refuse("line %d: unexpected %.64q in %s; it takes %s", key.Line, key.Value, what, strings.Join(known, ", "))
		}
		found[key.Value] = n.Content[i+1]
	}
	return found, nil
}

func (b *builder) file(n *yaml.Node) error {
	if n.Kind == yaml.SequenceNode {
		b.program.main = &routine{name: "main", callers: map[*routine]bool{}}
		b.program.routines["main"] = b.program.main
		return b.routine(b.program.main, n)
	}
	if n.Kind != yaml.MappingNode {
		return b.refuse("the source must be a list of steps, or a map with main and its subworkflows")
	}
	for i := 0; i < len(n.Content); i += 2 {
		name := n.Content[i].Value
		if !validName(name) {
			return b.refuse("line %d: %.64q is not a valid name of a subworkflow", n.Content[i].Line, name)
		}
		b.program.routines[name] = &routine{name: name, callers: map[*routine]bool{}}
	}
	if b.program.main = b.program.routines["main"]; b.program.main == nil {
		return b.refuse("the main workflow is missing")
	}
	// A call is checked against the parameters of a routine that may come later.
	steps := map[string]*yaml.Node{}
	for i := 0; i < len(n.Content); i += 2 {
		r := b.program.routines[n.Content[i].Value]
		parts, err := b.members(n.Content[i+1], "the workflow "+r.name, "params", "steps")
		if err != nil {
			return err
		}
		if steps[r.name] = parts["steps"]; steps[r.name] == nil {
			return b.refuse("the workflow %s has no steps", r.name)
		}
		if params := parts["params"]; params != nil {
			if err := b.params(r, params); err != nil {
				return err
			}
		}
	}
	for i := 0; i < len(n.Content); i += 2 {
		name := n.Content[i].Value
		if err := b.routine(b.program.routines[name], steps[name]); err != nil {
			return err
		}
	}
	return nil
}

func (b *builder) params(r *routine, n *yaml.Node) error {
	if n.Kind != yaml.SequenceNode {
		return b.refuse("line %d: params must be a list", n.Line)
	}
	seen := map[string]bool{}
	for _, item := range n.Content {
		p, key := param{}, item
		if item.Kind == yaml.MappingNode && len(item.Content) == 2 {
			key = item.Content[0]
			var err error
			if p.fallback, err = b.constant(item.Content[1], "the default of a parameter"); err != nil {
				return err
			}
		}
		p.name = key.Value
		if key.Kind != yaml.ScalarNode || !validName(p.name) || seen[p.name] {
			return b.refuse("line %d: a parameter must be a name that is there once, with or without a default", item.Line)
		}
		if len(r.params) == maxParams {
			return b.refuse("line %d: the simulator takes at most %d parameters of a subworkflow", item.Line, maxParams)
		}
		seen[p.name] = true
		r.params = append(r.params, p)
	}
	if r.name == "main" && len(r.params) > 1 {
		return b.refuse("the main workflow takes one parameter, the argument of the execution")
	}
	return nil
}

func (b *builder) constant(n *yaml.Node, what string) (*template, error) {
	t, err := b.template(n, nil, what)
	if err == nil && !t.fixed {
		err = b.refuse("line %d: %s cannot be an expression", n.Line, what)
	}
	return t, err
}

func (b *builder) routine(r *routine, steps *yaml.Node) error {
	r.scope = &scope{assigned: map[string]bool{}}
	for _, p := range r.params {
		r.scope.assigned[p.name] = true
	}
	b.current, b.names, b.now = r, map[string]bool{}, ""
	var err error
	r.body, err = b.steps(steps, at{scope: r.scope})
	return err
}

// steps builds a list of steps as a block of its own.
func (b *builder) steps(n *yaml.Node, where at) (*block, error) {
	where.block = &block{labels: map[string]int{}, outer: where.block}
	return where.block, b.fill(n, where)
}

// fill adds the steps of a list to the block of where.
func (b *builder) fill(n *yaml.Node, where at) error {
	if n.Kind != yaml.SequenceNode || len(n.Content) == 0 {
		return b.refuse("line %d: steps must be a list with at least one step", n.Line)
	}
	for _, item := range n.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 {
			return b.refuse("line %d: a step must be a map with its name as the only key", item.Line)
		}
		name := item.Content[0].Value
		if name == "" || len(name) > 256 || slices.Contains([]string{"end", "break", "continue"}, name) {
			return b.refuse("line %d: %.64q is not a valid name of a step", item.Line, name)
		}
		if b.names[name] {
			return b.refuse("line %d: the step name %.64q is there twice in the workflow", item.Line, name)
		}
		b.names[name], b.now = true, name
		target := where.block
		target.labels[name] = len(target.steps)
		body := item.Content[1]
		// The steps in a step share the variables and the jumps of the block around it.
		if inner := member(body, "steps"); inner != nil {
			parts, err := b.members(body, "the step", "steps", "next")
			if err != nil {
				return err
			}
			if err := b.fill(inner, where); err != nil {
				return err
			}
			b.now = name
			after := &step{name: name, line: item.Line}
			if after.next, err = b.next(parts["next"], where); err != nil {
				return err
			}
			target.steps = append(target.steps, after)
			continue
		}
		s, err := b.action(body, name, name, where)
		if err != nil {
			return err
		}
		target.steps = append(target.steps, s)
	}
	return nil
}

func member(n *yaml.Node, name string) *yaml.Node {
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			if n.Content[i].Value == name {
				return n.Content[i+1]
			}
		}
	}
	return nil
}

// without returns the map n without one member.
func without(n *yaml.Node, name string) *yaml.Node {
	rest := *n
	rest.Content = nil
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value != name {
			rest.Content = append(rest.Content, n.Content[i], n.Content[i+1])
		}
	}
	return &rest
}

// next reads a jump and checks it when all steps are known.
func (b *builder) next(n *yaml.Node, where at) (string, error) {
	if n == nil {
		return "", nil
	}
	if n.Kind != yaml.ScalarNode || n.Value == "" {
		return "", b.refuse("line %d: next must be the name of a step", n.Line)
	}
	target, now := n.Value, b.now
	switch target {
	case "break", "continue":
		if where.loop == "" {
			return "", b.refuse("next: %s stands outside of a loop", target)
		}
		if where.loop == "parallel" && target == "break" {
			return "", b.refuse("next: break cannot leave a parallel step; next: continue ends one iteration or branch")
		}
		return target, nil
	case "end":
		if where.levels > 0 {
			return "", b.refuse("next: end cannot stand in a parallel step")
		}
		return target, nil
	}
	b.checks = append(b.checks, func() error {
		for block := where.block; block != nil; block = block.outer {
			if _, ok := block.labels[target]; ok {
				return nil
			}
		}
		return &buildError{now, fmt.Sprintf("next: no step %.64q is in the list of this step or in one around it; a jump cannot enter or leave a loop or a branch", target)}
	})
	return target, nil
}

// actions are the members of which a step has one, with the ones that go with it.
var actions = map[string][]string{
	"assign": nil, "call": {"args", "result"}, "switch": nil, "for": nil, "parallel": nil,
	"try": {"retry", "except"}, "raise": nil, "return": nil,
}

// action builds what a step, a condition, a try or a branch does.
func (b *builder) action(n *yaml.Node, name, entry string, where at) (*step, error) {
	s := &step{name: name, entry: entry, line: n.Line}
	if n.Kind != yaml.MappingNode {
		return nil, b.refuse("line %d: a step must be a map with what it does", n.Line)
	}
	kind := ""
	for i := 0; i < len(n.Content); i += 2 {
		if _, ok := actions[n.Content[i].Value]; ok {
			if kind != "" {
				return nil, b.refuse("line %d: a step has either %s or %s", n.Line, kind, n.Content[i].Value)
			}
			kind = n.Content[i].Value
		}
	}
	known := []string{"next"}
	if kind != "" {
		known = append(append([]string{kind}, actions[kind]...), "next")
	}
	parts, err := b.members(n, "the step", known...)
	if err != nil {
		return nil, err
	}
	if s.next, err = b.next(parts["next"], where); err != nil {
		return nil, err
	}
	body := parts[kind]
	switch kind {
	case "":
		if s.kind = "STEP_GOTO"; s.next == "" {
			err = b.refuse("line %d: a step must have one of assign, call, for, parallel, raise, return, steps, switch, try or next", n.Line)
		}
	case "assign":
		s.kind, err = "STEP_ASSIGN", b.assign(s, body, where)
	case "call":
		err = b.call(s, body, parts["args"], parts["result"], where)
	case "switch":
		s.kind, err = "STEP_SWITCH", b.choose(s, body, where)
	case "for":
		s.kind = "STEP_FOR"
		s.loop, err = b.iterate(body, where, "for", nil)
	case "parallel":
		err = b.parallel(s, body, where)
	case "try":
		s.kind, err = "STEP_TRY_RETRY_EXCEPT", b.attempt(s, body, parts["retry"], parts["except"], where)
	case "raise":
		s.kind = "STEP_RAISE"
		s.value, err = b.template(body, where.scope, "raise value")
	case "return":
		if s.kind = "STEP_RETURN"; where.levels > 0 {
			return nil, b.refuse("return cannot stand in a parallel step")
		}
		s.value, err = b.template(body, where.scope, "return value")
	}
	return s, err
}

// inner builds the steps of a try, an except, a condition or a branch, which
// are a list under steps or one step without a name.
func (b *builder) inner(n *yaml.Node, name, entry string, where at) (*block, error) {
	if list := member(n, "steps"); list != nil {
		if _, err := b.members(n, "a list of steps", "steps"); err != nil {
			return nil, err
		}
		return b.steps(list, where)
	}
	where.block = &block{labels: map[string]int{}, outer: where.block}
	s, err := b.action(n, name, entry, where)
	where.block.steps = []*step{s}
	return where.block, err
}

// variable records a use of a variable, to be resolved when all are known.
func (b *builder) variable(name string, scope *scope, what string) *variable {
	v, now := &variable{name: name, scope: scope}, b.now
	b.checks = append(b.checks, func() error {
		var ok bool
		if v.hops, ok = scope.owner(name); !ok {
			return &buildError{now, fmt.Sprintf("error evaluating %s: symbol '%.64s' is neither a variable nor a sub-workflow name", what, name)}
		}
		return nil
	})
	return v
}

// declare is a variable that a step writes. A parallel step can write one of
// the steps around it only when it is shared.
func (b *builder) declare(n *yaml.Node, scope *scope, what string) (*variable, error) {
	if n.Kind != yaml.ScalarNode || !validName(n.Value) {
		return nil, b.refuse("line %d: %s must be the name of a variable", n.Line, what)
	}
	scope.assigned[n.Value] = true
	return b.write(b.variable(n.Value, scope, what)), nil
}

func (b *builder) write(v *variable) *variable {
	now := b.now
	b.checks = append(b.checks, func() error {
		s := v.scope
		for range v.hops {
			if s.parallel && !slices.Contains(s.shared, v.name) {
				return &buildError{now, fmt.Sprintf("variable '%s' is assigned in a parallel step and must be in its shared list", v.name)}
			}
			s = s.outer
		}
		return nil
	})
	return v
}

func (b *builder) assign(s *step, n *yaml.Node, where at) error {
	if n.Kind != yaml.SequenceNode || len(n.Content) == 0 || len(n.Content) > maxAssignments {
		return b.refuse("line %d: assign must be a list of 1 to %d assignments", n.Line, maxAssignments)
	}
	for _, item := range n.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 {
			return b.refuse("line %d: an assignment must be a map with one variable", item.Line)
		}
		var a assignment
		var err error
		key := item.Content[0]
		if validName(key.Value) {
			if a.target, err = b.declare(key, where.scope, "assign"); err != nil {
				return err
			}
		} else {
			target, err := b.expression(key.Value, where.scope, "assign target")
			if err != nil {
				return err
			}
			for target.op == "field" || target.op == "index" {
				element := &node{op: "literal", literal: target.name}
				if target.op == "index" {
					element = target.args[1]
				}
				a.path, target = append(a.path, element), target.args[0]
			}
			if target.op != "variable" || len(a.path) == 0 {
				return b.refuse("line %d: %.64q is not a variable or an element of one", key.Line, key.Value)
			}
			slices.Reverse(a.path)
			a.target = b.write(target.variable)
		}
		if a.value, err = b.template(item.Content[1], where.scope, "assign value"); err != nil {
			return err
		}
		s.assign = append(s.assign, a)
	}
	return nil
}

func (b *builder) choose(s *step, n *yaml.Node, where at) error {
	if n.Kind != yaml.SequenceNode || len(n.Content) == 0 || len(n.Content) > maxConditions {
		return b.refuse("line %d: switch must be a list of 1 to %d conditions", n.Line, maxConditions)
	}
	for i, item := range n.Content {
		when := member(item, "condition")
		if when == nil {
			return b.refuse("line %d: an element of switch must be a map with a condition", item.Line)
		}
		var c condition
		var err error
		if c.when, err = b.template(when, where.scope, "condition"); err != nil {
			return err
		}
		c.action = &step{name: s.name, entry: s.name, line: item.Line, kind: "STEP_CONDITION"}
		rest := without(item, "condition")
		if member(rest, "steps") != nil {
			if c.action.next, err = b.next(member(rest, "next"), where); err != nil {
				return err
			}
			rest = without(rest, "next")
		}
		if len(rest.Content) > 0 {
			if c.action.body, err = b.inner(rest, s.name, s.name+".condition"+strconv.Itoa(i+1), where); err != nil {
				return err
			}
			b.now = s.name
		}
		s.conditions = append(s.conditions, c)
	}
	return nil
}

// iterate builds a loop. Its variables live in a scope of their own.
func (b *builder) iterate(n *yaml.Node, where at, kind string, shared []string) (*loop, error) {
	parts, err := b.members(n, "the loop", "value", "index", "in", "range", "steps")
	if err != nil {
		return nil, err
	}
	if parts["value"] == nil || parts["steps"] == nil || (parts["in"] == nil) == (parts["range"] == nil) {
		return nil, b.refuse("line %d: for must have a value, steps and either in or range", n.Line)
	}
	if parts["index"] != nil && parts["in"] == nil {
		return nil, b.refuse("line %d: a loop over a range has no index", n.Line)
	}
	l := &loop{scope: &scope{outer: where.scope, assigned: map[string]bool{}, parallel: kind == "parallel", shared: shared}}
	if l.value, err = b.declare(parts["value"], l.scope, "the value of the loop"); err != nil {
		return nil, err
	}
	if parts["index"] != nil {
		if l.index, err = b.declare(parts["index"], l.scope, "the index of the loop"); err != nil {
			return nil, err
		}
	}
	if parts["in"] != nil {
		l.in, err = b.template(parts["in"], where.scope, "loop list")
	} else {
		l.span, err = b.template(parts["range"], where.scope, "loop range")
	}
	if err != nil {
		return nil, err
	}
	l.body, err = b.steps(parts["steps"], at{scope: l.scope, loop: kind, levels: where.levels})
	return l, err
}

func (b *builder) parallel(s *step, n *yaml.Node, where at) error {
	parts, err := b.members(n, "the parallel step", "shared", "concurrency_limit", "exception_policy", "branches", "for")
	if err != nil {
		return err
	}
	if where.levels++; where.levels > maxLevels {
		return b.refuse("parallel steps stand at most %d deep in one another", maxLevels)
	}
	if policy := parts["exception_policy"]; policy != nil && policy.Value != "continueAll" {
		return b.refuse("line %d: exception_policy must be continueAll", policy.Line)
	}
	if limit := parts["concurrency_limit"]; limit != nil {
		if s.limit, err = b.template(limit, where.scope, "concurrency_limit"); err != nil {
			return err
		}
	}
	var shared []string
	if list := parts["shared"]; list != nil {
		if list.Kind != yaml.SequenceNode {
			return b.refuse("line %d: shared must be a list of variables", list.Line)
		}
		for _, item := range list.Content {
			if item.Kind != yaml.ScalarNode || !validName(item.Value) {
				return b.refuse("line %d: shared must be a list of variables", list.Line)
			}
			b.variable(item.Value, where.scope, "shared")
			shared = append(shared, item.Value)
		}
	}
	branches, each := parts["branches"], parts["for"]
	if (branches == nil) == (each == nil) {
		return b.refuse("line %d: parallel must have either branches or for", n.Line)
	}
	if each != nil {
		s.kind = "STEP_PARALLEL_FOR"
		s.loop, err = b.iterate(each, where, "parallel", shared)
		return err
	}
	outer := where.scope
	where.block, where.loop = nil, "parallel"
	s.kind = "STEP_PARALLEL_BRANCH"
	if branches.Kind != yaml.SequenceNode || len(branches.Content) < 2 || len(branches.Content) > maxBranches {
		return b.refuse("line %d: branches must be a list of 2 to %d branches", branches.Line, maxBranches)
	}
	for _, item := range branches.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 || item.Content[0].Value == "" || b.names[item.Content[0].Value] {
			return b.refuse("line %d: a branch must be a map with its name, which no other step has, as the only key", item.Line)
		}
		name := item.Content[0].Value
		b.names[name] = true
		where.scope = &scope{outer: outer, assigned: map[string]bool{}, parallel: true, shared: shared}
		branch := &step{name: name, entry: name, line: item.Line, kind: "STEP_PARALLEL_BRANCH_ENTRY", scope: where.scope}
		if branch.body, err = b.inner(item.Content[1], name, name+".step", where); err != nil {
			return err
		}
		s.branches = append(s.branches, branch)
	}
	return nil
}

func (b *builder) attempt(s *step, body, again, caught *yaml.Node, where at) error {
	if again == nil && caught == nil {
		return b.refuse("line %d: try must have retry, except or both", body.Line)
	}
	if member(body, "for") != nil {
		return b.refuse("loop step name should not be empty") // as the service has it
	}
	var err error
	if s.body, err = b.inner(body, s.name, s.name, where); err != nil {
		return err
	}
	b.now = s.name
	if again != nil {
		if s.retry, err = b.retry(again, where); err != nil {
			return err
		}
	}
	if caught == nil {
		return nil
	}
	as := member(caught, "as")
	if as == nil {
		return b.refuse("line %d: except must have as, the variable of the error", caught.Line)
	}
	where.scope = &scope{outer: where.scope, assigned: map[string]bool{}}
	if s.caught, err = b.declare(as, where.scope, "as"); err != nil {
		return err
	}
	s.except = &step{name: s.name, entry: s.name, line: caught.Line, kind: "STEP_EXCEPT", scope: where.scope}
	if rest := without(caught, "as"); len(rest.Content) > 0 {
		s.except.body, err = b.inner(rest, s.name, s.name, where)
	}
	return err
}

func (b *builder) retry(n *yaml.Node, where at) (*retry, error) {
	r := &retry{}
	number := func(n int64) *template { return &template{constant: n, fixed: true} }
	r.limit, r.delay, r.most, r.factor = number(5), number(1), number(60), &template{constant: 1.25, fixed: true}
	predicate := n
	if n.Kind == yaml.MappingNode {
		parts, err := b.members(n, "retry", "predicate", "max_retries", "backoff")
		if err != nil {
			return nil, err
		}
		if predicate = parts["predicate"]; predicate == nil {
			return nil, b.refuse("line %d: retry must have a predicate", n.Line)
		}
		values := map[string]**template{"max_retries": &r.limit}
		if wait := parts["backoff"]; wait != nil && wait.Kind == yaml.MappingNode {
			inner, err := b.members(wait, "backoff", "initial_delay", "max_delay", "multiplier")
			if err != nil {
				return nil, err
			}
			for name, value := range map[string]**template{"initial_delay": &r.delay, "max_delay": &r.most, "multiplier": &r.factor} {
				values[name], parts[name] = value, inner[name]
			}
		} else if wait != nil && wait.Value != "${retry.default_backoff}" {
			return nil, b.refuse("line %d: backoff must be a map or ${retry.default_backoff}", wait.Line)
		}
		for name, value := range values {
			if parts[name] != nil {
				if *value, err = b.template(parts[name], where.scope, name); err != nil {
					return nil, err
				}
			}
		}
	}
	name, ok := "", false
	if text, is := inBraces(predicate.Value); is && predicate.Kind == yaml.ScalarNode {
		if e, err := parseExpression(text); err == nil {
			name, ok = e.dotted()
		}
	}
	if !ok {
		return nil, b.refuse("line %d: the predicate of retry must be ${name} with the name of a subworkflow or of a function", predicate.Line)
	}
	if n.Kind != yaml.MappingNode {
		policies := map[string]string{"http.default_retry": "http.default_retry_predicate", "http.default_retry_non_idempotent": "http.default_retry_predicate_non_idempotent"}
		if name = policies[name]; name == "" {
			return nil, b.refuse("line %d: retry must be a map, ${http.default_retry} or ${http.default_retry_non_idempotent}", n.Line)
		}
	}
	if r.routine = b.program.routines[name]; r.routine != nil && len(r.routine.params) == 1 {
		return r, nil
	}
	if r.function = functions[name]; r.routine == nil && r.function != nil && r.function.predicate {
		return r, nil
	}
	return nil, b.refuse("the predicate %.64q must be a subworkflow with one parameter or a predicate of the standard library", name)
}

// outside are the parts of the standard library that leave the simulator.
var outside = map[string]string{
	"http":         "The simulator makes no HTTP requests from a workflow",
	"googleapis":   "The simulator has no connectors for a workflow",
	"events":       "The simulator has no callback endpoints for a workflow",
	"experimental": "The simulator does not serve the experimental functions",
}

func (b *builder) called(name string) (*function, *routine, error) {
	if r := b.program.routines[name]; r != nil {
		return nil, r, nil
	}
	if f := functions[name]; f != nil {
		return f, nil, nil
	}
	family, _, _ := strings.Cut(name, ".")
	if why := outside[family]; why != "" {
		return nil, nil, fmt.Errorf("%s. It cannot call %.64s", why, name)
	}
	return nil, nil, fmt.Errorf("symbol '%.64s' is neither a function of the standard library nor a sub-workflow name", name)
}

func (b *builder) call(s *step, n, args, result *yaml.Node, where at) error {
	if n.Kind != yaml.ScalarNode || n.Value == "" {
		return b.refuse("line %d: call must be the name of a function or a subworkflow", n.Line)
	}
	c := &call{name: n.Value}
	s.call, s.kind = c, "STEP_STD_LIB_CALL"
	var err error
	if c.function, c.routine, err = b.called(c.name); err != nil {
		return b.refuse("%s", err.Error())
	}
	if c.routine != nil {
		s.kind = "STEP_SUBWORKFLOW_CALL"
		c.routine.callers[b.current] = true
	} else if c.function.blocks {
		b.current.blocks = true
	}
	if result != nil {
		if s.result, err = b.declare(result, where.scope, "result"); err != nil {
			return err
		}
	}
	if args == nil {
		return b.arity(c, nil, 0)
	}
	if c.args, err = b.template(args, where.scope, "args"); err != nil || c.args.expr != nil {
		return err
	}
	switch v := c.args.constant.(type) {
	case nil:
	case *object:
		return b.arity(c, v.keys(), 0)
	case *list:
		return b.arity(c, nil, len(v.items))
	default:
		return b.refuse("line %d: args must be a map or a list", args.Line)
	}
	if c.args.keys == nil {
		return b.arity(c, nil, len(c.args.items))
	}
	names := []string{}
	for _, key := range c.args.keys {
		if !key.fixed {
			return b.refuse("line %d: the name of an argument cannot be an expression", args.Line)
		}
		names = append(names, key.constant.(string))
	}
	return b.arity(c, names, 0)
}

func (b *builder) arity(c *call, names []string, count int) error {
	if err := c.arity(names, count); err != nil {
		return b.refuse("%v", err)
	}
	return nil
}

func (c *call) parameters() []param {
	if c.routine != nil {
		return c.routine.params
	}
	return c.function.params
}

// arity checks named or positional arguments against the parameters.
func (c *call) arity(names []string, count int) error {
	params := c.parameters()
	if count > len(params) {
		return fmt.Errorf("%s takes %d arguments, not %d", c.name, len(params), count)
	}
	for _, name := range names {
		if !slices.ContainsFunc(params, func(p param) bool { return p.name == name }) {
			return fmt.Errorf("%s has no parameter %.64q", c.name, name)
		}
	}
	for i, p := range params {
		if p.fallback == nil && i >= count && !slices.Contains(names, p.name) {
			return fmt.Errorf("%s needs the argument %q", c.name, p.name)
		}
	}
	return nil
}

func inBraces(text string) (string, bool) {
	if len(text) < 3 || !strings.HasPrefix(text, "${") || text[len(text)-1] != '}' {
		return "", false
	}
	return text[2 : len(text)-1], true
}

// expression parses text and records what it names. scope is nil where no
// variable can be used.
func (b *builder) expression(text string, scope *scope, what string) (*node, error) {
	n, err := parseExpression(text)
	if err != nil {
		return nil, b.refuse("error parsing %s: %v", what, err)
	}
	now := b.now
	n.each(func(n *node) {
		if n.op == "variable" {
			n.variable = b.variable(n.name, scope, what)
		}
		if n.op != "call" || err != nil {
			return
		}
		if n.function, n.routine, err = b.called(n.name); err != nil {
			return
		}
		if err = (&call{name: n.name, function: n.function, routine: n.routine}).arity(nil, len(n.args)); err != nil {
			return
		}
		if n.routine != nil {
			n.routine.callers[b.current] = true
		}
		b.checks = append(b.checks, func() error {
			if n.function != nil && n.function.blocks || n.routine != nil && n.routine.blocks {
				return &buildError{now, fmt.Sprintf("error evaluating %s: %s waits or writes, so only a call step can call it", what, n.name)}
			}
			return nil
		})
	})
	if err != nil {
		return nil, b.refuse("error evaluating %s: %v", what, err)
	}
	return n, nil
}

// spread marks the routines that call r, which waits or writes.
func (r *routine) spread() {
	for c := range r.callers {
		if !c.blocks {
			c.blocks = true
			c.spread()
		}
	}
}

// template builds a value of the source.
func (b *builder) template(n *yaml.Node, scope *scope, what string) (*template, error) {
	t := &template{at: place{n.Line, n.Column, len(n.Value)}, fixed: true}
	var err error
	switch n.Kind {
	case yaml.ScalarNode:
		text, is := inBraces(n.Value)
		if !is || n.ShortTag() != "!!str" {
			t.constant, err = b.scalar(n)
			return t, err
		}
		if scope == nil {
			return nil, b.refuse("line %d: %s cannot be an expression", n.Line, what)
		}
		t.fixed = false
		t.expr, err = b.expression(text, scope, what)
		return t, err
	case yaml.SequenceNode:
		t.items = make([]*template, len(n.Content))
		for i, item := range n.Content {
			if t.items[i], err = b.template(item, scope, what); err != nil {
				return nil, err
			}
			t.fixed = t.fixed && t.items[i].fixed
		}
	default:
		for i := 0; i < len(n.Content); i += 2 {
			key := &template{constant: n.Content[i].Value, fixed: true}
			if _, is := inBraces(n.Content[i].Value); is {
				if n.Content[i].ShortTag() != "!!str" {
					return nil, b.refuse("line %d: the key of a map must be a text", n.Content[i].Line)
				}
				if key, err = b.template(n.Content[i], scope, what); err != nil {
					return nil, err
				}
			}
			item, err := b.template(n.Content[i+1], scope, what)
			if err != nil {
				return nil, err
			}
			t.keys, t.items = append(t.keys, key), append(t.items, item)
			t.fixed = t.fixed && key.fixed && item.fixed
		}
	}
	if t.fixed {
		items := make([]value, len(t.items))
		for i, item := range t.items {
			items[i] = item.constant
		}
		if n.Kind == yaml.SequenceNode {
			t.constant, err = newList(items)
		} else {
			members := make(map[string]value, len(items))
			for i, key := range t.keys {
				members[key.constant.(string)] = items[i]
			}
			t.constant, err = newObject(members)
		}
		t.items, t.keys = nil, nil
	}
	if err != nil {
		return nil, b.refuse("line %d: %v", n.Line, err)
	}
	return t, nil
}

// scalar reads a constant with the types of YAML 1.2. A date is a text.
func (b *builder) scalar(n *yaml.Node) (value, error) {
	switch n.ShortTag() {
	case "!!null":
		return nil, nil
	case "!!bool":
		var v bool
		if err := n.Decode(&v); err != nil {
			return nil, b.refuse("line %d: %.40s is not a boolean", n.Line, n.Value)
		}
		return v, nil
	case "!!int":
		var i int64
		if err := n.Decode(&i); err != nil {
			return nil, b.refuse("line %d: %.40s is not an integer of 64 bits", n.Line, n.Value)
		}
		return i, nil
	case "!!float":
		var f float64
		if err := n.Decode(&f); err != nil {
			return nil, b.refuse("line %d: %.40s is not a double", n.Line, n.Value)
		}
		if _, err := finite(f); err != nil {
			return nil, b.refuse("line %d: the double must be finite", n.Line)
		}
		return f, nil
	case "!!str", "!!timestamp":
		return newString(n.Value)
	}
	return nil, b.refuse("line %d: the simulator does not read the YAML tag %.64s", n.Line, n.ShortTag())
}
