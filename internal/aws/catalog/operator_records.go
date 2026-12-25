package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"time"
)

// operatorFileLimit bounds a file of operator-supplied records. It is the
// simulator's choice.
const operatorFileLimit = 1 << 20

// suppliedRegion holds the Region of an operator's record that exists in one
// Region only. No answer has it.
const suppliedRegion = "$region"

// advance brings a row's document to the engine clock.
func (res *Resource) advance(r row, now time.Time) {
	if res.At != nil {
		res.At(r.Document, now)
	}
}

// current returns the rows of a kind as they are at the engine clock: the
// stored rows, or for a Supplied kind the records of the operator's file, in
// file order, with their identity in the request's scope.
func (q *request) current(res *Resource, rows []row) []row {
	if res.Supplied != nil {
		rows = nil
		for i, record := range res.Supplied(&q.e.cfg) {
			if region, ok := record[suppliedRegion]; ok && region != q.region {
				continue
			}
			r := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: dataText(record[res.IDMember]), Tags: map[string]string{}, Document: maps.Clone(record), Seq: int64(i + 1)}
			delete(r.Document, suppliedRegion)
			if r.Name = dataText(record[res.NameMember]); r.Name == "" {
				r.Name = r.ID
			}
			r.ARN = q.formatARN(res, r.ID, r.Name, nil)
			if res.ARNMember != "" {
				r.Document[res.ARNMember] = r.ARN
			}
			rows = append(rows, r)
		}
	}
	for _, r := range rows {
		res.advance(r, q.now())
	}
	return rows
}

// suppliedRow returns the operator's record that match selects.
func suppliedRow(rows []row, match func(row) bool) (row, error) {
	if i := slices.IndexFunc(rows, match); i >= 0 {
		return rows[i], nil
	}
	return row{}, sql.ErrNoRows
}

// readOperatorFile reads a file the operator named at start-up: a regular file
// of at most limit bytes. Errors call the file what.
func readOperatorFile(what, path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file, not a link or device", what)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", what, limit)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return data, nil
}

// readOperatorDocument reads the one JSON object of such a file. encoding/json
// keeps the last of two equal members, so a file that repeats one is refused.
func readOperatorDocument(what, path string) (map[string]any, error) {
	data, err := readOperatorFile(what, path, operatorFileLimit)
	if err != nil {
		return nil, err
	}
	return operatorDocument(what, data)
}

func operatorDocument(what string, data []byte) (map[string]any, error) {
	document, err := decodeJSONObject(data)
	if err != nil || !uniqueGroupJSON(data) {
		return nil, fmt.Errorf("%s must hold exactly one JSON object, and no object may repeat a member", what)
	}
	return document, nil
}

// operatorRecords takes one list out of an operator's document. Every record
// must be valid for its official shape and carry exactly the given members,
// the first of which identifies it.
func operatorRecords(model *Model, document map[string]any, list, shape string, members ...string) ([]map[string]any, error) {
	raw, present := document[list]
	delete(document, list)
	items, ok := raw.([]any)
	if present && !ok {
		return nil, fmt.Errorf("%s must be a list", list)
	}
	records, seen := []map[string]any{}, map[any]bool{}
	for i, item := range items {
		at := fmt.Sprintf("%s[%d]", list, i)
		decoded, err := (&decoder{model: model}).decode(shape, item, at, 0)
		if err != nil {
			return nil, err
		}
		record := decoded.(map[string]any)
		for _, member := range members {
			if _, ok := record[member]; !ok || len(record) != len(members) {
				return nil, fmt.Errorf("%s must have exactly the members %v", at, members)
			}
		}
		if id := record[members[0]]; seen[id] {
			return nil, fmt.Errorf("%s: %v is listed twice", at, id)
		} else {
			seen[id] = true
		}
		records = append(records, record)
	}
	return records, nil
}

// operatorRequest is the request of an operator control to the service of a
// model in a Region. It has no principal and no operation: only the server's
// operator check admits it.
func (e *Engine) operatorRequest(ctx context.Context, model, region string) (*request, error) {
	at := slices.IndexFunc(e.bindings, func(b *binding) bool { return b.spec.Model == model })
	if at < 0 || !slices.Contains(e.cfg.Regions, region) {
		return nil, controlRefusal(http.StatusBadRequest, "Region %q is not served.", region)
	}
	return &request{e: e, b: e.bindings[at], region: region, ctx: ctx}, nil
}

// operatorRefusal answers an operator control with the service's own refusal:
// 404 for a missing resource, 409 for a reached limit and 400 for the rest.
func operatorRefusal(err error) error {
	var refused *fault
	if !errors.As(err, &refused) {
		return err
	}
	status := http.StatusBadRequest
	switch refused.kind {
	case "notfound":
		status = http.StatusNotFound
	case "limit":
		status = http.StatusConflict
	}
	return controlRefusal(status, "%s", refused.message)
}
