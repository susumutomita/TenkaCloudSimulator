package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The values of a DB parameter group. The simulator has no list of the
// parameters of an engine, of their default values or of which of them are
// static, because the API publishes none outside an engine. It therefore keeps
// only what ModifyDBParameterGroup set, returns only that, says so in every
// parameter it returns, and applies no value to any database.

const (
	// rdsParameterBatch is "A maximum of 20 parameters can be modified in a
	// single request" of ModifyDBParameterGroup and ResetDBParameterGroup.
	rdsParameterBatch = 20
	// The next three are simulator limits: a group is one stored record.
	rdsParameterLimit      = 200
	rdsParameterNameLimit  = 255
	rdsParameterValueLimit = 2048
	// rdsParameters is stored beside the official group members and never
	// projected: the changed parameters by name.
	rdsParameters    = "SimulatorParameters"
	rdsParameterNote = "Set by ModifyDBParameterGroup. The simulator keeps only changed values: it has no list of this engine's parameters or default values and applies none to a database."
)

// rdsParameterText accepts printable text: no list of names exists to check
// against, and SQL Server parameter names contain spaces.
func rdsParameterText(text string, least, most int) bool {
	n := utf8.RuneCountInString(text)
	return n >= least && n <= most && !strings.ContainsFunc(text, unicode.IsControl)
}

// rdsParameterList checks the Parameters of a request, which name each
// parameter once. Only a modification gives values.
func rdsParameterList(input map[string]any, valued bool) error {
	parameters, _ := input["Parameters"].([]any)
	if len(parameters) > rdsParameterBatch {
		return invalid("At most %d parameters can be changed in one request.", rdsParameterBatch)
	}
	seen := map[string]bool{}
	for _, item := range parameters {
		parameter, _ := item.(map[string]any)
		for member := range parameter {
			if member != "ParameterName" && member != "ApplyMethod" && (member != "ParameterValue" || !valued) {
				return invalid("%s of a parameter cannot be set by this operation.", member)
			}
		}
		name, _ := parameter["ParameterName"].(string)
		if !rdsParameterText(name, 1, rdsParameterNameLimit) {
			return invalid("ParameterName is required: 1 to %d characters without control characters.", rdsParameterNameLimit)
		}
		if seen[name] {
			return invalid("The parameter %s is listed twice.", name)
		}
		seen[name] = true
		if _, given := parameter["ApplyMethod"]; !given {
			return invalid("ApplyMethod of the parameter %s is required: immediate or pending-reboot.", name)
		}
		if value, given := parameter["ParameterValue"].(string); valued && (!given || !rdsParameterText(value, 0, rdsParameterValueLimit)) {
			return invalid("ParameterValue of the parameter %s is required: at most %d characters without control characters.", name, rdsParameterValueLimit)
		}
	}
	return nil
}

func rdsModifyParametersInput(input map[string]any) error {
	lowerMember(input, "DBParameterGroupName")
	if parameters, _ := input["Parameters"].([]any); len(parameters) == 0 {
		return invalid("Parameters must name at least one parameter.")
	}
	return rdsParameterList(input, true)
}

// rdsResetParametersInput follows the API reference: without a list, all
// parameters are reset, which is also the default of ResetAllParameters.
func rdsResetParametersInput(input map[string]any) error {
	lowerMember(input, "DBParameterGroupName")
	parameters, _ := input["Parameters"].([]any)
	all, given := input["ResetAllParameters"].(bool)
	if len(parameters) > 0 && all {
		return invalid("Specify either Parameters or ResetAllParameters true, not both.")
	}
	if len(parameters) == 0 && given && !all {
		return invalid("Parameters is required when ResetAllParameters is false.")
	}
	return rdsParameterList(input, false)
}

