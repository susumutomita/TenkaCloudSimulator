package catalog

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// AWS Data Exchange assets and S3 jobs. Data sets and revisions stay generic
// catalog rows; assets and jobs live in two tables whose rows are tied to a
// revision row by a foreign key, so deleting a revision removes them in the
// same transaction and a re-created revision inherits nothing. A data set that
// still has revisions cannot be deleted, so its assets and jobs are always
// removed with their revision first.
//
// Simulator limits (the AWS quotas are 100 assets per job, 10,000 per revision
// and 100 GB per asset): 1-4 assets per job, 1 MiB per asset, 32 assets and 64
// live jobs per revision, and 32 MiB of asset bytes plus job records per Region.
// A job is charged the bytes of its details, plus a reserve while it can still
// record errors and the bytes of its errors afterwards.
const (
	dxMaxJobAssets      = 4
	dxMaxAssetBytes     = 1 << 20
	dxMaxRevisionAssets = 32
	dxMaxRevisionJobs   = 64
	dxMaxTextBytes      = 1024
	// One Region holds at most this many bytes of assets plus job rows; every
	// job is charged its details and a fixed reserve for its recorded errors.
	dxRegionBytes     = 32 << 20
	dxJobErrorReserve = 16 << 10
	dxDefaultPage     = 100
	// JobEntry documents that jobs are deleted 90 days after they are created.
	dxJobRetention = 90 * 24 * time.Hour
	dxTimeFormat   = "2006-01-02T15:04:05.000Z"
)

const dataExchangeSchema = `CREATE TABLE IF NOT EXISTS aws_dx_assets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=32),
 revision TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL CHECK(length(name)>0),
 size INTEGER NOT NULL CHECK(size BETWEEN 0 AND 1048576),
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 data BLOB NOT NULL CHECK(length(data)=size));
CREATE INDEX IF NOT EXISTS aws_dx_assets_revision ON aws_dx_assets(revision,name,seq);
CREATE TABLE IF NOT EXISTS aws_dx_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=32),
 region TEXT NOT NULL,
 revision TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 dataset TEXT NOT NULL, revid TEXT NOT NULL,
 type TEXT NOT NULL CHECK(type IN ('IMPORT_ASSETS_FROM_S3','EXPORT_ASSETS_TO_S3')),
 state TEXT NOT NULL CHECK(state IN ('WAITING','IN_PROGRESS','ERROR','COMPLETED','CANCELLED','TIMED_OUT')),
 details TEXT NOT NULL, errors TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_dx_jobs_revision ON aws_dx_jobs(revision,seq);
CREATE INDEX IF NOT EXISTS aws_dx_jobs_region ON aws_dx_jobs(region,seq)`

// ErrDataExchangeObjectMissing reports a bucket, key or Region the local S3
// store does not hold. ErrDataExchangeStorageFull reports a local S3 write the
// store refused for size or quota. Any other error is an infrastructure fault.
var (
	ErrDataExchangeObjectMissing = errors.New("the local S3 object or bucket does not exist in this Region")
	ErrDataExchangeStorageFull   = errors.New("the local S3 store refused the object write")
)

// DataExchangeObjects is the trusted local S3 bridge. Both functions run in
// the caller's SQLite transaction, so an S3 write and the job state that
// records it commit or roll back together.
type DataExchangeObjects struct {
	Read  func(ctx context.Context, tx *sql.Tx, region, bucket, key string) ([]byte, error)
	Write func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error
}

// dxRoom refuses bytes that would exceed the Region's asset and job budget.
func (q *request) dxRoom(tx *sql.Tx, more int) error {
	var used int64
	err := tx.QueryRowContext(q.ctx, `SELECT
 coalesce((SELECT sum(a.size) FROM aws_dx_assets a JOIN aws_catalog_resources r ON r.arn=a.revision WHERE r.region=?),0)
 +coalesce((SELECT sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ? ELSE length(CAST(errors AS BLOB)) END) FROM aws_dx_jobs WHERE region=?),0)`, q.region, dxJobErrorReserve, q.region).Scan(&used)
	if err != nil {
		return err
	}
	if used+int64(more) > dxRegionBytes {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator stores at most %d MiB of assets and job records per Region.", dxRegionBytes>>20)}
	}
	return nil
}

