package rosa

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// The host lends the team database, which uses immediate transactions.
// Bind it once so changing a flag cannot transfer clusters to another user.
func New(db *sql.DB, owner string) (*Provider, error) {
	if db == nil || !ValidOwner(owner) {
		return nil, errors.New("ROSA requires a database and a valid local owner")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS rosa_scope (singleton INTEGER PRIMARY KEY CHECK(singleton=1), owner TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS rosa_clusters (
            seq INTEGER PRIMARY KEY AUTOINCREMENT,
            id TEXT NOT NULL UNIQUE, name TEXT NOT NULL UNIQUE, created TEXT NOT NULL,
            region TEXT NOT NULL, installer TEXT NOT NULL,
            multi_az INTEGER NOT NULL CHECK (multi_az IN (0,1)),
            workers INTEGER NOT NULL CHECK (workers BETWEEN 2 AND 12 AND (multi_az=0 OR workers%3=0))
        )`,
	} {
		if _, err = tx.Exec(stmt); err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec("INSERT INTO rosa_scope VALUES(1,?) ON CONFLICT DO NOTHING", owner); err != nil {
		return nil, err
	}
	var saved string
	if err = tx.QueryRow("SELECT owner FROM rosa_scope WHERE singleton=1").Scan(&saved); err != nil {
		return nil, err
	}
	if saved != owner {
		return nil, errors.New("this database is bound to a different ROSA owner")
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Provider{db: db, owner: owner}, nil
}

type cluster struct {
	ID, Name, Created, Region, Role string
	Multi                           bool
	Workers                         int
}

const columns = "id,name,created,region,installer,multi_az,workers"

func (c *cluster) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&c.ID, &c.Name, &c.Created, &c.Region, &c.Role, &c.Multi, &c.Workers)
}

// State describes the lack of resources. There is no transition to ready.
func (c cluster) response() map[string]any {
	return map[string]any{
		"kind": "Cluster", "id": c.ID, "href": Path + "/" + c.ID, "name": c.Name, "creation_timestamp": c.Created,
		"product":  map[string]string{"kind": "ProductLink", "id": "rosa"},
		"region":   map[string]string{"kind": "CloudRegionLink", "id": c.Region},
		"aws":      map[string]any{"account_id": account, "sts": map[string]string{"role_arn": c.Role}},
		"multi_az": c.Multi, "nodes": nodes{Compute: c.Workers},
		"state": "pending", "status": map[string]any{"state": "pending", "description": Bounds},
	}
}

const Bounds = "Local ROSA configuration only. No infrastructure or OpenShift cluster will be provisioned."

func (p *Provider) run(ctx context.Context, op operation, id string, args query, in clusterInput) (any, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var answer any
	switch op.name {
	case "AddCluster":
		answer, err = create(ctx, tx, in, args.preview)
	case "ListClusters":
		answer, err = list(ctx, tx, args)
	default:
		answer, err = byID(ctx, tx, op, id, in, args.preview)
	}
	if err != nil || args.preview {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return answer, tx.Commit()
}

func create(ctx context.Context, tx *sql.Tx, in clusterInput, preview bool) (any, error) {
	var count int
	var taken bool
	err := tx.QueryRowContext(ctx, "SELECT count(*),count(*) FILTER (WHERE name=?) FROM rosa_clusters", in.Name).Scan(&count, &taken)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, refusal{409, "A cluster with that name already exists."}
	}
	if count >= limit {
		return nil, refusal{409, "The local limit of 25 clusters has been reached."}
	}
	if preview {
		return nil, nil
	}
	var bytes [16]byte
	rand.Read(bytes[:])
	c := cluster{ID: hex.EncodeToString(bytes[:]), Name: in.Name, Created: time.Now().UTC().Format(time.RFC3339Nano),
		Region: in.Region.ID, Role: in.AWS.STS.Role, Multi: in.Multi, Workers: in.Nodes.Compute}
	_, err = tx.ExecContext(ctx, "INSERT INTO rosa_clusters ("+columns+") VALUES (?,?,?,?,?,?,?)",
		c.ID, c.Name, c.Created, c.Region, c.Role, c.Multi, c.Workers)
	return c.response(), err
}

func list(ctx context.Context, tx *sql.Tx, q query) (any, error) {
	var total int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM rosa_clusters").Scan(&total); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+" FROM rosa_clusters ORDER BY seq LIMIT ? OFFSET ?", q.size, (q.page-1)*q.size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var c cluster
		if err = c.scan(rows); err != nil {
			return nil, err
		}
		items = append(items, c.response())
	}
	return map[string]any{"kind": "ClusterList", "page": q.page, "size": len(items), "total": total, "items": items}, rows.Err()
}

func byID(ctx context.Context, tx *sql.Tx, op operation, id string, in clusterInput, preview bool) (any, error) {
	var c cluster
	err := c.scan(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM rosa_clusters WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, refusal{404, "No cluster with this identifier."}
	}
	if err != nil {
		return nil, err
	}
	switch op.name {
	case "GetCluster":
		return c.response(), nil
	case "DeleteCluster":
		if !preview {
			_, err = tx.ExecContext(ctx, "DELETE FROM rosa_clusters WHERE id=?", id)
		}
		return nil, err
	case "UpdateCluster":
		if !validWorkers(c.Multi, in.Nodes.Compute) {
			return nil, workerError()
		}
		c.Workers = in.Nodes.Compute
		_, err = tx.ExecContext(ctx, "UPDATE rosa_clusters SET workers=? WHERE id=?", c.Workers, id)
		return c.response(), err
	default:
		return nil, errors.New("unregistered ROSA operation")
	}
}
