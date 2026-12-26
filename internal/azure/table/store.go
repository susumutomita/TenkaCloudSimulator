package table

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// The bounds of the account, which are the simulator's own.
const (
	maxTables      = 100
	maxEntities    = 10000
	maxStoredBytes = 64 << 20
	maxPageBytes   = 4 << 20
	pageSize       = 1000    // is the limit of Azure
	maxRequest     = 4 << 20 // is the limit of Azure for an entity group transaction
)

// The scope binds the content to one account and its owner. Its tick is the
// time of the last change: every change gets a later one, so that an entity tag
// is never used twice, also when the clock goes back.
const schema = `CREATE TABLE IF NOT EXISTS azure_table_scope(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), account TEXT NOT NULL, environment TEXT NOT NULL, owner TEXT NOT NULL, tick INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS azure_tables(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL COLLATE NOCASE UNIQUE);
CREATE TABLE IF NOT EXISTS azure_table_entities(
 table_id INTEGER NOT NULL REFERENCES azure_tables(id) ON DELETE CASCADE, partition_key TEXT NOT NULL, row_key TEXT NOT NULL,
 tick INTEGER NOT NULL, size INTEGER NOT NULL CHECK(size>0), properties TEXT NOT NULL CHECK(json_valid(properties)),
 PRIMARY KEY(table_id,partition_key,row_key));
CREATE INDEX IF NOT EXISTS azure_table_sizes ON azure_table_entities(size);`

func initialize(db *sql.DB, cfg Config) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO azure_table_scope VALUES(1,?,?,?,0) ON CONFLICT DO NOTHING", cfg.Account, cfg.Environment, cfg.Owner); err != nil {
		return err
	}
	var account, environment, owner string
	if err := tx.QueryRow("SELECT account,environment,owner FROM azure_table_scope").Scan(&account, &environment, &owner); err != nil {
		return err
	}
	if account != cfg.Account || environment != cfg.Environment || owner != cfg.Owner {
		return errors.New("the tables in the state file belong to another account, environment or owner of Azure Table Storage")
	}
	return tx.Commit()
}

// find returns the table of the call and its name as it was created.
func (c *call) find() (id int64, name string, err error) {
	err = c.tx.QueryRow("SELECT id,name FROM azure_tables WHERE name=?", c.table).Scan(&id, &name)
	if errors.Is(err, sql.ErrNoRows) {
		err = refuse("TableNotFound")
	}
	return id, name, err
}

func (c *call) addTable(name string) error {
	var same, all int
	if err := c.tx.QueryRow("SELECT count(*) FILTER (WHERE name=?),count(*) FROM azure_tables", name).Scan(&same, &all); err != nil {
		return err
	}
	switch {
	case same > 0:
		return refuse("TableAlreadyExists")
	case all >= maxTables:
		return refuse("QuotaExceeded")
	}
	return one(c.tx.Exec("INSERT INTO azure_tables(name) VALUES(?)", name))
}

const columns = "SELECT partition_key,row_key,tick,properties,size FROM azure_table_entities WHERE table_id=? AND "

func scanEntity(scan func(...any) error) (*entity, int64, error) {
	var e entity
	var properties []byte
	var size int64
	err := scan(&e.partition, &e.row, &e.tick, &properties, &size)
	if err == nil {
		err = json.Unmarshal(properties, &e.properties)
	}
	return &e, size, err
}

// load returns the entity that the call names, or nil when there is none.
func (c *call) load(id int64) (*entity, error) {
	e, _, err := scanEntity(c.tx.QueryRow(columns+"partition_key=? AND row_key=?", id, c.partition, c.row).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return e, err
}

// scan calls visit with the entities from a key on, in the order of the keys,
// until it returns false.
func (c *call) scan(id int64, partition, row string, visit func(*entity, int64) (bool, error)) error {
	rows, err := c.tx.Query(columns+"(partition_key,row_key)>=(?,?) ORDER BY partition_key,row_key", id, partition, row)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		e, size, err := scanEntity(rows.Scan)
		if err != nil {
			return err
		}
		if more, err := visit(e, size); err != nil || !more {
			return err
		}
	}
	return rows.Err()
}

// save writes the entity in the place of one with the same keys.
func (c *call) save(id int64, e *entity) error {
	switch {
	case len(e.properties) > maxProperties-3:
		return refuse("TooManyProperties")
	case e.size() > maxEntity:
		return refuse("EntityTooLarge")
	}
	properties, err := json.Marshal(e.properties)
	if err != nil {
		return err
	}
	if err := c.tx.QueryRow("UPDATE azure_table_scope SET tick=max(tick+1,?) RETURNING tick", c.cfg.Now().UnixNano()/100).Scan(&e.tick); err != nil {
		return err
	}
	if err := one(c.tx.Exec(`INSERT INTO azure_table_entities VALUES(?,?,?,?,?,?) ON CONFLICT(table_id,partition_key,row_key)
 DO UPDATE SET tick=excluded.tick,size=excluded.size,properties=excluded.properties`,
		id, e.partition, e.row, e.tick, len(e.partition)+len(e.row)+len(properties), string(properties))); err != nil {
		return err
	}
	var count, bytes int64
	if err := c.tx.QueryRow("SELECT count(*),sum(size) FROM azure_table_entities").Scan(&count, &bytes); err != nil {
		return err
	}
	if count > maxEntities || bytes > maxStoredBytes {
		return refuse("QuotaExceeded")
	}
	return nil
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("a Table Storage row was not written")
	}
	return err
}
