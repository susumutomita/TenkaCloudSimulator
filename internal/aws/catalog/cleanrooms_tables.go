package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// ----- configured tables (generic CRUD with Clean Rooms guards) -----

func cleanRoomsTable(input map[string]any) error {
	if reference, ok := input["tableReference"].(map[string]any); ok {
		if _, snowflake := reference["snowflake"]; snowflake {
			return Failure("ValidationException", "Snowflake table references name a secret and are not supported.")
		}
	}
	if err := crTagKeys(input); err != nil {
		return err
	}
	if columns, ok := input["allowedColumns"].([]any); ok && len(columns) > crAllowedColumns {
		return Failure("ServiceQuotaExceededException", "A configured table allows at most 100 columns.")
	}
	for _, member := range []string{"name"} {
		if v, ok := input[member].(string); ok {
			if err := crText(member, v, false, true); err != nil {
				return err
			}
		}
	}
	if v, ok := input["description"].(string); ok {
		if err := crText("description", v, true, false); err != nil {
			return err
		}
	}
	// Interpret the documented selection of at least two methods as a set.
	if methods, ok := input["selectedAnalysisMethods"].([]any); ok {
		seen := make(map[string]bool, len(methods))
		for _, method := range methods {
			name, _ := method.(string)
			if seen[name] {
				return Failure("ValidationException", "selectedAnalysisMethods must not repeat an analysis method.")
			}
			seen[name] = true
		}
		if len(seen) < 2 {
			return Failure("ValidationException", "When selectedAnalysisMethods is configured, specify at least two distinct analysis methods.")
		}
	}
	return nil
}

// crUpdateConfiguredTable checks the dependent actions the service
// authorization reference lists for UpdateConfiguredTable before the generic
// update, which authorizes cleanrooms:UpdateConfiguredTable itself.
func crUpdateConfiguredTable(q *request) (map[string]any, error) {
	id, _ := q.input["configuredTableIdentifier"].(string)
	arn := q.crARN("configuredtable", id)
	if _, ok := q.input["allowedColumns"]; ok {
		if err := q.authorizeAction(crService+":UpdateConfiguredTableAllowedColumns", arn); err != nil {
			return nil, err
		}
	}
	if _, ok := q.input["tableReference"]; ok {
		if err := q.authorizeAction(crService+":UpdateConfiguredTableReference", arn); err != nil {
			return nil, err
		}
	}
	return q.executeKind()
}

// crGlueTableExists checks the Glue table a configured table references in
// the local Glue Data Catalog of its Region (or of the reference's region).
// Athena references are stored without being resolved.
func crGlueTableExists(tx querier, r row) error {
	glueRef, _ := lookupPath(r.Document, "tableReference.glue").(map[string]any)
	if glueRef == nil {
		return nil
	}
	region := r.Region
	if v, ok := glueRef["region"].(string); ok {
		region = v
	}
	database, _ := glueRef["databaseName"].(string)
	name, _ := glueRef["tableName"].(string)
	_, err := findBy(tx, "glue", region, "table", database, name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return crMissing("The Glue table %s.%s does not exist in %s.", database, name, region)
	}
	return err
}

// crTableColumnsInUse refuses an update that changes the reference to a
// missing Glue table or removes a column the table's analysis rule still uses.
func crTableColumnsInUse(tx querier, previous, next row) error {
	if crJSON(previous.Document["tableReference"]) != crJSON(next.Document["tableReference"]) {
		if err := crGlueTableExists(tx, next); err != nil {
			return err
		}
	}
	rule, err := crLoadRule(tx, previous.ARN)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	allowed := crStrings(next.Document["allowedColumns"])
	for _, column := range rule.columns() {
		if !slices.Contains(allowed, column) {
			return crConflict("The analysis rule of this configured table uses column %s; keep it in allowedColumns or delete the rule first.", column)
		}
	}
	return nil
}

// crTableInUse refuses deleting a configured table that a configured table
// association still names.
func crTableInUse(q *request, tx querier, r row) error {
	associations, err := listKind(tx, crService, "configuredTableAssociation")
	if err != nil {
		return err
	}
	for _, a := range associations {
		if a.Region == r.Region && a.Document["configuredTableId"] == r.ID {
			return crConflict("The configured table %s is associated with membership %v; delete the association first.", r.ID, a.Document["membershipId"])
		}
	}
	return nil
}

// ----- analysis rules -----

type crRule struct {
	Type             string
	Policy           map[string]any
	Created, Updated int64
}

func (r crRule) aggregation() map[string]any {
	agg, _ := lookupPath(r.Policy, "v1.aggregation").(map[string]any)
	return agg
}

