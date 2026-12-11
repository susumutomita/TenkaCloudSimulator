package catalog

import (
	"database/sql"
	"errors"
	"fmt"
)

// Neptune Analytics graph snapshots and tags.

type ngSnapshot struct {
	ID, Name, Source, Status, Tags, Data string
	Seq, Changed, Memory, Created        int64
	Dimension                            sql.NullInt64
}

const ngSnapshotColumns = "id,name,source_graph,status,changed_ms,memory,dimension,tags,created_ms,seq"

func ngScanSnapshot(s scanner, withData bool) (ngSnapshot, error) {
	var n ngSnapshot
	targets := []any{&n.ID, &n.Name, &n.Source, &n.Status, &n.Changed, &n.Memory, &n.Dimension, &n.Tags, &n.Created, &n.Seq}
	if withData {
		targets = append(targets, &n.Data)
	}
	err := s.Scan(targets...)
	return n, err
}

func (q *request) ngReadSnapshot(db querier, id string, withData bool) (ngSnapshot, error) {
	columns := ngSnapshotColumns
	if withData {
		columns += ",data"
	}
	n, err := ngScanSnapshot(db.QueryRow("SELECT "+columns+" FROM aws_ng_snapshots WHERE region=? AND id=?", q.region, id), withData)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ngNotFound("The graph snapshot %s does not exist.", id)
	}
	return n, err
}

// ngSnapshotStatus settles CREATING to AVAILABLE after ngSettle.
func (q *request) ngSnapshotStatus(n ngSnapshot) string {
	if n.Status == "CREATING" && q.now().UnixMilli()-n.Changed >= ngSettle.Milliseconds() {
		return "AVAILABLE"
	}
	return n.Status
}

func (q *request) ngSnapshotDocument(n ngSnapshot) map[string]any {
	return map[string]any{"id": n.ID, "name": n.Name, "arn": q.ngARN("graph-snapshot", n.ID), "sourceGraphId": n.Source,
		"snapshotCreateTime": ngTime(n.Created), "status": q.ngSnapshotStatus(n)}
}

