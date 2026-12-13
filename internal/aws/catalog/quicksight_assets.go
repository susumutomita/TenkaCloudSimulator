package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Amazon Quick Sight groups, analyses, dashboards and dashboard sharing. An
// analysis or dashboard holds a definition whose dataset declarations name
// stored datasets and whose column references name their columns. Nothing is
// rendered or queried. A dashboard is shared with groups of the default
// namespace; who a dashboard is shared with decides what SearchDashboards
// returns for a group.

const qsAssetSchema = `
CREATE TABLE IF NOT EXISTS aws_qs_groups(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL, description TEXT,
 created_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,namespace,name));
CREATE TABLE IF NOT EXISTS aws_qs_analyses(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, definition TEXT NOT NULL,
 data_sets TEXT NOT NULL, sheets TEXT NOT NULL, updated INTEGER NOT NULL DEFAULT 0, created_ms INTEGER NOT NULL,
 updated_ms INTEGER NOT NULL, deleted_until_ms INTEGER, seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE IF NOT EXISTS aws_qs_dashboards(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 published INTEGER NOT NULL CHECK(published>=1), next_version INTEGER NOT NULL CHECK(next_version>=2),
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, published_ms INTEGER NOT NULL,
 seq INTEGER NOT NULL UNIQUE, UNIQUE(region,id));
CREATE TABLE IF NOT EXISTS aws_qs_dashboard_versions(
 dashboard TEXT NOT NULL REFERENCES aws_qs_dashboards(arn) ON DELETE CASCADE, version INTEGER NOT NULL CHECK(version>=1),
 definition TEXT NOT NULL, data_sets TEXT NOT NULL, sheets TEXT NOT NULL, description TEXT, publish_options TEXT,
 created_ms INTEGER NOT NULL, PRIMARY KEY(dashboard,version));
CREATE TABLE IF NOT EXISTS aws_qs_dashboard_grants(
 dashboard TEXT NOT NULL REFERENCES aws_qs_dashboards(arn) ON DELETE CASCADE, principal TEXT NOT NULL,
 actions TEXT NOT NULL, PRIMARY KEY(dashboard,principal));`

const (
	// The CreateGroup API reference: up to 10,000 groups in a namespace.
	qsMaxGroups = 10000
	// The model's maximum of ResourcePermissionList on a create operation,
	// used by the simulator as the limit of principals per dashboard.
	qsMaxPrincipals = 64
	// The model's maximum of ActionList.
	qsMaxActions = 20
	// Simulator choices, reported in Bounds and docs.
	qsMaxAnalyses   = 100
	qsMaxDashboards = 100
	qsMaxVersions   = 100
	// DeleteAnalysis: RecoveryWindowInDays defaults to 30.
	qsDefaultRecovery = 30
	// The permission that marks a dashboard owner in SearchDashboards.
	qsOwnerAction = "quicksight:UpdateDashboardPermissions"
)

var qsAction = regexp.MustCompile(`^quicksight:[A-Za-z]{1,128}$`)

// ---- groups ----

func (q *request) qsGroupARN(namespace, name string) string {
	return q.qsARN("group", namespace+"/"+name)
}

func (q *request) qsGroup() (map[string]any, error) {
	namespace, _ := q.input["Namespace"].(string)
	if namespace != "default" {
		return nil, qsInvalid("Namespace %s is not supported: the simulator keeps groups in the default namespace only.", namespace)
	}
	if q.op.Name == "ListGroups" {
		limit, after, err := q.qsPage(namespace)
		if err != nil {
			return nil, err
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT arn,name,description,seq FROM aws_qs_groups WHERE region=? AND namespace=? AND seq>? ORDER BY seq LIMIT ?", q.region, namespace, after, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []any
		var seqs []int64
		for rows.Next() {
			var arn, name string
			var description sql.NullString
			var seq int64
			if err := rows.Scan(&arn, &name, &description, &seq); err != nil {
				return nil, err
			}
			items = append(items, qsGroupDoc(arn, name, description))
			seqs = append(seqs, seq)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		page, token := q.qsPaged(namespace, items, seqs, limit)
		out := map[string]any{"GroupList": qsList(page)}
		if token != "" {
			out["NextToken"] = token
		}
		return q.qsOut(out)
	}
	name, _ := q.input["GroupName"].(string)
	arn := q.qsGroupARN(namespace, name)
	if err := qsPlain("GroupName", name); err != nil {
		return nil, err
	}
	description, hasDescription := q.input["Description"].(string)
	if err := qsPlain("Description", description); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "CreateGroup":
		stored := sql.NullString{String: description, Valid: hasDescription}
		err := q.commit(func(tx *sql.Tx) error {
			var count int
			var exists bool
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(max(name=?),0) FROM aws_qs_groups WHERE region=? AND namespace=?", name, q.region, namespace).Scan(&count, &exists); err != nil {
				return err
			}
			if exists {
				return qsExists("Group %s already exists.", name)
			}
			if count >= qsMaxGroups {
				return qsLimit("A namespace holds at most %d groups.", qsMaxGroups)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_groups(arn,region,namespace,name,description,created_ms,seq) VALUES(?,?,?,?,?,?,?)", arn, q.region, namespace, name, stored, q.now().UnixMilli(), seq))
		})
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"Group": qsGroupDoc(arn, name, stored)})
	case "DeleteGroup":
		err := q.commit(func(tx *sql.Tx) error {
			res, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qs_groups WHERE arn=? AND region=?", arn, q.region)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return qsNotFound("Group %s was not found.", name)
			}
			_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_qs_dashboard_grants WHERE principal=?", arn)
			return err
		})
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{})
	}
	var stored sql.NullString
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT description FROM aws_qs_groups WHERE arn=? AND region=?", arn, q.region).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, qsNotFound("Group %s was not found.", name)
	}
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"Group": qsGroupDoc(arn, name, stored)})
}

