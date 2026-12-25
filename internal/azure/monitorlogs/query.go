package monitorlogs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/kusto"
)

// workspace is a workspace of the resource catalog. id is its customer ID.
type workspace struct {
	key, resource, name, region, id string
	closedUpload, closedQuery       bool
}

var workspaceID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// newWorkspace reads what the resource catalog found.
func newWorkspace(found arm.Resource, err error) (workspace, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return workspace{}, fail(404, "WorkspaceNotFoundError", "The Log Analytics workspace does not exist.")
	}
	var stored struct {
		ID, Name, Location string
		Properties         struct{ CustomerID, PublicNetworkAccessForIngestion, PublicNetworkAccessForQuery string }
	}
	if err == nil {
		err = decode(found.Document, &stored)
	}
	p := stored.Properties
	closed := func(access string) bool { return access != "" && !strings.EqualFold(access, "Enabled") }
	return workspace{found.Key, stored.ID, stored.Name, stored.Location, p.CustomerID, closed(p.PublicNetworkAccessForIngestion), closed(p.PublicNetworkAccessForQuery)}, err
}

// asked finds the workspace of a query by its customer ID.
func (h *Handler) asked(tx *sql.Tx, id string) (workspace, error) {
	if !workspaceID.MatchString(id) {
		return newWorkspace(arm.Resource{}, sql.ErrNoRows)
	}
	w, err := newWorkspace(h.cfg.Catalog.Where(tx, arm.WorkspaceType, "properties.customerId", strings.ToLower(id)))
	if err == nil && w.closedQuery {
		err = fail(403, "InsufficientAccessError", "The workspace answers no queries from public networks.")
	}
	return w, err
}

// answer runs a query over the tables of a workspace.
func (h *Handler) answer(q *request) ([]byte, error) {
	var body struct {
		Query      string   `json:"query"`
		Timespan   *string  `json:"timespan"`
		Workspaces []string `json:"workspaces"`
	}
	if q.Method == "GET" {
		body.Query = q.query.Get("query")
		if span := q.query.Get("timespan"); span != "" {
			body.Timespan = &span
		}
	} else if err := dataplane.Object(q.body, &body); err != nil {
		return nil, fail(400, "BadArgumentError", "The request body is not valid: %s.", err)
	}
	switch {
	case strings.TrimSpace(body.Query) == "":
		return nil, fail(400, "BadArgumentError", "The request needs a query.")
	case len(body.Workspaces) > 0:
		return nil, fail(501, "NotImplemented", "The simulator has no queries over several workspaces.")
	}
	limit, err := prefer(q.Header.Values("Prefer"))
	if err != nil {
		return nil, err
	}
	now, from, to := kusto.TimeOf(q.now), kusto.Time(0), kusto.Time(1<<62)
	if body.Timespan != nil && *body.Timespan != "" {
		if from, to, err = parseTimespan(*body.Timespan, q.now); err != nil {
			return nil, err
		}
	}
	var w workspace
	if err := h.transact(q.Context(), func(tx *sql.Tx) error {
		w, err = h.asked(tx, q.names[0])
		return err
	}); err != nil {
		return nil, err
	}
	var out []byte
	err = h.compute(q.Context(), limit, func(ctx context.Context) error {
		b := kusto.NewBudget(ctx, queryWork, queryHeld)
		compiled, err := kusto.Compile(body.Query, kusto.Env{Now: q.now, Budget: b, Table: func(name string) (*kusto.Table, error) {
			return h.load(ctx, b, w, name, now, from, to)
		}})
		if err == nil {
			out, err = result(b, compiled)
		}
		return err
	})
	return out, err
}

var errEnough = errors.New("the result is complete")

