package catalog

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"errors"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var importBucketName = regexp.MustCompile("^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$")

func discoveryWorkflow(q *request) (map[string]any, error) {
	if q.op.Name == "StartImportTask" {
		return startDiscoveryImport(q)
	}

	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := migrationHome(q); err != nil {
		return nil, err
	}
	return migrationTransaction(q, func(tx *sql.Tx) (map[string]any, error) {
		switch q.op.Name {
		case "BatchDeleteImportData":
			return deleteDiscoveryImports(q, tx)
		case "DescribeImportTasks":
			return describeDiscoveryImports(q, tx)
		case "ListConfigurations", "DescribeConfigurations":
			return discoveryConfigurations(q, tx)
		}
		return nil, invalid("Unknown discovery import operation.")
	})
}

type importedServer struct {
	external, host string
	apps           []string
}

func importCell(value string, max int) bool {
	return value != "" && len(value) <= max && value == strings.TrimSpace(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func parseDiscoveryCSV(data []byte) ([]importedServer, error) {
	if !utf8.Valid(data) {
		return nil, invalid("A UTF-8 CSV is required.")
	}
	reader := csv.NewReader(bytes.NewReader(data))
	header, err := reader.Read()
	if err != nil || len(header) != 3 {
		return nil, invalid("Supply the three CSV columns ExternalId, HostName and Applications.")
	}
	columns := map[string]int{}
	for i, k := range header {
		columns[k] = i
	}
	for _, k := range []string{"ExternalId", "HostName", "Applications"} {
		if _, ok := columns[k]; !ok {
			return nil, invalid("Unsupported or repeated CSV column.")
		}
	}
	hosts, externalIDs := map[string]bool{}, map[string]bool{}
	var records []importedServer
	for {
		fields, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalid("Malformed CSV record.")
		}
		rec := importedServer{external: fields[columns["ExternalId"]], host: fields[columns["HostName"]]}
		if len(records) >= 100 || !importCell(rec.host, 255) || !importCell(rec.external, 255) || hosts[rec.host] || externalIDs[rec.external] {
			return nil, invalid("Supply up to 100 unique bounded server identities and host names.")
		}
		hosts[rec.host], externalIDs[rec.external] = true, true
		if field := fields[columns["Applications"]]; field != "" {
			for _, name := range strings.Split(field, ",") {
				name = strings.TrimSpace(name)
				if len(rec.apps) >= 10 || !importCell(name, 255) || slices.Contains(rec.apps, name) {
					return nil, invalid("Supply up to ten distinct named applications per server.")
				}
				rec.apps = append(rec.apps, name)
			}
		}
		records = append(records, rec)
	}
	if len(records) == 0 {
		return nil, invalid("The CSV must contain at least one server.")
	}
	return records, nil
}

func importLocation(raw string) (string, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "s3" || u.User != nil || !importBucketName.MatchString(u.Host) || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || !strings.HasSuffix(strings.ToLower(u.Path), ".csv") || len(u.Path) < 6 || len(u.Path) > 1025 || !utf8.ValidString(u.Path) || strings.IndexFunc(u.Path, unicode.IsControl) >= 0 {
		return "", "", invalid("Supply a local s3://bucket/object.csv import URL.")
	}
	return u.Host, u.Path[1:], nil
}

func startDiscoveryImport(q *request) (map[string]any, error) {
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("a discovery import requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("a discovery import requires a nonempty policy evaluator")
	}
	if err := q.checkDecision(decide("discovery:StartImportTask", "*")); err != nil {
		return nil, err
	}
	if err := migrationHome(q); err != nil {
		return nil, err
	}
	uri := q.input["importUrl"].(string)
	bucket, key, err := importLocation(uri)
	if err != nil {
		return nil, err
	}
	if err = q.checkDecision(decide("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key)); err != nil {
		return nil, err
	}
	if q.e.cfg.DiscoveryImportObject == nil {
		return nil, invalid("This provider has no S3 inventory source.")
	}
	name := q.input["name"].(string)
	token, _ := q.input["clientRequestToken"].(string)
	fp := fingerprint(q.input, "clientRequestToken")
	return migrationTransaction(q, func(tx *sql.Tx) (map[string]any, error) {
		if token != "" {
			var id, prior string
			err := tx.QueryRowContext(q.ctx, "SELECT id,fingerprint FROM aws_ads_imports WHERE region=? AND token=?", q.region, token).Scan(&id, &prior)
			if err == nil {
				if fp != prior {
					return nil, Failure("ResourceInUseException", "The import token names a different request.")
				}
				doc, err := readImport(q, tx, id)
				return map[string]any{"task": doc}, err
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if err := migrationQuota(q, tx, "SELECT count(*) FROM aws_ads_imports WHERE region=?", []any{q.region}, 32); err != nil {
			return nil, err
		}
		source, err := q.e.cfg.DiscoveryImportObject(q.ctx, tx, q.region, bucket, key, 64<<10)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalid("The source must be an existing local same-Region CSV of up to 64 KiB.")
		}
		if err != nil {
			return nil, err
		}
		records, err := parseDiscoveryCSV(source)
		if err != nil {
			return nil, err
		}
		applications := map[string]string{}
		for _, server := range records {
			for _, app := range server.apps {
				applications[app] = ""
			}
		}
		id, err := migrationID("import-task-", 16)
		if err != nil {
			return nil, err
		}
		created := q.now().Format(time.RFC3339Nano)
		err = exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_ads_imports(id,region,name,uri,token,fingerprint,created,servers,apps) VALUES(?,?,?,?,NULLIF(?,''),?,?,?,?)`, id, q.region, name, uri, token, fp, created, len(records), len(applications)))
		if err != nil {
			return nil, err
		}
		for app := range applications {
			appID, err := insertDiscoveryConfig(q, tx, id, "APPLICATION", app, "")
			if err != nil {
				return nil, err
			}
			applications[app] = appID
		}
		for _, server := range records {
			serverID, err := insertDiscoveryConfig(q, tx, id, "SERVER", server.host, server.external)
			if err != nil {
				return nil, err
			}
			for _, app := range server.apps {
				if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ads_members(server,app) VALUES(?,?)", serverID, applications[app])); err != nil {
					return nil, err
				}
			}
		}
		doc, err := readImport(q, tx, id)
		return map[string]any{"task": doc}, err
	})
}

func insertDiscoveryConfig(q *request, tx *sql.Tx, receipt, kind, name, external string) (string, error) {
	var exists bool
	err := tx.QueryRowContext(q.ctx, `SELECT EXISTS(SELECT 1 FROM aws_ads_configurations WHERE region=? AND ((kind=? AND name=?) OR external=NULLIF(?,'')))`, q.region, kind, name, external).Scan(&exists)
	if err != nil {
		return "", err
	}
	if exists {
		return "", Failure("ResourceInUseException", "This bounded importer requires fresh configuration identities.")
	}
	id, err := migrationID("d-"+strings.ToLower(kind)+"-", 8)
	if err != nil {
		return "", err
	}
	err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ads_configurations(id,region,kind,name,external,import_id) VALUES(?,?,?,?,NULLIF(?,''),?)", id, q.region, kind, name, external, receipt))
	return id, err
}

const importColumns = "id,name,uri,token,created,deleted,servers,apps"

func importDocument(scan scanner) (map[string]any, error) {
	var id, name, uri, created string
	var token, deleted sql.NullString
	var servers, apps int
	if err := scan.Scan(&id, &name, &uri, &token, &created, &deleted, &servers, &apps); err != nil {
		return nil, err
	}
	out := map[string]any{"importTaskId": id, "name": name, "importUrl": uri, "status": "IMPORT_COMPLETE", "importRequestTime": created, "importCompletionTime": created, "fileClassification": "IMPORT_TEMPLATE", "serverImportSuccess": servers, "applicationImportSuccess": apps, "serverImportFailure": 0, "applicationImportFailure": 0}
	if token.Valid {
		out["clientRequestToken"] = token.String
	}
	if deleted.Valid {
		out["status"] = "DELETE_COMPLETE"
		out["importDeletedTime"] = deleted.String
	}
	return out, nil
}
func readImport(q *request, tx *sql.Tx, id string) (map[string]any, error) {
	return importDocument(tx.QueryRowContext(q.ctx, "SELECT "+importColumns+" FROM aws_ads_imports WHERE region=? AND id=?", q.region, id))
}
func describeDiscoveryImports(q *request, tx *sql.Tx) (map[string]any, error) {
	filters, _ := q.input["filters"].([]any)
	by := map[string]string{"NAME": "name", "STATUS": "status", "IMPORT_TASK_ID": "importTaskId", "FILE_CLASSIFICATION": "fileClassification"}
	if len(filters) > 1 {
		return nil, invalid("Supply at most one import filter.")
	}
	var field string
	var values []string
	if len(filters) == 1 {
		f := filters[0].(map[string]any)
		name, _ := f["name"].(string)
		field = by[name]
		values = migrationValues(f["values"])
		if field == "" || len(values) == 0 {
			return nil, invalid("Supply a named import filter with values.")
		}
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT "+importColumns+" FROM aws_ads_imports WHERE region=?", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []migrationItem
	for rows.Next() {
		doc, err := importDocument(rows)
		if err != nil {
			return nil, err
		}
		if field == "" || slices.Contains(values, doc[field].(string)) {
			items = append(items, migrationItem{doc["importTaskId"].(string), doc})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return migrationPage(q, tx, items, "tasks", 100)
}
func deleteDiscoveryImports(q *request, tx *sql.Tx) (map[string]any, error) {
	ids := migrationValues(q.input["importTaskIds"])
	if len(ids) == 0 || len(ids) > 32 {
		return nil, invalid("Supply one to 32 import task IDs.")
	}
	seen := map[string]bool{}
	failures := []any{}
	for _, id := range ids {
		if seen[id] {
			return nil, invalid("Repeated import task ID.")
		}
		seen[id] = true
		_, err := readImport(q, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			failures = append(failures, map[string]any{"importTaskId": id, "errorCode": "NOT_FOUND", "errorDescription": "The import task does not exist."})
			continue
		}
		if err != nil {
			return nil, err
		}
		var expected int64
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_ads_configurations WHERE region=? AND import_id=?", q.region, id).Scan(&expected); err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ads_configurations WHERE region=? AND import_id=?", q.region, id)
		if err != nil {
			return nil, err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if rows != expected {
			return nil, errors.New("inventory deletion did not remove the selected configurations")
		}
		if history, _ := q.input["deleteHistory"].(bool); history {
			err = exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_ads_imports WHERE region=? AND id=?", q.region, id))
		} else {
			err = exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_ads_imports SET deleted=coalesce(deleted,?) WHERE region=? AND id=?", q.now().Format(time.RFC3339Nano), q.region, id))
		}
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"errors": failures}, nil
}
