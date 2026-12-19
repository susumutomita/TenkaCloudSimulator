package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Amazon Neptune Analytics (the neptune-graph API): graphs, graph snapshots,
// tags and an openCypher subset evaluated over graph data stored in SQLite.
// See docs/aws-neptune.md.
const ngModel = "neptune-graph"

const ngSchema = `
CREATE TABLE IF NOT EXISTS aws_ng_graphs(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, name TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('CREATING','AVAILABLE','UPDATING','RESETTING','SNAPSHOTTING','STARTING','STOPPING','STOPPED')),
 changed_ms INTEGER NOT NULL, memory INTEGER NOT NULL CHECK(memory BETWEEN 16 AND 24576),
 public INTEGER NOT NULL CHECK(public IN (0,1)), replicas INTEGER NOT NULL CHECK(replicas BETWEEN 0 AND 2),
 dimension INTEGER CHECK(dimension IS NULL OR dimension BETWEEN 1 AND 65536),
 protection INTEGER NOT NULL CHECK(protection IN (0,1)), source_snapshot TEXT,
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(region,id), UNIQUE(region,name));
CREATE TABLE IF NOT EXISTS aws_ng_snapshots(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, name TEXT NOT NULL,
 source_graph TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('CREATING','AVAILABLE')),
 changed_ms INTEGER NOT NULL, memory INTEGER NOT NULL CHECK(memory BETWEEN 16 AND 24576),
 dimension INTEGER CHECK(dimension IS NULL OR dimension BETWEEN 1 AND 65536),
 tags TEXT NOT NULL, created_ms INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(region,id), UNIQUE(region,name));`

const (
	// ngSettle is how long every asynchronous step takes on the engine clock.
	// AWS documents no duration (creation "can take up to 20 minutes"); this
	// is the simulator's choice.
	ngSettle = 2 * time.Second
	// Documented default quotas per Region (Neptune Analytics limits page).
	ngMaxGraphs, ngMaxSnapshots = 10, 50
	// The simulator's page size when maxResults is omitted; AWS documents none.
	ngPageSize = 10
)

var (
	ngNamePattern   = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	ngTagKeyPattern = regexp.MustCompile(`^[a-zA-Z+-=._:/]+$`)
	ngGraphARN      = regexp.MustCompile(`^arn:aws:neptune-graph:([a-z0-9-]+):([0-9]{12}):(graph|graph-snapshot)/(g-[a-z0-9]{10}|gs-[a-z0-9]{10})$`)
)

func ngNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", message: fmt.Sprintf(format, args...)}
}

func ngConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func ngInvalid(reason, format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": reason}}
}

func (q *request) ngARN(kind, id string) string {
	return "arn:aws:neptune-graph:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

// ngOperation serves every bound Neptune Analytics operation.
func ngOperation(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateGraph":
		out, err = q.ngCreateGraph()
	case "GetGraph":
		out, err = q.ngGetGraph()
	case "ListGraphs":
		out, err = q.ngListGraphs()
	case "UpdateGraph", "DeleteGraph", "StartGraph", "StopGraph", "ResetGraph":
		out, err = q.ngChangeGraph()
	case "CreateGraphSnapshot":
		out, err = q.ngCreateSnapshot()
	case "GetGraphSnapshot":
		out, err = q.ngGetSnapshot()
	case "ListGraphSnapshots":
		out, err = q.ngListSnapshots()
	case "DeleteGraphSnapshot":
		out, err = q.ngDeleteSnapshot()
	case "RestoreGraphFromSnapshot":
		out, err = q.ngRestore()
	case "ExecuteQuery":
		out, err = q.ngExecuteQuery()
	case "GetGraphSummary":
		out, err = q.ngGraphSummary()
	case "TagResource", "UntagResource", "ListTagsForResource":
		out, err = q.ngTags()
	default:
		err = errors.New("unbound Neptune Analytics operation")
	}
	var refused *cypherError
	if errors.As(err, &refused) {
		return nil, ngInvalid(refused.reason, "%s", refused.message)
	}
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Neptune Analytics output")
	}
	return value.(map[string]any), nil
}

