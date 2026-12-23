package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"
)

// operatorFileLimit bounds a file of operator-supplied records. It is the
// simulator's choice.
const operatorFileLimit = 1 << 20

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
			r := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: dataText(record[res.IDMember]), Tags: map[string]string{}, Document: maps.Clone(record), Seq: int64(i + 1)}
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

// readOperatorFile reads the one JSON object of a file the operator named at
// start-up. encoding/json keeps the last of two equal members, so a file that
// repeats one is refused.
func readOperatorFile(path string) (map[string]any, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > operatorFileLimit {
		return nil, fmt.Errorf("the file must be a regular file, not a link or device, of at most %d bytes", operatorFileLimit)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	document, err := decodeJSONObject(data)
	if err != nil || !uniqueGroupJSON(data) {
		return nil, errors.New("the file must hold exactly one JSON object, and no object may repeat a member")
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
