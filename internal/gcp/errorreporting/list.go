package errorreporting

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type listQuery struct {
	Kind, Service, Version, Order, Period string
	Groups                                []string
	Size                                  int
}
type cursor struct {
	Query    listQuery
	Revision int64
	Offset   int
	End      string
}
type logRead struct {
	Names  []string `json:"resourceNames"`
	Filter string   `json:"filter"`
	Order  string   `json:"orderBy"`
	Size   int      `json:"pageSize"`
	Token  string   `json:"pageToken"`
}

var periods = map[string]time.Duration{"PERIOD_1_HOUR": time.Hour, "PERIOD_6_HOURS": 6 * time.Hour, "PERIOD_1_DAY": 24 * time.Hour, "PERIOD_1_WEEK": 7 * 24 * time.Hour, "PERIOD_30_DAYS": retention}

func parseList(kind string, v url.Values) (listQuery, string, error) {
	q := listQuery{Kind: kind, Service: v.Get("serviceFilter.service"), Version: v.Get("serviceFilter.version"), Order: v.Get("order"), Period: v.Get("timeRange.period"), Size: 20, Groups: v["groupId"]}
	if !scalar(q.Service, 128, false) || !scalar(q.Version, 128, false) {
		return q, "", invalid("Invalid service filter.")
	}
	if q.Period == "" || q.Period == "PERIOD_UNSPECIFIED" {
		q.Period = "PERIOD_1_DAY"
	}
	if _, ok := periods[q.Period]; !ok {
		return q, "", invalid("Unknown time range.")
	}
	if len(q.Groups) > 16 || (kind == "events" && len(q.Groups) != 1) {
		return q, "", invalid("Events require exactly one groupId.")
	}
	for _, id := range q.Groups {
		if !groupID.MatchString(id) {
			return q, "", invalid("Invalid groupId.")
		}
	}
	if q.Order != "" && kind != "stats" {
		return q, "", invalid("Order applies to group statistics.")
	}
	if q.Order == "" || q.Order == "GROUP_ORDER_UNSPECIFIED" {
		q.Order = "COUNT_DESC"
	}
	if !slices.Contains([]string{"COUNT_DESC", "LAST_SEEN_DESC", "CREATED_DESC", "AFFECTED_USERS_DESC"}, q.Order) {
		return q, "", invalid("Unknown statistics order.")
	}
	if v.Has("pageSize") {
		n, err := strconv.Atoi(v.Get("pageSize"))
		if err != nil || n < 0 || n > 100 {
			return q, "", invalid("Use pageSize from zero through 100.")
		}
		if n > 0 {
			q.Size = n
		}
	}
	return q, v.Get("pageToken"), nil
}
func (e *Engine) logOptions(raw []byte) (listQuery, string, error) {
	var input logRead
	q := listQuery{Kind: "logs", Size: 20}
	if err := shape(raw, "logs"); err != nil {
		return q, "", err
	}
	if json.Unmarshal(raw, &input) != nil {
		return q, "", invalid("Malformed log list request.")
	}
	if len(input.Names) != 1 || input.Names[0] != "projects/"+e.cfg.Project {
		return q, "", forbidden()
	}
	field, value, ok := strings.Cut(input.Filter, "=")
	if !ok || strings.TrimSpace(field) != "logName" || strings.TrimSpace(value) != strconv.Quote(e.logName()) {
		return q, "", unsupported("Select the reported_errors source log using an exact logName filter.")
	}
	if input.Order == "" {
		input.Order = "timestamp asc"
	}
	if input.Order != "timestamp asc" && input.Order != "timestamp desc" {
		return q, "", unsupported("Only timestamp log ordering is supported.")
	}
	if input.Size < 0 || input.Size > 100 {
		return q, "", invalid("Use pageSize from zero through 100.")
	}
	if input.Size > 0 {
		q.Size = input.Size
	}
	q.Order = input.Order
	return q, input.Token, nil
}

