package catalog

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const waSchema = `
CREATE TABLE IF NOT EXISTS aws_wa_lenses(arn TEXT PRIMARY KEY, region TEXT NOT NULL, spec TEXT NOT NULL, version TEXT NOT NULL, tags TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_wa_reviews(workload TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, lens TEXT NOT NULL REFERENCES aws_wa_lenses(arn) ON DELETE RESTRICT, answers TEXT NOT NULL, updated TEXT NOT NULL, PRIMARY KEY(workload,lens));
CREATE INDEX IF NOT EXISTS aws_wa_by_lens ON aws_wa_reviews(lens);
CREATE TABLE IF NOT EXISTS aws_wa_detached_reviews(workload TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, lens TEXT NOT NULL REFERENCES aws_wa_lenses(arn) ON DELETE CASCADE, answers TEXT NOT NULL, updated TEXT NOT NULL, PRIMARY KEY(workload,lens));
CREATE INDEX IF NOT EXISTS aws_wa_detached_by_lens ON aws_wa_detached_reviews(lens);
CREATE TABLE IF NOT EXISTS aws_wa_milestones(workload TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, number INTEGER NOT NULL, name TEXT NOT NULL, recorded TEXT NOT NULL, snapshot TEXT NOT NULL, PRIMARY KEY(workload,number), UNIQUE(workload,name));
CREATE TABLE IF NOT EXISTS aws_wa_tokens(region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(region,operation,token));
CREATE TRIGGER IF NOT EXISTS aws_wa_delete_workload AFTER DELETE ON aws_catalog_resources WHEN OLD.service='wellarchitected' AND OLD.kind='workload' BEGIN
 DELETE FROM aws_wa_reviews WHERE workload=OLD.arn;
 DELETE FROM aws_wa_milestones WHERE workload=OLD.arn;
END;
`

func (e *Engine) initWellArchitected() error {
	if _, err := rand.Read(e.waPageKey[:]); err != nil {
		return err
	}
	_, err := e.store.db.Exec(waSchema)
	return err
}
func (q *request) waOwnLens(arn string) bool {
	prefix := "arn:aws:wellarchitected:" + q.region + ":" + q.e.cfg.Account + ":lens/"
	id, ok := strings.CutPrefix(arn, prefix)
	return ok && waHex.MatchString(id)
}
func (q *request) waPage(rows []any, member string, out map[string]any) error {
	limit := int64(50)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = n
	}
	if limit < 1 || limit > 100 {
		return invalid("Unsupported page size.")
	}
	sum := fingerprint(map[string]any{"rows": rows, "input": fingerprint(q.input, "NextToken", "MaxResults"), "op": q.op.Name, "region": q.region, "principal": q.principal})
	sign := func(n int64) string {
		v := strconv.FormatInt(n, 10)
		mac := hmac.New(sha256.New, q.e.waPageKey[:])
		fmt.Fprintf(mac, "wellarchitected:%s:%s", sum, v)
		return v + "." + hex.EncodeToString(mac.Sum(nil)[:16])
	}
	start := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		prefix, _, _ := strings.Cut(token, ".")
		var err error
		start, err = strconv.ParseInt(prefix, 10, 32)
		if err != nil || start <= 0 || start >= int64(len(rows)) || !hmac.Equal([]byte(token), []byte(sign(start))) {
			return invalid("The page token does not match this read.")
		}
	}
	end := min(start+limit, int64(len(rows)))
	out[member] = rows[start:end]
	if end < int64(len(rows)) {
		out["NextToken"] = sign(end)
	}
	return nil
}
func (q *request) waOperation() (map[string]any, error) {
	target := "*"
	if id, ok := q.input["WorkloadId"].(string); ok {
		target = q.formatARN(q.resource(), id, "", nil)
	} else if q.op.Name != "ImportLens" && q.op.Name != "ListLenses" {
		target = gitString(q.input["LensAlias"])
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	token, _ := q.input["ClientRequestToken"].(string)
	fingerprint := fingerprint(q.input, "ClientRequestToken")
	var output map[string]any
	if token != "" {
		var saved, raw string
		err = tx.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_wa_tokens WHERE region=? AND operation=? AND token=? AND created>?", q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&saved, &raw)
		if err == nil {
			if saved != fingerprint {
				return nil, waConflict("The client request token already identifies different parameters.")
			}
			if err = json.Unmarshal([]byte(raw), &output); err != nil {
				return nil, err
			}
			return output, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if _, ok := q.input["WorkloadId"]; ok {
		output, err = q.waWork(tx, target)
	} else {
		output, err = q.waLensOp(tx)
	}
	if err != nil {
		return nil, err
	}
	if q.official.Output != "" {
		// Pass typed maps and timestamps through the same official shape projection as generic catalog rows.
		raw, err := json.Marshal(output)
		if err != nil {
			return nil, err
		}
		var normalized map[string]any
		if err = json.Unmarshal(raw, &normalized); err != nil {
			return nil, err
		}
		enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
		value, ok := enc.project(q.official.Output, normalized, 0)
		if !ok {
			return nil, errors.New("invalid well-architected output")
		}
		output = value.(map[string]any)
	}
	if token != "" {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_wa_tokens WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
			return nil, err
		}
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wa_tokens").Scan(&n); err != nil {
			return nil, err
		}
		if n >= maxIdempotencyRows {
			return nil, waLimit("The local client-request-token budget is exhausted.")
		}
		raw, err := json.Marshal(output)
		if err != nil {
			return nil, err
		}
		created := q.now().Unix()
		q.waWrites.expect("EXISTS(SELECT 1 FROM aws_wa_tokens WHERE region=? AND operation=? AND token=? AND fingerprint=? AND result=? AND created=?)", q.region, q.op.Name, token, fingerprint, string(raw), created)
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wa_tokens VALUES(?,?,?,?,?,?)", q.region, q.op.Name, token, fingerprint, string(raw), created)); err != nil {
			return nil, err
		}
	}
	if q.op.Kind != Read && q.op.Kind != List {
		if err := q.waBudget(tx); err != nil {
			return nil, err
		}
	}
	if err := q.commitMutation(tx); err != nil {
		return nil, err
	}
	return output, nil
}

