package kusto

import (
	"context"
	"errors"
)

// The failures of a budget. A query also fails with the error of its context.
var (
	ErrWork   = errors.New("the query needs more work than the simulator allows; read fewer rows or use simpler expressions")
	ErrMemory = errors.New("the query keeps more data than the simulator allows; use fewer rows or columns before join, sort and summarize")
)

// Budget bounds a query. Everything that a query reads, makes and compares is
// taken from the one amount of work, and the time and the cancellation are
// checked at the same place. A unit is about a byte that is looked at.
type Budget struct {
	ctx               context.Context
	work, held, until int64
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

// Spend counts work of the caller for the query.
func (b *Budget) Spend(n int) error { return b.spend(n) }

// AppendJSON writes a row, or a value, as JSON. It fails when out gets longer
// than the limit.
func (b *Budget) AppendJSON(out []byte, value any, limit int) ([]byte, error) {
	return b.appendValue(out, value, limit)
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