func (e *Engine) page(q listQuery, token string, revision int64, now time.Time) (cursor, error) {
	p := cursor{Query: q, Revision: revision, End: now.UTC().Format(stampLayout)}
	if token == "" {
		return p, nil
	}
	if len(token) > 4096 {
		return p, invalid("Invalid page token.")
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) <= sha256.Size {
		return p, invalid("Invalid page token.")
	}
	content, tag := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	mac := hmac.New(sha256.New, e.pageKey[:])
	mac.Write(content)
	var c cursor
	if !hmac.Equal(mac.Sum(nil), tag) || json.Unmarshal(content, &c) != nil || c.Revision != revision || c.Offset <= 0 || c.Offset > maxLogs {
		return p, invalid("Expired or mismatched page token.")
	}
	actual, _ := json.Marshal(c.Query)
	want, _ := json.Marshal(q)
	if !bytes.Equal(actual, want) {
		return p, invalid("The page token belongs to another query.")
	}
	return c, nil
}
func (e *Engine) slice(items []any, p cursor) ([]any, string) {
	start := min(p.Offset, len(items))
	end := min(len(items), start+p.Query.Size)
	if end == len(items) {
		return items[start:end], ""
	}
	p.Offset = end
	b, _ := json.Marshal(p)
	mac := hmac.New(sha256.New, e.pageKey[:])
	mac.Write(b)
	return items[start:end], base64.RawURLEncoding.EncodeToString(append(b, mac.Sum(nil)...))
}
func (e *Engine) list(ctx context.Context, tx *sql.Tx, q listQuery, token string, rev int64, now time.Time) (any, error) {
	p, err := e.page(q, token, rev, now)
	if err != nil {
		return nil, err
	}
	var items []any
	key := "entries"
	res := map[string]any{}
	if q.Kind == "logs" {
		order := "ASC"
		if q.Order == "timestamp desc" {
			order = "DESC"
		}
		rows, err := tx.QueryContext(ctx, "SELECT document FROM gcp_error_source_logs WHERE project=? ORDER BY stamp "+order+",insert_id "+order, e.cfg.Project)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return nil, err
			}
			if !json.Valid([]byte(raw)) {
				return nil, errors.New("corrupt Error Reporting source log")
			}
			items = append(items, json.RawMessage(raw))
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
	} else {
		end, _ := time.Parse(stampLayout, p.End)
		begin := end.Add(-periods[q.Period]).UTC().Format(stampLayout)
		res["timeRangeBegin"] = begin
		key = "errorEvents"
		if q.Kind == "stats" {
			key = "errorGroupStats"
		}
		items, err = e.observations(ctx, tx, q, begin, p.End)
		if err != nil {
			return nil, err
		}
	}
	part, next := e.slice(items, p)
	if len(part) > 0 {
		res[key] = part
	} else {
		res[key] = []any{}
	}
	if next != "" {
		res["nextPageToken"] = next
	}
	return res, nil
}

type aggregate struct {
	id          string
	first, last string
	count       int
	users       map[string]bool
	services    map[serviceContext]bool
	sample      event
	group       group
}

func (e *Engine) observations(ctx context.Context, tx *sql.Tx, q listQuery, begin, end string) ([]any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.group_id,l.document FROM gcp_error_occurrences o JOIN gcp_error_source_logs l
		ON l.project=o.project AND l.insert_id=o.log_id WHERE o.project=? ORDER BY l.stamp DESC,l.insert_id DESC`, e.cfg.Project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	output := []any{}
	byID := make(map[string]*aggregate)
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if len(q.Groups) > 0 && !slices.Contains(q.Groups, id) {
			continue
		}
		var log reportedLog
		if err = json.Unmarshal([]byte(raw), &log); err != nil {
			return nil, err
		}
		ev := log.Payload.event
		if q.Service != "" && ev.Service.Service != q.Service || q.Version != "" && ev.Service.Version != q.Version || ev.Time > end {
			continue
		}
		if q.Kind == "events" {
			if ev.Time >= begin {
				output = append(output, ev)
			}
			continue
		}
		a := byID[id]
		if a == nil {
			a = &aggregate{id: id, users: map[string]bool{}, services: map[serviceContext]bool{}}
			byID[id] = a
		}
		a.first = ev.Time
		if ev.Time < begin {
			continue
		}
		if a.count == 0 {
			a.last = ev.Time
			a.sample = ev
		}
		a.count++
		a.services[ev.Service] = true
		if ev.Context.User != "" {
			a.users[ev.Context.User] = true
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	if q.Kind == "events" {
		return output, nil
	}
	groups := make([]*aggregate, 0, len(byID))
	for _, a := range byID {
		if a.count == 0 {
			continue
		}
		a.group, err = e.get(ctx, tx, a.id)
		if err != nil {
			return nil, err
		}
		groups = append(groups, a)
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		switch q.Order {
		case "COUNT_DESC":
			if a.count != b.count {
				return a.count > b.count
			}
		case "LAST_SEEN_DESC":
			if a.last != b.last {
				return a.last > b.last
			}
		case "CREATED_DESC":
			if a.first != b.first {
				return a.first > b.first
			}
		case "AFFECTED_USERS_DESC":
			if len(a.users) != len(b.users) {
				return len(a.users) > len(b.users)
			}
		}
		return a.id < b.id
	})
	for _, a := range groups {
		services := make([]serviceContext, 0, len(a.services))
		for service := range a.services {
			services = append(services, service)
		}
		sort.Slice(services, func(i, j int) bool {
			if services[i].Service == services[j].Service {
				return services[i].Version < services[j].Version
			}
			return services[i].Service < services[j].Service
		})
		output = append(output, map[string]any{"group": a.group, "count": strconv.Itoa(a.count), "affectedUsersCount": strconv.Itoa(len(a.users)), "firstSeenTime": a.first, "lastSeenTime": a.last, "representative": a.sample, "affectedServices": services, "numAffectedServices": len(services)})
	}
	return output, nil
}
