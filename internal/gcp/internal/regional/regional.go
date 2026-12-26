// Package regional holds what the APIs with resources in locations have in
// common: the locations and the operations that report a change.
package regional

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
)

// maxOperations is how many operations of a service are kept.
const maxOperations = 50

// Service is an API with locations.
type Service struct {
	DB       *sql.DB
	Config   rest.Config
	Name     string // the first part of its IAM permissions, such as workflows
	Metadata string // the message type of the metadata of its operations
}

func (s *Service) table() string { return "gcp_" + s.Name + "_operations" }

// Prepare creates the table of the operations and what else schema has.
func (s *Service) Prepare(schema string) error {
	_, err := s.DB.Exec("CREATE TABLE IF NOT EXISTS " + s.table() + `(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL);
` + schema)
	return err
}

// Methods adds the methods of the locations and the operations to those of the API.
func (s *Service) Methods(own map[string]rest.Method) map[string]rest.Method {
	paging := []string{"pageSize", "pageToken"}
	all := map[string]rest.Method{
		"GET locations":                {ID: "projects.locations.list", Permission: s.Name + ".locations.list", Query: paging, Serve: s.listLocations},
		"GET locations/*":              {ID: "projects.locations.get", Permission: s.Name + ".locations.get", Serve: func(q *rest.Request) (any, error) { return s.location(q.IDs[0]), nil }},
		"GET locations/*/operations":   {ID: "projects.locations.operations.list", Permission: s.Name + ".operations.list", Query: paging, Serve: s.listOperations},
		"GET locations/*/operations/*": {ID: "projects.locations.operations.get", Permission: s.Name + ".operations.get", Serve: s.getOperation},
	}
	maps.Copy(all, own)
	return all
}

// Transact runs work in a transaction.
func (s *Service) Transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Resource is the name of a resource in a location.
func (s *Service) Resource(location, collection, id string) string {
	return "projects/" + s.Config.Project + "/locations/" + location + "/" + collection + "/" + id
}

func (s *Service) location(id string) map[string]any {
	return map[string]any{"name": "projects/" + s.Config.Project + "/locations/" + id, "locationId": id, "labels": map[string]string{"cloud.googleapis.com/region": id}}
}

func (s *Service) listLocations(q *rest.Request) (any, error) {
	all := []map[string]any{}
	for _, id := range slices.Sorted(slices.Values(s.Config.Locations)) {
		all = append(all, s.location(id))
	}
	return rest.List(q, "locations", 100, all, func(l map[string]any) string { return l["locationId"].(string) })
}

// Change is what an operation reports.
type Change struct {
	Verb, Target string
	Kind         string         // the message type of the response
	Response     any            // what JSON writes as an object
	More         map[string]any // of the metadata of this service
}

// Done records an operation, which is done when the caller commits tx, and returns it.
func (s *Service) Done(tx *sql.Tx, location string, c Change) (json.RawMessage, error) {
	now := s.Config.Now()
	id := fmt.Sprintf("operation-%d-%s-%s-%s", now.UnixMilli(), Hex(13), Hex(8), Hex(8))
	raw, err := json.Marshal(c.Response)
	if err != nil {
		return nil, err
	}
	response := map[string]any{}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	response["@type"] = "type.googleapis.com/" + c.Kind
	metadata := map[string]any{"@type": "type.googleapis.com/" + s.Metadata, "createTime": rest.Stamp(now), "endTime": rest.Stamp(now), "target": c.Target, "verb": c.Verb}
	maps.Copy(metadata, c.More)
	body, err := json.Marshal(map[string]any{"name": s.Resource(location, "operations", id), "done": true, "response": response, "metadata": metadata})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec("INSERT INTO "+s.table()+"(project,location,id,body) VALUES(?,?,?,?)", s.Config.Project, location, id, string(body)); err != nil {
		return nil, err
	}
	return body, retention.Newest(tx, s.table(), s.Config.Project, maxOperations, "1")
}

func (s *Service) listOperations(q *rest.Request) (any, error) {
	rows, err := s.DB.QueryContext(q.Context, "SELECT seq, body FROM "+s.table()+" WHERE project=? AND location=? ORDER BY seq DESC", s.Config.Project, q.IDs[0])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all, seqs := []json.RawMessage{}, map[string]int64{}
	for rows.Next() {
		var seq int64
		var body string
		if err := rows.Scan(&seq, &body); err != nil {
			return nil, err
		}
		seqs[body] = seq // A body has the ID of the operation.
		all = append(all, json.RawMessage(body))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return rest.List(q, "operations", 100, all, func(body json.RawMessage) string { return NewestFirst(seqs[string(body)]) })
}

func (s *Service) getOperation(q *rest.Request) (any, error) {
	var body string
	err := s.DB.QueryRowContext(q.Context, "SELECT body FROM "+s.table()+" WHERE project=? AND location=? AND id=?", s.Config.Project, q.IDs[0], q.IDs[1]).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, rest.NotFound("The operation %s does not exist.", s.Resource(q.IDs[0], "operations", q.IDs[1]))
	}
	return json.RawMessage(body), err
}

var operationID = regexp.MustCompile(`^operation-[0-9a-f-]{1,64}$`)

// ValidOperation reports whether an ID can be the one of an operation.
func ValidOperation(id string) bool { return len(id) <= 100 && operationID.MatchString(id) }

// NewestFirst is a key that sorts the rows of a table from the last one.
func NewestFirst(seq int64) string { return fmt.Sprintf("%019d", math.MaxInt64-seq) }

// Hex returns random hexadecimal digits.
func Hex(digits int) string {
	raw := make([]byte, (digits+1)/2)
	_, _ = rand.Read(raw) // It never fails.
	return hex.EncodeToString(raw)[:digits]
}

// Enum reads a member that is an enum, by its name or its number. The
// unspecified value, the first of names, is an empty text.
func Enum(raw []byte, member string, names ...string) (string, error) {
	name, err := rest.Enum(raw, member, names)
	if err != nil {
		return "", jsonwire.Refusal(err.Error())
	}
	if name == names[0] {
		name = ""
	}
	return name, nil
}