// columns lists every column the aggregation rule names.
func (r crRule) columns() []string {
	agg := r.aggregation()
	var out []string
	for _, item := range agg["aggregateColumns"].([]any) {
		out = append(out, crStrings(item.(map[string]any)["columnNames"])...)
	}
	out = append(out, crStrings(agg["joinColumns"])...)
	out = append(out, crStrings(agg["dimensionColumns"])...)
	for _, item := range agg["outputConstraints"].([]any) {
		if name, ok := item.(map[string]any)["columnName"].(string); ok {
			out = append(out, name)
		}
	}
	return out
}

func crLoadRule(db querier, table string) (crRule, error) {
	var r crRule
	var policy string
	if err := db.QueryRow("SELECT type,policy,created_ms,updated_ms FROM aws_cleanrooms_rules WHERE configured_table=?", table).Scan(&r.Type, &policy, &r.Created, &r.Updated); err != nil {
		return r, err
	}
	decoder := json.NewDecoder(strings.NewReader(policy))
	decoder.UseNumber()
	if err := decoder.Decode(&r.Policy); err != nil || lookupPath(r.Policy, "v1.aggregation") == nil {
		return r, errors.New("clean rooms analysis rule is corrupt; preserved for explicit repair")
	}
	return r, nil
}

func (q *request) crRuleOutput(table row, r crRule) map[string]any {
	return map[string]any{"analysisRule": map[string]any{"configuredTableId": table.ID, "configuredTableArn": table.ARN,
		"policy": r.Policy, "type": r.Type, "createTime": mbTime(r.Created), "updateTime": mbTime(r.Updated)}}
}

// crValidateRule accepts only an aggregation rule whose columns are allowed
// columns of the table, with dimension columns kept apart from join and
// aggregate columns as the user guide states.
func crValidateRule(policy map[string]any, allowed []string) error {
	agg, _ := lookupPath(policy, "v1.aggregation").(map[string]any)
	v1, _ := policy["v1"].(map[string]any)
	if agg == nil || len(v1) != 1 {
		return crInvalid("Only an AGGREGATION analysis rule with policy.v1.aggregation is supported; LIST and CUSTOM rules are not simulated.")
	}
	if agg["additionalAnalyses"] == "REQUIRED" {
		return crInvalid("additionalAnalyses REQUIRED is not supported: additional analyses (Clean Rooms ML) are not simulated.")
	}
	rule := crRule{Policy: policy}
	for _, column := range rule.columns() {
		if !slices.Contains(allowed, column) {
			return crInvalid("Column %s of the analysis rule is not an allowed column of the configured table.", column)
		}
	}
	dimensions := crStrings(agg["dimensionColumns"])
	aggregated := crStrings(agg["joinColumns"])
	for _, item := range agg["aggregateColumns"].([]any) {
		aggregated = append(aggregated, crStrings(item.(map[string]any)["columnNames"])...)
	}
	for _, d := range dimensions {
		if slices.Contains(aggregated, d) {
			return crInvalid("Dimension column %s cannot also be a join column or an aggregate column.", d)
		}
	}
	return nil
}

func (q *request) crTable(db querier, id string) (row, error) {
	t, err := findBy(db, crService, q.region, "configuredTable", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return t, crMissing("The configured table %s does not exist.", id)
	}
	return t, err
}

