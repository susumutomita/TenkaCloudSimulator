package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// What AWS DevOps Agent and AWS Security Agent share: most of their operations
// work on what one resource holds (an agent space, a pack of requirements), and
// IAM checks them on that resource.

func agentMissing(kind, id string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", kind, id)}
}

// agentTagged refuses the ARN of what a resource holds, which only the store
// has. In AWS those have no ARN and no tags.
func agentTagged(input map[string]any) error {
	if strings.Count(dataText(input["resourceArn"]), "/") > 1 {
		return invalid("resourceArn must name a resource that can have tags.")
	}
	return nil
}

func (q *request) agentAnswer(out map[string]any, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	value, _ := (&encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}).project(q.official.Output, out, 0)
	answer, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("invalid output of an agent service")
	}
	return answer, nil
}

// agentAuthorize authorizes the operation on the resource that a member of the
// request names. Only then may the operation tell whether the resource exists.
func (q *request) agentAuthorize(kind, member string) error {
	return q.authorize(q.formatARN(q.b.spec.resource(kind), dataText(q.input[member]), "", nil))
}

func (q *request) agentFind(db querier, kind, parent, id string) (row, error) {
	r, err := findBy(db, q.b.spec.Model, q.region, kind, parent, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return r, agentMissing(kind, id)
	}
	return r, err
}

// agentStep answers for the resource that the request names.
type agentStep func(q *request, tx *sql.Tx, holder row) (map[string]any, error)

// agentReads makes the handler of an operation that reads what a resource holds.
func agentReads(kind, member string, step agentStep) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.agentAuthorize(kind, member); err != nil {
			return nil, err
		}
		tx, err := q.e.store.db.BeginTx(q.ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		holder, err := q.agentFind(tx, kind, "", dataText(q.input[member]))
		if err != nil {
			return nil, err
		}
		return q.agentAnswer(step(q, tx, holder))
	}
}

// agentPage answers the page of the items that the request asks for. place grows
// with the item and is what a token holds, so that an item which is deleted
// meanwhile moves no other out of the list.
func agentPage[T any](q *request, member string, items []T, place func(T) int64, descending bool, view func(T) any) (map[string]any, error) {
	limit := 100
	for _, name := range []string{"maxResults", "limit"} {
		if n, ok := q.input[name].(int64); ok {
			if n < 1 {
				return nil, invalid("%s must be at least 1.", name)
			}
			limit = int(min(n, maxListLimit))
		}
	}
	at := place
	if descending {
		at = func(item T) int64 { return 1<<62 - place(item) }
	}
	slices.SortStableFunc(items, func(a, b T) int { return int(min(max(at(a)-at(b), -1), 1)) })
	filters := map[string]any{}
	for name, value := range q.input {
		if name != "nextToken" && name != "maxResults" && name != "limit" {
			filters[name] = value
		}
	}
	scope, after := fingerprint(filters), int64(0)
	if text := dataText(q.input["nextToken"]); text != "" {
		var ok bool
		if after, ok = pageAfter(text, q.op.Name, q.region, scope); !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
	}
	page, out := []any{}, map[string]any{}
	last := int64(0)
	for _, item := range items {
		if at(item) <= after {
			continue
		}
		if len(page) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		page, last = append(page, view(item)), at(item)
	}
	out[member] = page
	return out, nil
}
