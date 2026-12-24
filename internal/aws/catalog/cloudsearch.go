package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// Amazon CloudSearch keeps text index fields, their deployed copies and the
// documents of a domain in their own tables, keyed by the creation sequence of
// the domain row. A trigger removes all of them when the domain row goes, so a
// domain created again under the same name starts empty and an endpoint that
// names the earlier creation cannot reach it.
const cloudSearchSchema = `CREATE TABLE IF NOT EXISTS aws_cloudsearch_fields(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, name TEXT NOT NULL,
	pending TEXT, deployed TEXT, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	version INTEGER NOT NULL, PRIMARY KEY(region, domain_seq, name));
CREATE TABLE IF NOT EXISTS aws_cloudsearch_indexed(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, indexed_ms INTEGER NOT NULL,
	PRIMARY KEY(region, domain_seq));
CREATE TABLE IF NOT EXISTS aws_cloudsearch_documents(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, id TEXT NOT NULL, fields TEXT NOT NULL,
	PRIMARY KEY(region, domain_seq, id));
CREATE TRIGGER IF NOT EXISTS aws_cloudsearch_domain_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='cloudsearch' AND old.kind='domain'
BEGIN
	DELETE FROM aws_cloudsearch_fields WHERE region=old.region AND domain_seq=old.seq;
	DELETE FROM aws_cloudsearch_indexed WHERE region=old.region AND domain_seq=old.seq;
	DELETE FROM aws_cloudsearch_documents WHERE region=old.region AND domain_seq=old.seq;
END;`

// The first four limits are the simulator's own choices, stated in the service
// bounds; AWS documents larger batches and domains.
const (
	cloudSearchMaxFields     = 8
	cloudSearchMaxBatchOps   = 64
	cloudSearchMaxBatchBytes = 256 << 10
	cloudSearchMaxFieldBytes = 4 << 10
	cloudSearchMaxDocuments  = 1024
	cloudSearchMaxPage       = 100
	cloudSearchDefaultPage   = 10
	cloudSearchPathPrefix    = "/_cloudsearch/"
	cloudSearchAPIVersion    = "2013-01-01"
)

var (
	cloudSearchFieldName = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)
	cloudSearchDocID     = regexp.MustCompile(`^[A-Za-z0-9_/#:=;?@&-]{1,128}$`)
	cloudSearchQueryWord = regexp.MustCompile(`^[A-Za-z0-9]{1,128}$`)
)

func (q *request) cloudSearchARN(name string) string {
	return "arn:aws:cloudsearch:" + q.region + ":" + q.e.cfg.Account + ":domain/" + name
}

func cloudSearchDomainARN(region, account, name string) string {
	return "arn:aws:cloudsearch:" + region + ":" + account + ":domain/" + name
}

func cloudSearchMissing() error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The search domain does not exist."}
}

// cloudSearchSeq returns the creation sequence of the named domain.
func cloudSearchSeq(db querier, region, name string) (int64, error) {
	var seq int64
	err := db.QueryRow(`SELECT seq FROM aws_catalog_resources WHERE service='cloudsearch' AND region=? AND kind='domain' AND parent='' AND name=?`, region, name).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, cloudSearchMissing()
	}
	return seq, err
}

// cloudSearchField is one index field as stored: the normalized official
// IndexField for the pending and the deployed configuration.
type cloudSearchField struct {
	name                      string
	pending, deployed         sql.NullString
	createdMS, updatedMS      int64
	version                   int64
	pendingJSON, deployedJSON map[string]any
}

func (f cloudSearchField) requiresIndexing() bool {
	return f.pending != f.deployed
}

