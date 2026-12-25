package monitorlogs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/kusto"
)

// A chunk holds records of one table that came together: data is a JSON array of
// arrays, with the values in the order of columns, a JSON array of names and
// types. oldest and newest are the bounds of TimeGenerated in ticks. A chunk
// hangs on the table in the resource catalog, so nothing outlives its table.
const schema = `CREATE TABLE IF NOT EXISTS azure_monitor_chunks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, log TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 rows INTEGER NOT NULL CHECK(rows>0), bytes INTEGER NOT NULL CHECK(bytes>0), oldest INTEGER NOT NULL, newest INTEGER NOT NULL CHECK(newest>=oldest),
 columns TEXT NOT NULL CHECK(json_valid(columns)), data BLOB NOT NULL CHECK(typeof(data)='blob'));
CREATE INDEX IF NOT EXISTS azure_monitor_time ON azure_monitor_chunks(log,newest,rows,bytes);`

// expire deletes the chunks whose records are all older than the retention of
// their table. A query does not show the older records of the other chunks.
const expire = `DELETE FROM azure_monitor_chunks WHERE seq IN (
 SELECT c.seq FROM azure_arm_resources r CROSS JOIN azure_monitor_chunks c
 ON c.log=r.key AND c.newest<?-864000000000*CAST(json_extract(r.document,'$.properties.retentionInDays') AS INTEGER)
 WHERE r.type='microsoft.operationalinsights/workspaces/tables')`

const ticksPerDay = 864_000_000_000

const timeColumn = "TimeGenerated"

type chunk struct {
	columns        string
	data           []byte
	rows           int
	oldest, newest kusto.Time
}

// table is a table of the resource catalog.
type table struct {
	key, name string
	columns   []kusto.Column
	days      int64
}

