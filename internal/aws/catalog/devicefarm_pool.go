package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// AWS Device Farm device pools are stored as catalog rows of kind
// "devicePool" whose parent is the project's ID, so the generic tag
// operations reach them by ARN and DeleteProject removes them with the
// project. They are looked up only by their own ARN, as the API documents.
// The simulator has no device fleet: a pool's rules are stored and returned,
// never evaluated, and no device is ever added to a pool.
const (
	dfModel = "devicefarm"
	// The only Region of the Device Farm API endpoint ("AWS Device Farm
	// endpoints and quotas" lists devicefarm.us-west-2.amazonaws.com only).
	dfRegion = "us-west-2"

	// Simulator choices: AWS documents neither a device pool quota nor a
	// ListDevicePools page size.
	dfPoolsPerProject = 100
	dfPoolPage        = 50
)

// dfRuleOperators is the operator list the pinned model's Rule.attribute
// documentation gives for each attribute.
var dfRuleOperators = map[string][]string{
	"APPIUM_VERSION":        {"CONTAINS"},
	"ARN":                   {"EQUALS", "IN", "NOT_IN"},
	"AVAILABILITY":          {"EQUALS"},
	"FLEET_TYPE":            {"EQUALS"},
	"FORM_FACTOR":           {"EQUALS", "IN", "NOT_IN"},
	"INSTANCE_ARN":          {"IN", "NOT_IN"},
	"INSTANCE_LABELS":       {"CONTAINS"},
	"MANUFACTURER":          {"EQUALS", "IN", "NOT_IN"},
	"MODEL":                 {"CONTAINS", "EQUALS", "IN", "NOT_IN"},
	"OS_VERSION":            {"EQUALS", "GREATER_THAN", "GREATER_THAN_OR_EQUALS", "IN", "LESS_THAN", "LESS_THAN_OR_EQUALS", "NOT_IN"},
	"PLATFORM":              {"EQUALS", "IN", "NOT_IN"},
	"REMOTE_ACCESS_ENABLED": {"EQUALS"},
	"REMOTE_DEBUG_ENABLED":  {"EQUALS"},
}

func dfArgument(format string, args ...any) error {
	return &fault{kind: "validation", code: "ArgumentException", message: fmt.Sprintf(format, args...)}
}

func dfNotFound(kind, arn string) error {
	return &fault{kind: "notfound", code: "NotFoundException", message: fmt.Sprintf("The %s %s was not found.", kind, arn)}
}

// dfText refuses control characters in a stored text member. A description
// may hold tabs and line breaks.
func dfText(member, value string, lines bool) error {
	for _, r := range value {
		if r == 0x7f || r < 0x20 && !(lines && (r == '\t' || r == '\n' || r == '\r')) {
			return dfArgument("%s must not contain control characters.", member)
		}
	}
	return nil
}

// dfRules checks each rule: attribute, operator and value are required, and
// the operator must be one the attribute supports.
func dfRules(value any) ([]any, error) {
	items, _ := value.([]any)
	out := make([]any, 0, len(items))
	for i, item := range items {
		m, _ := item.(map[string]any)
		attribute, _ := m["attribute"].(string)
		operator, _ := m["operator"].(string)
		text, hasValue := m["value"].(string)
		if attribute == "" || operator == "" || !hasValue {
			return nil, dfArgument("Rule %d needs attribute, operator and value.", i+1)
		}
		if !slices.Contains(dfRuleOperators[attribute], operator) {
			return nil, dfArgument("The %s attribute does not support the %s operator.", attribute, operator)
		}
		if err := dfText("The rule value", text, false); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"attribute": attribute, "operator": operator, "value": text})
	}
	return out, nil
}

// dfProject reads a live project of this Region by its ARN.
func (q *request) dfProject(db querier, arn string) (row, error) {
	r, err := findARN(db, dfModel, arn)
	if err == nil && (r.Kind != "project" || r.Region != q.region) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, dfNotFound("project", arn)
	}
	return r, err
}

// dfPool reads a device pool of this Region by its ARN.
func (q *request) dfPool(db querier, arn string) (row, error) {
	r, err := findARN(db, dfModel, arn)
	if err == nil && (r.Kind != "devicePool" || r.Region != q.region) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, dfNotFound("device pool", arn)
	}
	return r, err
}

// deviceFarmOperation serves the device pool operations.
func (q *request) deviceFarmOperation() (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateDevicePool":
		out, err = q.dfCreatePool()
	case "GetDevicePool":
		out, err = q.dfGetPool()
	case "ListDevicePools":
		out, err = q.dfListPools()
	case "UpdateDevicePool":
		out, err = q.dfUpdatePool()
	default: // DeleteDevicePool, the last operation bound to this handler
		out, err = q.dfDeletePool()
	}
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Device Farm output")
	}
	return raw.(map[string]any), nil
}

