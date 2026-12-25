package monitorlogs

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/kusto"
)

var ruleID = regexp.MustCompile(`^dcr-[0-9a-f]{32}$`)

// flow is a data flow of a rule for one stream, with the tables that exist.
type flow struct {
	transform string
	tables    []*table
}

// upload takes the records for a stream of a data collection rule.
func (h *Handler) upload(q *request) ([]byte, error) {
	data, err := unpack(q)
	if err != nil {
		return nil, err
	}
	var columns []any
	var flows []flow
	if err := h.transact(q.Context(), func(tx *sql.Tx) error {
		columns, flows, err = h.flows(tx, q.names[0], q.names[1])
		return err
	}); err != nil {
		return nil, err
	}
	now := kusto.TimeOf(q.now)
	added := map[*table][]chunk{}
	err = h.compute(q.Context(), maxTime, func(ctx context.Context) error {
		b := kusto.NewBudget(ctx, uploadWork, maxAdded)
		value, err := b.ParseJSON(data)
		records, ok := value.([]any)
		if err == nil && ok {
			ok = !slices.ContainsFunc(records, func(record any) bool { _, object := record.(map[string]any); return !object })
		}
		if errors.Is(err, kusto.ErrWork) || errors.Is(err, kusto.ErrNested) {
			return err
		}
		if err != nil || !ok {
			return fail(400, "InvalidPayload", "The request body must be a JSON array of objects.")
		}
		for _, f := range flows {
			if err := f.run(b, columns, records, len(data), now, q, added); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		var e *kusto.Error
		if errors.As(err, &e) {
			err = fail(400, "InvalidTransformOutput", "The transformation of the data collection rule failed: %s", e)
		} else if errors.Is(err, kusto.ErrNested) {
			err = fail(400, "InvalidPayload", "A record cannot be stored: %s.", err)
		}
		return nil, err
	}
	return nil, h.add(q.Context(), now, added)
}

// unpack returns the body, which can be compressed.
func unpack(q *request) ([]byte, error) {
	switch q.Header.Get("Content-Encoding") {
	case "":
		return q.body, nil
	case "gzip":
		r, err := gzip.NewReader(bytes.NewReader(q.body))
		var data []byte
		if err == nil {
			data, err = io.ReadAll(io.LimitReader(r, maxUnpacked+1))
		}
		if len(data) > maxUnpacked {
			return nil, dataplane.ErrTooLarge
		}
		if err != nil {
			return nil, fail(400, "InvalidPayload", "The request body is not compressed with gzip.")
		}
		return data, nil
	}
	return nil, fail(415, "UnsupportedMediaType", "The Content-Encoding must be gzip, or be left out.")
}

// flows finds the declared columns of a stream and where its records go.
func (h *Handler) flows(tx *sql.Tx, id, stream string) ([]any, []flow, error) {
	missing := fail(404, "NotFound", "There is no data collection rule with this immutable ID.")
	if !ruleID.MatchString(id) {
		return nil, nil, missing
	}
	found, err := h.cfg.Catalog.Where(tx, arm.CollectionRuleType, "properties.immutableId", id)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing
	}
	var rule struct {
		Properties struct {
			StreamDeclarations map[string]struct{ Columns []any }
			Destinations       struct {
				LogAnalytics []struct{ Name, WorkspaceResourceID string }
			}
			DataFlows []struct {
				Streams, Destinations      []string
				TransformKQL, OutputStream string
			}
		}
	}
	if err == nil {
		err = decode(found.Document, &rule)
	}
	if err != nil {
		return nil, nil, err
	}
	p := rule.Properties
	var flows []flow
	known := map[string]*table{}
	for _, from := range p.DataFlows {
		if !slices.Contains(from.Streams, stream) {
			continue
		}
		f := flow{transform: from.TransformKQL}
		name := from.OutputStream
		if name == "" {
			name = stream
		}
		name = strings.TrimPrefix(name, "Custom-")
		for _, d := range p.Destinations.LogAnalytics {
			if !slices.Contains(from.Destinations, d.Name) {
				continue
			}
			w, err := newWorkspace(h.cfg.Catalog.Get(tx, strings.ToLower(d.WorkspaceResourceID)))
			if err != nil {
				return nil, nil, err
			}
			if w.closedUpload {
				return nil, nil, fail(403, "InsufficientAccessError", "The workspace '%s' takes no records from public networks.", w.name)
			}
			t, err := h.table(tx, w.key, name)
			if err == nil && t == nil {
				err = missingTable(name)
			}
			if err != nil {
				return nil, nil, err
			}
			// Two flows can go to one table.
			if known[t.key] == nil {
				known[t.key] = t
			}
			f.tables = append(f.tables, known[t.key])
		}
		flows = append(flows, f)
	}
	if len(flows) == 0 {
		return nil, nil, fail(400, "InvalidStream", "The stream was not configured in the data collection rule.")
	}
	return p.StreamDeclarations[stream].Columns, flows, nil
}

// run transforms the records and adds the result to the chunks of the tables.
func (f flow) run(b *kusto.Budget, columns, records []any, size int, now kusto.Time, q *request, added map[*table][]chunk) error {
	declared := arm.Columns(columns)
	source := func(yield func([]any) error) error {
		if err := b.Spend(size); err != nil {
			return err
		}
		for _, record := range records {
			if err := b.Spend(32 * len(declared)); err != nil {
				return err
			}
			members := record.(map[string]any)
			row := make([]any, len(declared))
			for i, c := range declared {
				value := members[c.Name]
				switch value.(type) {
				case []any, map[string]any:
					if c.Type == kusto.String { // keeps its JSON text
						text, err := b.AppendJSON(nil, value, maxAdded)
						if err != nil {
							return tooLong(err)
						}
						value = string(text)
					}
				}
				row[i] = kusto.Cast(value, c.Type)
			}
			if err := yield(row); err != nil {
				return err
			}
		}
		return nil
	}
	made, err := arm.Transformation(columns, f.transform, source, q.now, b)
	if err != nil {
		return err
	}
	writers := []*writer{}
	for _, t := range f.tables {
		writers = append(writers, newWriter(b, t, made.Columns, now))
	}
	if err := made.Run(func(row []any) error {
		for _, w := range writers {
			if err := w.write(row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for i, w := range writers {
		if err := w.flush(); err != nil {
			return err
		}
		added[f.tables[i]] = append(added[f.tables[i]], w.done...)
	}
	return nil
}

// writer makes the chunks of one table.
type writer struct {
	b      *kusto.Budget
	places []int // of the columns of the table in a row of the flow, or -1
	time   int   // the place of TimeGenerated among them
	layout string
	now    kusto.Time
	chunk
	done []chunk
}

func newWriter(b *kusto.Budget, t *table, made []kusto.Column, now kusto.Time) *writer {
	w := &writer{b: b, layout: t.layout(), now: now}
	for i, c := range t.columns {
		// The table can have another type since the rule was checked.
		w.places = append(w.places, slices.Index(made, c))
		if c.Name == timeColumn {
			w.time = i
		}
	}
	return w
}

func (w *writer) write(row []any) error {
	at, _ := pick(row, w.places[w.time]).(kusto.Time)
	// Azure takes the time of arrival for a record without a time, and for one
	// that is older than two days or more than a day ahead.
	if at < w.now-2*ticksPerDay || at > w.now+ticksPerDay {
		at = w.now
	}
	separator := byte(',')
	if w.rows == 0 {
		separator, w.oldest, w.newest = '[', at, at
	}
	w.rows, w.oldest, w.newest = w.rows+1, min(w.oldest, at), max(w.newest, at)
	out := append(w.data, separator, '[')
	for i, place := range w.places {
		if i > 0 {
			out = append(out, ',')
		}
		value := pick(row, place)
		if i == w.time {
			value = at
		}
		var err error
		if value, err = w.cut(value); err != nil {
			return err
		}
		if out, err = w.b.AppendJSON(out, value, maxAdded); err != nil {
			return tooLong(err)
		}
	}
	if w.data = append(out, ']'); len(w.data) >= chunkBytes {
		return w.flush()
	}
	return nil
}

func tooLong(err error) error {
	if errors.Is(err, kusto.ErrMemory) {
		return fail(413, "ContentLengthLimitExceeded", "One request can add at most %d MiB to the tables. Send fewer records.", maxAdded>>20)
	}
	return err
}

func pick(row []any, place int) any {
	if place < 0 {
		return nil
	}
	return row[place]
}

// cut shortens a text, or a dynamic value, that is too long, as Azure does.
func (w *writer) cut(value any) (any, error) {
	text, ok := value.(string)
	switch value.(type) {
	case []any, map[string]any:
		data, err := w.b.AppendJSON(nil, value, maxAdded)
		if err != nil {
			return nil, tooLong(err)
		}
		text, ok = string(data), len(data) > maxText
	}
	if !ok || len(text) <= maxText {
		return value, nil
	}
	end := maxText
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], nil
}

// flush ends a chunk. What one request adds is limited over all of its tables.
func (w *writer) flush() error {
	if w.rows == 0 {
		return nil
	}
	w.columns, w.data = w.layout, append(w.data, ']')
	w.done = append(w.done, w.chunk)
	size := len(w.data)
	w.chunk = chunk{}
	return tooLong(w.b.Hold(size))
}
