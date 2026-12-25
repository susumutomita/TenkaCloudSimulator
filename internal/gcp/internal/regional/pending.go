package regional

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/retention"
)

const (
	// maxOperationWait is shorter than the time in which the server cuts a reply.
	maxOperationWait = 20 * time.Second
	waitStep         = 200 * time.Millisecond
	maxWaitBody      = 1 << 10
)

// Operation is one that can take longer than the request that began it, or that
// can fail. It is done once it has a Response or an Error.
type Operation struct {
	ID       string // that Save gives to a new one
	Metadata map[string]any
	Response map[string]any
	Error    *rest.Error
}

// Message is a message in a google.protobuf.Any: its members beside its type.
func Message(kind string, message any) (map[string]any, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	all := map[string]any{}
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, err
	}
	if all == nil {
		return nil, errors.New("a message must be an object")
	}
	all["@type"] = "type.googleapis.com/" + kind
	return all, nil
}

func (s *Service) pending() string { return "gcp_" + s.Name + "_pending" }

// PreparePending creates the table of the operations that are not done. They
// are apart from the others, whose number is limited: the caller limits the
// work that is under way.
func (s *Service) PreparePending() error {
	_, err := s.DB.Exec("CREATE TABLE IF NOT EXISTS " + s.pending() + `(
 project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(project, id))`)
	return err
}

// PendingMethods adds the methods of the operations, with those that are not
// done, to the methods of the API.
func (s *Service) PendingMethods(own map[string]rest.Method) map[string]rest.Method {
	paging := []string{"pageSize", "pageToken"}
	all := map[string]rest.Method{
		"GET locations/*/operations":         {ID: "projects.locations.operations.list", Permission: s.Name + ".operations.list", Query: paging, Serve: s.listAll},
		"GET locations/*/operations/*":       {ID: "projects.locations.operations.get", Permission: s.Name + ".operations.get", Serve: s.getAny},
		"DELETE locations/*/operations/*":    {ID: "projects.locations.operations.delete", Permission: s.Name + ".operations.delete", Serve: s.deleteOperation},
		"POST locations/*/operations/*:wait": {ID: "projects.locations.operations.wait", Permission: s.Name + ".operations.get", Body: maxWaitBody, Serve: s.waitOperation},
	}
	maps.Copy(all, own)
	return s.Methods(all)
}

// Save records an operation, or the end of one, and returns it.
func (s *Service) Save(tx *sql.Tx, location string, o *Operation) (json.RawMessage, error) {
	if o.ID == "" {
		o.ID = fmt.Sprintf("operation-%d-%s-%s-%s", s.Config.Now().UnixMilli(), Hex(13), Hex(8), Hex(8))
	}
	message := map[string]any{"name": s.Resource(location, "operations", o.ID), "metadata": o.Metadata}
	switch {
	case o.Error != nil:
		message["done"], message["error"] = true, map[string]any{"code": rpcCodes[o.Error.Status], "message": o.Error.Message}
	case o.Response != nil:
		message["done"], message["response"] = true, o.Response
	}
	body, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	if message["done"] == nil {
		_, err = tx.Exec("INSERT INTO "+s.pending()+"(project,location,id,body) VALUES(?,?,?,?) ON CONFLICT(project,id) DO UPDATE SET body=excluded.body", s.Config.Project, location, o.ID, string(body))
		return body, err
	}
	if _, err := tx.Exec("DELETE FROM "+s.pending()+" WHERE project=? AND id=?", s.Config.Project, o.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("INSERT INTO "+s.table()+"(project,location,id,body) VALUES(?,?,?,?)", s.Config.Project, location, o.ID, string(body)); err != nil {
		return nil, err
	}
	return body, retention.Newest(tx, s.table(), s.Config.Project, maxOperations, "1")
}

// rpcCodes are the numbers of google.rpc.Code.
var rpcCodes = map[string]int{"CANCELLED": 1, "UNKNOWN": 2, "INVALID_ARGUMENT": 3, "DEADLINE_EXCEEDED": 4, "NOT_FOUND": 5, "ALREADY_EXISTS": 6,
	"PERMISSION_DENIED": 7, "RESOURCE_EXHAUSTED": 8, "FAILED_PRECONDITION": 9, "ABORTED": 10, "OUT_OF_RANGE": 11, "UNIMPLEMENTED": 12, "INTERNAL": 13, "UNAVAILABLE": 14}

func (s *Service) isPending(ctx context.Context, location, id string) (body json.RawMessage, pending bool, err error) {
	var text string
	err = s.DB.QueryRowContext(ctx, "SELECT body FROM "+s.pending()+" WHERE project=? AND location=? AND id=?", s.Config.Project, location, id).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return json.RawMessage(text), err == nil, err
}

func (s *Service) getAny(q *rest.Request) (any, error) {
	if body, pending, err := s.isPending(q.Context, q.IDs[0], q.IDs[1]); pending || err != nil {
		return body, err
	}
	return s.getOperation(q)
}

func (s *Service) waitOperation(q *rest.Request) (any, error) {
	var given struct {
		Timeout *rest.Duration `json:"timeout,omitempty"`
	}
	if err := q.Decode("WaitOperationRequest", "It is not a member of the message.", &given); err != nil {
		return nil, err
	}
	limit := maxOperationWait
	if given.Timeout != nil {
		limit = min(limit, time.Duration(*given.Timeout))
	}
	// The next step can be the first one after the end, so the limit is by the
	// clock of the process, whatever the clock of the service says.
	end := time.Now().Add(limit)
	for {
		body, pending, err := s.isPending(q.Context, q.IDs[0], q.IDs[1])
		if err != nil {
			return nil, err
		}
		if !pending {
			return s.getOperation(q)
		}
		if time.Until(end) <= 0 {
			return body, nil
		}
		select {
		case <-q.Context.Done():
			return nil, q.Context.Err()
		case <-time.After(min(waitStep, time.Until(end))):
		}
	}
}

func (s *Service) deleteOperation(q *rest.Request) (any, error) {
	if _, pending, err := s.isPending(q.Context, q.IDs[0], q.IDs[1]); err != nil {
		return nil, err
	} else if pending {
		return nil, rest.FailedPrecondition("The operation is not done. The simulator keeps it until then.")
	}
	if _, err := s.getOperation(q); err != nil {
		return nil, err
	}
	_, err := s.DB.ExecContext(q.Context, "DELETE FROM "+s.table()+" WHERE project=? AND location=? AND id=?", s.Config.Project, q.IDs[0], q.IDs[1])
	return struct{}{}, err
}

// listAll lists the operations that are not done before the others.
func (s *Service) listAll(q *rest.Request) (any, error) {
	rows, err := s.DB.QueryContext(q.Context, `SELECT '0' || id, body FROM `+s.pending()+` WHERE project=?1 AND location=?2
 UNION ALL SELECT '1' || printf('%019d', 9223372036854775807-seq), body FROM `+s.table()+` WHERE project=?1 AND location=?2`, s.Config.Project, q.IDs[0])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bodies := map[string]json.RawMessage{}
	for rows.Next() {
		var key, body string
		if err := rows.Scan(&key, &body); err != nil {
			return nil, err
		}
		bodies[key] = json.RawMessage(body)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page, next, err := rest.Page(q, "operations", 100, slices.Sorted(maps.Keys(bodies)), func(key string) string { return key })
	reply, all := map[string]any{}, []json.RawMessage{}
	for _, key := range page {
		all = append(all, bodies[key])
	}
	if len(all) > 0 {
		reply["operations"] = all
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply, err
}
