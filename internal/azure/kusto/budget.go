package kusto

import (
	"context"
	"errors"
)

// The failures of a budget. A query also fails with the error of its context.
var (
	ErrNested = errors.New("a dynamic value is nested deeper than the simulator allows, which is 100 levels")
	ErrWork   = errors.New("the query needs more work than the simulator allows; read fewer rows or use simpler expressions")
	ErrMemory = errors.New("the query keeps more data than the simulator allows; use fewer rows or columns before join, sort and summarize")
)

// Budget bounds a query. Everything that a query reads, makes and compares is
// taken from the one amount of work, and the time and the cancellation are
// checked at the same place. A unit is about a byte that is looked at.
type Budget struct {
	ctx                     context.Context
	work, held, until, made int64
}

// NewBudget allows an amount of work, and of bytes that are kept at one time.
// The context has the time limit.
func NewBudget(ctx context.Context, work, held int64) *Budget {
	return &Budget{ctx: ctx, work: work, held: held}
}

func (b *Budget) spend(n int) error { return b.spend64(int64(n)) }

func (b *Budget) spend64(n int64) error {
	if b.work -= n; b.work < 0 {
		return ErrWork
	}
	if b.until -= n; b.until < 0 {
		b.until = 1 << 18
		return b.ctx.Err()
	}
	return nil
}

// hold counts bytes that stay until the query ends. A negative number gives them
// back.
func (b *Budget) hold(n int) error {
	if b.held -= int64(n); b.held < 0 {
		return ErrMemory
	}
	return b.spend(max(n, 0))
}

// make counts bytes that live until the row in work is done, such as a string
// that a function returns.
func (b *Budget) make(n int) error {
	b.made += int64(n)
	return b.hold(n)
}

// during runs a function and then gives back what was made in it.
func (b *Budget) during(f func() error) error {
	made := b.made
	err := f()
	b.held, b.made = b.held+b.made-made, made
	return err
}

// search counts the most work of strings.Index and its like. They can compare
// the whole wanted text at one of 16 places.
func (b *Budget) search(text, wanted string) error {
	places := max(0, len(text)-len(wanted)+1)
	return b.spend64(int64(places)*int64(len(wanted))/16 + 2*int64(len(text)+len(wanted)))
}

// Spend counts work of the caller for the query.
func (b *Budget) Spend(n int) error { return b.spend(n) }

// AppendJSON writes a row, or a value, as JSON. It fails when out gets longer
// than the limit.
func (b *Budget) AppendJSON(out []byte, value any, limit int) ([]byte, error) {
	return b.appendValue(out, value, limit, 0)
}

// Hold counts bytes that a table of the caller keeps for the query.
func (b *Budget) Hold(n int) error { return b.hold(n) }

// size is about the memory of a value.
func (b *Budget) size(value any) (int, error) {
	n := 16
	switch v := value.(type) {
	case string:
		n += len(v)
	case ID:
		n += len(v)
	case []any:
		for _, item := range v {
			m, err := b.size(item)
			if err != nil {
				return 0, err
			}
			n += m
		}
	case map[string]any:
		n += 320 // the smallest map
		for name, item := range v {
			m, err := b.size(item)
			if err != nil {
				return 0, err
			}
			n += m + 32 + len(name)
		}
	}
	return n, b.spend(8)
}

// holdRow counts a row that is kept.
func (b *Budget) holdRow(row []any) error {
	n := 24
	for _, value := range row {
		m, err := b.size(value)
		if err != nil {
			return err
		}
		n += m
	}
	return b.hold(n)
}