func qsGroupDoc(arn, name string, description sql.NullString) map[string]any {
	doc := map[string]any{"Arn": arn, "GroupName": name}
	if description.Valid {
		doc["Description"] = description.String
	}
	return doc
}

// ---- definitions ----

// qsDefinition is a validated analysis or dashboard definition.
type qsDefinition struct {
	raw      map[string]any
	declared map[string]string // identifier -> dataset ARN
	dataSets []string
	sheets   []any
}

// qsParseDefinition reads the declarations and sheets of a definition from the
// input. It reads no state.
func (q *request) qsParseDefinition() (*qsDefinition, error) {
	raw, ok := q.input["Definition"].(map[string]any)
	if !ok {
		return nil, qsInvalid("Definition is required: the simulator keeps no templates, so SourceEntity is not supported.")
	}
	d := &qsDefinition{raw: raw, declared: map[string]string{}}
	declarations, _ := raw["DataSetIdentifierDeclarations"].([]any)
	for _, item := range declarations {
		declaration, _ := item.(map[string]any)
		identifier, _ := declaration["Identifier"].(string)
		arn, _ := declaration["DataSetArn"].(string)
		if _, dup := d.declared[identifier]; dup {
			return nil, qsInvalid("Dataset identifier %s is declared twice.", identifier)
		}
		d.declared[identifier] = arn
		if !slices.Contains(d.dataSets, arn) {
			d.dataSets = append(d.dataSets, arn)
		}
	}
	sheets, _ := raw["Sheets"].([]any)
	for _, item := range sheets {
		sheet, _ := item.(map[string]any)
		entry := map[string]any{"SheetId": sheet["SheetId"]}
		if name, ok := sheet["Name"].(string); ok {
			entry["Name"] = name
		}
		d.sheets = append(d.sheets, entry)
	}
	return d, nil
}

// qsAuthorizeDataSets checks quicksight:PassDataSet on each declared dataset,
// the dependent action the reference lists for these operations.
func (q *request) qsAuthorizeDataSets(d *qsDefinition) error {
	for _, arn := range d.dataSets {
		if err := q.authorizeAction("quicksight:PassDataSet", arn); err != nil {
			return err
		}
	}
	return nil
}

// qsCheckDefinition resolves every declared dataset in the transaction and
// checks every dataset identifier and column reference of the definition.
func (q *request) qsCheckDefinition(tx *sql.Tx, d *qsDefinition) error {
	columns := map[string]map[string]bool{}
	for identifier, arn := range d.declared {
		set, err := q.qsLoadDataSet(tx, arn)
		var missing *fault
		if errors.As(err, &missing) && missing.kind == "notfound" {
			return qsNotFound("Dataset %s declared as %s was not found in this account and Region.", arn, identifier)
		}
		if err != nil {
			return err
		}
		columns[identifier] = map[string]bool{}
		for _, column := range set.Columns {
			columns[identifier][column] = true
		}
	}
	// Calculated fields add columns to their dataset identifier.
	fields, _ := d.raw["CalculatedFields"].([]any)
	for _, item := range fields {
		field, _ := item.(map[string]any)
		identifier, _ := field["DataSetIdentifier"].(string)
		name, _ := field["Name"].(string)
		if columns[identifier] == nil {
			return qsInvalid("Calculated field %s names the undeclared dataset identifier %s.", name, identifier)
		}
		columns[identifier][name] = true
	}
	return qsWalk(d.raw, columns, "Definition")
}