// ngCheckName applies the documented name rule; the model's look-ahead that
// refuses the generated-identifier prefix cannot be compiled by Go.
func ngCheckName(member, name, reserved string) error {
	if !ngNamePattern.MatchString(name) || strings.HasPrefix(name, reserved) {
		return ngInvalid("CONSTRAINT_VIOLATION", "%s must be 1 to 63 lowercase letters, digits or single hyphens, start with a letter, not end with a hyphen and not start with %s.", member, reserved)
	}
	return nil
}

// ngInputTags checks a tag map against the model's TagKey pattern, which Go
// cannot compile because of its look-ahead, and refuses NUL in values.
func ngInputTags(raw any) (map[string]string, error) {
	tags := map[string]string{}
	object, _ := raw.(map[string]any)
	for key, value := range object {
		if !ngTagKeyPattern.MatchString(key) || strings.HasPrefix(key, "aws:") {
			return nil, ngInvalid("CONSTRAINT_VIOLATION", "Tag key %q must match [a-zA-Z+-=._:/]+ and not start with aws:.", key)
		}
		text, _ := value.(string)
		if strings.ContainsRune(text, 0) {
			return nil, ngInvalid("CONSTRAINT_VIOLATION", "Tag values cannot contain NUL.")
		}
		tags[key] = text
	}
	return tags, nil
}

func ngEncodeTags(tags map[string]string) string {
	raw, _ := json.Marshal(tags)
	return string(raw)
}

func ngDecodeTags(text string) (map[string]string, error) {
	tags := map[string]string{}
	if err := json.Unmarshal([]byte(text), &tags); err != nil {
		return nil, fmt.Errorf("stored Neptune Analytics tags are unreadable: %w", err)
	}
	return tags, nil
}

// ngAuthorizeAll evaluates one action on every resource the service
// authorization reference lists for it; a denial on any of them wins.
func (q *request) ngAuthorizeAll(action string, arns ...string) error {
	for _, arn := range arns {
		if err := q.authorizeAction("neptune-graph:"+action, arn); err != nil {
			return err
		}
	}
	return nil
}

func ngTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// ----- graphs -----

type ngGraph struct {
	ID, Name, Status, Tags, Data            string
	Seq, Changed, Memory, Replicas, Created int64
	Public, Protection                      bool
	Dimension                               sql.NullInt64
	Source                                  sql.NullString
}

const ngGraphColumns = "id,name,status,changed_ms,memory,public,replicas,dimension,protection,source_snapshot,tags,created_ms,seq"

func ngScanGraph(s scanner) (ngGraph, error) {
	var g ngGraph
	err := s.Scan(&g.ID, &g.Name, &g.Status, &g.Changed, &g.Memory, &g.Public, &g.Replicas, &g.Dimension, &g.Protection, &g.Source, &g.Tags, &g.Created, &g.Seq)
	return g, err
}

func (q *request) ngReadGraph(db querier, id string, withData bool) (ngGraph, error) {
	columns := ngGraphColumns
	if withData {
		columns += ",data"
	}
	row := db.QueryRow("SELECT "+columns+" FROM aws_ng_graphs WHERE region=? AND id=?", q.region, id)
	var g ngGraph
	var err error
	if withData {
		err = row.Scan(&g.ID, &g.Name, &g.Status, &g.Changed, &g.Memory, &g.Public, &g.Replicas, &g.Dimension, &g.Protection, &g.Source, &g.Tags, &g.Created, &g.Seq, &g.Data)
	} else {
		g, err = ngScanGraph(row)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return g, ngNotFound("The graph %s does not exist.", id)
	}
	return g, err
}

// ngGraphStatus evaluates the stored status at the engine clock: every
// transitional status settles after ngSettle.
func ngGraphStatus(status string, changed int64, now time.Time) string {
	if now.UnixMilli()-changed < ngSettle.Milliseconds() {
		return status
	}
	switch status {
	case "CREATING", "UPDATING", "RESETTING", "SNAPSHOTTING", "STARTING":
		return "AVAILABLE"
	case "STOPPING":
		return "STOPPED"
	}
	return status
}

