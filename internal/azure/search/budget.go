package search

import (
	"context"
	"time"
)

// What one request may use. They are variables for the tests only.
var (
	maxSteps int64 = 600 << 20
	maxMade  int64 = 48 << 20
	maxTime        = 10 * time.Second
	// maxResponse is for the answer, which stays in memory for as long as its
	// client reads it.
	maxResponse = 4 << 20
)

// budget is what the work of one request may still use. A step is about one
// byte that is read, compared or copied. The bytes are those that stay in
// memory until the response is written.
//
// Work without a budget left stops where it is, however deep that is: work and
// keep panic, and only within recovers. No caller can forget to look.
type budget struct {
	ctx         context.Context
	steps, made int64
	said        int
	next        int64 // the steps until the clock is read again
	until       time.Time
}

type spent struct{ err error }

func newBudget(ctx context.Context) *budget {
	return &budget{ctx: ctx, steps: maxSteps, made: maxMade, until: time.Now().Add(maxTime)}
}

func (b *budget) work(steps int) {
	b.steps -= int64(steps) + 1
	if b.next -= int64(steps) + 1; b.next > 0 && b.steps >= 0 {
		return
	}
	b.next = 1 << 16
	switch {
	case b.ctx.Err() != nil:
		panic(spent{b.ctx.Err()})
	case b.steps < 0 || time.Now().After(b.until):
		panic(spent{&failure{400, "RequestTooExpensive", "The request needs more work than the simulator does for one request. Use fewer or narrower expressions, or a smaller index."}})
	}
}

// terms bounds the terms of one text. Only n-grams make more of them than the
// text has characters.
func (b *budget) terms(count int) {
	if b.work(8); count > maxDocTokens {
		panic(spent{errTerms})
	}
}

var errTerms = bad("The analyzer of a field makes more than %d terms of one text.", maxDocTokens)

func (b *budget) keep(bytes int) {
	b.work(bytes)
	if b.made -= int64(bytes); b.made < 0 {
		panic(spent{&failure{400, "RequestTooExpensive", "The request makes a larger result than the simulator keeps. Ask for fewer results, fields, facets or highlights."}})
	}
}

// value counts a value of a document that stays.
func (b *budget) value(v any) {
	text, _ := v.(string)
	b.keep(64 + len(text))
}

// slots counts the terms of a text that stay.
func (b *budget) slots(words []slot) {
	for _, s := range words {
		b.keep(64)
		for _, term := range s.terms {
			b.keep(64 + len(term))
		}
	}
}

// say counts a text of the answer before it is written as JSON, which makes six
// bytes of a control character and of "<", ">" and "&".
func (b *budget) say(bytes int) {
	b.said += bytes
	b.answer(b.said)
}

// answer refuses an answer that is too long.
func (b *budget) answer(bytes int) {
	if bytes > maxResponse {
		panic(spent{&failure{400, "RequestTooExpensive", "The answer is longer than 4 MiB. Ask for fewer results, fields, facets or highlights."}})
	}
}

// within runs work that uses a budget.
func within[T any](run func() (T, error)) (out T, err error) {
	defer func() {
		if r := recover(); r != nil {
			s, ok := r.(spent)
			if !ok {
				panic(r)
			}
			err = s.err
		}
	}()
	return run()
}