func (q *request) ngCreateSnapshot() (map[string]any, error) {
	graphID, _ := q.input["graphIdentifier"].(string)
	name, _ := q.input["snapshotName"].(string)
	if err := ngCheckName("snapshotName", name, "gs-"); err != nil {
		return nil, err
	}
	tags, err := ngInputTags(q.input["tags"])
	if err != nil {
		return nil, err
	}
	suffix, err := newID("alnum:10", "")
	if err != nil {
		return nil, err
	}
	n := ngSnapshot{ID: "gs-" + suffix, Name: name, Source: graphID, Status: "CREATING", Tags: ngEncodeTags(tags)}
	arn := q.ngARN("graph-snapshot", n.ID)
	if err := q.ngAuthorizeAll("CreateGraphSnapshot", q.ngARN("graph", graphID), arn); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.ngAuthorizeAll("TagResource", arn); err != nil {
			return nil, err
		}
	}
	now := q.now().UnixMilli()
	n.Created, n.Changed = now, now
	err = q.commit(func(tx *sql.Tx) error {
		g, err := q.ngReadGraph(tx, graphID, true)
		if err != nil {
			return err
		}
		if status := ngGraphStatus(g.Status, g.Changed, q.now()); status != "AVAILABLE" {
			return ngConflict("The graph %s is %s; a snapshot needs it to be AVAILABLE.", graphID, status)
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_ng_snapshots WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= ngMaxSnapshots {
			return &fault{kind: "limit", message: fmt.Sprintf("At most %d graph snapshots exist per Region (the default Neptune Analytics quota).", ngMaxSnapshots)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		var dimension any
		if g.Dimension.Valid {
			dimension = g.Dimension.Int64
		}
		n.Memory, n.Dimension = g.Memory, g.Dimension
		err = exactlyOne(tx.Exec("INSERT INTO aws_ng_snapshots(region,id,seq,name,source_graph,status,changed_ms,memory,dimension,tags,created_ms,data) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
			q.region, n.ID, seq, name, graphID, n.Status, now, g.Memory, dimension, n.Tags, now, g.Data))
		var f *fault
		if errors.As(err, &f) && f.kind == "conflict" {
			return ngConflict("A graph snapshot named %s already exists in this Region.", name)
		}
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_ng_graphs SET status='SNAPSHOTTING', changed_ms=? WHERE region=? AND id=?", now, q.region, graphID))
	})
	if err != nil {
		return nil, err
	}
	return q.ngSnapshotDocument(n), nil
}

func (q *request) ngGetSnapshot() (map[string]any, error) {
	id, _ := q.input["snapshotIdentifier"].(string)
	if err := q.ngAuthorizeAll("GetGraphSnapshot", q.ngARN("graph-snapshot", id)); err != nil {
		return nil, err
	}
	n, err := q.ngReadSnapshot(mskReader{q.ctx, q.e.store.db}, id, false)
	if err != nil {
		return nil, err
	}
	return q.ngSnapshotDocument(n), nil
}

func (q *request) ngListSnapshots() (map[string]any, error) {
	if err := q.ngAuthorizeAll("ListGraphSnapshots", q.ngARN("graph-snapshot", "*")); err != nil {
		return nil, err
	}
	graphID, _ := q.input["graphIdentifier"].(string)
	items, token, err := q.ngPage(graphID, "SELECT "+ngSnapshotColumns+" FROM aws_ng_snapshots WHERE region=? AND (?='' OR source_graph=?) AND seq>? ORDER BY seq LIMIT ?",
		[]any{q.region, graphID, graphID}, func(rows *sql.Rows) (any, int64, error) {
			n, err := ngScanSnapshot(rows, false)
			return q.ngSnapshotDocument(n), n.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"graphSnapshots": items}
	if token != "" {
		out["nextToken"] = token
	}
	return out, nil
}

func (q *request) ngDeleteSnapshot() (map[string]any, error) {
	id, _ := q.input["snapshotIdentifier"].(string)
	if err := q.ngAuthorizeAll("DeleteGraphSnapshot", q.ngARN("graph-snapshot", id)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		n, err := q.ngReadSnapshot(tx, id, false)
		if err != nil {
			return err
		}
		if status := q.ngSnapshotStatus(n); status != "AVAILABLE" {
			return ngConflict("The graph snapshot %s is %s; it can be deleted once it is AVAILABLE.", id, status)
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_ng_snapshots WHERE region=? AND id=?", q.region, id)); err != nil {
			return err
		}
		out = q.ngSnapshotDocument(n)
		out["status"] = "DELETING"
		return nil
	})
	return out, err
}

func (q *request) ngRestore() (map[string]any, error) {
	snapshotID, _ := q.input["snapshotIdentifier"].(string)
	name, _ := q.input["graphName"].(string)
	if err := ngCheckName("graphName", name, "g-"); err != nil {
		return nil, err
	}
	tags, err := ngInputTags(q.input["tags"])
	if err != nil {
		return nil, err
	}
	public, replicas, protection, err := q.ngGraphSettings()
	if err != nil {
		return nil, err
	}
	suffix, err := newID("alnum:10", "")
	if err != nil {
		return nil, err
	}
	g := ngGraph{ID: "g-" + suffix, Name: name, Status: "CREATING", Public: public, Replicas: replicas, Protection: protection,
		Tags: ngEncodeTags(tags), Source: sql.NullString{String: snapshotID, Valid: true}}
	arn := q.ngARN("graph", g.ID)
	if err := q.ngAuthorizeAll("RestoreGraphFromSnapshot", q.ngARN("graph-snapshot", snapshotID), arn); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.ngAuthorizeAll("TagResource", arn); err != nil {
			return nil, err
		}
	}
	now := q.now().UnixMilli()
	g.Created, g.Changed = now, now
	err = q.commit(func(tx *sql.Tx) error {
		n, err := q.ngReadSnapshot(tx, snapshotID, true)
		if err != nil {
			return err
		}
		if status := q.ngSnapshotStatus(n); status != "AVAILABLE" {
			return ngConflict("The graph snapshot %s is %s; a restore needs it to be AVAILABLE.", snapshotID, status)
		}
		if err := q.ngCountGraphs(tx); err != nil {
			return err
		}
		g.Memory, g.Dimension, g.Data = n.Memory, n.Dimension, n.Data
		if v, ok := q.input["provisionedMemory"].(int64); ok {
			g.Memory = v
		}
		return q.ngInsertGraph(tx, g)
	})
	if err != nil {
		return nil, err
	}
	return q.ngGraphDocument(g), nil
}

// ----- tags -----

// ngTarget resolves a resource ARN to its table. Only ARNs of this Region and
// account address a resource; any other ARN is not found.
func (q *request) ngTarget(arn string) (table, id string, ok bool) {
	m := ngGraphARN.FindStringSubmatch(arn)
	if m == nil || m[1] != q.region || m[2] != q.e.cfg.Account {
		return "", "", false
	}
	if m[3] == "graph" && len(m[4]) == 12 {
		return "aws_ng_graphs", m[4], true
	}
	if m[3] == "graph-snapshot" && len(m[4]) == 13 {
		return "aws_ng_snapshots", m[4], true
	}
	return "", "", false
}

func (q *request) ngTags() (map[string]any, error) {
	arn, _ := q.input["resourceArn"].(string)
	var add map[string]string
	if q.op.Name == "TagResource" {
		var err error
		if add, err = ngInputTags(q.input["tags"]); err != nil {
			return nil, err
		}
	}
	if err := q.ngAuthorizeAll(q.op.Name, arn); err != nil {
		return nil, err
	}
	table, id, ok := q.ngTarget(arn)
	if !ok {
		return nil, ngNotFound("No Neptune Analytics graph or graph snapshot has the ARN %s in this Region.", arn)
	}
	read := func(db querier) (map[string]string, error) {
		var text string
		err := db.QueryRow("SELECT tags FROM "+table+" WHERE region=? AND id=?", q.region, id).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ngNotFound("The resource %s does not exist.", arn)
		}
		if err != nil {
			return nil, err
		}
		return ngDecodeTags(text)
	}
	if q.op.Name == "ListTagsForResource" {
		tags, err := read(mskReader{q.ctx, q.e.store.db})
		if err != nil {
			return nil, err
		}
		return map[string]any{"tags": tags}, nil
	}
	err := q.commit(func(tx *sql.Tx) error {
		tags, err := read(tx)
		if err != nil {
			return err
		}
		for key, value := range add {
			tags[key] = value
		}
		if q.op.Name == "UntagResource" {
			keys, _ := q.input["tagKeys"].([]any)
			for _, key := range keys {
				delete(tags, fmt.Sprint(key))
			}
		}
		if len(tags) > maxTagsPerResource {
			return ngInvalid("CONSTRAINT_VIOLATION", "A resource holds at most %d tags.", maxTagsPerResource)
		}
		return exactlyOne(tx.Exec("UPDATE "+table+" SET tags=? WHERE region=? AND id=?", ngEncodeTags(tags), q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