func (q *request) ngGraphDocument(g ngGraph) map[string]any {
	doc := map[string]any{
		"id": g.ID, "name": g.Name, "arn": q.ngARN("graph", g.ID), "status": ngGraphStatus(g.Status, g.Changed, q.now()),
		"createTime": ngTime(g.Created), "provisionedMemory": g.Memory, "publicConnectivity": g.Public,
		"replicaCount": g.Replicas, "deletionProtection": g.Protection,
	}
	if g.Dimension.Valid {
		doc["vectorSearchConfiguration"] = map[string]any{"dimension": g.Dimension.Int64}
	}
	if g.Source.Valid {
		doc["sourceSnapshotId"] = g.Source.String
	}
	return doc
}

// ngGraphSettings reads the optional settings shared by CreateGraph and
// RestoreGraphFromSnapshot with their documented defaults.
func (q *request) ngGraphSettings() (public bool, replicas int64, protection bool, err error) {
	if _, ok := q.input["kmsKeyIdentifier"]; ok {
		return false, 0, false, ngInvalid("UNSUPPORTED_OPERATION", "Customer managed KMS keys are not supported: the simulator encrypts no graph data. Omit kmsKeyIdentifier.")
	}
	public, _ = q.input["publicConnectivity"].(bool)
	replicas = 1
	if n, ok := q.input["replicaCount"].(int64); ok {
		replicas = n
	}
	protection = true
	if v, ok := q.input["deletionProtection"].(bool); ok {
		protection = v
	}
	return public, replicas, protection, nil
}

func (q *request) ngCountGraphs(tx *sql.Tx) error {
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM aws_ng_graphs WHERE region=?", q.region).Scan(&count); err != nil {
		return err
	}
	if count >= ngMaxGraphs {
		return &fault{kind: "limit", message: fmt.Sprintf("At most %d graphs exist per Region (the default Neptune Analytics quota).", ngMaxGraphs)}
	}
	return nil
}

func (q *request) ngInsertGraph(tx *sql.Tx, g ngGraph) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	var dimension, source any
	if g.Dimension.Valid {
		dimension = g.Dimension.Int64
	}
	if g.Source.Valid {
		source = g.Source.String
	}
	err = exactlyOne(tx.Exec("INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,dimension,protection,source_snapshot,tags,created_ms,data) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		q.region, g.ID, seq, g.Name, g.Status, g.Changed, g.Memory, boolInt(g.Public), g.Replicas, dimension, boolInt(g.Protection), source, g.Tags, g.Created, g.Data))
	var f *fault
	if errors.As(err, &f) && f.kind == "conflict" {
		return ngConflict("A graph named %s already exists in this Region.", g.Name)
	}
	return err
}

func (q *request) ngCreateGraph() (map[string]any, error) {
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
	g := ngGraph{ID: "g-" + suffix, Name: name, Status: "CREATING", Public: public, Replicas: replicas, Protection: protection, Tags: ngEncodeTags(tags), Data: `{"nodes":[],"edges":[]}`}
	g.Memory, _ = q.input["provisionedMemory"].(int64)
	if v, ok := lookupPath(q.input, "vectorSearchConfiguration.dimension").(int64); ok {
		g.Dimension = sql.NullInt64{Int64: v, Valid: true}
	}
	arn := q.ngARN("graph", g.ID)
	if err := q.ngAuthorizeAll("CreateGraph", arn); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.ngAuthorizeAll("TagResource", arn); err != nil {
			return nil, err
		}
	}
	g.Created, g.Changed = q.now().UnixMilli(), q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.ngCountGraphs(tx); err != nil {
			return err
		}
		return q.ngInsertGraph(tx, g)
	})
	if err != nil {
		return nil, err
	}
	return q.ngGraphDocument(g), nil
}

func (q *request) ngGetGraph() (map[string]any, error) {
	id, _ := q.input["graphIdentifier"].(string)
	if err := q.ngAuthorizeAll("GetGraph", q.ngARN("graph", id)); err != nil {
		return nil, err
	}
	g, err := q.ngReadGraph(mskReader{q.ctx, q.e.store.db}, id, false)
	if err != nil {
		return nil, err
	}
	return q.ngGraphDocument(g), nil
}

