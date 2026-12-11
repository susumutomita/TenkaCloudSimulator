package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// macieTables is the part of the core object store Amazon Macie reads, for a
// database that was not opened by core.New.
const macieTables = `CREATE TABLE IF NOT EXISTS buckets(name TEXT PRIMARY KEY, region TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS objects(bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT, key TEXT NOT NULL, content_type TEXT NOT NULL, etag TEXT NOT NULL, modified TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(bucket,key))`

// macieStore reads the core bucket and object tables the way the AWS
// provider's bridge does.
func macieStore() MacieObjects {
	return MacieObjects{
		Buckets: func(ctx context.Context, tx *sql.Tx, region string) ([]MacieBucket, error) {
			rows, err := tx.QueryContext(ctx, "SELECT name,created FROM buckets WHERE region=? ORDER BY name", region)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var buckets []MacieBucket
			for rows.Next() {
				var name, created string
				if err := rows.Scan(&name, &created); err != nil {
					return nil, err
				}
				at, _ := time.Parse(time.RFC3339Nano, created)
				buckets = append(buckets, MacieBucket{name, at})
			}
			return buckets, rows.Err()
		},
		Objects: func(ctx context.Context, tx *sql.Tx, region, bucket string) ([]MacieObject, error) {
			var home string
			if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=? AND region=?", bucket, region).Scan(&home); err != nil {
				return nil, err
			}
			rows, err := tx.QueryContext(ctx, "SELECT key,etag,length(data),modified FROM objects WHERE bucket=? ORDER BY key", bucket)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var objects []MacieObject
			for rows.Next() {
				var o MacieObject
				var modified string
				if err := rows.Scan(&o.Key, &o.ETag, &o.Size, &modified); err != nil {
					return nil, err
				}
				o.Modified, _ = time.Parse(time.RFC3339Nano, modified)
				objects = append(objects, o)
			}
			return objects, rows.Err()
		},
		Read: core.ReadObjectSnapshot,
	}
}

type macieLab struct {
	*harness
	n int
}

const (
	macieBucketTime = "2026-10-01T08:09:10.123Z"
	macieObjectTime = "2026-10-02T03:04:05.678Z"
)

func newMacieLab(t *testing.T) *macieLab {
	t.Helper()
	l := &macieLab{harness: newHarness(t, macie)}
	l.now = time.Date(2026, 11, 6, 12, 0, 0, 456_000_000, time.UTC)
	l.engine.cfg.Macie = macieStore()
	return l
}

// macieLabOn serves Amazon Macie from an open database, as after a restart.
func macieLabOn(t *testing.T, db *sql.DB, now time.Time) *macieLab {
	t.Helper()
	inject(t, db, macieTables)
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, Macie: macieStore()}, []*Service{macie})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return &macieLab{harness: h}
}

func (l *macieLab) in(region, method, path string, input any) reply {
	l.t.Helper()
	req := l.request(method, path, input)
	sign(req, "macie2", region)
	return l.do(req)
}

func (l *macieLab) request(method, path string, input any) *http.Request {
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "macie2", "us-east-1")
	return req
}

func (l *macieLab) call(method, path string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", method, path, input)
}

func (l *macieLab) ok(method, path string, input any) map[string]any {
	l.t.Helper()
	r := l.call(method, path, input)
	if r.status != 200 {
		l.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

func (l *macieLab) bucket(region, name string) {
	l.t.Helper()
	inject(l.t, l.db, fmt.Sprintf("INSERT INTO buckets VALUES('%s','%s','%s')", name, region, macieBucketTime))
}

func (l *macieLab) object(bucket, key, data string) {
	l.t.Helper()
	if _, err := l.db.Exec("INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,?,?,?,?) ON CONFLICT(bucket,key) DO UPDATE SET data=excluded.data",
		bucket, key, "text/plain", `"etag-`+key+`"`, macieObjectTime, []byte(data)); err != nil {
		l.t.Fatal(err)
	}
}

// identifier creates a custom data identifier and returns its ID.
func (l *macieLab) identifier(name, regex string, extra map[string]any) string {
	l.t.Helper()
	l.n++
	input := map[string]any{"name": name, "regex": regex, "clientToken": fmt.Sprint("cdi-", l.n)}
	for k, v := range extra {
		input[k] = v
	}
	return str(l.ok("POST", "/custom-data-identifiers", input)["customDataIdentifierId"])
}

func macieJobInput(token string, identifiers []string, buckets ...string) map[string]any {
	ids := []any{}
	for _, id := range identifiers {
		ids = append(ids, id)
	}
	names := []any{}
	for _, bucket := range buckets {
		names = append(names, bucket)
	}
	return map[string]any{
		"clientToken": token, "jobType": "ONE_TIME", "name": "job " + token, "managedDataIdentifierSelector": "NONE",
		"customDataIdentifierIds": ids,
		"s3JobDefinition":         map[string]any{"bucketDefinitions": []any{map[string]any{"accountId": "000000000000", "buckets": names}}},
	}
}

// job runs a one-time job over the buckets and returns its ID.
func (l *macieLab) job(identifiers []string, buckets ...string) string {
	l.t.Helper()
	l.n++
	return str(l.ok("POST", "/jobs", macieJobInput(fmt.Sprint("job-", l.n), identifiers, buckets...))["jobId"])
}

func (l *macieLab) findingIDs(input map[string]any) []string {
	l.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	var ids []string
	for _, id := range l.ok("POST", "/findings", input)["findingIds"].([]any) {
		ids = append(ids, str(id))
	}
	return ids
}

func (l *macieLab) findings(ids ...string) []map[string]any {
	l.t.Helper()
	list := []any{}
	for _, id := range ids {
		list = append(list, id)
	}
	var out []map[string]any
	for _, f := range l.ok("POST", "/findings/describe", map[string]any{"findingIds": list})["findings"].([]any) {
		out = append(out, f.(map[string]any))
	}
	return out
}

// macieState counts everything a classification job writes.
func (l *macieLab) macieState() string {
	l.t.Helper()
	return fmt.Sprint(
		l.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='classificationJob'"), " jobs ",
		l.rows("SELECT count(*) FROM aws_macie_findings"), " findings ",
		l.rows("SELECT count(*) FROM aws_catalog_idempotency WHERE operation='CreateClassificationJob'"), " tokens")
}

func at(value any, path string) any {
	for _, part := range strings.Split(path, ".") {
		switch v := value.(type) {
		case map[string]any:
			value = v[part]
		case []any:
			var i int
			fmt.Sscan(part, &i)
			if i >= len(v) {
				return nil
			}
			value = v[i]
		default:
			return nil
		}
	}
	return value
}
