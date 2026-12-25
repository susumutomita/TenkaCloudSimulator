package cosmos

import (
	"context"
	"database/sql"
	"errors"
)

// The bounds of all accounts together, which are the simulator's own.
const (
	maxDocuments   = 10_000
	maxStoredBytes = 64 << 20
)

// The documents of a container go with its row in the resource catalog. The two
// indexes that end in the container or the partition give their documents in the
// order of the creation.
const schema = `CREATE TABLE IF NOT EXISTS azure_cosmos_documents(
 id INTEGER PRIMARY KEY AUTOINCREMENT, container TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 partition TEXT NOT NULL, name TEXT NOT NULL, etag TEXT NOT NULL, changed INTEGER NOT NULL, ttl INTEGER,
 size INTEGER NOT NULL CHECK(size>0), body TEXT NOT NULL CHECK(json_valid(body)), UNIQUE(container,partition,name));
CREATE INDEX IF NOT EXISTS azure_cosmos_containers ON azure_cosmos_documents(container);
CREATE INDEX IF NOT EXISTS azure_cosmos_partitions ON azure_cosmos_documents(container,partition);
CREATE INDEX IF NOT EXISTS azure_cosmos_lifetimes ON azure_cosmos_documents(container,ttl,changed);
CREATE INDEX IF NOT EXISTS azure_cosmos_sizes ON azure_cosmos_documents(size);`

const columns = "SELECT id,partition,name,etag,changed,body FROM azure_cosmos_documents "

func scanDocument(read func(...any) error) (*document, error) {
	var d document
	err := read(&d.row, &d.partition, &d.name, &d.tag, &d.changed, &d.body)
	return &d, err
}

// load returns a document of the container, or nil when there is none.
func (c *call) load(partition, name string) (*document, error) {
	d, err := scanDocument(c.tx.QueryRow(columns+"WHERE container=? AND partition=? AND name=?", c.container.key, partition, name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// save writes a document, in the place of the one with the same row.
func (c *call) save(d *document) error {
	d.tag, d.changed = `"`+newID()+`"`, c.cfg.Now().Unix()
	size := len(d.partition) + len(d.name) + len(d.body)
	if d.row == 0 {
		result, err := c.tx.Exec("INSERT INTO azure_cosmos_documents(container,partition,name,etag,changed,ttl,size,body) VALUES(?,?,?,?,?,?,?,?)",
			c.container.key, d.partition, d.name, d.tag, d.changed, d.ttl, size, string(d.body))
		if err == nil {
			d.row, err = result.LastInsertId()
		}
		if err != nil {
			return err
		}
	} else if err := one(c.tx.Exec("UPDATE azure_cosmos_documents SET name=?,etag=?,changed=?,ttl=?,size=?,body=? WHERE id=?",
		d.name, d.tag, d.changed, d.ttl, size, string(d.body), d.row)); err != nil {
		return err
	}
	if full, err := c.full(); err != nil || !full {
		return err
	}
	// Documents at the end of their lifetime, in any container, take no space.
	if err := c.expireAll(); err != nil {
		return err
	}
	full, err := c.full()
	if err == nil && full {
		err = because("Forbidden", "The documents of all accounts are at a limit of the simulator: 10,000 documents or 64 MiB.")
	}
	return err
}

func (c *call) full() (bool, error) {
	var count, bytes int64
	err := c.tx.QueryRow("SELECT count(*),coalesce(sum(size),0) FROM azure_cosmos_documents").Scan(&count, &bytes)
	return count > maxDocuments || bytes > maxStoredBytes, err
}

// expire deletes the documents of the container whose lifetime has ended.
// Nobody can read them, as in Azure. A document has a lifetime only when the
// container has a default, which can be -1 for none.
func (c *call) expire() error {
	if lifetime, ok := c.container.members["defaultTtl"].(int64); ok {
		return c.expireIn(c.container.key, lifetime)
	}
	return nil
}

func (c *call) expireIn(container string, lifetime int64) error {
	_, err := c.tx.Exec(`DELETE FROM azure_cosmos_documents WHERE container=?1 AND (ttl>0 AND changed+ttl<=?2
 OR ttl IS NULL AND ?3>0 AND changed+?3<=?2)`, container, c.cfg.Now().Unix(), lifetime)
	return err
}

// expireAll does the same for every container that has documents.
func (c *call) expireAll() error {
	rows, err := c.tx.Query(`SELECT r.key,json_extract(r.document,'$.properties.resource.defaultTtl') FROM azure_arm_resources r
 WHERE r.key IN (SELECT DISTINCT container FROM azure_cosmos_documents)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	lifetimes := map[string]int64{}
	for rows.Next() {
		var key string
		var lifetime sql.NullInt64
		if err := rows.Scan(&key, &lifetime); err != nil {
			return err
		}
		if lifetime.Valid {
			lifetimes[key] = lifetime.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for key, lifetime := range lifetimes {
		if err := c.expireIn(key, lifetime); err != nil {
			return err
		}
	}
	return nil
}

// scan reads the documents of a container, or of one partition, in the order of
// their rows.
type scan struct {
	container string
	partition string
	one       bool  // only this partition
	done      int64 // the last row that was read
	more      bool  // there are documents after it
}

// maxBatch bounds what one read takes from the state file.
const maxBatch = maxPageBytes

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// read reads the next documents: at most limit, and no more after maxBatch
// bytes.
func (s *scan) read(ctx context.Context, q querier, limit int) ([]*document, error) {
	where, args := "INDEXED BY azure_cosmos_containers WHERE container=? AND id>? ORDER BY id LIMIT ?", []any{s.container, s.done, limit}
	if s.one {
		where, args = "INDEXED BY azure_cosmos_partitions WHERE container=? AND partition=? AND id>? ORDER BY id LIMIT ?", []any{s.container, s.partition, s.done, limit}
	}
	rows, err := q.QueryContext(ctx, columns+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found, bytes := []*document{}, 0
	for bytes < maxBatch && rows.Next() {
		d, err := scanDocument(rows.Scan)
		if err != nil {
			return nil, err
		}
		found, bytes, s.done = append(found, d), bytes+len(d.body), d.row
	}
	s.more = bytes >= maxBatch || len(found) == limit
	return found, rows.Err()
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("an Azure Cosmos DB document was not written")
	}
	return err
}