// dfPoolInput validates the members a create or update stores.
func (q *request) dfPoolInput() (rules []any, err error) {
	if name, ok := q.input["name"].(string); ok {
		if err := dfText("name", name, false); err != nil {
			return nil, err
		}
	}
	if description, ok := q.input["description"].(string); ok {
		if err := dfText("description", description, true); err != nil {
			return nil, err
		}
	}
	if _, ok := q.input["rules"]; ok {
		return dfRules(q.input["rules"])
	}
	return nil, nil
}

func (q *request) dfCreatePool() (map[string]any, error) {
	project, _ := q.input["projectArn"].(string)
	rules, err := q.dfPoolInput()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(project); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	document := map[string]any{"name": q.input["name"], "type": "PRIVATE", "rules": rules}
	if description, ok := q.input["description"]; ok {
		document["description"] = description
	}
	if maxDevices, ok := q.input["maxDevices"]; ok {
		document["maxDevices"] = maxDevices
	}
	err = q.commit(func(tx *sql.Tx) error {
		parent, err := q.dfProject(tx, project)
		if err != nil {
			return err
		}
		count, err := countKind(tx, dfModel, q.region, "devicePool", parent.ID)
		if err != nil {
			return err
		}
		if count >= dfPoolsPerProject {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A project holds at most %d device pools in the simulator.", dfPoolsPerProject)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		arn := fmt.Sprintf("arn:aws:devicefarm:%s:%s:devicepool:%s/%s", q.region, q.e.cfg.Account, parent.ID, id)
		document["arn"] = arn
		return insertRow(tx, row{Service: dfModel, Region: q.region, Kind: "devicePool", Parent: parent.ID, ID: id,
			Name: dataText(document["name"]), ARN: arn, Document: document, Tags: map[string]string{}, Seq: seq})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"devicePool": document}, nil
}

func (q *request) dfGetPool() (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	pool, err := q.dfPool(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"devicePool": pool.Document}, nil
}

func (q *request) dfListPools() (map[string]any, error) {
	project, _ := q.input["arn"].(string)
	if err := q.authorize(project); err != nil {
		return nil, err
	}
	poolType, _ := q.input["type"].(string)
	scope := project + "\x00" + poolType
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, dfArgument("The nextToken is not valid for this request.")
		}
	}
	// The project and its pools are read in one transaction, so a concurrent
	// DeleteProject answers NotFoundException rather than a partial list.
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	parent, err := q.dfProject(tx, project)
	if err != nil {
		return nil, err
	}
	pools := []any{}
	out := map[string]any{"devicePools": pools}
	// The simulator holds no curated (AWS-managed) pools.
	if poolType == "CURATED" {
		return out, nil
	}
	rows, err := tx.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind='devicePool' AND parent=? AND seq>? ORDER BY seq LIMIT ?",
		dfModel, q.region, parent.ID, after, dfPoolPage+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		if len(pools) == dfPoolPage {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		pools = append(pools, r.Document)
		last = r.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["devicePools"] = pools
	return out, nil
}

func (q *request) dfUpdatePool() (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	rules, err := q.dfPoolInput()
	if err != nil {
		return nil, err
	}
	_, setMax := q.input["maxDevices"]
	clear, clearGiven := q.input["clearMaxDevices"].(bool)
	if setMax && clearGiven {
		return nil, dfArgument("maxDevices and clearMaxDevices cannot be used in the same request.")
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var document map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		pool, err := q.dfPool(tx, arn)
		if err != nil {
			return err
		}
		for _, member := range []string{"name", "description", "maxDevices"} {
			if value, ok := q.input[member]; ok {
				pool.Document[member] = value
			}
		}
		if rules != nil {
			pool.Document["rules"] = rules
		}
		if clear {
			delete(pool.Document, "maxDevices")
		}
		pool.Name = dataText(pool.Document["name"])
		if _, err := tx.Exec("UPDATE aws_catalog_resources SET name=? WHERE service=? AND arn=? AND generation=?", pool.Name, dfModel, arn, pool.Generation); err != nil {
			return err
		}
		document = pool.Document
		return updateRow(tx, pool)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"devicePool": document}, nil
}

func (q *request) dfDeletePool() (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		pool, err := q.dfPool(tx, arn)
		if err != nil {
			return err
		}
		return deleteRow(tx, pool)
	})
	return map[string]any{}, err
}

// dfRegionError refuses a Device Farm request signed for another Region.
func dfRegionError(region string) error {
	return invalid("AWS Device Farm has no endpoint in %s; its only endpoint is %s.", strings.TrimSpace(region), dfRegion)
}
