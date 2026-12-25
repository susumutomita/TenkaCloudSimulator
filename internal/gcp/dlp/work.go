package dlp

import (
	"context"
	"errors"
	"io"
	"regexp"
	"regexp/syntax"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The most that one request about content may cost. A step takes about 10 ns or
// less, so the time ends the work only on a slow or busy machine.
const (
	maxSteps    = 1_000_000_000
	maxMade     = 8 << 20 // bytes of the reply
	maxDuration = 10 * time.Second
	betweenLook = 1 << 20 // steps between two looks at the clock
)

// work is what one request may still do. Everything whose cost a caller can
// choose is charged here before it is done.
type work struct {
	context      context.Context
	steps, bytes int64
	look         int64
	err          error // why the work ended
}

func newWork(ctx context.Context) (*work, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, maxDuration)
	return &work{context: ctx, steps: maxSteps, bytes: maxMade, look: betweenLook}, cancel
}

// spend charges steps, and reports false when the work has to end.
func (w *work) spend(steps int64) bool {
	if w.err != nil {
		return false
	}
	w.steps -= steps
	if w.look -= steps; w.look < 0 {
		w.look = betweenLook
		w.err = w.context.Err()
		if errors.Is(w.err, context.DeadlineExceeded) {
			w.err = &rest.Error{Code: 504, Status: "DEADLINE_EXCEEDED", Message: "The request took longer than the " + maxDuration.String() + " that the simulator gives to one."}
		}
	}
	if w.steps < 0 && w.err == nil {
		w.err = rest.Exhausted("The request needs more work than the simulator does for one. Send less content, or fewer and simpler regular expressions, words and rules.")
	}
	return w.err == nil
}

// produce charges the bytes of a part of the reply.
func (w *work) produce(bytes int) bool {
	if w.bytes -= int64(bytes); w.bytes < 0 && w.err == nil {
		w.err = rest.Exhausted("The reply would have more than %d bytes. Send less content, or shorter replacements.", maxMade)
	}
	return w.spend(int64(bytes) / 8)
}

// pattern is a regular expression of a caller.
type pattern struct {
	first *regexp.Regexp // from the start of a text
	// later begins at the character before the place where the search goes on,
	// so that ^ and \b see what is there. Its first group is the expression.
	later *regexp.Regexp
	whole *regexp.Regexp // the expression as all of a text
	cost  int64          // of one character
}

// compile checks the size of a regular expression before it is built, because
// a short one can have many instructions. Its errors do not repeat it.
func (c *plan) compile(where, text string) (*pattern, error) {
	if text == "" || len(text) > 4*maxPattern || utf8.RuneCountInString(text) > maxPattern {
		return nil, rest.Invalid("%s.pattern must have 1 to %d characters.", where, maxPattern)
	}
	tree, err := syntax.Parse(text, syntax.Perl)
	if err != nil {
		reason := "it cannot be read"
		var wrong *syntax.Error
		if errors.As(err, &wrong) {
			reason = wrong.Code.String()
		}
		return nil, rest.Invalid("%s.pattern is not a valid RE2 expression: %s.", where, reason)
	}
	size := instructions(tree)
	if c.programs += size; size > maxProgram || c.programs > maxPrograms {
		return nil, rest.Invalid("%s.pattern is too large. The simulator allows about %d instructions for one pattern and %d for all of a request.", where, maxProgram, maxPrograms)
	}
	p := &pattern{cost: 4 + size}
	canonical := tree.String() // has no \Q without its \E, which would swallow what follows here
	for target, source := range map[**regexp.Regexp]string{&p.first: canonical, &p.later: `\A(?s:.)(?s:.*?)(` + canonical + `)`, &p.whole: `\A(?:` + canonical + `)\z`} {
		if *target, err = regexp.Compile(source); err != nil {
			return nil, rest.Invalid("%s.pattern is too large.", where)
		}
	}
	return p, nil
}

// instructions is about the size of the program of an expression. The parser
// allows at most 1000 repetitions, nested ones multiplied, and 1000 levels.
func instructions(re *syntax.Regexp) int64 {
	size := int64(1)
	switch re.Op {
	case syntax.OpLiteral:
		size += int64(len(re.Rune))
	case syntax.OpCharClass:
		size += int64(len(re.Rune)) / 16 // of all letters there are hundreds of ranges
	}
	for _, sub := range re.Sub {
		size += instructions(sub) + 1
	}
	if re.Op == syntax.OpRepeat {
		size *= int64(max(re.Max, re.Min+1, 1))
	}
	return size
}

// reader gives a text to a regular expression and charges what it reads. It
// ends the text when the work ends. So a match costs what it reads, whatever the
// expression is, and there is no input for which the search is not charged.
type reader struct {
	text string
	at   int
	cost int64
	work *work
}

func (r *reader) ReadRune() (rune, int, error) {
	if r.at >= len(r.text) || !r.work.spend(r.cost) {
		return 0, 0, io.EOF
	}
	c, size := utf8.DecodeRuneInString(r.text[r.at:])
	r.at += size
	return c, size, nil
}

// startCost is what a search costs before it reads.
const startCost = 100

// each calls found with the places of the matches that are not empty and do not
// overlap, from left to right, until it returns false.
func (p *pattern) each(text string, w *work, found func(places []int) bool) error {
	for from := 0; from < len(text); {
		re, start := p.first, 0
		if from > 0 {
			_, size := utf8.DecodeLastRuneInString(text[:from])
			re, start = p.later, from-size
		}
		if !w.spend(startCost) {
			return w.err
		}
		places := re.FindReaderSubmatchIndex(&reader{text: text, at: start, cost: p.cost, work: w})
		if w.err != nil || places == nil {
			return w.err
		}
		if from > 0 {
			places = places[2:]
		}
		for i := range places {
			if places[i] >= 0 {
				places[i] += start
			}
		}
		if places[0] < places[1] {
			if !found(places) {
				return nil
			}
			from = places[1]
			continue
		}
		_, size := utf8.DecodeRuneInString(text[places[1]:])
		from = places[1] + max(size, 1)
	}
	return nil
}

// in reports a match in text, an empty one too.
func (p *pattern) in(text string, all bool, w *work) (bool, error) {
	re := p.first
	if all {
		re = p.whole
	}
	w.spend(startCost)
	found := re.FindReaderIndex(&reader{text: text, cost: p.cost, work: w}) != nil
	return found && w.err == nil, w.err
}
