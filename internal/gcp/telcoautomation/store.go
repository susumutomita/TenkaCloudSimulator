package telcoautomation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const schema = `
CREATE TABLE IF NOT EXISTS gcp_telco_projects(
 project TEXT PRIMARY KEY, number TEXT NOT NULL UNIQUE, owner TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS gcp_telco_blueprints(
 name TEXT PRIMARY KEY, parent TEXT NOT NULL, doc BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS gcp_telco_parent ON gcp_telco_blueprints(parent,name);
CREATE TABLE IF NOT EXISTS gcp_telco_revisions(
 blueprint TEXT NOT NULL REFERENCES gcp_telco_blueprints(name) ON DELETE CASCADE,
 revision INTEGER NOT NULL, doc BLOB NOT NULL, PRIMARY KEY(blueprint,revision));`

func (e *Engine) bind(number string) error {
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return err
	}
	c := e.api.Config
	if _, err = tx.Exec("INSERT INTO gcp_telco_projects(project,number,owner) VALUES(?,?,?) ON CONFLICT(project) DO NOTHING", c.Project, number, c.Owner); err != nil {
		return err
	}
	var stored, owner string
	if err = tx.QueryRow("SELECT number,owner FROM gcp_telco_projects WHERE project=?", c.Project).Scan(&stored, &owner); err != nil {
		return err
	}
	if stored != number || owner != c.Owner {
		return errors.New("Telco Automation project binding does not match the stored project number and owner")
	}
	return tx.Commit()
}

type reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func read(ctx context.Context, db reader, name string) (blueprint, error) {
	var raw []byte
	var b blueprint
	id, rev, history := strings.Cut(name, "@")
	var err error
	if history {
		err = db.QueryRowContext(ctx, "SELECT doc FROM gcp_telco_revisions WHERE blueprint=? AND revision=?", id, rev).Scan(&raw)
	} else {
		err = db.QueryRowContext(ctx, "SELECT doc FROM gcp_telco_blueprints WHERE name=?", name).Scan(&raw)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return b, rest.NotFound("Blueprint or revision not found.")
	}
	if err != nil {
		return b, err
	}
	if err = json.Unmarshal(raw, &b); err != nil {
		return b, err
	}
	if b.Name != name || len(b.Files) != 1 || b.Files[0].Path != "config.yaml" || !b.Files[0].Editable {
		return b, errors.New("inconsistent stored blueprint")
	}
	return b, nil
}

// A single read transaction prevents a concurrent delete and re-create of
// the same name from mixing histories in a revision listing.
func (e *Engine) list(q *rest.Request, history bool) (any, error) {
	scope := e.parent(q)
	filter := q.Query.Get("filter")
	allowed, err := states(filter)
	if err != nil {
		return nil, err
	}
	tx, err := e.db.BeginTx(q.Context, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var rows *sql.Rows
	key := func(b blueprint) string { return b.Name }
	if history {
		scope += "/" + q.IDs[2]
		if _, err = read(q.Context, tx, scope); err != nil {
			return nil, err
		}
		rows, err = tx.QueryContext(q.Context, "SELECT doc FROM gcp_telco_revisions WHERE blueprint=? ORDER BY revision", scope)
		key = func(b blueprint) string { return fmt.Sprintf("%09s", b.Revision) }
	} else {
		rows, err = tx.QueryContext(q.Context, "SELECT doc FROM gcp_telco_blueprints WHERE parent=? ORDER BY name", scope)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []blueprint
	for rows.Next() {
		var doc []byte
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var b blueprint
		if err := json.Unmarshal(doc, &b); err != nil {
			return nil, err
		}
		if slices.Contains(allowed, b.State) {
			b.Files = nil
			items = append(items, b)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page(q, "blueprints", scope+"?"+filter, items, key)
}

// In the simulator SQLite uses immediate transactions. Read, validate and
// write the head and its new immutable revision as a single decision.
func (e *Engine) mutate(q *rest.Request, op string) (any, error) {
	parent := e.parent(q)
	ctx := q.Context
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var b blueprint
	now := rest.Stamp(e.api.Config.Now())
	if op == "create" {
		id := q.Query.Get("blueprintId")
		if !identifier.MatchString(id) {
			return nil, rest.Invalid("Specify a lowercase blueprintId of 1 to 63 characters starting with a letter and ending with a letter or digit.")
		}
		b.Name = parent + "/" + id
		b.Created = now
		if err := b.change(q, true); err != nil {
			return nil, err
		}
		var count int
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*), EXISTS(SELECT 1 FROM gcp_telco_blueprints WHERE name=?) FROM gcp_telco_blueprints WHERE parent=?", b.Name, parent).Scan(&count, &exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, rest.Exists("A blueprint with this ID already exists.")
		}
		if count >= maxBlueprints {
			return nil, rest.Exhausted("A local cluster holds up to %d blueprints.", maxBlueprints)
		}
	} else {
		b, err = read(ctx, tx, parent+"/"+q.IDs[2])
		if err != nil {
			return nil, err
		}
		switch op {
		case "delete":
			if _, err := tx.ExecContext(ctx, "DELETE FROM gcp_telco_blueprints WHERE name=?", b.Name); err != nil {
				return nil, err
			}
			return struct{}{}, tx.Commit()
		case "update":
			if err = b.change(q, false); err != nil {
				return nil, err
			}
		case "propose":
			if b.State != draft {
				return nil, rest.FailedPrecondition("Only a draft can be proposed.")
			}
			b.State = proposed
		case "reject", "approve":
			if b.State != proposed {
				return nil, rest.FailedPrecondition("A proposal is required.")
			}
			b.State = draft
			if op == "approve" {
				var n int
				if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM gcp_telco_revisions WHERE blueprint=?", b.Name).Scan(&n); err != nil {
					return nil, err
				}
				if n >= maxRevisions {
					return nil, rest.Exhausted("A local blueprint holds up to %d approved revisions.", maxRevisions)
				}
				b.State, b.Revision, b.RevisionTime = approved, strconv.Itoa(n+1), now
			}
		default:
			return nil, errors.New("unknown blueprint transition")
		}
	}
	b.Updated = now
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	if op == "create" {
		_, err = tx.ExecContext(ctx, "INSERT INTO gcp_telco_blueprints(name,parent,doc) VALUES(?,?,?)", b.Name, parent, raw)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE gcp_telco_blueprints SET doc=? WHERE name=?", raw, b.Name)
	}
	if err != nil {
		return nil, err
	}
	if op == "approve" {
		snapshot := b
		snapshot.Name += "@" + b.Revision
		doc, err := json.Marshal(snapshot)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO gcp_telco_revisions(blueprint,revision,doc) VALUES(?,?,?)", b.Name, b.Revision, doc); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return b, nil
}