func (q *request) waBudget(tx *sql.Tx) error {
	var used int64
	if err := tx.QueryRowContext(q.ctx, `SELECT (SELECT COALESCE(sum(length(CAST(spec AS BLOB))+length(CAST(tags AS BLOB))),0) FROM aws_wa_lenses)+(SELECT COALESCE(sum(length(CAST(answers AS BLOB))),0) FROM aws_wa_reviews)+(SELECT COALESCE(sum(length(CAST(answers AS BLOB))),0) FROM aws_wa_detached_reviews)+(SELECT COALESCE(sum(length(CAST(snapshot AS BLOB))),0) FROM aws_wa_milestones)`).Scan(&used); err != nil {
		return err
	}
	if used > 16<<20 {
		return waLimit("The local lens, review and milestone storage budget is 16 MiB per team.")
	}
	return nil
}

// SQLite reports a successful row change even when a later trigger restores it.
// Verify the intended state once, after the workload, answer, snapshot and token writes.
type waWrites struct {
	predicates []string
	args       []any
}

func (w *waWrites) expect(predicate string, args ...any) {
	w.predicates = append(w.predicates, predicate)
	w.args = append(w.args, args...)
}

func (w *waWrites) workload(r row, generation int64) error {
	doc, tags, err := encodeRow(r)
	if err != nil {
		return err
	}
	w.expect("EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND id=? AND name=? AND arn=? AND document=? AND tags=? AND seq=? AND generation=?)", r.Service, r.Region, r.Kind, r.Parent, r.ID, r.Name, r.ARN, doc, tags, r.Seq, generation)
	return nil
}

func (w *waWrites) review(workload, lens, answers, updated string) {
	w.expect("EXISTS(SELECT 1 FROM aws_wa_reviews WHERE workload=? AND lens=? AND answers=? AND updated=?)", workload, lens, answers, updated)
}

func (w *waWrites) verify(ctx context.Context, tx *sql.Tx) error {
	if len(w.predicates) == 0 {
		return nil
	}
	var ok bool
	if err := tx.QueryRowContext(ctx, "SELECT "+strings.Join(w.predicates, " AND ")+" AS persisted", w.args...).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("Well-Architected did not persist the requested change")
	}
	return nil
}

type waStoredLens struct{ ARN, Spec, Version, Tags, Created, Updated string }

func (l waStoredLens) metadata(account string) (map[string]any, error) {
	var lens waLens
	var tags map[string]string
	if err := json.Unmarshal([]byte(l.Spec), &lens); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(l.Tags), &tags); err != nil {
		return nil, err
	}
	result := map[string]any{"LensArn": l.ARN, "LensAlias": l.ARN, "Name": lens.Name, "LensName": lens.Name, "Description": lens.Description, "Owner": account, "Tags": tags, "LensType": "CUSTOM_SELF", "CreatedAt": l.Created, "UpdatedAt": l.Updated}
	if l.Version != "" {
		result["LensVersion"] = l.Version
		result["LensStatus"] = "CURRENT"
	}
	return result, nil
}
func waScanLens(s scanner) (waStoredLens, error) {
	var l waStoredLens
	err := s.Scan(&l.ARN, &l.Spec, &l.Version, &l.Tags, &l.Created, &l.Updated)
	return l, err
}