// qsWalk checks each object that carries a DataSetIdentifier, and its
// ColumnName when it has one, against the declared datasets.
func qsWalk(value any, columns map[string]map[string]bool, path string) error {
	switch v := value.(type) {
	case map[string]any:
		if identifier, ok := v["DataSetIdentifier"].(string); ok {
			known := columns[identifier]
			if known == nil {
				return qsInvalid("%s names the undeclared dataset identifier %s.", path, identifier)
			}
			if column, ok := v["ColumnName"].(string); ok && !known[column] {
				return qsInvalid("%s names column %s, which dataset identifier %s does not have.", path, column, identifier)
			}
		}
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if err := qsWalk(v[key], columns, path+"."+key); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range v {
			if err := qsWalk(item, columns, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func qsJSON(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

// qsShaped checks a stored document against its official shape, so a damaged
// row is reported instead of being projected into an incomplete answer.
func (q *request) qsShaped(shape string, value map[string]any) error {
	raw, _ := json.Marshal(value)
	var copy map[string]any
	reader := json.NewDecoder(bytes.NewReader(raw))
	reader.UseNumber()
	_ = reader.Decode(&copy)
	_, err := (&decoder{model: q.b.model}).decode(shape, copy, shape, 0)
	return err
}

func qsDecode(text string, into any) error {
	if err := json.Unmarshal([]byte(text), into); err != nil {
		return errors.New("stored Quick Sight document is damaged")
	}
	return nil
}

// ---- analyses ----

type qsAnalysisRow struct {
	ARN, ID, Name             string
	Definition                map[string]any
	DataSets, Sheets          []any
	Updated                   bool
	Created, LastUpdated, Seq int64
	DeletedUntil              sql.NullInt64
}

func (a qsAnalysisRow) status() string {
	switch {
	case a.DeletedUntil.Valid:
		return "DELETED"
	case a.Updated:
		return "UPDATE_SUCCESSFUL"
	}
	return "CREATION_SUCCESSFUL"
}

// qsLoadAnalysis reads an analysis. One whose recovery window has ended at the
// engine clock no longer exists.
func (q *request) qsLoadAnalysis(db qsQuerier, arn string) (qsAnalysisRow, error) {
	var a qsAnalysisRow
	var definition, sets, sheets string
	err := db.QueryRowContext(q.ctx, `SELECT arn,id,name,definition,data_sets,sheets,updated,created_ms,updated_ms,deleted_until_ms,seq FROM aws_qs_analyses
		WHERE arn=? AND region=? AND (deleted_until_ms IS NULL OR deleted_until_ms>?)`, arn, q.region, q.now().UnixMilli()).
		Scan(&a.ARN, &a.ID, &a.Name, &definition, &sets, &sheets, &a.Updated, &a.Created, &a.LastUpdated, &a.DeletedUntil, &a.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return a, qsNotFound("Analysis %s was not found.", strings.TrimPrefix(arn, q.qsARN("analysis", "")))
	}
	if err != nil {
		return a, err
	}
	if qsDecode(definition, &a.Definition) != nil || qsDecode(sets, &a.DataSets) != nil || qsDecode(sheets, &a.Sheets) != nil || q.qsShaped("AnalysisDefinition", a.Definition) != nil {
		return a, errors.New("stored Quick Sight analysis is damaged")
	}
	return a, nil
}

// qsPurge removes analyses whose recovery window has ended.
func (q *request) qsPurge(tx *sql.Tx) error {
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qs_analyses WHERE region=? AND deleted_until_ms<=?", q.region, q.now().UnixMilli())
	return err
}

func (q *request) qsAnalysis() (map[string]any, error) {
	if q.op.Name == "ListAnalyses" {
		limit, after, err := q.qsPage("")
		if err != nil {
			return nil, err
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT arn,id,name,updated,created_ms,updated_ms,deleted_until_ms,seq FROM aws_qs_analyses
			WHERE region=? AND seq>? AND (deleted_until_ms IS NULL OR deleted_until_ms>?) ORDER BY seq LIMIT ?`, q.region, after, q.now().UnixMilli(), limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []any
		var seqs []int64
		for rows.Next() {
			var a qsAnalysisRow
			if err := rows.Scan(&a.ARN, &a.ID, &a.Name, &a.Updated, &a.Created, &a.LastUpdated, &a.DeletedUntil, &a.Seq); err != nil {
				return nil, err
			}
			items = append(items, map[string]any{"Arn": a.ARN, "AnalysisId": a.ID, "Name": a.Name, "Status": a.status(), "CreatedTime": qsTime(a.Created), "LastUpdatedTime": qsTime(a.LastUpdated)})
			seqs = append(seqs, a.Seq)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		page, token := q.qsPaged("", items, seqs, limit)
		out := map[string]any{"AnalysisSummaryList": qsList(page)}
		if token != "" {
			out["NextToken"] = token
		}
		return q.qsOut(out)
	}
	id, _ := q.input["AnalysisId"].(string)
	arn := q.qsARN("analysis", id)
	switch q.op.Name {
	case "CreateAnalysis", "UpdateAnalysis":
		return q.qsWriteAnalysis(id, arn)
	case "DeleteAnalysis":
		return q.qsDeleteAnalysis(id, arn)
	case "RestoreAnalysis":
		if restore, _ := q.input["RestoreToFolders"].(bool); restore {
			return nil, qsInvalid("RestoreToFolders is not supported: the simulator keeps no folder membership.")
		}
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		err := q.commit(func(tx *sql.Tx) error {
			a, err := q.qsLoadAnalysis(tx, arn)
			if err != nil {
				return err
			}
			if !a.DeletedUntil.Valid {
				return qsInvalid("Analysis %s is not scheduled for deletion.", id)
			}
			return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_analyses SET deleted_until_ms=NULL WHERE arn=? AND seq=?", arn, a.Seq))
		})
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"Arn": arn, "AnalysisId": id})
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	a, err := q.qsLoadAnalysis(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DescribeAnalysisDefinition" {
		return q.qsOut(map[string]any{"AnalysisId": id, "Name": a.Name, "ResourceStatus": a.status(), "Definition": a.Definition})
	}
	doc := map[string]any{"AnalysisId": id, "Arn": arn, "Name": a.Name, "Status": a.status(), "DataSetArns": a.DataSets, "CreatedTime": qsTime(a.Created), "LastUpdatedTime": qsTime(a.LastUpdated)}
	if len(a.Sheets) > 0 {
		doc["Sheets"] = a.Sheets
	}
	return q.qsOut(map[string]any{"Analysis": doc})
}

const qsAssetRefusal = "the simulator keeps no templates, themes, folders, tags or parameter overrides"

func (q *request) qsWriteAnalysis(id, arn string) (map[string]any, error) {
	if err := qsRefuse(q.input, qsAssetRefusal, "SourceEntity", "Parameters", "ThemeArn", "Tags", "FolderArns"); err != nil {
		return nil, err
	}
	if err := qsRefuse(q.input, "the simulator shares dashboards only", "Permissions"); err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	if err := qsPlain("Name", name); err != nil {
		return nil, err
	}
	d, err := q.qsParseDefinition()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.qsAuthorizeDataSets(d); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.qsPurge(tx); err != nil {
			return err
		}
		if err := q.qsCheckDefinition(tx, d); err != nil {
			return err
		}
		if q.op.Name == "UpdateAnalysis" {
			a, err := q.qsLoadAnalysis(tx, arn)
			if err != nil {
				return err
			}
			if a.DeletedUntil.Valid {
				return qsConflict("Analysis %s is scheduled for deletion; restore it first.", id)
			}
			return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_analyses SET name=?,definition=?,data_sets=?,sheets=?,updated=1,updated_ms=? WHERE arn=? AND seq=?",
				name, qsJSON(d.raw), qsJSON(d.dataSets), qsJSON(qsList(d.sheets)), now, arn, a.Seq))
		}
		var count int
		var exists bool
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(max(id=?),0) FROM aws_qs_analyses WHERE region=?", id, q.region).Scan(&count, &exists); err != nil {
			return err
		}
		if exists {
			return qsExists("Analysis %s already exists.", id)
		}
		if count >= qsMaxAnalyses {
			return qsLimit("The simulator keeps at most %d analyses per Region.", qsMaxAnalyses)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_analyses(arn,region,id,name,definition,data_sets,sheets,created_ms,updated_ms,seq) VALUES(?,?,?,?,?,?,?,?,?,?)",
			arn, q.region, id, name, qsJSON(d.raw), qsJSON(d.dataSets), qsJSON(qsList(d.sheets)), now, now, seq))
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "UpdateAnalysis" {
		return q.qsOut(map[string]any{"Arn": arn, "AnalysisId": id, "UpdateStatus": "UPDATE_SUCCESSFUL"})
	}
	return q.qsOut(map[string]any{"Arn": arn, "AnalysisId": id, "CreationStatus": "CREATION_SUCCESSFUL"})
}

func (q *request) qsDeleteAnalysis(id, arn string) (map[string]any, error) {
	window, hasWindow := q.input["RecoveryWindowInDays"].(int64)
	force, _ := q.input["ForceDeleteWithoutRecovery"].(bool)
	if hasWindow && force {
		return nil, qsInvalid("RecoveryWindowInDays can't be used with ForceDeleteWithoutRecovery in the same call.")
	}
	if !hasWindow {
		window = qsDefaultRecovery
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	now := q.now()
	deletion := now
	if !force {
		deletion = now.Add(time.Duration(window) * 24 * time.Hour)
	}
	err := q.commit(func(tx *sql.Tx) error {
		a, err := q.qsLoadAnalysis(tx, arn)
		if err != nil {
			return err
		}
		if force {
			return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_qs_analyses WHERE arn=? AND seq=?", arn, a.Seq))
		}
		if a.DeletedUntil.Valid {
			return qsConflict("Analysis %s is already scheduled for deletion.", id)
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_analyses SET deleted_until_ms=? WHERE arn=? AND seq=?", deletion.UnixMilli(), arn, a.Seq))
	})
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"Arn": arn, "AnalysisId": id, "DeletionTime": deletion.Format(time.RFC3339Nano)})
}

// ---- dashboards ----

type qsDashboardRow struct {
	ARN, ID, Name                      string
	Published, Next                    int64
	Created, Updated, PublishedAt, Seq int64
}

func (q *request) qsLoadDashboard(db qsQuerier, arn string) (qsDashboardRow, error) {
	var d qsDashboardRow
	err := db.QueryRowContext(q.ctx, "SELECT arn,id,name,published,next_version,created_ms,updated_ms,published_ms,seq FROM aws_qs_dashboards WHERE arn=? AND region=?", arn, q.region).
		Scan(&d.ARN, &d.ID, &d.Name, &d.Published, &d.Next, &d.Created, &d.Updated, &d.PublishedAt, &d.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return d, qsNotFound("Dashboard %s was not found.", strings.TrimPrefix(arn, q.qsARN("dashboard", "")))
	}
	return d, err
}

type qsVersion struct {
	Number                     int64
	Definition, PublishOptions map[string]any
	DataSets, Sheets           []any
	Description                sql.NullString
	Created                    int64
}

func (q *request) qsLoadVersion(db qsQuerier, arn string, number int64) (qsVersion, error) {
	var v qsVersion
	var definition, sets, sheets string
	var options sql.NullString
	err := db.QueryRowContext(q.ctx, "SELECT version,definition,data_sets,sheets,description,publish_options,created_ms FROM aws_qs_dashboard_versions WHERE dashboard=? AND version=?", arn, number).
		Scan(&v.Number, &definition, &sets, &sheets, &v.Description, &options, &v.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return v, qsNotFound("Version %d of the dashboard was not found.", number)
	}
	if err != nil {
		return v, err
	}
	if qsDecode(definition, &v.Definition) != nil || qsDecode(sets, &v.DataSets) != nil || qsDecode(sheets, &v.Sheets) != nil || options.Valid && qsDecode(options.String, &v.PublishOptions) != nil ||
		q.qsShaped("DashboardVersionDefinition", v.Definition) != nil || v.PublishOptions != nil && q.qsShaped("DashboardPublishOptions", v.PublishOptions) != nil {
		return v, errors.New("stored Quick Sight dashboard version is damaged")
	}
	return v, nil
}

func (q *request) qsDashboard() (map[string]any, error) {
	switch q.op.Name {
	case "ListDashboards", "SearchDashboards":
		return q.qsListDashboards()
	}
	id, _ := q.input["DashboardId"].(string)
	arn := q.qsARN("dashboard", id)
	switch q.op.Name {
	case "CreateDashboard", "UpdateDashboard":
		return q.qsWriteDashboard(id, arn)
	case "UpdateDashboardPermissions":
		return q.qsUpdatePermissions(id, arn)
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "DeleteDashboard":
		return q.qsDeleteDashboard(id, arn)
	case "UpdateDashboardPublishedVersion":
		number, _ := q.input["VersionNumber"].(int64)
		err := q.commit(func(tx *sql.Tx) error {
			d, err := q.qsLoadDashboard(tx, arn)
			if err != nil {
				return err
			}
			if _, err := q.qsLoadVersion(tx, arn, number); err != nil {
				return err
			}
			return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_dashboards SET published=?,published_ms=? WHERE arn=? AND seq=?", number, q.now().UnixMilli(), arn, d.Seq))
		})
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"DashboardId": id, "DashboardArn": arn})
	case "DescribeDashboardPermissions":
		if _, err := q.qsLoadDashboard(q.e.store.db, arn); err != nil {
			return nil, err
		}
		grants, err := q.qsGrants(q.e.store.db, arn)
		if err != nil {
			return nil, err
		}
		return q.qsOut(map[string]any{"DashboardId": id, "DashboardArn": arn, "Permissions": qsGrantList(grants)})
	case "ListDashboardVersions":
		limit, after, err := q.qsPage(id)
		if err != nil {
			return nil, err
		}
		if _, err := q.qsLoadDashboard(q.e.store.db, arn); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT version,description,created_ms FROM aws_qs_dashboard_versions WHERE dashboard=? AND version>? ORDER BY version LIMIT ?", arn, after, limit+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var items []any
		var seqs []int64
		for rows.Next() {
			var number, created int64
			var description sql.NullString
			if err := rows.Scan(&number, &description, &created); err != nil {
				return nil, err
			}
			item := map[string]any{"Arn": fmt.Sprintf("%s/version/%d", arn, number), "VersionNumber": number, "Status": "CREATION_SUCCESSFUL", "CreatedTime": qsTime(created)}
			if description.Valid {
				item["Description"] = description.String
			}
			items = append(items, item)
			seqs = append(seqs, number)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		page, token := q.qsPaged(id, items, seqs, limit)
		out := map[string]any{"DashboardVersionSummaryList": qsList(page)}
		if token != "" {
			out["NextToken"] = token
		}
		return q.qsOut(out)
	}
	// DescribeDashboard and DescribeDashboardDefinition.
	number, hasNumber := q.input["VersionNumber"].(int64)
	alias, hasAlias := q.input["AliasName"].(string)
	if hasNumber && hasAlias {
		return nil, qsInvalid("Send VersionNumber or AliasName, not both.")
	}
	d, err := q.qsLoadDashboard(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	switch {
	case hasNumber:
	case !hasAlias || alias == "$PUBLISHED":
		number = d.Published
	case alias == "$LATEST":
		if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT max(version) FROM aws_qs_dashboard_versions WHERE dashboard=?", arn).Scan(&number); err != nil {
			return nil, err
		}
	default:
		return nil, qsNotFound("Alias %s was not found: dashboards have only the $LATEST and $PUBLISHED aliases.", alias)
	}
	v, err := q.qsLoadVersion(q.e.store.db, arn, number)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DescribeDashboardDefinition" {
		out := map[string]any{"DashboardId": id, "Name": d.Name, "ResourceStatus": "CREATION_SUCCESSFUL", "Definition": v.Definition}
		if v.PublishOptions != nil {
			out["DashboardPublishOptions"] = v.PublishOptions
		}
		return q.qsOut(out)
	}
	version := map[string]any{"CreatedTime": qsTime(v.Created), "VersionNumber": v.Number, "Status": "CREATION_SUCCESSFUL",
		"Arn": fmt.Sprintf("%s/version/%d", arn, v.Number), "DataSetArns": v.DataSets}
	if v.Description.Valid {
		version["Description"] = v.Description.String
	}
	if len(v.Sheets) > 0 {
		version["Sheets"] = v.Sheets
	}
	return q.qsOut(map[string]any{"Dashboard": map[string]any{"DashboardId": id, "Arn": arn, "Name": d.Name, "Version": version,
		"CreatedTime": qsTime(d.Created), "LastPublishedTime": qsTime(d.PublishedAt), "LastUpdatedTime": qsTime(d.Updated)}})
}

func (q *request) qsWriteDashboard(id, arn string) (map[string]any, error) {
	if err := qsRefuse(q.input, qsAssetRefusal, "SourceEntity", "Parameters", "ThemeArn", "Tags", "FolderArns"); err != nil {
		return nil, err
	}
	if err := qsRefuse(q.input, "the simulator keeps no shareable links or linked analyses", "LinkSharingConfiguration", "LinkEntities"); err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	if err := qsPlain("Name", name); err != nil {
		return nil, err
	}
	description, hasDescription := q.input["VersionDescription"].(string)
	if err := qsPlain("VersionDescription", description); err != nil {
		return nil, err
	}
	var grants map[string][]string
	if list, ok := q.input["Permissions"].([]any); ok {
		var err error
		if grants, err = qsGrantInput(list, map[string][]string{}, false); err != nil {
			return nil, err
		}
	}
	d, err := q.qsParseDefinition()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.qsAuthorizeDataSets(d); err != nil {
		return nil, err
	}
	options := sql.NullString{}
	if value, ok := q.input["DashboardPublishOptions"]; ok {
		options = sql.NullString{String: qsJSON(value), Valid: true}
	}
	stored := sql.NullString{String: description, Valid: hasDescription}
	now := q.now().UnixMilli()
	var number int64 = 1
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.qsCheckDefinition(tx, d); err != nil {
			return err
		}
		if q.op.Name == "UpdateDashboard" {
			current, err := q.qsLoadDashboard(tx, arn)
			if err != nil {
				return err
			}
			var count int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_qs_dashboard_versions WHERE dashboard=?", arn).Scan(&count); err != nil {
				return err
			}
			if count >= qsMaxVersions {
				return qsLimit("The simulator keeps at most %d versions per dashboard; delete one first.", qsMaxVersions)
			}
			number = current.Next
			if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_qs_dashboards SET name=?,next_version=next_version+1,updated_ms=? WHERE arn=? AND seq=? AND next_version=?", name, now, arn, current.Seq, number)); err != nil {
				return err
			}
		} else {
			if err := q.qsCheckPrincipals(tx, grants); err != nil {
				return err
			}
			var count int
			var exists bool
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(max(id=?),0) FROM aws_qs_dashboards WHERE region=?", id, q.region).Scan(&count, &exists); err != nil {
				return err
			}
			if exists {
				return qsExists("Dashboard %s already exists.", id)
			}
			if count >= qsMaxDashboards {
				return qsLimit("The simulator keeps at most %d dashboards per Region.", qsMaxDashboards)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_dashboards(arn,region,id,name,published,next_version,created_ms,updated_ms,published_ms,seq) VALUES(?,?,?,?,1,2,?,?,?,?)",
				arn, q.region, id, name, now, now, now, seq)); err != nil {
				return err
			}
			if err := q.qsStoreGrants(tx, arn, grants); err != nil {
				return err
			}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_dashboard_versions(dashboard,version,definition,data_sets,sheets,description,publish_options,created_ms) VALUES(?,?,?,?,?,?,?,?)",
			arn, number, qsJSON(d.raw), qsJSON(d.dataSets), qsJSON(qsList(d.sheets)), stored, options, now))
	})
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"Arn": arn, "VersionArn": fmt.Sprintf("%s/version/%d", arn, number), "DashboardId": id, "CreationStatus": "CREATION_SUCCESSFUL"})
}

func (q *request) qsDeleteDashboard(id, arn string) (map[string]any, error) {
	number, hasNumber := q.input["VersionNumber"].(int64)
	err := q.commit(func(tx *sql.Tx) error {
		d, err := q.qsLoadDashboard(tx, arn)
		if err != nil {
			return err
		}
		if !hasNumber {
			return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_qs_dashboards WHERE arn=? AND seq=?", arn, d.Seq))
		}
		if _, err := q.qsLoadVersion(tx, arn, number); err != nil {
			return err
		}
		if number == d.Published {
			return qsConflict("Version %d is the published version; publish another version first.", number)
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_qs_dashboard_versions WHERE dashboard=? AND version=?", arn, number))
	})
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"Arn": arn, "DashboardId": id})
}

// ---- sharing ----

// qsGrantInput applies a permission list to grants. With revoke it removes the
// actions, otherwise it adds them. Principals are checked in the transaction.
func qsGrantInput(list []any, grants map[string][]string, revoke bool) (map[string][]string, error) {
	for _, item := range list {
		permission, _ := item.(map[string]any)
		principal, _ := permission["Principal"].(string)
		actions, _ := permission["Actions"].([]any)
		current := grants[principal]
		for _, raw := range actions {
			action, _ := raw.(string)
			if !qsAction.MatchString(action) {
				return nil, qsInvalid("Action %q is not a quicksight: action.", action)
			}
			if revoke {
				current = slices.DeleteFunc(current, func(a string) bool { return a == action })
			} else if !slices.Contains(current, action) {
				current = append(current, action)
			}
		}
		if len(current) > qsMaxActions {
			return nil, qsInvalid("A principal holds at most %d actions.", qsMaxActions)
		}
		sort.Strings(current)
		if len(current) == 0 {
			delete(grants, principal)
		} else {
			grants[principal] = current
		}
	}
	if len(grants) > qsMaxPrincipals {
		return nil, qsLimit("A dashboard is shared with at most %d principals.", qsMaxPrincipals)
	}
	return grants, nil
}

var qsPrincipalKind = regexp.MustCompile(`^arn:aws:quicksight:[a-z0-9-]+:[0-9]{12}:(user|group|namespace)/`)

// qsCheckPrincipals requires each principal to be a stored group of the
// default namespace in this account and Region.
func (q *request) qsCheckPrincipals(tx *sql.Tx, grants map[string][]string) error {
	for principal := range grants {
		match := qsPrincipalKind.FindStringSubmatch(principal)
		switch {
		case match == nil:
			return qsInvalid("Principal %s is not a Quick Sight user, group or namespace ARN.", principal)
		case match[1] != "group":
			return qsInvalid("Principal %s is not supported: the simulator shares dashboards with groups only and has no users.", principal)
		}
		var exists bool
		if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_qs_groups WHERE arn=? AND region=?)", principal, q.region).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return qsNotFound("Group %s was not found in this account and Region.", principal)
		}
	}
	return nil
}

func (q *request) qsStoreGrants(tx *sql.Tx, arn string, grants map[string][]string) error {
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qs_dashboard_grants WHERE dashboard=?", arn); err != nil {
		return err
	}
	for principal, actions := range grants {
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_qs_dashboard_grants(dashboard,principal,actions) VALUES(?,?,?)", arn, principal, qsJSON(actions))); err != nil {
			return err
		}
	}
	return nil
}

type qsRows interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (q *request) qsGrants(db qsRows, arn string) (map[string][]string, error) {
	rows, err := db.QueryContext(q.ctx, "SELECT principal,actions FROM aws_qs_dashboard_grants WHERE dashboard=?", arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grants := map[string][]string{}
	for rows.Next() {
		var principal, actions string
		if err := rows.Scan(&principal, &actions); err != nil {
			return nil, err
		}
		var list []string
		if qsDecode(actions, &list) != nil || len(list) == 0 {
			return nil, errors.New("stored Quick Sight dashboard permission is damaged")
		}
		grants[principal] = list
	}
	return grants, rows.Err()
}

func qsGrantList(grants map[string][]string) []any {
	principals := make([]string, 0, len(grants))
	for principal := range grants {
		principals = append(principals, principal)
	}
	sort.Strings(principals)
	list := []any{}
	for _, principal := range principals {
		list = append(list, map[string]any{"Principal": principal, "Actions": grants[principal]})
	}
	return list
}

func (q *request) qsUpdatePermissions(id, arn string) (map[string]any, error) {
	if err := qsRefuse(q.input, "the simulator keeps no shareable links", "GrantLinkPermissions", "RevokeLinkPermissions"); err != nil {
		return nil, err
	}
	grant, _ := q.input["GrantPermissions"].([]any)
	revoke, _ := q.input["RevokePermissions"].([]any)
	named := map[string]bool{}
	for _, item := range grant {
		principal, _ := item.(map[string]any)["Principal"].(string)
		named[principal] = true
	}
	for _, item := range revoke {
		principal, _ := item.(map[string]any)["Principal"].(string)
		if named[principal] {
			return nil, qsInvalid("Principal %s is both granted and revoked in one request.", principal)
		}
	}
	// Validate the action names before anything is read.
	if _, err := qsGrantInput(grant, map[string][]string{}, false); err != nil {
		return nil, err
	}
	if _, err := qsGrantInput(revoke, map[string][]string{}, true); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var result map[string][]string
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.qsLoadDashboard(tx, arn); err != nil {
			return err
		}
		grants, err := q.qsGrants(tx, arn)
		if err != nil {
			return err
		}
		added := map[string][]string{}
		for _, item := range grant {
			principal, _ := item.(map[string]any)["Principal"].(string)
			added[principal] = nil
		}
		if err := q.qsCheckPrincipals(tx, added); err != nil {
			return err
		}
		if grants, err = qsGrantInput(grant, grants, false); err != nil {
			return err
		}
		if grants, err = qsGrantInput(revoke, grants, true); err != nil {
			return err
		}
		result = grants
		return q.qsStoreGrants(tx, arn, grants)
	})
	if err != nil {
		return nil, err
	}
	return q.qsOut(map[string]any{"DashboardId": id, "DashboardArn": arn, "Permissions": qsGrantList(result)})
}

// qsMatcher decides whether a dashboard matches a SearchDashboards filter.
type qsMatcher func(name string, grants map[string][]string) bool

func qsSearchFilter(input map[string]any) (qsMatcher, error) {
	filters, _ := input["Filters"].([]any)
	filter, _ := filters[0].(map[string]any)
	operator, _ := filter["Operator"].(string)
	attribute, _ := filter["Name"].(string)
	value, _ := filter["Value"].(string)
	switch attribute {
	case "DASHBOARD_NAME":
		return func(name string, _ map[string][]string) bool { return strings.Contains(name, value) }, nil
	case "":
		return nil, qsInvalid("The filter needs a Name.")
	case "QUICKSIGHT_USER":
		return nil, qsInvalid("QUICKSIGHT_USER is not supported: the simulator has no users.")
	}
	if operator != "StringEquals" {
		return nil, qsInvalid("StringLike only supports the DASHBOARD_NAME filter.")
	}
	owner := func(actions []string) bool { return slices.Contains(actions, qsOwnerAction) }
	switch attribute {
	case "QUICKSIGHT_VIEWER_OR_OWNER", "DIRECT_QUICKSIGHT_VIEWER_OR_OWNER":
		return func(_ string, grants map[string][]string) bool { return grants[value] != nil }, nil
	case "QUICKSIGHT_OWNER", "DIRECT_QUICKSIGHT_OWNER":
		return func(_ string, grants map[string][]string) bool { return owner(grants[value]) }, nil
	default: // DIRECT_QUICKSIGHT_SOLE_OWNER
		return func(_ string, grants map[string][]string) bool {
			if !owner(grants[value]) {
				return false
			}
			for principal, actions := range grants {
				if principal != value && owner(actions) {
					return false
				}
			}
			return true
		}, nil
	}
}

func (q *request) qsListDashboards() (map[string]any, error) {
	match := qsMatcher(func(string, map[string][]string) bool { return true })
	if q.op.Name == "SearchDashboards" {
		var err error
		if match, err = qsSearchFilter(q.input); err != nil {
			return nil, err
		}
	}
	limit, after, err := q.qsPage("")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// One transaction reads the dashboards and their grants together.
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(q.ctx, "SELECT arn,id,name,published,created_ms,updated_ms,published_ms,seq FROM aws_qs_dashboards WHERE region=? AND seq>? ORDER BY seq", q.region, after)
	if err != nil {
		return nil, err
	}
	var all []qsDashboardRow
	for rows.Next() {
		var d qsDashboardRow
		if err := rows.Scan(&d.ARN, &d.ID, &d.Name, &d.Published, &d.Created, &d.Updated, &d.PublishedAt, &d.Seq); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var items []any
	var seqs []int64
	for _, d := range all {
		grants, err := q.qsGrants(tx, d.ARN)
		if err != nil {
			return nil, err
		}
		if !match(d.Name, grants) {
			continue
		}
		items = append(items, map[string]any{"Arn": d.ARN, "DashboardId": d.ID, "Name": d.Name, "CreatedTime": qsTime(d.Created), "LastUpdatedTime": qsTime(d.Updated),
			"PublishedVersionNumber": d.Published, "LastPublishedTime": qsTime(d.PublishedAt)})
		seqs = append(seqs, d.Seq)
		if len(items) > limit {
			break
		}
	}
	page, token := q.qsPaged("", items, seqs, limit)
	out := map[string]any{"DashboardSummaryList": qsList(page)}
	if token != "" {
		out["NextToken"] = token
	}
	return q.qsOut(out)
}
