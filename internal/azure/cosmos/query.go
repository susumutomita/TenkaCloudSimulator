package cosmos

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	queryMedia = "application/query+json"
	maxQueries = 2 // at the same time
	queryWait  = 10 * time.Second
	batchRows  = 200
)

// request is the body of a query.
type request struct {
	query      *query
	parameters *object
}

// readQuery reads and checks a query before anything is read from the state
// file.
func (c *call) readQuery() error {
	if c.header.Get("Content-Type") != queryMedia {
		return bad("A query needs the header Content-Type with the value application/query+json.")
	}
	v, err := decode(c.body)
	if err != nil {
		return err
	}
	body, _ := v.(*object)
	if body == nil || slices.ContainsFunc(body.names, func(name string) bool { return name != "query" && name != "parameters" }) {
		return bad("The body of a query must be an object with only query and parameters.")
	}
	text, ok := body.get("query").(string)
	if !ok {
		return bad("The body of a query needs the property query, a text.")
	}
	parameters := &object{}
	switch list := body.get("parameters").(type) {
	case undefined, nil:
	case []any:
		for _, item := range list {
			parameter, _ := item.(*object)
			if parameter == nil {
				parameter = &object{}
			}
			name, _ := parameter.get("name").(string)
			if !strings.HasPrefix(name, "@") || parameter.find("value") < 0 || !parameters.add(name, parameter.get("value")) {
				return bad("Each parameter of a query needs a value and its own name, which begins with @.")
			}
		}
	default:
		return bad("The parameters of a query must be an array.")
	}
	q, err := parse(text)
	c.query = &request{query: q, parameters: parameters}
	return err
}

// runQuery checks the headers of a query. The answer is made after the
// transaction.
func (c *call) runQuery() (*response, error) {
	size, err := c.pageSize()
	if err != nil {
		return nil, err
	}
	s := scan{container: c.container.key}
	if s.partition, s.one, err = c.partition(); err != nil {
		return nil, err
	}
	across, err := flag(c.header, "x-ms-documentdb-query-enablecrosspartition")
	if err != nil {
		return nil, err
	}
	if !s.one && !across {
		return nil, bad("A query needs the header x-ms-documentdb-partitionkey, or x-ms-documentdb-query-enablecrosspartition with the value True.")
	}
	// A token is good only for the same query on the same documents.
	sum := sha256.Sum256(slices.Concat([]byte(c.container.text("_rid")+"\n"+s.partition+"\n"), c.body))
	at, err := c.position(hex.EncodeToString(sum[:12]))
	if err != nil {
		return nil, err
	}
	return &response{after: func(out *response) error {
		done, err := c.turn(c.ctx)
		if err != nil {
			return err
		}
		defer done()
		items, next, err := c.page(s, at, size)
		if err == nil {
			*out = *list(c.container.text("_rid"), "Documents", items, next)
		}
		return err
	}}, nil
}

// turn waits until fewer than maxQueries queries run.
func (h *Handler) turn(ctx context.Context) (func(), error) {
	timer := time.NewTimer(queryWait)
	defer timer.Stop()
	select {
	case h.queries <- struct{}{}:
		return func() { <-h.queries }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, because("TooManyRequests", "The simulator runs only 2 queries at the same time.")
	}
}

// page makes one page of the answer. The results of a query without ORDER BY,
// DISTINCT, GROUP BY, an aggregate, TOP or LIMIT belong to one document each,
// so its next page begins at a document. Any other query runs again for each
// page, and leaves out the results that were sent. The connection to the state
// file is free while the query computes.
func (c *call) page(s scan, at position, size int) ([][]byte, *position, error) {
	q := c.query.query
	resumable := !q.distinct && !q.grouped && len(q.order) == 0 && q.top == nil && q.limit == nil
	if !resumable && (at.Done != 0 || at.In != 0) {
		return nil, nil, bad("The header x-ms-continuation is not a token of this request.")
	}
	ev := &evaluator{ctx: c.ctx, deadline: time.Now().Add(maxTime), now: c.cfg.Now(), work: c.work, kept: maxKept, made: maxMade,
		main: q, parameters: c.query.parameters, vars: make([]any, q.slots)}
	var next *position
	items, bytes := [][]byte{}, 0
	done, row, results := at.Done, int64(0), 0 // the last document, this one, and its results
	before := 0                                // the items of the documents up to done
	s.done = at.Done
	ev.documents = func(each func() bool) bool {
		for {
			batch, err := s.read(c.ctx, c.db, batchRows)
			if err != nil {
				ev.err = err
				return false
			}
			for _, d := range batch {
				if resumable {
					row, results, before = d.row, 0, len(items)
				}
				if !ev.load(d, c.system(d)) || !each() {
					return false
				}
				if resumable {
					done = d.row
				}
			}
			if !s.more {
				return true
			}
		}
	}
	ev.run(q, func(v any) bool {
		if results++; row == at.In && results <= at.Skip {
			return true
		}
		data := ev.encode(v, false)
		if len(items) == size || len(items) > 0 && bytes+len(data) > maxPageBytes {
			next = &position{Query: at.Query, Done: done, In: row, Skip: results - 1}
			return false
		}
		items, bytes = append(items, data), bytes+len(data)
		return ev.err == nil
	})
	if next != nil {
		return items, next, nil
	}
	if ev.exhausted && done > at.Done {
		return items[:before], &position{Query: at.Query, Done: done}, nil // a page may have fewer items
	}
	return items, nil, ev.err
}

// load makes a document the current one, with its system properties.
func (ev *evaluator) load(d *document, system *object) bool {
	ev.made = maxMade
	if !ev.spend(len(d.body)) {
		return false
	}
	v, err := decode(d.body)
	content, ok := v.(*object)
	if err != nil || !ok {
		ev.err = errors.New("an Azure Cosmos DB document could not be read")
		return false
	}
	for i, name := range system.names {
		content.add(name, system.values[i])
	}
	ev.vars[0] = content
	return true
}