func crCreateRule(q *request) (map[string]any, error) {
	id, _ := q.input["configuredTableIdentifier"].(string)
	if err := q.authorize(q.crARN("configuredtable", id)); err != nil {
		return nil, err
	}
	policy, _ := q.input["analysisRulePolicy"].(map[string]any)
	if q.input["analysisRuleType"] != "AGGREGATION" {
		return nil, crInvalid("Only the AGGREGATION analysis rule type is supported; LIST and CUSTOM rules are not simulated.")
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	if len(raw) > crRuleBytes {
		return nil, crQuota("An analysis rule is at most 100 KB.")
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		table, err := q.crTable(tx, id)
		if err != nil {
			return err
		}
		if err := crValidateRule(policy, crStrings(table.Document["allowedColumns"])); err != nil {
			return err
		}
		now := q.now().UnixMilli()
		result, err := tx.Exec("INSERT INTO aws_cleanrooms_rules(configured_table,type,policy,created_ms,updated_ms) VALUES(?,?,?,?,?) ON CONFLICT(configured_table) DO NOTHING", table.ARN, "AGGREGATION", string(raw), now, now)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return crConflict("The configured table %s already has an analysis rule; only one is allowed.", id)
		}
		table.Document["analysisRuleTypes"] = []any{"AGGREGATION"}
		table.Document["updateTime"] = q.crStamp()
		if err := updateRow(tx, table); err != nil {
			return err
		}
		out = q.crRuleOutput(table, crRule{Type: "AGGREGATION", Policy: policy, Created: now, Updated: now})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.crProject(out)
}

func crGetRule(q *request) (map[string]any, error) {
	id, _ := q.input["configuredTableIdentifier"].(string)
	if err := q.authorize(q.crARN("configuredtable", id)); err != nil {
		return nil, err
	}
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	table, err := q.crTable(tx, id)
	if err != nil {
		return nil, err
	}
	rule, err := crLoadRule(tx, table.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && rule.Type != q.input["analysisRuleType"] {
		return nil, crMissing("The configured table %s has no %v analysis rule.", id, q.input["analysisRuleType"])
	}
	if err != nil {
		return nil, err
	}
	return q.crProject(q.crRuleOutput(table, rule))
}

func crDeleteRule(q *request) (map[string]any, error) {
	id, _ := q.input["configuredTableIdentifier"].(string)
	if err := q.authorize(q.crARN("configuredtable", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		table, err := q.crTable(tx, id)
		if err != nil {
			return err
		}
		result, err := tx.Exec("DELETE FROM aws_cleanrooms_rules WHERE configured_table=? AND type=?", table.ARN, q.input["analysisRuleType"])
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return crMissing("The configured table %s has no %v analysis rule.", id, q.input["analysisRuleType"])
		}
		table.Document["analysisRuleTypes"] = []any{}
		table.Document["updateTime"] = q.crStamp()
		return updateRow(tx, table)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// ----- configured table associations -----

func crCreateAssociation(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	tableID, _ := q.input["configuredTableIdentifier"].(string)
	name, _ := q.input["name"].(string)
	if v, ok := q.input["description"].(string); ok {
		if err := crText("description", v, true, false); err != nil {
			return nil, err
		}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	arn := q.crAssociationARN(membershipID, id)
	if err := q.crAuthorizeAll(q.crARN("configuredtable", tableID), arn, q.crARN("membership", membershipID)); err != nil {
		return nil, err
	}
	role, _ := q.input["roleArn"].(string)
	if err := q.crPassRole(role); err != nil {
		return nil, err
	}
	tags, err := q.crTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		m, err := q.crMembership(tx, membershipID)
		if err != nil {
			return err
		}
		if m.Document["status"] != "ACTIVE" {
			return crConflict("The membership %s is %v; tables can be associated only with an ACTIVE membership.", membershipID, m.Document["status"])
		}
		table, err := q.crTable(tx, tableID)
		if err != nil {
			return err
		}
		stamp := q.crStamp()
		// The documented name is returned in lowercase; protected queries
		// name the table by it.
		lower := toLowerASCII(name)
		doc = map[string]any{"arn": arn, "id": id, "configuredTableId": table.ID, "configuredTableArn": table.ARN,
			"membershipId": m.ID, "membershipArn": m.ARN, "roleArn": role, "name": lower, "createTime": stamp, "updateTime": stamp}
		if v, ok := q.input["description"]; ok {
			doc["description"] = v
		}
		r := row{Service: crService, Region: q.region, Kind: "configuredTableAssociation", Parent: m.ID, ID: id, Name: lower, ARN: arn, Document: doc, Tags: tags}
		return insertNewResource(tx, q.b.spec.resource("configuredTableAssociation"), &r, &m)
	})
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"configuredTableAssociation": doc})
}

func (q *request) crAssociation(db querier, membershipID, id string) (row, error) {
	a, err := findBy(db, crService, q.region, "configuredTableAssociation", membershipID, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return a, crMissing("The configured table association %s does not exist in membership %s.", id, membershipID)
	}
	return a, err
}

func crGetAssociation(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	id, _ := q.input["configuredTableAssociationIdentifier"].(string)
	if err := q.authorize(q.crAssociationARN(membershipID, id)); err != nil {
		return nil, err
	}
	a, err := q.crAssociation(q.e.store.db, membershipID, id)
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"configuredTableAssociation": a.Document})
}

func crListAssociations(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	if err := q.authorize(q.crARN("membership", membershipID)); err != nil {
		return nil, err
	}
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.crMembership(tx, membershipID); err != nil {
		return nil, err
	}
	rows, err := list(tx, crService, q.region, "configuredTableAssociation", membershipID)
	if err != nil {
		return nil, err
	}
	var items []any
	var seqs []int64
	for _, a := range rows {
		items, seqs = append(items, a.Document), append(seqs, a.Seq)
	}
	page, token, err := q.crPage(membershipID, items, seqs, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"configuredTableAssociationSummaries": page}
	if token != "" {
		out["nextToken"] = token
	}
	return q.crProject(out)
}

func crDeleteAssociation(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	id, _ := q.input["configuredTableAssociationIdentifier"].(string)
	if err := q.authorize(q.crAssociationARN(membershipID, id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		a, err := q.crAssociation(tx, membershipID, id)
		if err != nil {
			return err
		}
		return deleteRow(tx, a)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func toLowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
