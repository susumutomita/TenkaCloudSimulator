package functions

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// function is one function of an app with its trigger and its bindings, as
// function.json or the decorators of function_app.py declare them.
type function struct {
	Name   string
	Module string // of the package, with dots
	Entry  string
	Script string
	Off    bool // "disabled" of function.json
	// Bindings are kept as they were declared, for the resource manager.
	Bindings []map[string]any

	// What starts the function by itself, with the app settings put in. Both are
	// empty for a function that is switched off.
	queue, schedule string
	last, next      int64 // times of the timer
}

// The members of the bindings that the simulator has, besides type, direction
// and name. A trigger is the only binding with the direction in.
var triggers = map[string][]string{
	"httpTrigger":  {"authLevel", "methods", "route"},
	"timerTrigger": {"schedule", "runOnStartup", "useMonitor"},
	"queueTrigger": {"queueName", "connection"},
}

var outputs = map[string][]string{
	"http":  {},
	"queue": {"queueName", "connection"},
}

const (
	maxFunctions = 64
	maxRoute     = 512
	maxBindings  = 8
)

var (
	functionName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,127}$`)
	argumentName = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]{0,127}|\$return)$`)
	moduleName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)*$`)
	methods      = []string{"GET", "POST", "DELETE", "HEAD", "PATCH", "PUT", "OPTIONS"}
)

// binding returns the text of a member of a binding.
func member(binding map[string]any, name string) string {
	text, _ := binding[name].(string)
	return text
}

// trigger is the binding that starts the function. check has seen that there
// is one.
func (f *function) trigger() map[string]any {
	for _, b := range f.Bindings {
		if triggers[member(b, "type")] != nil {
			return b
		}
	}
	return map[string]any{}
}

func (f *function) kind() string { return member(f.trigger(), "type") }

// check refuses every part of a function that the simulator does not have.
func (f *function) check() error {
	if !functionName.MatchString(f.Name) {
		return wrong("The name of a function has at most 128 letters, digits, hyphens and underscores and starts with a letter: %.200q.", f.Name)
	}
	if !moduleName.MatchString(f.Module) || !argumentName.MatchString(f.Entry) {
		return wrong("The function %s has a script or an entry point whose name the simulator cannot load.", f.Name)
	}
	if len(f.Bindings) > maxBindings {
		return wrong("The function %s has more than %d bindings.", f.Name, maxBindings)
	}
	started, names, http := 0, map[string]bool{}, 0
	for _, b := range f.Bindings {
		kind, direction, name := member(b, "type"), strings.ToLower(member(b, "direction")), member(b, "name")
		known, starts := triggers[kind]
		if !starts {
			known = outputs[kind]
		}
		switch {
		case known == nil:
			return wrong("The function %s has a binding of the type %.100q. The simulator has %s.", f.Name, kind,
				strings.Join(slices.Sorted(maps.Keys(triggers)), ", ")+" and, as outputs, "+strings.Join(slices.Sorted(maps.Keys(outputs)), " and "))
		case starts && direction != "in" && direction != "", !starts && direction != "out":
			return wrong("The binding %.100q of the function %s has the wrong direction.", kind, f.Name)
		case !argumentName.MatchString(name) || names[name] || starts && name == "$return":
			return wrong("The function %s has a binding without a name of its own: %.200q.", f.Name, name)
		}
		names[name] = true
		for _, given := range slices.Sorted(maps.Keys(b)) {
			if !slices.Contains([]string{"type", "direction", "name"}, given) && !slices.Contains(known, given) {
				return wrong("The function %s sets %.100q in its %s. The simulator does not have it.", f.Name, given, kind)
			}
		}
		if starts {
			started++
		}
		if kind == "http" {
			http++
		}
		if err := f.members(kind, b); err != nil {
			return err
		}
	}
	switch {
	case started != 1:
		return wrong("The function %s must have exactly one trigger.", f.Name)
	case http > 1 || http == 1 && f.kind() != "httpTrigger":
		return wrong("The function %s can have one http output, and only with an httpTrigger.", f.Name)
	}
	return nil
}

// members checks the values of a binding.
func (f *function) members(kind string, b map[string]any) error {
	switch kind {
	case "http":
		return nil
	case "timerTrigger":
		for _, flag := range []string{"runOnStartup", "useMonitor"} {
			if _, is := b[flag].(bool); b[flag] != nil && !is {
				return wrong("The %s of the function %s must be true or false.", flag, f.Name)
			}
		}
		if member(b, "schedule") == "" {
			return wrong("The function %s has no schedule.", f.Name)
		}
		return nil
	case "queue", "queueTrigger":
		if member(b, "queueName") == "" {
			return wrong("A %s of the function %s has no queueName.", kind, f.Name)
		}
		if _, is := b["connection"].(string); b["connection"] != nil && !is {
			return wrong("The connection of the function %s must be a text.", f.Name)
		}
		return nil
	}
	// Without a level, Azure asks for a function key.
	if level := cmp.Or(member(b, "authLevel"), "function"); !strings.EqualFold(level, "anonymous") {
		return wrong("The function %s has the authLevel %.50q, which needs a key. The simulator makes no function or host keys, so every HTTP function must say anonymous. The local token of the simulator still protects it.", f.Name, level)
	}
	if given, there := b["methods"]; there {
		list, ok := given.([]any)
		if !ok || len(list) > len(methods) {
			return wrong("The function %s must give its methods as a list.", f.Name)
		}
		for _, one := range list {
			text, _ := one.(string)
			if !slices.Contains(methods, strings.ToUpper(text)) {
				return wrong("The function %s has the unknown method %.50q.", f.Name, text)
			}
		}
	}
	if given, there := b["route"]; there {
		if _, ok := given.(string); !ok && given != nil {
			return wrong("The route of the function %s must be a text.", f.Name)
		}
	}
	_, err := f.route()
	return err
}

// takes reports whether an HTTP function has the method.
func (f *function) takes(method string) bool {
	list, there := f.trigger()["methods"].([]any)
	return !there || len(list) == 0 || slices.ContainsFunc(list, func(one any) bool {
		text, _ := one.(string)
		return strings.EqualFold(text, method)
	})
}

// A route is a template of ASP.NET, such as products/{category:alpha}/{id:int?}.
type route []part

type part struct {
	literal, name  string
	rules          []rule
	optional, rest bool
}

type rule struct {
	name      string
	low, high int64
}

var (
	variable = regexp.MustCompile(`^\{(\*{0,2})([A-Za-z_][A-Za-z0-9_]{0,63})((?::[A-Za-z]+(?:\(-?\d{1,18}(?:,-?\d{1,18})?\))?)*)(\??)\}$`)
	ruleForm = regexp.MustCompile(`:([A-Za-z]+)(?:\((-?\d+)(?:,(-?\d+))?\))?`)
	guidForm = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	letters  = regexp.MustCompile(`^[A-Za-z]*$`)
)

// arguments is the number of the values of each constraint.
var arguments = map[string][]int{"alpha": {0}, "int": {0}, "long": {0}, "bool": {0}, "guid": {0},
	"length": {1, 2}, "minlength": {1}, "maxlength": {1}, "min": {1}, "max": {1}, "range": {2}}

// route reads the template of an HTTP function, without the prefix. An empty
// one is the name of the function, as in Azure.
func (f *function) route() (route, error) {
	text := strings.Trim(member(f.trigger(), "route"), "/")
	if text == "" {
		text = f.Name
	}
	if len(text) > maxRoute || !utf8.ValidString(text) {
		return nil, wrong("The route of the function %s is longer than %d bytes.", f.Name, maxRoute)
	}
	out, names := route{}, map[string]bool{}
	words := strings.Split(text, "/")
	for i, word := range words {
		p := part{literal: word}
		if strings.ContainsAny(word, "{}*?%") {
			found := variable.FindStringSubmatch(word)
			if found == nil || names[strings.ToLower(found[2])] {
				return nil, wrong("The function %s has the route segment %.100q. A segment is a plain text or one variable such as {id:int?}, with the constraints %s.",
					f.Name, word, strings.Join(slices.Sorted(maps.Keys(arguments)), ", "))
			}
			names[strings.ToLower(found[2])] = true
			p = part{name: found[2], rest: found[1] != "", optional: found[4] != "" || found[1] != ""}
			if p.optional && i != len(words)-1 {
				return nil, wrong("The function %s has an optional variable that does not end its route.", f.Name)
			}
			for _, one := range ruleForm.FindAllStringSubmatch(found[3], -1) {
				r, given := rule{name: strings.ToLower(one[1])}, 0
				for n, value := range one[2:] {
					if value == "" {
						continue
					}
					number, err := strconv.ParseInt(value, 10, 64)
					if err != nil {
						return nil, err // The form allows 18 digits, which fit.
					}
					if given++; n == 0 {
						r.low, r.high = number, number
					} else {
						r.high = number
					}
				}
				if !slices.Contains(arguments[r.name], given) {
					return nil, wrong("The function %s has the route constraint %.100q, which the simulator does not have.", f.Name, one[0])
				}
				p.rules = append(p.rules, r)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// allows reports whether a value keeps a constraint.
func (r rule) allows(value string) bool {
	n, err := strconv.ParseInt(value, 10, 64)
	size := int64(utf8.RuneCountInString(value))
	switch r.name {
	case "alpha":
		return letters.MatchString(value)
	case "int":
		return err == nil && n >= -1<<31 && n < 1<<31
	case "long":
		return err == nil
	case "bool":
		return strings.EqualFold(value, "true") || strings.EqualFold(value, "false")
	case "guid":
		return guidForm.MatchString(value)
	case "length":
		return size >= r.low && size <= r.high
	case "minlength":
		return size >= r.low
	case "maxlength":
		return size <= r.low
	case "min":
		return err == nil && n >= r.low
	case "max":
		return err == nil && n <= r.low
	}
	return err == nil && n >= r.low && n <= r.high
}

// match compares the segments of a path with the route.
func (t route) match(words []string) (map[string]string, bool) {
	values := map[string]string{}
	for i, p := range t {
		switch {
		case p.rest:
			values[p.name] = strings.Join(words[min(i, len(words)):], "/")
			return values, true
		case i >= len(words) || words[i] == "":
			return values, p.optional && i >= len(words)
		case p.name == "":
			if !strings.EqualFold(p.literal, words[i]) {
				return nil, false
			}
			continue
		}
		if slices.ContainsFunc(p.rules, func(r rule) bool { return !r.allows(words[i]) }) {
			return nil, false
		}
		values[p.name] = words[i]
	}
	return values, len(words) == len(t)
}

// before orders routes as ASP.NET does: a text goes before a variable with a
// constraint, that one before a variable without one, and the rest comes last.
func (t route) before(other route) int {
	return slices.CompareFunc(t, other, func(a, b part) int { return cmp.Compare(a.rank(), b.rank()) })
}

func (p part) rank() int {
	switch {
	case p.name == "":
		return 0
	case p.rest:
		return 3
	case len(p.rules) > 0:
		return 1
	}
	return 2
}
