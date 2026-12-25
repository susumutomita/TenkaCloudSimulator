package logging

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	normalPage = 50   // the default of Cloud Logging
	maxPage    = 1000 // local bounds from here on
	maxReply   = 10 << 20
	chunkRows  = 500 // that are read from SQLite at once
	chunkBytes = 4 << 20
)

// search is a walk through the entries from one end of a time range.
type search struct {
	last       key   // the entry before the next one
	limit      int64 // the time at the other end
	descending bool
	others     []record // entries of other services, in the order of the walk
	seen       bool     // whether others were read
}

func (s *search) compare(a, b key) int {
	order := cmp.Or(cmp.Compare(a.stamp, b.stamp), strings.Compare(a.id, b.id))
	if s.descending {
		return -order
	}
	return order
}

// list returns entries in the order of time. Like Cloud Logging, it can stop
// after some time with fewer entries than a page has; the token then continues
// the search.
func (e *Engine) list(q *rest.Request) (any, error) {
	var body struct {
		ResourceNames []string `json:"resourceNames"`
		ProjectIDs    []string `json:"projectIds"`
		Filter        string   `json:"filter"`
		OrderBy       string   `json:"orderBy"`
		PageSize      int32    `json:"pageSize"`
		PageToken     string   `json:"pageToken"`
	}
	if err := q.Decode("ListLogEntriesRequest", unread, &body); err != nil {
		return nil, err
	}
	if n := len(body.ResourceNames) + len(body.ProjectIDs); n == 0 || n > 100 {
		return nil, rest.Invalid("resourceNames must have 1 to 100 names.")
	}
	for _, name := range body.ResourceNames {
		project, ok := strings.CutPrefix(name, "projects/")
		if !ok || strings.Contains(project, "/") {
			return nil, rest.Invalid("The simulator lists the entries of a whole project. resourceNames must have projects/{project}.")
		}
		body.ProjectIDs = append(body.ProjectIDs, project)
	}
	if slices.ContainsFunc(body.ProjectIDs, func(project string) bool { return !e.ours(project) }) {
		return nil, denied("logging.logEntries.list")
	}
	if body.PageSize < 0 {
		return nil, rest.Invalid("pageSize must not be negative.")
	}
	size := min(int(body.PageSize), maxPage)
	if size == 0 {
		size = normalPage
	}
	filter, err := e.parse(body.Filter)
	if err != nil {
		return nil, err
	}
	low, high := times(filter)
	low, high = max(low, q.Now.Add(-retention).UnixNano()), min(high, q.Now.Add(maxAhead).UnixNano())
	s := search{limit: high, last: key{low, ""}} // no entry has an empty ID
	switch body.OrderBy {
	case "timestamp desc":
		s = search{limit: low, last: key{high + 1, ""}, descending: true}
	case "", "timestamp asc":
	default:
		return nil, rest.Invalid(`orderBy must be "timestamp asc" or "timestamp desc".`)
	}
	sum := sha256.Sum256([]byte(strconv.FormatBool(s.descending) + body.Filter))
	if body.PageToken != "" {
		raw, err := base64.RawURLEncoding.DecodeString(body.PageToken)
		if err != nil || len(raw) <= 16 || !bytes.Equal(raw[:8], sum[:8]) {
			return nil, rest.Invalid("The page token is not one of this list. Every other member of the request must stay the same.")
		}
		s.last = key{int64(binary.BigEndian.Uint64(raw[8:16])), string(raw[16:])}
	}
	release, err := e.reading.Take(q.Context)
	if err != nil {
		return nil, err
	}
	defer release()
	b, cancel := budget.New(q.Context)
	defer cancel()
	found, more, err := e.find(b, &s, q, filter, size)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Entries       []json.RawMessage `json:"entries"`
		NextPageToken string            `json:"nextPageToken,omitempty"`
	}
	if reply.Entries = found; more {
		token := binary.BigEndian.AppendUint64(sum[:8:8], uint64(s.last.stamp))
		reply.NextPageToken = base64.RawURLEncoding.EncodeToString(append(token, s.last.id...))
	}
	return reply, nil
}

// find walks until the page is full, the entries end or the budget does.
func (e *Engine) find(b *budget.Budget, s *search, q *rest.Request, filter *query, size int) ([]json.RawMessage, bool, error) {
	found, bytes := []json.RawMessage{}, 0
	// An error after the first entry ends the page early. The next request, which
	// begins with the entry that failed, then tells it if it was not the time.
	walked := false
	for more := true; more; {
		var chunk []record
		var err error
		if chunk, more, err = e.next(b.Context, s, q); err != nil {
			return found, walked, unless(walked, b.Over(err))
		}
		for i, r := range chunk {
			matches, err := selects(b, filter, r.data)
			if err != nil {
				return found, walked, unless(walked, err)
			}
			if matches && len(found) > 0 && bytes+len(r.data) > maxReply {
				return found, true, nil
			}
			s.last, walked = r.key, true
			if matches {
				found, bytes = append(found, r.data), bytes+len(r.data)
			}
			if len(found) == size {
				return found, more || i < len(chunk)-1, nil
			}
		}
	}
	return found, false, nil
}

func unless(fine bool, err error) error {
	if fine {
		return nil
	}
	return err
}

// next reads the entries after the last one, some at a time, and reports
// whether there are more. No SQLite transaction is open while they are searched.
func (e *Engine) next(ctx context.Context, s *search, q *rest.Request) (chunk []record, more bool, err error) {
	where := "stamp<=? AND (stamp, insert_id)>(?,?) ORDER BY stamp, insert_id"
	if s.descending {
		where = "stamp>=? AND (stamp, insert_id)<(?,?) ORDER BY stamp DESC, insert_id DESC"
	}
	err = e.inside(ctx, func(tx *sql.Tx) error {
		if !s.seen {
			if s.others, err = e.fromSources(ctx, tx, q.Now); err != nil {
				return err
			}
			slices.SortFunc(s.others, func(a, b record) int { return s.compare(a.key, b.key) })
			s.seen = true
		}
		rows, err := tx.QueryContext(ctx, "SELECT stamp, insert_id, entry FROM gcp_log_entries WHERE project=? AND "+where+" LIMIT ?", e.api.Config.Project, s.limit, s.last.stamp, s.last.id, chunkRows+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for bytes := 0; rows.Next(); {
			var r record
			if more = len(chunk) == chunkRows || bytes > chunkBytes; more {
				break
			}
			if err := rows.Scan(&r.stamp, &r.id, &r.data); err != nil {
				return err
			}
			chunk, bytes = append(chunk, r), bytes+len(r.data)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, err
	}
	// The entries of other services belong between those of this chunk, or
	// after them if it is the last one.
	others := []record{}
	for _, r := range s.others {
		inside := r.stamp <= s.limit
		if s.descending {
			inside = r.stamp >= s.limit
		}
		if inside && s.compare(r.key, s.last) > 0 && (!more || s.compare(r.key, chunk[len(chunk)-1].key) <= 0) {
			others = append(others, r)
		}
	}
	if len(others) > 0 {
		chunk = append(chunk, others...)
		slices.SortFunc(chunk, func(a, b record) int { return s.compare(a.key, b.key) })
	}
	return chunk, more, nil
}