func dxText(s string, limit int) bool {
	if s == "" || len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if c < 32 || c == 0xfffe || c == 0xffff {
			return false
		}
	}
	return true
}

func dxNotFound(kind, id, what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The " + what + " does not exist in this Region.",
		fields: map[string]any{"ResourceId": id, "ResourceType": kind}}
}

func dxConflict(kind, id, message string) error {
	f := map[string]any{"ResourceType": kind}
	if id != "" {
		f["ResourceId"] = id
	}
	return &fault{kind: "conflict", code: "ConflictException", message: message, fields: f}
}

func (q *request) dxARN(path string) string {
	return "arn:aws:dataexchange:" + q.region + ":" + q.e.cfg.Account + ":" + path
}

func dxRevisionPath(dataSet, revision string) string {
	return "data-sets/" + dataSet + "/revisions/" + revision
}

func dxTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(dxTimeFormat) }

type dxReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// dxRevision resolves a revision by its documented identifiers in this Region.
func (q *request) dxRevision(db dxReader, dataSet, revision string) (row, row, error) {
	ds, err := scanRow(db.QueryRowContext(q.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='dataexchange' AND region=? AND kind='dataSet' AND parent='' AND id=?", q.region, dataSet))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, row{}, dxNotFound("DATA_SET", dataSet, "data set")
	}
	if err != nil {
		return row{}, row{}, err
	}
	rev, err := scanRow(db.QueryRowContext(q.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='dataexchange' AND region=? AND kind='revision' AND parent=? AND id=?", q.region, dataSet, revision))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, row{}, dxNotFound("REVISION", revision, "revision")
	}
	return ds, rev, err
}

type dxAsset struct {
	seq              int64
	id, name         string
	size             int64
	created, updated int64
}

const dxAssetColumns = "seq,id,name,size,created_ms,updated_ms"

func (a *dxAsset) scan(s scanner) error {
	return s.Scan(&a.seq, &a.id, &a.name, &a.size, &a.created, &a.updated)
}

func dxLoadAsset(ctx context.Context, db dxReader, revisionARN, id string) (dxAsset, error) {
	var a dxAsset
	err := a.scan(db.QueryRowContext(ctx, "SELECT "+dxAssetColumns+" FROM aws_dx_assets WHERE revision=? AND id=?", revisionARN, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, dxNotFound("ASSET", id, "asset")
	}
	return a, err
}

func (q *request) dxAssetOutput(dataSet, revision string, a dxAsset) map[string]any {
	return map[string]any{
		"Arn":          q.dxARN(dxRevisionPath(dataSet, revision) + "/assets/" + a.id),
		"AssetDetails": map[string]any{"S3SnapshotAsset": map[string]any{"Size": a.size}},
		"AssetType":    "S3_SNAPSHOT", "CreatedAt": dxTime(a.created), "DataSetId": dataSet, "Id": a.id,
		"Name": a.name, "RevisionId": revision, "UpdatedAt": dxTime(a.updated),
	}
}

func dxAssetIDs(q *request) (dataSet, revision, asset string) {
	dataSet, _ = q.input["DataSetId"].(string)
	revision, _ = q.input["RevisionId"].(string)
	asset, _ = q.input["AssetId"].(string)
	return
}

func dxGetAsset(q *request) (map[string]any, error) {
	dataSet, revision, id := dxAssetIDs(q)
	if err := q.authorize(q.dxARN(dxRevisionPath(dataSet, revision) + "/assets/" + id)); err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, rev, err := q.dxRevision(db, dataSet, revision); err != nil {
		return nil, err
	} else if a, err := dxLoadAsset(q.ctx, db, rev.ARN, id); err != nil {
		return nil, err
	} else {
		return q.dxAssetOutput(dataSet, revision, a), nil
	}
}

// dxMutableAsset runs a change of one asset in its own transaction. A
// finalized revision is read-only, so it refuses before anything changes.
func dxMutableAsset(q *request, change func(tx *sql.Tx, rev row, a dxAsset) error) (dxAsset, error) {
	dataSet, revision, id := dxAssetIDs(q)
	if err := q.authorize(q.dxARN(dxRevisionPath(dataSet, revision) + "/assets/" + id)); err != nil {
		return dxAsset{}, err
	}
	var out dxAsset
	err := q.commit(func(tx *sql.Tx) error {
		_, rev, err := q.dxRevision(tx, dataSet, revision)
		if err != nil {
			return err
		}
		if out, err = dxLoadAsset(q.ctx, tx, rev.ARN, id); err != nil {
			return err
		}
		if finalized, _ := rev.Document["Finalized"].(bool); finalized {
			return dxConflict("REVISION", revision, "The revision is finalized and its assets are read-only.")
		}
		return change(tx, rev, out)
	})
	return out, err
}

func dxUpdateAsset(q *request) (map[string]any, error) {
	name, _ := q.input["Name"].(string)
	if !dxText(name, dxMaxTextBytes) {
		return nil, invalid("Name must be 1-%d bytes of printable UTF-8.", dxMaxTextBytes)
	}
	var updated dxAsset
	_, err := dxMutableAsset(q, func(tx *sql.Tx, _ row, a dxAsset) error {
		updated = a
		updated.name, updated.updated = name, q.now().UnixMilli()
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_dx_assets SET name=?,updated_ms=? WHERE id=? AND seq=?", updated.name, updated.updated, a.id, a.seq))
	})
	if err != nil {
		return nil, err
	}
	dataSet, revision, _ := dxAssetIDs(q)
	return q.dxAssetOutput(dataSet, revision, updated), nil
}

func dxDeleteAsset(q *request) (map[string]any, error) {
	_, err := dxMutableAsset(q, func(tx *sql.Tx, _ row, a dxAsset) error {
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_dx_assets WHERE id=? AND seq=?", a.id, a.seq))
	})
	return map[string]any{}, err
}

// dxPage returns the page size. The model bounds MaxResults to 1-200 and
// documents no default; the default is the simulator's choice.
func dxPage(input map[string]any) int {
	if n, ok := input["MaxResults"].(int64); ok {
		return int(n)
	}
	return dxDefaultPage
}

func dxBadToken() error {
	return &fault{kind: "token", message: "The pagination token is not valid for this request."}
}

// Asset pages sort by name, then creation order, both descending. The token
// carries the last name so a deleted cursor row cannot break the next page.
func dxAssetToken(region, scope, name string, seq int64) string {
	return pageDigest("ListRevisionAssets", region, scope) + fmt.Sprintf("%016x", seq) + hex.EncodeToString([]byte(name))
}

func dxAssetAfter(token, region, scope string) (string, int64, bool) {
	if len(token) < 32 || (len(token)-32)%2 != 0 {
		return "", 0, false
	}
	seq, ok := pageAfter(token[:32], "ListRevisionAssets", region, scope)
	name, err := hex.DecodeString(token[32:])
	if !ok || err != nil || !utf8.Valid(name) || token != dxAssetToken(region, scope, string(name), seq) {
		return "", 0, false
	}
	return string(name), seq, true
}

func dxListAssets(q *request) (map[string]any, error) {
	dataSet, revision, _ := dxAssetIDs(q)
	if err := q.authorize(q.dxARN(dxRevisionPath(dataSet, revision))); err != nil {
		return nil, err
	}
	scope := dataSet + "/" + revision
	token, _ := q.input["NextToken"].(string)
	query, args := "SELECT "+dxAssetColumns+" FROM aws_dx_assets WHERE revision=?", []any{""}
	if token != "" {
		name, seq, ok := dxAssetAfter(token, q.region, scope)
		if !ok {
			return nil, dxBadToken()
		}
		query += " AND (name<? OR (name=? AND seq<?))"
		args = append(args, name, name, seq)
	}
	limit := dxPage(q.input)
	_, rev, err := q.dxRevision(q.e.store.db, dataSet, revision)
	if err != nil {
		return nil, err
	}
	args[0] = rev.ARN
	rows, err := q.e.store.db.QueryContext(q.ctx, query+" ORDER BY name DESC,seq DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last dxAsset
	more := false
	for rows.Next() {
		var a dxAsset
		if err := a.scan(rows); err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		items = append(items, q.dxAssetOutput(dataSet, revision, a))
		last = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Assets": items}
	if more {
		out["NextToken"] = dxAssetToken(q.region, scope, last.name, last.seq)
	}
	return out, nil
}

// ---- jobs ----

type dxJob struct {
	seq                                int64
	id, dataSet, revision, kind, state string
	revisionARN                        string
	details, errors                    string
	created, updated                   int64
}

const dxJobColumns = "seq,id,dataset,revid,revision,type,state,details,errors,created_ms,updated_ms"

func (j *dxJob) scan(s scanner) error {
	return s.Scan(&j.seq, &j.id, &j.dataSet, &j.revision, &j.revisionARN, &j.kind, &j.state, &j.details, &j.errors, &j.created, &j.updated)
}

// A job older than the documented retention is gone for every reader; the
// rows are physically removed by the next job creation.
func (q *request) dxCutoff() int64 { return q.now().Add(-dxJobRetention).UnixMilli() }

func (q *request) dxLoadJob(db dxReader, id string) (dxJob, error) {
	var j dxJob
	err := j.scan(db.QueryRowContext(q.ctx, "SELECT "+dxJobColumns+" FROM aws_dx_jobs WHERE id=? AND region=? AND created_ms>?", id, q.region, q.dxCutoff()))
	if errors.Is(err, sql.ErrNoRows) {
		return j, dxNotFound("JOB", id, "job")
	}
	return j, err
}

func (q *request) dxJobOutput(j dxJob) (map[string]any, error) {
	var details map[string]any
	var errs []any
	if err := json.Unmarshal([]byte(j.details), &details); err != nil || details == nil {
		return nil, errors.New("stored Data Exchange job details are corrupt")
	}
	if err := json.Unmarshal([]byte(j.errors), &errs); err != nil {
		return nil, errors.New("stored Data Exchange job errors are corrupt")
	}
	out := map[string]any{"Arn": q.dxARN("jobs/" + j.id), "CreatedAt": dxTime(j.created), "Details": details, "Id": j.id,
		"State": j.state, "Type": j.kind, "UpdatedAt": dxTime(j.updated)}
	if len(errs) > 0 {
		out["Errors"] = errs
	}
	return out, nil
}

func dxGetJob(q *request) (map[string]any, error) {
	id, _ := q.input["JobId"].(string)
	if err := q.authorize(q.dxARN("jobs/" + id)); err != nil {
		return nil, err
	}
	j, err := q.dxLoadJob(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	return q.dxJobOutput(j)
}

func dxListJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	dataSet, _ := q.input["DataSetId"].(string)
	revision, _ := q.input["RevisionId"].(string)
	scope := dataSet + "\x00" + revision
	query, args := "SELECT "+dxJobColumns+" FROM aws_dx_jobs WHERE region=? AND created_ms>?", []any{q.region, q.dxCutoff()}
	if dataSet != "" {
		query, args = query+" AND dataset=?", append(args, dataSet)
	}
	if revision != "" {
		query, args = query+" AND revid=?", append(args, revision)
	}
	if token, _ := q.input["NextToken"].(string); token != "" {
		after, ok := pageAfter(token, "ListJobs", q.region, scope)
		if !ok {
			return nil, dxBadToken()
		}
		query, args = query+" AND seq<?", append(args, after)
	}
	limit := dxPage(q.input)
	rows, err := q.e.store.db.QueryContext(q.ctx, query+" ORDER BY seq DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last dxJob
	more := false
	for rows.Next() {
		var j dxJob
		if err := j.scan(rows); err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		item, err := q.dxJobOutput(j)
		if err != nil {
			return nil, err
		}
		items, last = append(items, item), j
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Jobs": items}
	if more {
		out["NextToken"] = pageToken("ListJobs", q.region, scope, last.seq)
	}
	return out, nil
}

// dxCheckJob validates the request shape before authorization. Only the two S3
// asset job types are served; every other member is refused rather than ignored.
func dxCheckJob(input map[string]any) error {
	kind, _ := input["Type"].(string)
	details, _ := input["Details"].(map[string]any)
	member, list, entry := "", "", ""
	switch kind {
	case "IMPORT_ASSETS_FROM_S3":
		member, list, entry = "ImportAssetsFromS3", "AssetSources", "source"
	case "EXPORT_ASSETS_TO_S3":
		member, list, entry = "ExportAssetsToS3", "AssetDestinations", "destination"
	default:
		return Failure("ValidationException", "Only IMPORT_ASSETS_FROM_S3 and EXPORT_ASSETS_TO_S3 jobs are supported by the simulator.")
	}
	body, ok := details[member].(map[string]any)
	if len(details) != 1 || !ok {
		return Failure("ValidationException", "Details must contain exactly the "+member+" member for this job type.")
	}
	if _, encrypted := body["Encryption"]; encrypted {
		return Failure("ValidationException", "Server-side encryption options are not supported by the simulator's local S3 export.")
	}
	items, _ := body[list].([]any)
	if len(items) < 1 || len(items) > dxMaxJobAssets {
		return Failure("ValidationException", fmt.Sprintf("A job must name 1-%d %ss in the simulator.", dxMaxJobAssets, entry))
	}
	for _, item := range items {
		m, _ := item.(map[string]any)
		bucket, _ := m["Bucket"].(string)
		if !dxText(bucket, 255) {
			return Failure("ValidationException", "Bucket must be 1-255 bytes of printable UTF-8.")
		}
		if key, present := m["Key"]; present || kind == "IMPORT_ASSETS_FROM_S3" {
			if text, _ := key.(string); !dxText(text, dxMaxTextBytes) {
				return Failure("ValidationException", fmt.Sprintf("Key must be 1-%d bytes of printable UTF-8.", dxMaxTextBytes))
			}
		}
	}
	return nil
}

func dxCreateJob(q *request) (map[string]any, error) {
	kind, _ := q.input["Type"].(string)
	details, _ := q.input["Details"].(map[string]any)
	member, list := "ImportAssetsFromS3", "AssetSources"
	if kind == "EXPORT_ASSETS_TO_S3" {
		member, list = "ExportAssetsToS3", "AssetDestinations"
	}
	body, _ := details[member].(map[string]any)
	dataSet, _ := body["DataSetId"].(string)
	revision, _ := body["RevisionId"].(string)
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	// Authorize the job being created before any state is read or disclosed.
	if err := q.authorize(q.dxARN("jobs/" + id)); err != nil {
		return nil, err
	}
	if q.e.cfg.DataExchangeS3 == nil {
		return nil, Failure("ValidationException", "Local S3 asset transfer is not available in this simulator process.")
	}
	stored, err := json.Marshal(map[string]any{member: body})
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	var job dxJob
	err = q.commit(func(tx *sql.Tx) error {
		ds, rev, err := q.dxRevision(tx, dataSet, revision)
		if err != nil {
			return err
		}
		if ds.Document["AssetType"] != "S3_SNAPSHOT" {
			return invalid("Only S3_SNAPSHOT data sets accept S3 asset jobs.")
		}
		if finalized, _ := rev.Document["Finalized"].(bool); finalized && kind == "IMPORT_ASSETS_FROM_S3" {
			return dxConflict("REVISION", revision, "The revision is finalized and its assets are read-only.")
		}
		if kind == "EXPORT_ASSETS_TO_S3" {
			targets := map[string]bool{}
			for _, item := range body[list].([]any) {
				m := item.(map[string]any)
				a, err := dxLoadAsset(q.ctx, tx, rev.ARN, m["AssetId"].(string))
				if err != nil {
					return err
				}
				key, _ := m["Key"].(string)
				if key == "" {
					key = a.name
				}
				target := m["Bucket"].(string) + "\x00" + key
				if targets[target] {
					return invalid("Two destinations of one export job name the same bucket and key.")
				}
				targets[target] = true
			}
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dx_jobs WHERE created_ms<=?", q.dxCutoff()); err != nil {
			return err
		}
		var live int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_dx_jobs WHERE revision=?", rev.ARN).Scan(&live); err != nil {
			return err
		}
		if live >= dxMaxRevisionJobs {
			return dxConflict("REVISION", revision, fmt.Sprintf("The simulator keeps at most %d jobs per revision for 90 days.", dxMaxRevisionJobs))
		}
		if err := q.dxRoom(tx, len(stored)+dxJobErrorReserve); err != nil {
			return err
		}
		job = dxJob{id: id, dataSet: dataSet, revision: revision, revisionARN: rev.ARN, kind: kind, state: "WAITING", details: string(stored), errors: "[]", created: now, updated: now}
		return exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_dx_jobs(id,region,revision,dataset,revid,type,state,details,errors,created_ms,updated_ms) VALUES(?,?,?,?,?,?,'WAITING',?,'[]',?,?)`,
			id, q.region, rev.ARN, dataSet, revision, kind, job.details, now, now))
	})
	if err != nil {
		return nil, err
	}
	return q.dxJobOutput(job)
}

func dxCancelJob(q *request) (map[string]any, error) {
	id, _ := q.input["JobId"].(string)
	if err := q.authorize(q.dxARN("jobs/" + id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		j, err := q.dxLoadJob(tx, id)
		if err != nil {
			return err
		}
		if j.state != "WAITING" {
			return dxConflict("JOB", id, "Only a job in the WAITING state can be cancelled.")
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_dx_jobs SET state='CANCELLED',updated_ms=? WHERE id=? AND state='WAITING'", q.now().UnixMilli(), id))
	})
	return map[string]any{}, err
}

func dxJobError(code, message string, extra map[string]any) map[string]any {
	e := map[string]any{"Code": code, "Message": message}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func dxS3ARN(bucket, key string) string { return "arn:aws:s3:::" + bucket + "/" + key }

func dxStartJob(q *request) (map[string]any, error) {
	id, _ := q.input["JobId"].(string)
	if err := q.authorize(q.dxARN("jobs/" + id)); err != nil {
		return nil, err
	}
	if q.e.cfg.DataExchangeS3 == nil || q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("Data Exchange local S3 transfer is not configured")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("Data Exchange caller evaluator unavailable")
	}
	err = q.commit(func(tx *sql.Tx) error {
		job, err := q.dxLoadJob(tx, id)
		if err != nil {
			return err
		}
		if job.state != "WAITING" {
			return dxConflict("JOB", id, "Only a job in the WAITING state can be started.")
		}
		var details map[string]any
		if err := json.Unmarshal([]byte(job.details), &details); err != nil {
			return errors.New("stored Data Exchange job details are corrupt")
		}
		var failures []any
		if job.kind == "IMPORT_ASSETS_FROM_S3" {
			failures, err = q.dxImport(tx, decide, job, details["ImportAssetsFromS3"])
		} else {
			failures, err = q.dxExport(tx, decide, job, details["ExportAssetsToS3"])
		}
		if err != nil {
			return err
		}
		state, encoded := "COMPLETED", []byte("[]")
		if len(failures) > 0 {
			state = "ERROR"
			if encoded, err = json.Marshal(failures); err != nil {
				return err
			}
			if len(encoded) > dxJobErrorReserve {
				// The optional Details echo of an oversize source is dropped so
				// every stored error fits the reserve that was charged.
				for _, f := range failures {
					delete(f.(map[string]any), "Details")
				}
				if encoded, err = json.Marshal(failures); err != nil || len(encoded) > dxJobErrorReserve {
					return errors.New("a Data Exchange job error exceeds its reserve")
				}
			}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_dx_jobs SET state=?,errors=?,updated_ms=? WHERE id=? AND state='WAITING'", state, string(encoded), q.now().UnixMilli(), id))
	})
	return map[string]any{}, err
}

func dxEntries(body any, list string) []map[string]any {
	m, _ := body.(map[string]any)
	items, _ := m[list].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		entry, _ := item.(map[string]any)
		out = append(out, entry)
	}
	return out
}

// dxImport copies the named local S3 objects into new assets. Every check and
// read finishes before the first insert, so a failed job stores no asset.
func (q *request) dxImport(tx *sql.Tx, decide func(string, string) string, job dxJob, body any) ([]any, error) {
	rev, err := scanRow(tx.QueryRowContext(q.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE arn=?", job.revisionARN))
	if err != nil {
		return nil, err
	}
	if finalized, _ := rev.Document["Finalized"].(bool); finalized {
		return []any{dxJobError("VALIDATION_EXCEPTION", "The revision was finalized before the job started.", map[string]any{"ResourceType": "REVISION", "ResourceId": job.revision})}, nil
	}
	if err := q.checkDecision(decide("dataexchange:CreateAsset", job.revisionARN)); err != nil {
		return nil, err
	}
	sources := dxEntries(body, "AssetSources")
	var existing int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_dx_assets WHERE revision=?", job.revisionARN).Scan(&existing); err != nil {
		return nil, err
	}
	if existing+len(sources) > dxMaxRevisionAssets {
		return []any{dxJobError("SERVICE_QUOTA_EXCEEDED_EXCEPTION", fmt.Sprintf("The simulator keeps at most %d assets per revision.", dxMaxRevisionAssets), map[string]any{"ResourceType": "REVISION", "ResourceId": job.revision, "LimitName": "Assets per revision", "LimitValue": dxMaxRevisionAssets})}, nil
	}
	objects := make([][]byte, len(sources))
	total := 0
	for i, source := range sources {
		bucket, key := source["Bucket"].(string), source["Key"].(string)
		where := map[string]any{"ImportAssetsFromS3JobErrorDetails": []any{map[string]any{"Bucket": bucket, "Key": key}}}
		if d := decide("s3:GetObject", dxS3ARN(bucket, key)); d != "allowed" {
			return []any{dxJobError("ACCESS_DENIED_EXCEPTION", "IAM evaluation of s3:GetObject: "+d, map[string]any{"Details": where})}, nil
		}
		data, err := q.e.cfg.DataExchangeS3.Read(q.ctx, tx, q.region, bucket, key)
		if errors.Is(err, ErrDataExchangeObjectMissing) {
			return []any{dxJobError("RESOURCE_NOT_FOUND_EXCEPTION", "The S3 object does not exist in this Region.", map[string]any{"Details": where})}, nil
		}
		if err != nil {
			return nil, err
		}
		if len(data) > dxMaxAssetBytes {
			return []any{dxJobError("SERVICE_QUOTA_EXCEEDED_EXCEPTION", fmt.Sprintf("The simulator accepts assets of at most %d bytes.", dxMaxAssetBytes), map[string]any{"Details": where, "LimitName": "Asset size in GB", "LimitValue": float64(dxMaxAssetBytes) / (1 << 30)})}, nil
		}
		total += len(data)
		objects[i] = data
	}
	if err := q.dxRoom(tx, total); err != nil {
		var f *fault
		if errors.As(err, &f) {
			return []any{dxJobError("SERVICE_QUOTA_EXCEEDED_EXCEPTION", f.message, nil)}, nil
		}
		return nil, err
	}
	now := q.now().UnixMilli()
	for i, source := range sources {
		assetID, err := newID("hex:32", "")
		if err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_dx_assets(id,revision,name,size,created_ms,updated_ms,data) VALUES(?,?,?,?,?,?,?)",
			assetID, job.revisionARN, source["Key"], len(objects[i]), now, now, objects[i])); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// dxExport copies assets to local S3 objects. All authorization and lookups
// finish first; the writes run under a savepoint so a refused write leaves
// every earlier destination of the job unchanged.
func (q *request) dxExport(tx *sql.Tx, decide func(string, string) string, job dxJob, body any) ([]any, error) {
	type target struct {
		bucket, key string
		data        []byte
	}
	var targets []target
	seen := map[string]bool{}
	for _, dest := range dxEntries(body, "AssetDestinations") {
		assetID := dest["AssetId"].(string)
		assetARN := q.dxARN(dxRevisionPath(job.dataSet, job.revision) + "/assets/" + assetID)
		if err := q.checkDecision(decide("dataexchange:GetAsset", assetARN)); err != nil {
			return nil, err
		}
		var name string
		var data []byte
		err := tx.QueryRowContext(q.ctx, "SELECT name,data FROM aws_dx_assets WHERE revision=? AND id=?", job.revisionARN, assetID).Scan(&name, &data)
		if errors.Is(err, sql.ErrNoRows) {
			return []any{dxJobError("RESOURCE_NOT_FOUND_EXCEPTION", "The asset no longer exists in the revision.", map[string]any{"ResourceType": "ASSET", "ResourceId": assetID})}, nil
		}
		if err != nil {
			return nil, err
		}
		bucket, key := dest["Bucket"].(string), name
		if explicit, ok := dest["Key"].(string); ok {
			key = explicit
		}
		if d := decide("s3:PutObject", dxS3ARN(bucket, key)); d != "allowed" {
			return []any{dxJobError("ACCESS_DENIED_EXCEPTION", "IAM evaluation of s3:PutObject: "+d, map[string]any{"ResourceType": "ASSET", "ResourceId": assetID})}, nil
		}
		if seen[bucket+"\x00"+key] {
			return []any{dxJobError("VALIDATION_EXCEPTION", "Two destinations of the job name the same bucket and key.", map[string]any{"ResourceType": "ASSET", "ResourceId": assetID})}, nil
		}
		seen[bucket+"\x00"+key] = true
		targets = append(targets, target{bucket, key, data})
	}
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT dx_export"); err != nil {
		return nil, err
	}
	for _, t := range targets {
		err := q.e.cfg.DataExchangeS3.Write(q.ctx, tx, q.region, t.bucket, t.key, t.data)
		if err == nil {
			continue
		}
		code, message := "", ""
		switch {
		case errors.Is(err, ErrDataExchangeObjectMissing):
			code, message = "RESOURCE_NOT_FOUND_EXCEPTION", "The destination bucket does not exist in this Region."
		case errors.Is(err, ErrDataExchangeStorageFull):
			code, message = "SERVICE_QUOTA_EXCEEDED_EXCEPTION", "The local S3 store refused the object write."
		default:
			return nil, err
		}
		if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO dx_export"); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(q.ctx, "RELEASE dx_export"); err != nil {
			return nil, err
		}
		return []any{dxJobError(code, message, nil)}, nil
	}
	_, err := tx.ExecContext(q.ctx, "RELEASE dx_export")
	return nil, err
}