// result writes the answer. One that is too long is cut and says so.
func result(b *kusto.Budget, q *kusto.Query) ([]byte, error) {
	columns := []map[string]any{}
	for _, c := range q.Columns {
		columns = append(columns, map[string]any{"name": c.Name, "type": c.Type.String()})
	}
	head, err := json.Marshal(columns)
	if err != nil {
		return nil, err
	}
	out := append(append([]byte(`{"tables":[{"name":"PrimaryResult","columns":`), head...), `,"rows":[`...)
	rows, cut := 0, ""
	err = q.Run(func(row []any) error {
		if rows == maxResultRows {
			cut = strconv.Itoa(maxResultRows) + " records"
			return errEnough
		}
		full := func(err error) error {
			if errors.Is(err, kusto.ErrMemory) {
				cut = strconv.Itoa(maxResult>>20) + " MiB"
				return errEnough
			}
			return err
		}
		values, room := make([]any, len(row)), maxResult-len(out)
		for i, value := range row {
			if q.Columns[i].Type == kusto.Dynamic && value != nil {
				text, err := b.AppendJSON(nil, value, room)
				if err != nil {
					return full(err)
				}
				room -= len(text)
				value = string(text)
			}
			values[i] = value
		}
		next := out
		if rows > 0 {
			next = append(next, ',')
		}
		next, err := b.AppendJSON(next, values, maxResult)
		if err != nil {
			return full(err)
		}
		out = next
		rows++
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return nil, err
	}
	out = append(out, "]}]"...)
	if cut != "" {
		message := "The results of this query exceed the limit of " + cut + " of the simulator, so not all records were returned."
		partial, _ := json.Marshal(map[string]any{"code": "PartialError", "message": "There were some errors when processing your query.",
			"details": []any{map[string]any{"code": "ResultLimitExceeded", "message": message}}})
		out = append(append(out, `,"error":`...), partial...)
	}
	return append(out, '}'), nil
}

// prefer reads the wishes of a client: how long to wait, and what else to send.
func prefer(headers []string) (time.Duration, error) {
	limit := maxTime
	for _, wish := range strings.Split(strings.Join(headers, ","), ",") {
		name, value, _ := strings.Cut(strings.ToLower(strings.TrimSpace(wish)), "=")
		switch name {
		case "wait":
			seconds, err := strconv.ParseUint(value, 10, 16)
			if err != nil || seconds == 0 {
				return 0, fail(400, "BadArgumentError", "The wait of the header Prefer must be a number of seconds.")
			}
			limit = min(limit, time.Duration(seconds)*time.Second)
		case "include-statistics", "include-render":
			if value != "false" {
				return 0, fail(501, "NotImplemented", "The simulator has no statistics and no visualization of a query. Leave '%s' out of the header Prefer.", name)
			}
		}
	}
	return limit, nil
}

var duration = regexp.MustCompile(`^P(?:([0-9]{1,5})W)?(?:([0-9]{1,6})D)?(?:T(?:([0-9]{1,8})H)?(?:([0-9]{1,9})M)?(?:([0-9]{1,10})(?:\.([0-9]{1,7})[0-9]{0,2})?S)?)?$`)

// parseDuration reads an ISO 8601 duration without years and months, which have
// no fixed length.
func parseDuration(text string) (kusto.Time, bool) {
	if len(text) > 64 {
		return 0, false
	}
	parts := duration.FindStringSubmatch(text)
	if parts == nil || strings.HasSuffix(text, "P") || strings.HasSuffix(text, "T") {
		return 0, false
	}
	var seconds int64
	for i, unit := range []int64{7 * 86400, 86400, 3600, 60, 1} {
		n, _ := strconv.ParseInt(parts[i+1], 10, 64) // "" is 0
		seconds += n * unit
	}
	fraction, _ := strconv.ParseInt((parts[6] + "0000000")[:7], 10, 64)
	return kusto.Time(seconds*(ticksPerDay/86400) + fraction), seconds <= 3_000_000*86400
}

// parseTimespan reads "duration", "start/end", "start/duration" or
// "duration/end".
func parseTimespan(text string, now time.Time) (from, to kusto.Time, err error) {
	bad := fail(400, "BadArgumentError", "The timespan must be an ISO 8601 interval, such as P1D, PT1H/2026-01-02T00:00:00Z or 2026-01-01T00:00:00Z/2026-01-02T00:00:00Z, without years and months.")
	first, second, both := strings.Cut(text, "/")
	if length, ok := parseDuration(first); ok {
		to = kusto.TimeOf(now)
		if both {
			if to, ok = parseMoment(second); !ok {
				return 0, 0, bad
			}
		}
		return to - length, to, nil
	}
	from, ok := parseMoment(first)
	if !ok || !both {
		return 0, 0, bad
	}
	if length, ok := parseDuration(second); ok {
		return from, from + length, nil
	}
	if to, ok = parseMoment(second); !ok || to < from {
		return 0, 0, bad
	}
	return from, to, nil
}

func parseMoment(text string) (kusto.Time, bool) {
	if len(text) > 64 {
		return 0, false
	}
	at, ok := kusto.Cast(text, kusto.Datetime).(kusto.Time)
	return at, ok
}

// metadata describes the tables of a workspace.
func (h *Handler) metadata(q *request) ([]byte, error) {
	var w workspace
	tables, names := []any{}, []string{}
	if err := h.transact(q.Context(), func(tx *sql.Tx) error {
		var err error
		if w, err = h.asked(tx, q.names[0]); err != nil {
			return err
		}
		found, err := h.cfg.Catalog.Below(tx, w.key, arm.TableType)
		if err != nil {
			return err
		}
		for _, r := range found {
			t, err := newTable(r)
			if err != nil {
				return err
			}
			columns := []any{map[string]any{"name": "TenantId", "type": "string"}}
			for _, c := range t.columns {
				columns = append(columns, map[string]any{"name": c.Name, "type": c.Type.String()})
			}
			columns = append(columns, map[string]any{"name": "Type", "type": "string"})
			tables = append(tables, map[string]any{"id": t.name, "name": t.name, "timespanColumn": timeColumn, "columns": columns, "related": map[string]any{"workspaces": []string{w.id}}})
			names = append(names, t.name)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"tables": tables,
		"workspaces": []any{map[string]any{"id": w.id, "resourceId": w.resource, "name": w.name, "region": w.region, "related": map[string]any{"tables": names}}}})
}