func cloudSearchLoadFields(db querier, region string, seq int64) ([]cloudSearchField, error) {
	rows, err := db.Query(`SELECT name,pending,deployed,created_ms,updated_ms,version FROM aws_cloudsearch_fields WHERE region=? AND domain_seq=? ORDER BY name`, region, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cloudSearchField
	for rows.Next() {
		var f cloudSearchField
		if err := rows.Scan(&f.name, &f.pending, &f.deployed, &f.createdMS, &f.updatedMS, &f.version); err != nil {
			return nil, err
		}
		for _, side := range []struct {
			text sql.NullString
			dst  *map[string]any
		}{{f.pending, &f.pendingJSON}, {f.deployed, &f.deployedJSON}} {
			if !side.text.Valid {
				continue
			}
			if err := json.Unmarshal([]byte(side.text.String), side.dst); err != nil || *side.dst == nil {
				return nil, errors.New("invalid stored CloudSearch index field")
			}
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// cloudSearchReturnable reports whether a stored IndexField returns its value.
func cloudSearchReturnable(field map[string]any) bool {
	options, _ := field["TextOptions"].(map[string]any)
	returnable, present := options["ReturnEnabled"].(bool)
	return !present || returnable
}

func cloudSearchTimestamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func (f cloudSearchField) status(deployed bool) map[string]any {
	options, state, pendingDeletion := f.pendingJSON, "Active", false
	switch {
	case deployed:
		options = f.deployedJSON
	case f.pending != f.deployed:
		state = "RequiresIndexDocuments"
		if !f.pending.Valid {
			options, pendingDeletion = f.deployedJSON, true
		}
	}
	return map[string]any{
		"Options": options,
		"Status": map[string]any{
			"CreationDate":    cloudSearchTimestamp(f.createdMS),
			"UpdateDate":      cloudSearchTimestamp(f.updatedMS),
			"UpdateVersion":   f.version,
			"State":           state,
			"PendingDeletion": pendingDeletion,
		},
	}
}

// cloudSearchTextField validates one IndexField against the bounded text
// field the simulator serves and returns its normalized stored form.
func cloudSearchTextField(input map[string]any) (map[string]any, error) {
	name, _ := input["IndexFieldName"].(string)
	if !cloudSearchFieldName.MatchString(name) || name == "score" {
		return nil, invalid("IndexFieldName must be 3 to 64 characters, begin with a lowercase letter, use only a-z, 0-9 and _, and not be the reserved name score. Dynamic field names are not supported.")
	}
	if kind, _ := input["IndexFieldType"].(string); kind != "text" {
		return nil, invalid("Only text index fields are supported; %s fields are not.", kind)
	}
	for member := range input {
		if member != "IndexFieldName" && member != "IndexFieldType" && member != "TextOptions" {
			return nil, invalid("Member %s of IndexField is not supported by the simulator; only TextOptions apply to a text field.", member)
		}
	}
	returnEnabled := true
	if options, ok := input["TextOptions"].(map[string]any); ok {
		for member, value := range options {
			if member != "ReturnEnabled" {
				return nil, invalid("TextOptions member %s is not supported by the simulator; only ReturnEnabled is.", member)
			}
			returnEnabled, _ = value.(bool)
		}
	}
	return map[string]any{
		"IndexFieldName": name,
		"IndexFieldType": "text",
		"TextOptions":    map[string]any{"ReturnEnabled": returnEnabled},
	}, nil
}

func cloudSearchIndexFields(q *request) (map[string]any, error) {
	name, _ := q.input["DomainName"].(string)
	if err := q.authorize(q.cloudSearchARN(name)); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "DefineIndexField":
		return q.cloudSearchDefine(name)
	case "DeleteIndexField":
		return q.cloudSearchDelete(name)
	case "DescribeIndexFields":
		return q.cloudSearchDescribe(name)
	default:
		return q.cloudSearchIndex(name)
	}
}

func (q *request) cloudSearchDefine(domain string) (map[string]any, error) {
	spec, _ := q.input["IndexField"].(map[string]any)
	stored, err := cloudSearchTextField(spec)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	name := stored["IndexFieldName"].(string)
	var result cloudSearchField
	err = q.commit(func(tx *sql.Tx) error {
		seq, err := cloudSearchSeq(tx, q.region, domain)
		if err != nil {
			return err
		}
		fields, err := cloudSearchLoadFields(tx, q.region, seq)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		var current *cloudSearchField
		for i := range fields {
			if fields[i].name == name {
				current = &fields[i]
			}
		}
		if current == nil {
			if len(fields) >= cloudSearchMaxFields {
				return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A domain holds at most %d index fields in the simulator.", cloudSearchMaxFields)}
			}
			result = cloudSearchField{name: name, createdMS: now, updatedMS: now, version: 1}
			_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_cloudsearch_fields(region,domain_seq,name,pending,deployed,created_ms,updated_ms,version) VALUES(?,?,?,?,NULL,?,?,1)`, q.region, seq, name, string(encoded), now, now)
		} else {
			result = *current
			result.updatedMS, result.version = now, current.version+1
			_, err = tx.ExecContext(q.ctx, `UPDATE aws_cloudsearch_fields SET pending=?, updated_ms=?, version=? WHERE region=? AND domain_seq=? AND name=?`, string(encoded), now, result.version, q.region, seq, name)
		}
		result.pending = sql.NullString{String: string(encoded), Valid: true}
		result.pendingJSON = stored
		if current != nil {
			result.deployed, result.deployedJSON = current.deployed, current.deployedJSON
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"IndexField": result.status(false)}, nil
}

func (q *request) cloudSearchDelete(domain string) (map[string]any, error) {
	name, _ := q.input["IndexFieldName"].(string)
	if !cloudSearchFieldName.MatchString(name) {
		return nil, invalid("IndexFieldName must name a regular text index field; dynamic field names are not supported.")
	}
	var result cloudSearchField
	err := q.commit(func(tx *sql.Tx) error {
		seq, err := cloudSearchSeq(tx, q.region, domain)
		if err != nil {
			return err
		}
		fields, err := cloudSearchLoadFields(tx, q.region, seq)
		if err != nil {
			return err
		}
		var found *cloudSearchField
		for i := range fields {
			if fields[i].name == name {
				found = &fields[i]
			}
		}
		if found == nil {
			return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The index field does not exist."}
		}
		result = *found
		if !found.pending.Valid {
			return nil // Already pending deletion.
		}
		if !found.deployed.Valid {
			// A field that was never deployed is removed at once. Nothing is
			// left to deploy, so its last definition is reported Active and
			// not pending deletion, as DescribeDomains reports no indexing
			// needed for it.
			result.pending = sql.NullString{}
			_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_cloudsearch_fields WHERE region=? AND domain_seq=? AND name=?`, q.region, seq, name)
			return err
		}
		result.pending, result.pendingJSON = sql.NullString{}, nil
		result.updatedMS, result.version = q.now().UnixMilli(), found.version+1
		_, err = tx.ExecContext(q.ctx, `UPDATE aws_cloudsearch_fields SET pending=NULL, updated_ms=?, version=? WHERE region=? AND domain_seq=? AND name=?`, result.updatedMS, result.version, q.region, seq, name)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"IndexField": result.status(false)}, nil
}

func (q *request) cloudSearchDescribe(domain string) (map[string]any, error) {
	deployed, _ := q.input["Deployed"].(bool)
	want := map[string]bool{}
	names, filtered := q.input["FieldNames"].([]any)
	for _, item := range names {
		name, _ := item.(string)
		want[name] = true
	}
	seq, err := cloudSearchSeq(q.e.store.db, q.region, domain)
	if err != nil {
		return nil, err
	}
	fields, err := cloudSearchLoadFields(q.e.store.db, q.region, seq)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, f := range fields {
		if filtered && !want[f.name] || deployed && !f.deployed.Valid {
			continue
		}
		out = append(out, f.status(deployed))
	}
	return map[string]any{"IndexFields": out}, nil
}

func (q *request) cloudSearchIndex(domain string) (map[string]any, error) {
	names := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		seq, err := cloudSearchSeq(tx, q.region, domain)
		if err != nil {
			return err
		}
		fields, err := cloudSearchLoadFields(tx, q.region, seq)
		if err != nil {
			return err
		}
		for _, f := range fields {
			if !f.requiresIndexing() {
				continue
			}
			names = append(names, f.name)
			if f.pending.Valid {
				_, err = tx.ExecContext(q.ctx, `UPDATE aws_cloudsearch_fields SET deployed=pending WHERE region=? AND domain_seq=? AND name=?`, q.region, seq, f.name)
			} else {
				_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_cloudsearch_fields WHERE region=? AND domain_seq=? AND name=?`, q.region, seq, f.name)
			}
			if err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_cloudsearch_indexed(region,domain_seq,indexed_ms) VALUES(?,?,?)
			ON CONFLICT(region,domain_seq) DO UPDATE SET indexed_ms=excluded.indexed_ms`, q.region, seq, q.now().UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FieldNames": names}, nil
}

// cloudSearchDomains wraps the generic domain operations: the generic code
// owns the domain row, this adds what depends on the index configuration.
func cloudSearchDomains(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	statuses := []any{}
	switch value := out["DomainStatus"].(type) {
	case map[string]any:
		statuses = append(statuses, value)
	}
	if list, ok := out["DomainStatusList"].([]any); ok {
		statuses = append(statuses, list...)
	}
	for _, item := range statuses {
		status, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := status["DomainName"].(string)
		if err := q.cloudSearchDecorate(status, name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q *request) cloudSearchDecorate(status map[string]any, name string) error {
	db := q.e.store.db
	seq, err := cloudSearchSeq(db, q.region, name)
	if err != nil {
		// A deleted domain has no index state left to report.
		var f *fault
		if errors.As(err, &f) {
			status["RequiresIndexDocuments"] = false
			return nil
		}
		return err
	}
	fields, err := cloudSearchLoadFields(db, q.region, seq)
	if err != nil {
		return err
	}
	requires := false
	for _, f := range fields {
		requires = requires || f.requiresIndexing()
	}
	status["RequiresIndexDocuments"] = requires
	var indexed int64
	err = db.QueryRow(`SELECT indexed_ms FROM aws_cloudsearch_indexed WHERE region=? AND domain_seq=?`, q.region, seq).Scan(&indexed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	endpoint, err := cloudSearchEndpoint(q.ctx, q.tls)
	if err != nil {
		return err
	}
	base := endpoint + cloudSearchPathPrefix + q.region + "/" + name + "/" + strconv.FormatInt(seq, 10) + "/"
	status["DocService"] = map[string]any{"Endpoint": base + "doc"}
	status["SearchService"] = map[string]any{"Endpoint": base + "search"}
	return nil
}

func cloudSearchEndpoint(ctx context.Context, secure bool) (string, error) {
	origin, ok := loopbackOrigin(ctx, secure)
	if !ok {
		return "", Failure("ValidationException", "A numeric loopback listener is required for local CloudSearch endpoints.")
	}
	return origin, nil
}

// loopbackOrigin is the address of the accepted numeric loopback socket. The
// accepted connection determines the scheme, never a forwarded header.
func loopbackOrigin(ctx context.Context, secure bool) (string, bool) {
	addr, ok := ctx.Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() || addr.Port <= 0 || addr.Zone != "" {
		return "", false
	}
	scheme := "http"
	if secure {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(addr.IP.String(), strconv.Itoa(addr.Port)), true
}
