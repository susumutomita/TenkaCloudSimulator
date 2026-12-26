package workflows

import (
	"regexp/syntax"
	"unicode/utf8"
)

const (
	maxPattern = 1000 // bytes of a regular expression
	// Repetitions in one another make a large program from a short pattern.
	maxProgram = 50000 // instructions
)

// span is where a match stands in a text, in bytes.
type span struct{ from, to int }

// finder finds what package regexp finds after Longest: the leftmost match and,
// of these, the longest. A search of package regexp cannot be stopped, and its
// time grows with the square of the text when each match looks at all that
// follows. So the finder follows all states itself and charges every character.
type finder struct {
	machine    *machine
	program    *syntax.Prog
	added      []int // the list to which an instruction was added last
	list       int   // counts the lists of states
	visited    int
	now, after []pending
}

// pending is an instruction that reads the next character for a match from start on.
type pending struct {
	at    uint32
	start int
}

// search finds the leftmost longest matches of a pattern, at most so many when
// most is not negative.
func (t *thread) search(s, pattern string, most int) ([]span, error) {
	if len(pattern) > maxPattern {
		return nil, valueError("The simulator accepts a regular expression of at most %d bytes", maxPattern)
	}
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, valueError("The regular expression is not valid")
	}
	size := instructions(tree)
	if size > maxProgram {
		return nil, valueError("The repetitions of the regular expression are larger than the limit of the simulator")
	}
	if err := t.m.charge(200 * size); err != nil {
		return nil, err
	}
	program, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return nil, valueError("The regular expression is not valid")
	}
	f := &finder{machine: t.m, program: program, added: make([]int, len(program.Inst))}
	found, last := []span{}, -1
	for at := 0; at <= len(s) && len(found) != most; {
		m, ok, err := f.next(s, at)
		if err != nil || !ok {
			return found, err
		}
		// An empty match right after another match does not count.
		counts := m.to != at || m.from != last
		if m.to == at {
			_, width := decode(s, at)
			at += max(width, 1)
		} else {
			at = m.to
		}
		if last = m.to; counts {
			found = append(found, m)
		}
	}
	return found, nil
}

// instructions is about the size of the program of a regular expression.
func instructions(tree *syntax.Regexp) int {
	size := 2
	if tree.Op == syntax.OpLiteral {
		size += len(tree.Rune)
	}
	for _, sub := range tree.Sub {
		size = min(size+instructions(sub), maxProgram+1)
	}
	if tree.Op == syntax.OpRepeat {
		size *= max(tree.Min, tree.Max, 1)
	}
	return min(size, maxProgram+1)
}

// decode reads the character at a place, -1 at the end.
func decode(s string, at int) (rune, int) {
	if at >= len(s) {
		return -1, 0
	}
	return utf8.DecodeRuneInString(s[at:])
}

// next finds the first match from at on.
func (f *finder) next(s string, at int) (found span, ok bool, err error) {
	before := rune(-1)
	if at > 0 {
		before, _ = utf8.DecodeLastRuneInString(s[:at])
	}
	r, width := decode(s, at)
	now, after := f.now[:0], f.after[:0]
	defer func() { f.now, f.after = now, after }()
	f.list++
	for {
		// The states stay in the order of their starts, the leftmost first.
		if !ok {
			now = f.add(now, uint32(f.program.Start), at, syntax.EmptyOpContext(before, r))
		} else if len(now) == 0 {
			return found, ok, nil
		}
		if err := f.machine.charge(20 + 10*(f.visited+len(now))); err != nil {
			return found, false, err
		}
		f.visited = 0
		following, next := decode(s, at+width)
		flags := syntax.EmptyOpContext(r, following)
		f.list++
		after = after[:0]
		for _, one := range now {
			if ok && one.start > found.from {
				continue
			}
			i := &f.program.Inst[one.at]
			if i.Op == syntax.InstMatch {
				if !ok || one.start < found.from || at > found.to {
					found, ok = span{one.start, at}, true
				}
			} else if width > 0 && reads(i, r) {
				after = f.add(after, i.Out, one.start, flags)
			}
		}
		if width == 0 {
			return found, ok, nil
		}
		now, after = after, now
		at += width
		before, r, width = r, following, next
	}
}

func reads(i *syntax.Inst, r rune) bool {
	switch i.Op {
	case syntax.InstRune, syntax.InstRune1:
		return i.MatchRune(r)
	case syntax.InstRuneAny:
		return true
	case syntax.InstRuneAnyNotNL:
		return r != '\n'
	}
	return false
}

// add puts the instructions that read a character, and that can come next, into to.
func (f *finder) add(to []pending, at uint32, start int, flags syntax.EmptyOp) []pending {
	if f.added[at] == f.list {
		return to
	}
	f.added[at] = f.list
	f.visited++
	switch i := &f.program.Inst[at]; i.Op {
	case syntax.InstFail:
	case syntax.InstAlt, syntax.InstAltMatch:
		return f.add(f.add(to, i.Out, start, flags), i.Arg, start, flags)
	case syntax.InstEmptyWidth:
		if syntax.EmptyOp(i.Arg)&^flags == 0 {
			return f.add(to, i.Out, start, flags)
		}
	case syntax.InstCapture, syntax.InstNop:
		return f.add(to, i.Out, start, flags)
	default:
		return append(to, pending{at, start})
	}
	return to
}
