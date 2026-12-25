package workflows

import (
	"errors"
	"iter"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxSteps     = 100000
	maxCalls     = 20 // of routines in one another, with main
	maxThreads   = 20 // branches and iterations that run at once
	maxUnhandled = 100
	maxDuration  = 365 * 24 * time.Hour
	maxEntries   = 1000 // steps in the history of an execution

	// A run has a budget of work, so that no source, however its loops and
	// functions multiply, holds the processor for long. A unit is about a
	// nanosecond: a byte that is copied, or a part of a larger cost.
	maxWork = 400_000_000
	// What the budget does not count, the clock does: a run computes at most so
	// long between two waits.
	maxCompute = 30 * time.Second
	// The values that are computed while no variable holds them, such as the
	// first items of a list whose next item is a call.
	maxHeld = 2 * maxData

	costNode = 50  // of a part of an expression
	costStep = 500 // of a step with its entry
)

// machine runs one execution. Its threads take turns and never run at the same
// time. All that they do follows from the source, the argument, the seed and
// the times at which waits ended. So a run that starts again after a stop
// repeats what it did, without an effect, and goes on where it was.
type machine struct {
	program     *program
	environment map[string]string
	seed        []byte
	uuids       uint64
	began, now  time.Time
	clock       func() time.Time
	// wait returns when until has come, with the time that it is then. All
	// threads sleep during the call.
	wait func(until time.Time) (time.Time, error)
	// interrupted returns why the run must end now. It can be nil.
	interrupted func() error

	work, charges, steps int
	used, held           int   // bytes of the variables, and of other values
	final                error // why the execution cannot go on
	zones                map[string]*time.Location

	threads   map[*thread]bool
	ready     []*thread
	asleep    []*thread
	forks     []*fork
	active    int // branches and iterations that do not wait for their own
	unhandled int

	entries []*entry
	current frame // the last step that began
}

// entry is a step in the history.
type entry struct {
	id, parent, previous int64
	routine, step, kind  string
	state                string
	created, updated     time.Time
	thread, progress     string // of an iteration or a branch
	number               int
	exception            string
	changed              bool // since the last time that the history was stored
}

// thread runs main, a branch or an iteration.
type thread struct {
	m            *machine
	env          *env
	routine      *routine
	calls        int
	levels       int // of parallel steps around it
	parent, last int64

	resume  func() (struct{}, bool)
	stop    func()
	yield   func(struct{}) bool
	stopped bool
	wake    time.Time
	ended   func()
}

// env holds the variables of a scope that runs.
type env struct {
	outer *env
	vars  map[string]value
	size  int
}

// fork is a parallel step that runs.
type fork struct {
	parent               *thread
	count, next, running int
	limit                int
	begin                func(int)
	failures             []value
	truncated            bool
}

// signal is how a step or a block ends. Its zero value goes on with the step after.
type signal struct {
	jump  string // the name of a step, break, continue or end
	done  bool   // the routine returns value
	value value
}

func (s signal) goesOn() bool { return s.jump == "" && !s.done }

var errStopped = errors.New("the run was stopped")

// charge takes from the budget of the run before the work is done.
func (m *machine) charge(cost int) error {
	if m.work += cost; m.work > maxWork {
		return m.fail("The execution needs more computation than the limit of the simulator")
	}
	if m.charges++; m.charges%16 == 0 && m.final == nil && m.interrupted != nil {
		m.final = m.interrupted()
	}
	return m.final
}

// hold counts a value that no variable has. The caller releases it.
func (m *machine) hold(size int) error {
	if m.held += size; m.held > maxHeld {
		return memoryError("The values of the steps that run are larger than the memory limit of %d bytes", maxHeld)
	}
	return nil
}