const waLensColumns = "arn,spec,version,tags,created,updated"

func (q *request) waLensOp(tx *sql.Tx) (map[string]any, error) {
	arn := gitString(q.input["LensAlias"])
	now := q.now().Format(time.RFC3339Nano)
	if q.op.Name == "ImportLens" {
		if arn != "" {
			return nil, invalid("This local profile imports new custom lenses and publishes their first version.")
		}
		raw := gitString(q.input["JSONString"])
		if _, err := waParseLens(raw); err != nil {
			return nil, err
		}
		id, err := newID("hex:32", "")
		if err != nil {
			return nil, err
		}
		arn = q.formatARN(q.resource(), id, "", nil)
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wa_lenses WHERE region=?", q.region).Scan(&count); err != nil {
			return nil, err
		}
		if count >= 100 {
			return nil, waLimit("The local region already has 100 custom lenses.")
		}
		tags := []byte("{}")
		if t, ok := q.input["Tags"]; ok {
			tags, err = json.Marshal(t)
			if err != nil {
				return nil, err
			}
		}
		q.waWrites.expect("EXISTS(SELECT 1 FROM aws_wa_lenses WHERE arn=? AND region=? AND spec=? AND version='' AND tags=? AND created=? AND updated=?)", arn, q.region, raw, string(tags), now, now)
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wa_lenses VALUES(?,?,?,'',?,?,?)", arn, q.region, raw, string(tags), now, now)); err != nil {
			return nil, err
		}
		return map[string]any{"LensArn": arn, "Status": "COMPLETE"}, nil
	}
	if q.op.Name == "ListLenses" {
		rows, err := tx.QueryContext(q.ctx, "SELECT "+waLensColumns+" FROM aws_wa_lenses WHERE region=? ORDER BY arn", q.region)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items := []any{}
		status, typ, name := gitString(q.input["LensStatus"]), gitString(q.input["LensType"]), gitString(q.input["LensName"])
		for rows.Next() {
			l, err := waScanLens(rows)
			if err != nil {
				return nil, err
			}
			m, err := l.metadata(q.e.cfg.Account)
			if err != nil {
				return nil, err
			}
			if (status == "" || status == "ALL" || status == waStatus(l.Version)) && (typ == "" || typ == "CUSTOM_SELF") && (name == "" || name == m["LensName"]) {
				items = append(items, m)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out := map[string]any{}
		return out, q.waPage(items, "LensSummaries", out)
	}
	if !q.waOwnLens(arn) {
		return nil, waMissing("The custom lens ARN is outside this account or region.")
	}
	l, err := waScanLens(tx.QueryRowContext(q.ctx, "SELECT "+waLensColumns+" FROM aws_wa_lenses WHERE arn=?", arn))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, waMissing("The custom lens does not exist.")
	}
	if err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetLens":
		if requested := gitString(q.input["LensVersion"]); requested != "" && requested != l.Version {
			return nil, waMissing("That version of this lens does not exist.")
		}
		m, err := l.metadata(q.e.cfg.Account)
		return map[string]any{"Lens": m}, err
	case "CreateLensVersion":
		version := gitString(q.input["LensVersion"])
		if !waVersion.MatchString(version) {
			return nil, invalid("Use 1–32 alphanumerics or periods for the version.")
		}
		if l.Version != "" {
			return nil, waConflict("The local lens already has its published version.")
		}
		q.waWrites.expect("EXISTS(SELECT 1 FROM aws_wa_lenses WHERE arn=? AND region=? AND spec=? AND version=? AND tags=? AND created=? AND updated=?)", arn, q.region, l.Spec, version, l.Tags, l.Created, now)
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_wa_lenses SET version=?,updated=? WHERE arn=? AND version=''", version, now, arn)); err != nil {
			return nil, err
		}
		return map[string]any{"LensArn": arn, "LensVersion": version}, nil
	case "DeleteLens":
		if status := gitString(q.input["LensStatus"]); status != "ALL" && status != waStatus(l.Version) {
			return nil, waMissing("The lens has no version in that status.")
		}
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wa_reviews WHERE lens=?", arn).Scan(&n); err != nil {
			return nil, err
		}
		if n != 0 {
			return nil, waConflict("Disassociate the custom lens from its current workloads before deletion.")
		}
		q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_lenses WHERE arn=?)", arn)
		q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_detached_reviews WHERE lens=?)", arn)
		return map[string]any{}, exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_wa_lenses WHERE arn=?", arn))
	}
	return nil, errors.New("unbound custom lens operation")
}
