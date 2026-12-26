package vmwarecloud

import (
	"database/sql"
	"encoding/json"
	"net/http"
)

const (
	maxSDDCs        = 10
	maxDeletedSDDCs = 10
	maxClusters     = 20
	maxHosts        = 16
	maxTasks        = 500
)

var schema = []string{
	`CREATE TABLE IF NOT EXISTS vmware_cloud_organization(singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT NOT NULL, account TEXT NOT NULL, created TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS vmware_cloud_sddcs(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, deleted TEXT, document TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS vmware_cloud_tasks(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, document TEXT NOT NULL)`,
}

type organization struct{ ID, Account, Created string }

// openStore makes the organization at the first start of a database.
func openStore(db *sql.DB, now string) (organization, error) {
	for _, statement := range schema {
		if _, err := db.Exec(statement); err != nil {
			return organization{}, err
		}
	}
	if _, err := db.Exec("INSERT INTO vmware_cloud_organization VALUES(1,?,?,?) ON CONFLICT DO NOTHING", newID(), newID(), now); err != nil {
		return organization{}, err
	}
	org := organization{}
	err := db.QueryRow("SELECT id, account, created FROM vmware_cloud_organization").Scan(&org.ID, &org.Account, &org.Created)
	return org, err
}

// documents reads the column document of a query.
func documents[T any](c *call, query string, args ...any) ([]T, error) {
	rows, err := c.tx.QueryContext(c, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	found := []T{}
	for rows.Next() {
		var data []byte
		var item T
		if err = rows.Scan(&data); err == nil {
			err = json.Unmarshal(data, &item)
		}
		if err != nil {
			return nil, err
		}
		found = append(found, item)
	}
	return found, rows.Err()
}

func (c *call) save(statement string, document any, args ...any) error {
	data, err := json.Marshal(document)
	if err == nil {
		_, err = c.tx.ExecContext(c, statement, append([]any{string(data)}, args...)...)
	}
	return err
}

// record is an SDDC as the API answers it, and what the simulator remembers
// besides.
type record struct {
	SDDC        sddc         `json:"sddc"`
	Clusters    int          `json:"clusters"` // the number of the newest cluster
	Connections []connection `json:"connections"`
}

func (c *call) records(deleted bool) ([]record, error) {
	return documents[record](c, "SELECT document FROM vmware_cloud_sddcs WHERE ? OR deleted IS NULL ORDER BY seq", deleted)
}

func (c *call) record() (record, error) {
	id := c.path["sddc"]
	found, err := documents[record](c, "SELECT document FROM vmware_cloud_sddcs WHERE id=?", id)
	if err == nil && len(found) == 0 {
		err = missing("SDDC", id)
	}
	if err != nil {
		return record{}, err
	}
	return found[0], nil
}

// editable is the SDDC of a request that changes it.
func (c *call) editable() (record, error) {
	r, err := c.record()
	if err == nil && r.SDDC.State == stateDeleted {
		err = invalid("The SDDC %s is DELETED.", r.SDDC.ID)
	}
	return r, err
}

func (c *call) add(r record) error {
	var count int
	if err := c.tx.QueryRowContext(c, "SELECT COUNT(*) FROM vmware_cloud_sddcs WHERE deleted IS NULL").Scan(&count); err != nil {
		return err
	}
	if count >= maxSDDCs {
		return &fault{http.StatusBadRequest, "LIMIT_EXCEEDED", "The simulator keeps at most 10 SDDCs. Delete one first."}
	}
	return c.save("INSERT INTO vmware_cloud_sddcs(document, id) VALUES(?,?)", r, r.SDDC.ID)
}

// update saves a change with the next version. An SDDC that is DELETED stays
// readable until ten others were deleted after it.
func (c *call) update(r record) error {
	r.SDDC.Version++
	r.SDDC.Updated, r.SDDC.UpdatedBy, r.SDDC.UpdatedByName = c.now, c.subject, c.subject
	var deleted any
	if r.SDDC.State == stateDeleted {
		deleted = c.now
	}
	err := c.save("UPDATE vmware_cloud_sddcs SET document=?, deleted=? WHERE id=?", r, deleted, r.SDDC.ID)
	if err == nil && deleted != nil {
		_, err = c.tx.ExecContext(c, "DELETE FROM vmware_cloud_sddcs WHERE deleted IS NOT NULL AND id<>? AND id NOT IN (SELECT id FROM vmware_cloud_sddcs WHERE deleted IS NOT NULL AND id<>? ORDER BY deleted DESC, seq DESC LIMIT ?)", r.SDDC.ID, r.SDDC.ID, maxDeletedSDDCs-1)
	}
	return err
}