// each computes values one after another. The ones that are ready count until
// all are.
func (t *thread) each(count int, compute func(int) (value, error)) ([]value, error) {
	values, held := make([]value, count), 0
	defer func() { t.m.held -= held }()
	for i := range values {
		v, err := compute(i)
		if err != nil {
			return nil, err
		}
		values[i] = v
		held += sizeOf(v)
		if err := t.m.hold(sizeOf(v)); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// fail ends the execution. The first reason counts.
func (m *machine) fail(format string, args ...any) error {
	if m.final == nil {
		m.final = limitError("ResourceLimitError", format, args...)
	}
	return m.final
}

// run runs main to its end and returns its result.
func (m *machine) run(argument value) (value, error) {
	var result value
	var failed error
	m.threads = map[*thread]bool{}
	defer func() {
		for t := range m.threads {
			t.stop()
		}
	}()
	m.start(&thread{m: m}, func(t *thread) error {
		var args []value
		if len(m.program.main.params) == 1 {
			args = []value{argument}
		}
		result, failed = t.invoke(m.program.main, args)
		return failed
	}, func(error) {})
	for len(m.threads) > 0 {
		m.launch()
		if len(m.ready) > 0 {
			t := m.ready[0]
			m.ready = m.ready[1:]
			if _, alive := t.resume(); !alive {
				delete(m.threads, t)
				t.ended()
			}
			if m.final != nil {
				return nil, m.final
			}
			continue
		}
		if len(m.asleep) == 0 {
			return nil, errors.New("no thread of the workflow can go on")
		}
		first := slices.MinFunc(m.asleep, func(a, b *thread) int { return a.wake.Compare(b.wake) }).wake
		end := m.began.Add(maxDuration)
		if end.Before(first) {
			first = end
		}
		now, err := m.wait(first)
		if err != nil {
			return nil, err
		}
		if m.now = now; !now.Before(end) {
			return nil, limitError("TimeoutError", "The execution ran longer than one year")
		}
		var awake []*thread
		m.asleep = slices.DeleteFunc(m.asleep, func(t *thread) bool {
			if t.wake.After(now) {
				return false
			}
			awake = append(awake, t)
			return true
		})
		slices.SortStableFunc(awake, func(a, b *thread) int { return a.wake.Compare(b.wake) })
		m.ready = append(m.ready, awake...)
	}
	return result, failed
}

// start makes a thread that runs body in the place of parent. done gets the error.
func (m *machine) start(parent *thread, body func(*thread) error, done func(error)) {
	t := &thread{m: m, env: parent.env, routine: parent.routine, calls: parent.calls, levels: parent.levels, parent: parent.parent, last: parent.last}
	var err error
	t.ended = func() { done(err) }
	t.resume, t.stop = iter.Pull(func(yield func(struct{}) bool) {
		t.yield = yield
		err = body(t)
	})
	m.threads[t] = true
	m.ready = append(m.ready, t)
}

// launch starts the branches and iterations for which there is room, and lets
// the parallel steps go on that have none left.
func (m *machine) launch() {
	m.forks = slices.DeleteFunc(m.forks, func(f *fork) bool {
		for f.next < f.count && f.running < f.limit && m.active < maxThreads {
			f.next, f.running, m.active = f.next+1, f.running+1, m.active+1
			f.begin(f.next - 1)
		}
		if f.next < f.count || f.running > 0 {
			return false
		}
		m.ready = append(m.ready, f.parent)
		return true
	})
}

// park lets the other threads run until something makes t ready.
func (t *thread) park() error {
	if t.stopped || !t.yield(struct{}{}) {
		t.stopped = true
		return errStopped
	}
	return nil
}

func (t *thread) sleep(until time.Time) error {
	if !until.After(t.m.now) {
		return nil
	}
	t.wake = until
	t.m.asleep = append(t.m.asleep, t)
	return t.park()
}

// enter opens a scope inside the one of t. The caller defers the result.
func (t *thread) enter(outer *env) (leave func()) {
	before, inner := t.env, &env{outer: outer, vars: map[string]value{}}
	t.env = inner
	return func() {
		t.env = before
		t.m.used -= inner.size
	}
}

func (t *thread) holder(v *variable) *env {
	e := t.env
	for range v.hops {
		e = e.outer
	}
	return e
}

func (t *thread) read(v *variable) (value, error) {
	found, ok := t.holder(v).vars[v.name]
	if !ok {
		return nil, keyError("the variable %s has no value yet", v.name)
	}
	return found, nil
}

func (t *thread) write(v *variable, to value) error {
	return t.store(t.holder(v), v.name, to)
}

func (t *thread) store(e *env, name string, to value) error {
	more := sizeOf(to)
	if old, ok := e.vars[name]; ok {
		more -= sizeOf(old)
	}
	if more > 0 && t.m.used+more > maxData {
		return memoryError("The variables are larger than the memory limit of %d bytes", maxData)
	}
	e.vars[name] = to
	e.size += more
	t.m.used += more
	return nil
}

// fill computes a value of the source.
func (t *thread) fill(from *template) (value, error) {
	if from.fixed {
		return from.constant, nil
	}
	if from.expr != nil {
		v, err := t.evaluate(from.expr)
		var r *raised
		if errors.As(err, &r) && r.at.line == 0 {
			r.at = from.at
		}
		return v, err
	}
	if err := t.m.charge(costNode * (1 + len(from.items))); err != nil {
		return nil, err
	}
	items, err := t.each(len(from.items), func(i int) (value, error) { return t.fill(from.items[i]) })
	if err != nil {
		return nil, err
	}
	if from.keys == nil {
		return newList(items)
	}
	// The items were checked, but they do not count while the keys are computed.
	list, err := newList(items)
	if err != nil {
		return nil, err
	}
	defer func() { t.m.held -= list.size }()
	if err := t.m.hold(list.size); err != nil {
		return nil, err
	}
	keys, err := t.each(len(from.keys), func(i int) (value, error) { return t.fill(from.keys[i]) })
	if err != nil {
		return nil, err
	}
	members := make(map[string]value, len(items))
	for i, key := range keys {
		name, ok := key.(string)
		if !ok {
			return nil, typeError("The key of a map must be a string; got: %s", typeOf(key))
		}
		members[name] = items[i]
	}
	return newObject(members)
}

// begin records a step that starts.
func (t *thread) begin(kind, name string) (*entry, error) {
	m := t.m
	if m.steps++; m.steps > maxSteps {
		return nil, m.fail("The execution ran more than %d steps", maxSteps)
	}
	if err := m.charge(costStep); err != nil {
		return nil, err
	}
	now := m.clock()
	e := &entry{id: int64(m.steps), parent: t.parent, previous: t.last, routine: t.routine.name, step: name, kind: kind,
		state: "STATE_IN_PROGRESS", created: now, updated: now, changed: true}
	t.last = e.id
	if len(m.entries) < maxEntries {
		m.entries = append(m.entries, e)
	}
	m.current = frame{routine: t.routine.name, step: name}
	return e, nil
}

// end records how a step ended.
func (t *thread) end(e *entry, err error) {
	if errors.Is(err, errStopped) {
		return
	}
	e.state, e.updated, e.changed = "STATE_SUCCEEDED", t.m.clock(), true
	if r := (*raised)(nil); errors.As(err, &r) {
		e.state, e.exception = "STATE_FAILED", r.brief()
	}
}

// inside runs work as a step of its own, whose own steps are its children.
func (t *thread) inside(kind, name string, work func(*entry) (signal, error)) (signal, error) {
	e, err := t.begin(kind, name)
	if err != nil {
		return signal{}, err
	}
	before := t.parent
	t.parent = e.id
	s, err := work(e)
	t.parent = before
	t.end(e, err)
	return s, err
}

// invoke runs a routine.
func (t *thread) invoke(r *routine, args []value) (value, error) {
	if t.calls++; t.calls > maxCalls {
		t.calls--
		return nil, raiseTagged([]string{"RecursionError", "RuntimeError"}, "RecursionError: the calls are more than %d deep", maxCalls)
	}
	before := t.routine
	leave := t.enter(nil)
	defer func() {
		leave()
		t.routine = before
		t.calls--
	}()
	t.routine = r
	if err := t.m.charge(costNode * len(r.params)); err != nil {
		return nil, err
	}
	for i, p := range r.params {
		var v value
		if i < len(args) {
			v = args[i]
		} else if p.fallback != nil {
			v = p.fallback.constant
		}
		if err := t.store(t.env, p.name, v); err != nil {
			return nil, err
		}
	}
	s, err := t.block(r.body)
	if e := (*raised)(nil); errors.As(err, &e) {
		e.framed = false
	}
	return s.value, err
}

// block runs steps until one of them leaves it.
func (t *thread) block(b *block) (signal, error) {
	for i := 0; i < len(b.steps); {
		s := b.steps[i]
		how, err := signal{}, error(nil)
		if s.kind != "" {
			how, err = t.inside(s.kind, s.entry, func(*entry) (signal, error) { return t.perform(s) })
		}
		if err != nil {
			if r := (*raised)(nil); errors.As(err, &r) && !r.framed {
				at := place{line: s.line}
				if len(r.trace) == 0 && r.at.line > 0 {
					at = r.at
				}
				r.trace, r.framed = append(r.trace, frame{t.routine.name, s.name, at}), true
			}
			return signal{}, err
		}
		if how.goesOn() {
			how.jump = s.next
		}
		if how.jump == "end" {
			return signal{done: true}, nil
		}
		to, here := b.labels[how.jump]
		switch {
		case here:
			i = to
		case how.jump != "" || how.done:
			return how, nil
		default:
			i++
		}
	}
	return signal{}, nil
}

// perform does what a step says.
func (t *thread) perform(s *step) (signal, error) {
	switch s.kind {
	case "STEP_ASSIGN":
		for _, a := range s.assign {
			if err := t.assign(a); err != nil {
				return signal{}, err
			}
		}
	case "STEP_STD_LIB_CALL", "STEP_SUBWORKFLOW_CALL":
		args, err := t.arguments(s.call)
		if err != nil {
			return signal{}, err
		}
		var v value
		if s.call.routine != nil {
			v, err = t.invoke(s.call.routine, args)
		} else {
			v, err = s.call.function.run(t, args)
		}
		if err == nil && s.result != nil {
			err = t.write(s.result, v)
		}
		return signal{}, err
	case "STEP_SWITCH":
		return t.choose(s)
	case "STEP_FOR":
		return t.iterate(s)
	case "STEP_PARALLEL_FOR", "STEP_PARALLEL_BRANCH":
		return signal{}, t.parallel(s)
	case "STEP_TRY_RETRY_EXCEPT":
		return t.attempt(s)
	case "STEP_RAISE":
		v, err := t.fill(s.value)
		if err != nil {
			return signal{}, err
		}
		if _, isMap := v.(*object); !isMap && typeOf(v) != "string" {
			return signal{}, typeError("Only a string or a map can be raised; got: %s", typeOf(v))
		}
		if err := t.m.charge(16 * sizeOf(v)); err != nil {
			return signal{}, err
		}
		text, err := encodeJSON(v, "", "")
		if err != nil {
			return signal{}, err
		}
		return signal{}, &raised{payload: v, text: "RuntimeError: " + cut(text, 2000), at: s.value.at}
	case "STEP_RETURN":
		v, err := t.fill(s.value)
		return signal{done: true, value: v}, err
	}
	return signal{}, nil
}

// cut shortens a text to about most bytes.
func cut(text string, most int) string {
	if len(text) <= most {
		return text
	}
	return strings.ToValidUTF8(text[:most], "") + "..."
}

func (t *thread) assign(a assignment) error {
	v, err := t.fill(a.value)
	if err != nil {
		return err
	}
	if len(a.path) > 0 {
		path := make([]value, len(a.path))
		for i, key := range a.path {
			if path[i], err = t.evaluate(key); err != nil {
				return err
			}
		}
		root, err := t.read(a.target)
		if err != nil {
			return err
		}
		if v, err = t.replace(root, path, v); err != nil {
			return err
		}
	}
	return t.write(a.target, v)
}

// replace returns a copy of in with another element at path.
func (t *thread) replace(in value, path []value, to value) (value, error) {
	if len(path) == 0 {
		return to, nil
	}
	switch in := in.(type) {
	case *list:
		i, err := position(path[0], len(in.items))
		if err != nil {
			return nil, err
		}
		v, err := t.replace(in.items[i], path[1:], to)
		if err != nil {
			return nil, err
		}
		if err := t.m.charge(len(in.items) * 4 * word); err != nil {
			return nil, err
		}
		items := slices.Clone(in.items)
		items[i] = v
		return newList(items)
	case *object:
		name, ok := path[0].(string)
		if !ok {
			return nil, typeError("The key of a map must be a string; got: %s", typeOf(path[0]))
		}
		inner, there := in.members[name]
		if !there && len(path) > 1 {
			return nil, keyError("key not found: %.200s", name)
		}
		v, err := t.replace(inner, path[1:], to)
		if err != nil {
			return nil, err
		}
		return t.changed(in, func(members map[string]value) error { members[name] = v; return nil })
	}
	return nil, typeError("Only an element of a list or a map can be assigned; got: %s", typeOf(in))
}

// arguments puts the arguments of a call in the order of the parameters.
func (t *thread) arguments(c *call) ([]value, error) {
	params := c.parameters()
	args := make([]value, len(params))
	for i, p := range params {
		if p.fallback != nil {
			args[i] = p.fallback.constant
		}
	}
	if c.args == nil {
		return args, nil
	}
	v, err := t.fill(c.args)
	if err != nil {
		return nil, err
	}
	names, items := []string{}, []value{}
	switch v := v.(type) {
	case nil:
	case *list:
		items = v.items
	case *object:
		if err := t.m.charge(16 * v.size); err != nil {
			return nil, err
		}
		names = v.keys()
		for i, p := range params {
			if arg, given := v.members[p.name]; given {
				args[i] = arg
			}
		}
	default:
		return nil, typeError("The arguments of a call must be a map or a list; got: %s", typeOf(v))
	}
	if err := c.arity(names, len(items)); err != nil {
		return nil, typeError("%v", err)
	}
	copy(args, items)
	return args, nil
}

func (t *thread) choose(s *step) (signal, error) {
	for _, c := range s.conditions {
		v, err := t.fill(c.when)
		if err != nil {
			return signal{}, err
		}
		yes, ok := v.(bool)
		if !ok {
			return signal{}, typeError("The condition must be a boolean; got: %s", typeOf(v))
		}
		if !yes {
			continue
		}
		return t.inside(c.action.kind, c.action.entry, func(*entry) (signal, error) {
			if c.action.body == nil {
				return signal{}, nil
			}
			how, err := t.block(c.action.body)
			if err == nil && how.goesOn() {
				how.jump = c.action.next
			}
			return how, err
		})
	}
	return signal{}, nil
}

// span returns how many times a loop runs, and the value of each time. A list
// counts as held until the caller calls release, also after an error.
func (t *thread) span(l *loop) (count int, at func(int) value, release func(), err error) {
	size := 0
	release = func() { t.m.held -= size }
	count, at, err = t.bounds(l, &size)
	return count, at, release, err
}

func (t *thread) bounds(l *loop, size *int) (int, func(int) value, error) {
	if l.in != nil {
		v, err := t.fill(l.in)
		if err != nil {
			return 0, nil, err
		}
		items, ok := v.(*list)
		if !ok {
			return 0, nil, typeError("A loop runs over a list, such as keys(map) for a map; got: %s", typeOf(v))
		}
		*size = items.size
		return len(items.items), func(i int) value { return items.items[i] }, t.m.hold(items.size)
	}
	v, err := t.fill(l.span)
	if err != nil {
		return 0, nil, err
	}
	bounds, ok := v.(*list)
	if !ok || len(bounds.items) != 2 {
		return 0, nil, typeError("The range of a loop must be a list of two numbers")
	}
	from, to, ok := doubles(bounds.items[0], bounds.items[1])
	if !ok {
		return 0, nil, typeError("The range of a loop must be a list of two numbers; got: %s and %s", typeOf(bounds.items[0]), typeOf(bounds.items[1]))
	}
	if to < from {
		return 0, nil, nil
	}
	// No loop gets further than maxSteps.
	count := int(math.Min(math.Floor(to-from)+1, maxSteps+1))
	first, whole := bounds.items[0].(int64)
	if _, too := bounds.items[1].(int64); whole && too {
		return count, func(i int) value { return first + int64(i) }, nil
	}
	return count, func(i int) value { return from + float64(i) }, nil
}

// turn runs one iteration in the scope that the caller opened.
func (t *thread) turn(l *loop, name string, i int, v value, thread, progress string) (signal, error) {
	return t.inside("STEP_FOR_ITERATION", name, func(e *entry) (signal, error) {
		e.thread, e.progress, e.number = thread, progress, i+1
		if err := t.write(l.value, v); err != nil {
			return signal{}, err
		}
		if l.index != nil {
			if err := t.write(l.index, int64(i)); err != nil {
				return signal{}, err
			}
		}
		return t.block(l.body)
	})
}

func (t *thread) iterate(s *step) (signal, error) {
	count, at, release, err := t.span(s.loop)
	defer release()
	if err != nil {
		return signal{}, err
	}
	defer t.enter(t.env)()
	for i := range count {
		how, err := t.turn(s.loop, s.entry, i, at(i), "", "PROGRESS_TYPE_FOR")
		switch {
		case err != nil || how.done:
			return how, err
		case how.jump == "break":
			return signal{}, nil
		}
	}
	return signal{}, nil
}

func (t *thread) parallel(s *step) error {
	if t.levels >= maxLevels {
		return raiseTagged([]string{"RuntimeError"}, "Parallel steps run at most %d deep in one another", maxLevels)
	}
	m := t.m
	f := &fork{parent: t, count: len(s.branches), limit: maxThreads}
	if s.limit != nil {
		v, err := t.fill(s.limit)
		if err != nil {
			return err
		}
		n, ok := v.(int64)
		if !ok || n < 1 {
			return typeError("The concurrency_limit must be a positive integer")
		}
		f.limit = int(min(n, maxThreads))
	}
	at := func(int) value { return nil }
	if s.loop != nil {
		var err error
		var release func()
		f.count, at, release, err = t.span(s.loop)
		defer release()
		if err != nil {
			return err
		}
	}
	if f.count == 0 {
		return nil
	}
	f.begin = func(i int) {
		id := strconv.Itoa(i)
		m.start(t, func(c *thread) error {
			c.levels++
			defer c.enter(c.env)()
			var err error
			if s.loop != nil {
				_, err = c.turn(s.loop, s.entry, i, at(i), id, "PROGRESS_TYPE_PARALLEL_FOR")
				return err
			}
			branch := s.branches[i]
			_, err = c.inside(branch.kind, branch.entry, func(e *entry) (signal, error) {
				e.thread, e.progress = id, "PROGRESS_TYPE_PARALLEL_BRANCH"
				return c.block(branch.body)
			})
			return err
		}, func(err error) {
			f.running--
			m.active--
			f.add(m, id, err)
		})
	}
	// A thread that waits for its own does not count.
	if t.levels > 0 {
		m.active--
		defer func() { m.active++ }()
	}
	m.forks = append(m.forks, f)
	if err := t.park(); err != nil {
		return err
	}
	if len(f.failures) == 0 {
		return nil
	}
	return f.raise()
}

// add keeps the error of a branch or an iteration, without its payload when
// that would take most of the memory that is left.
func (f *fork) add(m *machine, id string, err error) {
	var r *raised
	if !errors.As(err, &r) || r.final {
		return
	}
	if m.unhandled++; m.unhandled > maxUnhandled {
		_ = m.fail("The execution has more than %d unhandled exceptions in its parallel steps", maxUnhandled)
		return
	}
	detail, broken := newObject(map[string]value{"context": r.context(), "payload": r.payload})
	taken := 0
	for _, failure := range f.failures {
		taken += sizeOf(failure)
	}
	members := map[string]value{"id": id, "error": detail}
	if broken != nil || taken+detail.size > (maxData-m.used)*9/10 {
		members["error"], f.truncated = nil, true
	}
	failure, _ := newObject(members)
	f.failures = append(f.failures, failure)
}

func (f *fork) raise() error {
	const text = "UnhandledBranchError: One or more branches or iterations encountered an unhandled runtime error"
	branches, err := newList(f.failures)
	if err != nil {
		return err
	}
	tags, _ := newList([]value{"UnhandledBranchError", "RuntimeError"})
	payload, err := newObject(map[string]value{"branches": branches, "message": text, "tags": tags, "truncated": f.truncated})
	if err != nil {
		return err
	}
	return &raised{payload: payload, text: text}
}

// attempt runs a try, again after a wait while its retry says so, and then its except.
func (t *thread) attempt(s *step) (signal, error) {
	var delay, most, factor float64
	for tries := int64(0); ; tries++ {
		how, err := t.inside("STEP_TRY", s.entry, func(*entry) (signal, error) { return t.block(s.body) })
		var r *raised
		if !errors.As(err, &r) || r.final {
			return how, err
		}
		again := false
		if s.retry != nil {
			var wrong error
			if again, wrong = t.retries(s.retry, tries, r.payload); wrong != nil {
				return signal{}, wrong
			}
		}
		if again {
			_, err := t.inside("STEP_RETRY", s.entry, func(*entry) (signal, error) {
				if tries == 0 {
					var err error
					if delay, most, factor, err = t.backoff(s.retry); err != nil {
						return signal{}, err
					}
				}
				wait := min(delay, most)
				delay = wait * factor
				return signal{}, t.sleep(t.m.now.Add(time.Duration(min(wait, maxSleep) * float64(time.Second))))
			})
			if err != nil {
				return signal{}, err
			}
			continue
		}
		if s.except == nil {
			return signal{}, err
		}
		return t.inside(s.except.kind, s.except.entry, func(*entry) (signal, error) {
			defer t.enter(t.env)()
			if err := t.write(s.caught, r.payload); err != nil || s.except.body == nil {
				return signal{}, err
			}
			return t.block(s.except.body)
		})
	}
}

// retries asks the predicate of a retry about an error.
func (t *thread) retries(r *retry, tries int64, payload value) (bool, error) {
	limit, err := t.fill(r.limit)
	if err != nil {
		return false, err
	}
	n, ok := limit.(int64)
	if !ok || n < 0 {
		return false, typeError("The max_retries must be an integer that is not negative")
	}
	if tries >= n {
		return false, nil
	}
	var v value
	if r.routine != nil {
		v, err = t.invoke(r.routine, []value{payload})
	} else {
		v, err = r.function.run(t, []value{payload})
	}
	if err != nil {
		return false, err
	}
	yes, ok := v.(bool)
	if !ok {
		return false, typeError("The predicate of retry must return a boolean; got: %s", typeOf(v))
	}
	return yes, nil
}

func (t *thread) backoff(r *retry) (delay, most, factor float64, err error) {
	for _, one := range []struct {
		from *template
		to   *float64
		name string
	}{{r.delay, &delay, "initial_delay"}, {r.most, &most, "max_delay"}, {r.factor, &factor, "multiplier"}} {
		v, err := t.fill(one.from)
		if err != nil {
			return 0, 0, 0, err
		}
		n, ok := toDouble(v)
		if !ok || !(n >= 0) {
			return 0, 0, 0, typeError("The %s must be a number that is not negative", one.name)
		}
		*one.to = n
	}
	return delay, most, factor, nil
}

// brief is the payload for the history, where it is kept short.
func (r *raised) brief() string {
	if r.short == "" {
		text := cut(r.text, 500)
		if sizeOf(r.payload) <= 2000 {
			// Characters that JSON escapes take up to six times their bytes.
			if whole, err := encodeJSON(r.payload, "", ""); err == nil && len(whole) <= 4000 {
				r.short = whole
				return whole
			}
		}
		r.short, _ = encodeJSON(text, "", "")
	}
	return r.short
}