// decode reads a document of the resource catalog into a structure.
func decode(document map[string]any, target any) error {
	data, err := json.Marshal(document)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func newTable(r arm.Resource) (*table, error) {
	var stored struct {
		Name       string
		Properties struct {
			RetentionInDays int64
			Schema          struct {
				Columns []struct{ Name, Type string }
			}
		}
	}
	if err := decode(r.Document, &stored); err != nil {
		return nil, err
	}
	t := &table{key: r.Key, name: stored.Name, days: stored.Properties.RetentionInDays}
	for _, c := range stored.Properties.Schema.Columns {
		t.columns = append(t.columns, kusto.Column{Name: c.Name, Type: arm.ColumnType(c.Type)})
	}
	return t, nil
}

// table finds the table of a workspace. It is nil when there is none with
// exactly this name.
func (h *Handler) table(tx *sql.Tx, workspace, name string) (*table, error) {
	found, err := h.cfg.Catalog.Get(tx, workspace+"/tables/"+strings.ToLower(name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := newTable(found)
	if err != nil || t.name != name {
		return nil, err
	}
	return t, nil
}

// layout is the stored form of the columns of a chunk.
func (t *table) layout() string {
	list := [][2]string{}
	for _, c := range t.columns {
		list = append(list, [2]string{c.Name, c.Type.String()})
	}
	data, _ := json.Marshal(list)
	return string(data)
}

// add stores the chunks of one request, for all tables or for none.
func (h *Handler) add(ctx context.Context, now kusto.Time, added map[*table][]chunk) error {
	return h.transact(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(expire, now); err != nil {
			return err
		}
		for t, chunks := range added {
			// The table can be gone since the rule was read.
			if _, err := h.cfg.Catalog.Get(tx, t.key); errors.Is(err, sql.ErrNoRows) {
				return missingTable(t.name)
			} else if err != nil {
				return err
			}
			for _, c := range chunks {
				if _, err := tx.Exec("INSERT INTO azure_monitor_chunks(log,rows,bytes,oldest,newest,columns,data) VALUES(?,?,?,?,?,?,?)",
					t.key, c.rows, rowBytes+len(c.columns)+len(c.data), c.oldest, c.newest, c.columns, c.data); err != nil {
					return err
				}
			}
			var rows, bytes int64
			if err := tx.QueryRow("SELECT coalesce(sum(rows),0),coalesce(sum(bytes),0) FROM azure_monitor_chunks WHERE log=?", t.key).Scan(&rows, &bytes); err != nil {
				return err
			}
			if rows > maxTableRows || bytes > maxTableBytes {
				return fail(409, "QuotaExceeded", "The table '%s' is full: the simulator keeps at most %d records and %d MiB in a table. Delete the table, or shorten its retention period.", t.name, maxTableRows, maxTableBytes>>20)
			}
		}
		var bytes int64
		if err := tx.QueryRow("SELECT coalesce(sum(bytes),0) FROM azure_monitor_chunks").Scan(&bytes); err != nil {
			return err
		}
		if bytes > maxStoredBytes {
			return fail(409, "QuotaExceeded", "The simulator keeps at most %d MiB of log records. Delete a table, or shorten its retention period.", maxStoredBytes>>20)
		}
		return nil
	})
}

func missingTable(name string) error {
	return fail(404, "TableNotFound", "The table '%s' of the data collection rule does not exist any more.", name)
}

// load reads the records of a table that a query can see. The connection is free
// again before the first record is decoded.
func (h *Handler) load(ctx context.Context, b *kusto.Budget, w workspace, name string, now, from, to kusto.Time) (*kusto.Table, error) {
	var t *table
	var chunks []chunk
	err := h.transact(ctx, func(tx *sql.Tx) error {
		var err error
		if t, err = h.table(tx, w.key, name); err != nil || t == nil {
			return err
		}
		from = max(from, now-kusto.Time(t.days*ticksPerDay))
		rows, err := tx.Query("SELECT columns,data FROM azure_monitor_chunks WHERE log=? AND newest>=? AND oldest<=? ORDER BY seq", t.key, from, to)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c chunk
			if err := rows.Scan(&c.columns, &c.data); err != nil {
				return err
			}
			if err := b.Hold(rowBytes + len(c.columns) + len(c.data)); err != nil {
				return err
			}
			chunks = append(chunks, c)
		}
		return rows.Err()
	})
	if err != nil || t == nil {
		return nil, err
	}
	out := &kusto.Table{Columns: append(append([]kusto.Column{{Name: "TenantId", Type: kusto.String}}, t.columns...), kusto.Column{Name: "Type", Type: kusto.String})}
	out.Rows = func(yield func([]any) error) error {
		for _, c := range chunks {
			if err := t.read(b, c, func(row []any, at kusto.Time) error {
				if at < from || at > to {
					return nil
				}
				row[0], row[len(row)-1] = w.id, t.name
				return yield(row)
			}); err != nil {
				return err
			}
		}
		return nil
	}
	return out, nil
}

var errChunk = errors.New("stored log records cannot be read")

// read decodes the records of a chunk with the columns that the table has now. A
// column that came later, or that has another type now, is null. The first and
// the last value of a row are free for the columns of the service.
func (t *table) read(b *kusto.Budget, c chunk, yield func([]any, kusto.Time) error) error {
	var layout [][2]string
	if json.Unmarshal([]byte(c.columns), &layout) != nil {
		return errChunk
	}
	places := map[[2]string]int{}
	for i, column := range layout {
		places[column] = i
	}
	value, err := b.ParseJSON(c.data)
	if err != nil {
		return err
	}
	records, _ := value.([]any)
	for _, record := range records {
		values, _ := record.([]any)
		if len(values) != len(layout) {
			return errChunk
		}
		if err := b.Spend(32 * (len(t.columns) + 2)); err != nil {
			return err
		}
		row := make([]any, len(t.columns)+2)
		var at kusto.Time
		for i, column := range t.columns {
			var value any
			if place, ok := places[[2]string{column.Name, column.Type.String()}]; ok {
				value = values[place]
			}
			row[i+1] = kusto.Cast(value, column.Type)
			if column.Name == timeColumn {
				at, _ = row[i+1].(kusto.Time)
			}
		}
		if err := yield(row, at); err != nil {
			return err
		}
	}
	return nil
}