func rdsDescribeParametersInput(input map[string]any) error {
	switch source, given := input["Source"].(string); {
	case !given || source == "user":
	case source == "system" || source == "engine-default":
		return invalid("Source %s is not supported: the simulator keeps only the values that ModifyDBParameterGroup set (Source user) and has no list of default parameters.", source)
	default:
		return invalid("Source must be user, system or engine-default.")
	}
	return rdsDescribe("DBParameterGroupName")(input)
}

// rdsParameterGroup reads the group that a request names, once its action on
// the group is allowed.
func (q *request) rdsParameterGroup(db querier) (row, error) {
	name, _ := q.input["DBParameterGroupName"].(string)
	group, err := findBy(db, "rds", q.region, "dbParameterGroup", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "DBParameterGroupNotFoundFault", message: fmt.Sprintf("DBParameterGroup %s not found.", name)}
	}
	return group, err
}

func (q *request) rdsAuthorizeParameterGroup() error {
	name, _ := q.input["DBParameterGroupName"].(string)
	return q.authorize(q.docdbARN("dbParameterGroup", name))
}

// rdsChangeParameters serves ModifyDBParameterGroup and, with reset,
// ResetDBParameterGroup. Resetting a parameter forgets its value. Only a
// modification records events: AWS documents no event text for a reset.
func rdsChangeParameters(reset bool) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.rdsAuthorizeParameterGroup(); err != nil {
			return nil, err
		}
		parameters, _ := q.input["Parameters"].([]any)
		var group row
		err := q.commit(func(tx *sql.Tx) error {
			var err error
			if group, err = q.rdsParameterGroup(tx); err != nil {
				return err
			}
			values, _ := group.Document[rdsParameters].(map[string]any)
			if values == nil || reset && len(parameters) == 0 {
				values = map[string]any{}
			}
			for _, item := range parameters {
				parameter := item.(map[string]any)
				name := parameter["ParameterName"].(string)
				if reset {
					delete(values, name)
					continue
				}
				values[name] = map[string]any{"ParameterValue": parameter["ParameterValue"], "ApplyMethod": parameter["ApplyMethod"]}
				if err := q.rdsEvent(tx, group, 0, "RDS-EVENT-0037", name, parameter["ParameterValue"], parameter["ApplyMethod"]); err != nil {
					return err
				}
			}
			if len(values) > rdsParameterLimit {
				return invalid("The simulator keeps at most %d changed parameters in a DB parameter group.", rdsParameterLimit)
			}
			group.Document[rdsParameters] = values
			return updateRow(tx, group)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"DBParameterGroupName": group.Name}, nil
	}
}

func rdsDescribeParameters(q *request) (map[string]any, error) {
	if err := q.rdsAuthorizeParameterGroup(); err != nil {
		return nil, err
	}
	group, err := q.rdsParameterGroup(q.readStore())
	if err != nil {
		return nil, err
	}
	values, _ := group.Document[rdsParameters].(map[string]any)
	listed := []any{}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		parameter := map[string]any{"ParameterName": name, "Source": "user", "Description": rdsParameterNote}
		value, _ := values[name].(map[string]any)
		maps.Copy(parameter, value)
		if q.rdsSelects(parameter) {
			listed = append(listed, parameter)
		}
	}
	// A page continues at a position, so a token is good only for the group
	// as it was: any change of the group makes it invalid.
	scope := fmt.Sprint(fingerprint(q.input, "Marker", "MaxRecords"), group.Seq, group.Generation)
	start := int64(0)
	if token, given := q.input["Marker"].(string); given && token != "" {
		after, ok := pageAfter(token, q.op.Name, q.region, scope)
		if !ok || after > int64(len(listed)) {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		start = after
	}
	limit := int64(100)
	if n, given := q.input["MaxRecords"].(int64); given {
		limit = n
	}
	end := min(start+limit, int64(len(listed)))
	out := map[string]any{"Parameters": listed[start:end]}
	if end < int64(len(listed)) {
		out["Marker"] = pageToken(q.op.Name, q.region, scope, end)
	}
	return out, nil
}