// ngPage reads one page in sequence order. query selects the rows after the
// cursor and takes (after, limit+1) as its last two arguments.
func (q *request) ngPage(scope, query string, args []any, build func(*sql.Rows) (any, int64, error)) ([]any, string, error) {
	limit := ngPageSize
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, "", ngInvalid("ILLEGAL_ARGUMENT", "The nextToken is not valid for this request.")
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, query, append(args, after, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items, seqs := []any{}, []int64{}
	for rows.Next() {
		item, seq, err := build(rows)
		if err != nil {
			return nil, "", err
		}
		items, seqs = append(items, item), append(seqs, seq)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	token := ""
	if len(items) > limit {
		items = items[:limit]
		token = pageToken(q.op.Name, q.region, scope, seqs[limit-1])
	}
	return items, token, nil
}

func (q *request) ngListGraphs() (map[string]any, error) {
	if err := q.ngAuthorizeAll("ListGraphs", q.ngARN("graph", "*")); err != nil {
		return nil, err
	}
	items, token, err := q.ngPage("", "SELECT "+ngGraphColumns+" FROM aws_ng_graphs WHERE region=? AND seq>? ORDER BY seq LIMIT ?", []any{q.region},
		func(rows *sql.Rows) (any, int64, error) {
			g, err := ngScanGraph(rows)
			return q.ngGraphDocument(g), g.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"graphs": items}
	if token != "" {
		out["nextToken"] = token
	}
	return out, nil
}

// ngChangeGraph serves the five operations that change one graph. Each reads
// the graph inside its write transaction and evaluates its status there.
func (q *request) ngChangeGraph() (map[string]any, error) {
	id, _ := q.input["graphIdentifier"].(string)
	if q.op.Name == "DeleteGraph" || q.op.Name == "ResetGraph" {
		if skip, _ := q.input["skipSnapshot"].(bool); !skip {
			return nil, ngInvalid("UNSUPPORTED_OPERATION", "A final snapshot is not supported: AWS does not document its name. Call CreateGraphSnapshot first and pass skipSnapshot true.")
		}
	}
	if err := q.ngAuthorizeAll(q.op.Name, q.ngARN("graph", id)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		g, err := q.ngReadGraph(tx, id, false)
		if err != nil {
			return err
		}
		now := q.now()
		status := ngGraphStatus(g.Status, g.Changed, now)
		require := func(allowed ...string) error {
			for _, s := range allowed {
				if status == s {
					return nil
				}
			}
			return ngConflict("The graph %s is %s; %s needs it to be %s.", id, status, q.op.Name, strings.Join(allowed, " or "))
		}
		next, data := "", ""
		switch q.op.Name {
		case "StopGraph":
			err, next = require("AVAILABLE"), "STOPPING"
		case "StartGraph":
			err, next = require("STOPPED"), "STARTING"
		case "ResetGraph":
			err, next, data = require("AVAILABLE"), "RESETTING", `{"nodes":[],"edges":[]}`
		case "DeleteGraph":
			if err = require("AVAILABLE", "STOPPED"); err == nil && g.Protection {
				err = ngInvalid("CONSTRAINT_VIOLATION", "The graph %s has deletion protection enabled and cannot be deleted.", id)
			}
		case "UpdateGraph":
			if err = require("AVAILABLE"); err != nil {
				break
			}
			if v, ok := q.input["deletionProtection"].(bool); ok {
				g.Protection = v
			}
			if v, ok := q.input["provisionedMemory"].(int64); ok && v != g.Memory {
				g.Memory, next = v, "UPDATING"
			}
			if v, ok := q.input["publicConnectivity"].(bool); ok && v != g.Public {
				g.Public, next = v, "UPDATING"
			}
		}
		if err != nil {
			return err
		}
		if q.op.Name == "DeleteGraph" {
			if err := exactlyOne(tx.Exec("DELETE FROM aws_ng_graphs WHERE region=? AND id=?", q.region, id)); err != nil {
				return err
			}
			out = q.ngGraphDocument(g)
			out["status"] = "DELETING"
			return nil
		}
		if next != "" {
			g.Status, g.Changed = next, now.UnixMilli()
		} else {
			// Store the settled status so a later transition starts from it.
			g.Status = status
		}
		if data != "" {
			if err := exactlyOne(tx.Exec("UPDATE aws_ng_graphs SET data=? WHERE region=? AND id=?", data, q.region, id)); err != nil {
				return err
			}
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_ng_graphs SET status=?, changed_ms=?, memory=?, public=?, protection=? WHERE region=? AND id=?",
			g.Status, g.Changed, g.Memory, boolInt(g.Public), boolInt(g.Protection), q.region, id)); err != nil {
			return err
		}
		out = q.ngGraphDocument(g)
		return nil
	})
	return out, err
}

// ----- queries -----

// ngQueryable lists the graph states in which data operations run: the graph
// has compute while AVAILABLE and while a snapshot is being taken.
func ngQueryable(status string) bool { return status == "AVAILABLE" || status == "SNAPSHOTTING" }

func (q *request) ngExecuteQuery() (map[string]any, error) {
	id, _ := q.input["graphIdentifier"].(string)
	text, _ := q.input["queryString"].(string)
	if _, ok := q.input["explainMode"]; ok {
		return nil, ngInvalid("UNSUPPORTED_OPERATION", "Query explain is not supported: the simulator has no query planner.")
	}
	if cache, _ := q.input["planCache"].(string); cache == "ENABLED" {
		return nil, ngInvalid("UNSUPPORTED_OPERATION", "planCache ENABLED is not supported: the simulator caches no query plans. Use AUTO or DISABLED.")
	}
	var deadline time.Time
	if ms, ok := q.input["queryTimeoutMilliseconds"].(int64); ok {
		if ms < 1 {
			return nil, ngInvalid("ILLEGAL_ARGUMENT", "queryTimeoutMilliseconds must be positive.")
		}
		deadline = time.Now().Add(time.Duration(min(ms, int64(time.Hour/time.Millisecond))) * time.Millisecond)
	}
	if len(text) > ngMaxQueryBytes {
		return nil, ngInvalid("QUERY_TOO_LARGE", "The query is longer than the simulator's %d bytes.", ngMaxQueryBytes)
	}
	query, err := parseCypher(text)
	if err != nil {
		return nil, err
	}
	raw, _ := q.input["parameters"].(map[string]any)
	params, err := ngParams(raw)
	if err != nil {
		return nil, err
	}
	arn := q.ngARN("graph", id)
	if query.reads() {
		if err := q.ngAuthorizeAll("ReadDataViaQuery", arn); err != nil {
			return nil, err
		}
	}
	if query.writes() {
		if err := q.ngAuthorizeAll("WriteDataViaQuery", arn); err != nil {
			return nil, err
		}
	}
	if query.deletes() {
		if err := q.ngAuthorizeAll("DeleteDataViaQuery", arn); err != nil {
			return nil, err
		}
	}
	var payload []byte
	err = q.commit(func(tx *sql.Tx) error {
		g, err := q.ngReadGraph(tx, id, true)
		if err != nil {
			return err
		}
		if status := ngGraphStatus(g.Status, g.Changed, q.now()); !ngQueryable(status) {
			return ngInvalid("BAD_REQUEST", "The graph %s is %s; queries run only while it is AVAILABLE or SNAPSHOTTING.", id, status)
		}
		data, err := ngDecodeData(g.Data)
		if err != nil {
			return err
		}
		eval := &ngEval{query: query, params: params, data: data, deadline: deadline, newID: func() (string, error) { return newID("uuid", "") }}
		if payload, err = eval.run(); err != nil {
			return err
		}
		if !eval.changed {
			return nil
		}
		encoded, err := data.encode()
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_ng_graphs SET data=? WHERE region=? AND id=?", encoded, q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"payload": string(payload)}, nil
}

func (q *request) ngGraphSummary() (map[string]any, error) {
	id, _ := q.input["graphIdentifier"].(string)
	if err := q.ngAuthorizeAll("GetGraphSummary", q.ngARN("graph", id)); err != nil {
		return nil, err
	}
	g, err := q.ngReadGraph(mskReader{q.ctx, q.e.store.db}, id, true)
	if err != nil {
		return nil, err
	}
	if status := ngGraphStatus(g.Status, g.Changed, q.now()); !ngQueryable(status) {
		return nil, ngInvalid("BAD_REQUEST", "The graph %s is %s; a summary is computed only while it is AVAILABLE or SNAPSHOTTING.", id, status)
	}
	data, err := ngDecodeData(g.Data)
	if err != nil {
		return nil, err
	}
	mode, _ := q.input["mode"].(string)
	return map[string]any{"version": "v1", "lastStatisticsComputationTime": q.now(), "graphSummary": ngSummary(data, mode == "DETAILED")}, nil
}
