package expression

import (
	"context"
	"strings"
	"time"
)

// Budget bounds the work of a group of evaluations. Steps count evaluated
// parts and visited values, and text counts characters that are read or
// produced. The time limit runs from the first step and stops work whose cost
// the two counts describe badly.
type Budget struct {
	ctx         context.Context
	limit       time.Duration
	until       time.Time
	steps, text int
	ticks       int
	spent       error
}

// NewBudget returns a budget that also ends with ctx.
func NewBudget(ctx context.Context, limit time.Duration, steps, text int) *Budget {
	return &Budget{ctx: ctx, limit: limit, steps: steps, text: text}
}

// Spent returns the error that ended the budget, or nil. Every use of an
// ended budget fails, so a caller that ignores a fault cannot continue.
func (b *Budget) Spent() error { return b.spent }

func (b *Budget) end(err error) error {
	b.spent = err
	return err
}

// Step spends n steps.
func (b *Budget) Step(n int) error {
	if b.spent != nil {
		return b.spent
	}
	if n < 0 || n > b.steps {
		return b.end(Errorf("The expressions need more evaluation steps than the simulator allows."))
	}
	b.steps -= n
	if b.ticks++; b.ticks%64 != 1 {
		return nil
	}
	if err := b.ctx.Err(); err != nil {
		return b.end(err)
	}
	now := time.Now()
	if b.until.IsZero() {
		b.until = now.Add(b.limit)
	}
	if now.After(b.until) {
		return b.end(Errorf("The expressions take longer than the simulator allows."))
	}
	return nil
}

// Grow spends n characters before the text is read or built.
func (b *Budget) Grow(n int) error {
	if err := b.Step(0); err != nil {
		return err
	}
	if n < 0 || n > b.text {
		return b.end(Errorf("The expressions produce more text than the simulator allows."))
	}
	b.text -= n
	return nil
}

// maxValueDepth is how deep a value may nest. The simulator could store a deeper
// one, but not read it again.
const maxValueDepth = 64

// Measure spends the cost of walking a whole value. Values share members, so a
// short expression can describe one that is far too large to write out.
func (b *Budget) Measure(value any) error { return b.measure(value, 0) }

func (b *Budget) measure(value any, depth int) error {
	if err := b.Step(1); err != nil {
		return err
	}
	if depth > maxValueDepth {
		return b.end(Errorf("The expressions produce a value that nests more than %d levels.", maxValueDepth))
	}
	switch v := value.(type) {
	case string:
		return b.Grow(len(v))
	case []any:
		for _, item := range v {
			if err := b.measure(item, depth+1); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, item := range v {
			if err := b.Grow(len(key)); err != nil {
				return err
			}
			if err := b.measure(item, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// Function is one callable function. Exactly one of Call, which receives
// values, and Lazy, which evaluates its own arguments, is set.
type Function struct {
	Min  int
	Max  int // -1 accepts any number of arguments
	Call func(s *Scope, args []any) (any, error)
	Lazy func(s *Scope, args []*Node) (any, error)
}

// Functions maps lower-case names to functions.
type Functions map[string]*Function

// Scope is the context of one evaluation.
type Scope struct {
	Budget *Budget
	// Host looks up the caller's functions, which take precedence.
	Host func(name string) *Function
	// Library holds the functions of the language.
	Library Functions

	lambda *binding
}

// binding is one lambda variable, linked to the enclosing ones.
type binding struct {
	name  string
	value any
	outer *binding
}

// Eval computes a parsed expression.
func (s *Scope) Eval(n *Node) (any, error) {
	if err := s.Budget.Step(1); err != nil {
		return nil, err
	}
	value := n.Literal
	if n.Name != "" {
		var err error
		if value, err = s.call(n); err != nil {
			return nil, err
		}
	}
	for _, access := range n.Path {
		key, err := s.Eval(access.Key)
		if err != nil {
			return nil, err
		}
		found, ok, err := s.Budget.member(value, key, access.Key.Shown())
		if err != nil && !(access.Safe && value == nil && s.Budget.Spent() == nil) {
			return nil, err
		}
		if !ok && !access.Safe {
			return nil, missing(value, access.Key.Shown())
		}
		value = found
	}
	return value, nil
}

func (s *Scope) call(n *Node) (any, error) {
	var f *Function
	if s.Host != nil {
		f = s.Host(n.Name)
	}
	if f == nil {
		f = s.Library[n.Name]
	}
	if f == nil {
		return nil, Errorf("The template function '%s' is not valid or is not supported by the simulator.", excerpt(n.Name))
	}
	if len(n.Args) < f.Min || f.Max >= 0 && len(n.Args) > f.Max {
		return nil, Errorf("The template function '%s' does not accept %d arguments.", n.Name, len(n.Args))
	}
	if f.Lazy != nil {
		return f.Lazy(s, n.Args)
	}
	args := make([]any, len(n.Args))
	for i, arg := range n.Args {
		value, err := s.Eval(arg)
		if err != nil {
			return nil, err
		}
		args[i] = value
	}
	value, err := f.Call(s, args)
	if e, ok := err.(*Error); ok && !strings.HasPrefix(e.Message, "The template function") {
		return nil, Errorf("The template function '%s' failed: %s", n.Name, e.Message)
	}
	return value, err
}

// member reads a property, compared without case as both languages do, or an
// element. The error reports a value that has neither; shown is the key as an
// error may repeat it.
func (b *Budget) member(value, key any, shown string) (any, bool, error) {
	switch v := value.(type) {
	case map[string]any:
		name, ok := key.(string)
		if !ok {
			return nil, false, Errorf("An object property is read by its name, not by %s.", kindOf(key))
		}
		return b.Property(v, name)
	case []any:
		index, ok := integer(key)
		if !ok {
			return nil, false, Errorf("An array element is read by an integer index, not by %s.", kindOf(key))
		}
		if index < 0 || index >= int64(len(v)) {
			return nil, false, nil
		}
		return v[index], true, nil
	}
	return nil, false, Errorf("The property '%s' cannot be read from %s.", shown, kindOf(value))
}

func missing(value any, shown string) error {
	if _, ok := value.(map[string]any); ok {
		return Errorf("The language expression property '%s' doesn't exist.", shown)
	}
	return Errorf("The language expression property array index '%s' is out of bounds.", shown)
}

// Property finds a member as the function Property does, charging for the
// search among all members that a name in another case needs.
func (b *Budget) Property(object map[string]any, name string) (any, bool, error) {
	if value, ok := object[name]; ok {
		return value, true, nil
	}
	if err := b.Step(1 + len(object)/8); err != nil {
		return nil, false, err
	}
	value, ok := Property(object, name)
	return value, ok, nil
}

// Property finds a member by exact name first and then without case.
func Property(object map[string]any, name string) (any, bool) {
	if value, ok := object[name]; ok {
		return value, true
	}
	for key, value := range object {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return nil, false
}

// bind evaluates body with one more set of lambda variables.
func (s *Scope) bind(names []string, values []any, body *Node) (any, error) {
	inner := *s
	for i, name := range names {
		inner.lambda = &binding{name, values[i], inner.lambda}
	}
	return inner.Eval(body)
}
