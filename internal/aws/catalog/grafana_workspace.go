package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// grafanaSchema holds the role each IAM Identity Center user or group has in
// a workspace. Deleting the workspace row deletes its permissions with it.
const grafanaSchema = `CREATE TABLE IF NOT EXISTS aws_grafana_permissions(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	user_type TEXT NOT NULL CHECK(user_type IN ('SSO_USER','SSO_GROUP')),
	user_id TEXT NOT NULL,
	role TEXT NOT NULL CHECK(role IN ('ADMIN','EDITOR','VIEWER')),
	UNIQUE(workspace_arn,user_type,user_id));`

// grafanaVersions are the Grafana versions whose exact strings the official
// pages state, oldest first. Version 8.4 is no longer supported.
var grafanaVersions = []string{"9.4", "10.4", "12.4"}

// grafanaPermissionLimit is the documented quota of provisioned users per workspace.
const grafanaPermissionLimit = 10000

// grafanaPageSize is the largest page the model allows; the simulator uses
// it when a request names no maxResults.
const grafanaPageSize = 100

var (
	// grafanaUserID is the pattern the API reference gives for User.id.
	grafanaUserID = regexp.MustCompile(`^([0-9a-fA-F]{10}-|)[A-Fa-f0-9]{8}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{4}-[A-Fa-f0-9]{12}$`)
	// grafanaDescription is the character class the model documents for a
	// description; the model shape bounds its length at 2048.
	grafanaDescription = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}\p{P}]*$`)
	// grafanaOptions are the configuration options the user guide lists.
	grafanaOptions = map[string]string{"plugins": "pluginAdminEnabled", "unifiedAlerting": "enabled"}
)

// grafanaConfiguration accepts one JSON object that holds only the two
// documented options with boolean values.
func grafanaConfiguration(text string) error {
	var document map[string]any
	if !uniqueGroupJSON([]byte(text)) || json.Unmarshal([]byte(text), &document) != nil || document == nil {
		return invalid("configuration must be one JSON object whose options are plugins.pluginAdminEnabled and unifiedAlerting.enabled with boolean values.")
	}
	for section, value := range document {
		options, isObject := value.(map[string]any)
		if _, known := grafanaOptions[section]; !known || !isObject {
			return invalid("configuration section %s is not supported; the documented options are plugins.pluginAdminEnabled and unifiedAlerting.enabled.", section)
		}
		for option, setting := range options {
			if _, isBoolean := setting.(bool); grafanaOptions[section] != option || !isBoolean {
				return invalid("configuration option %s.%s is not a supported boolean option; the documented options are plugins.pluginAdminEnabled and unifiedAlerting.enabled.", section, option)
			}
		}
	}
	return nil
}

// grafanaCompare orders two dotted numeric versions of any length.
func grafanaCompare(a, b string) (int, bool) {
	if !grafanaVersion.MatchString(a) || !grafanaVersion.MatchString(b) {
		return 0, false
	}
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(left) || i < len(right); i++ {
		x, y := "", ""
		if i < len(left) {
			x = strings.TrimLeft(left[i], "0")
		}
		if i < len(right) {
			y = strings.TrimLeft(right[i], "0")
		}
		if len(x) != len(y) {
			return len(x) - len(y), true
		}
		if x != y {
			return strings.Compare(x, y), true
		}
	}
	return 0, true
}

// grafanaUpgrades lists the supported versions later than a stored one.
func grafanaUpgrades(current any) ([]string, error) {
	text, _ := current.(string)
	later := []string{}
	for _, version := range grafanaVersions {
		order, ok := grafanaCompare(version, text)
		if !ok {
			return nil, errors.New("stored Grafana workspace version is not a dotted number")
		}
		if order > 0 {
			later = append(later, version)
		}
	}
	return later, nil
}

// grafanaPassRole authorizes iam:PassRole on a workspace role the request supplies.
func (q *request) grafanaPassRole(role any) error {
	if arn, ok := role.(string); ok {
		return q.authorizeAction("iam:PassRole", arn)
	}
	return nil
}

func (q *request) grafanaARN() string {
	id, _ := q.input["workspaceId"].(string)
	return q.formatARN(q.b.spec.resource("workspace"), id, "", nil)
}

// grafanaFind reads the workspace of the request's Region by its ARN only.
func grafanaFind(db querier, arn string) (row, error) {
	w, err := findARN(db, "grafana", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return w, &fault{kind: "notfound", message: "The workspace does not exist in this Region."}
	}
	return w, err
}

// grafanaPage reads the page size and the position a continuation token names.
func (q *request) grafanaPage(scope string) (int, int64, error) {
	limit := grafanaPageSize
	if size, ok := q.input["maxResults"].(int64); ok {
		limit = int(size)
	}
	token, supplied := q.input["nextToken"].(string)
	if !supplied {
		return limit, 0, nil
	}
	after, ok := pageAfter(token, q.op.Name, q.region, scope)
	if !ok {
		return 0, 0, invalid("nextToken is not a token this request returned.")
	}
	return limit, after, nil
}

func grafanaDescribeConfiguration(q *request) (map[string]any, error) {
	arn := q.grafanaARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	w, err := grafanaFind(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"configuration": "{}", "grafanaVersion": w.Document["grafanaVersion"]}
	if text, ok := w.Document["configuration"].(string); ok {
		out["configuration"] = text
	}
	return out, nil
}

func grafanaUpdateConfiguration(q *request) (map[string]any, error) {
	arn := q.grafanaARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	text, _ := q.input["configuration"].(string)
	if err := grafanaConfiguration(text); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		w, err := grafanaFind(tx, arn)
		if err != nil {
			return err
		}
		if version, ok := q.input["grafanaVersion"].(string); ok && version != w.Document["grafanaVersion"] {
			upgrades, err := grafanaUpgrades(w.Document["grafanaVersion"])
			if err != nil {
				return err
			}
			if !containsString(upgrades, version) {
				return invalid("grafanaVersion %s is not a version this workspace can be upgraded to: %s. A workspace cannot be downgraded.", version, strings.Join(upgrades, ", "))
			}
			w.Document["grafanaVersion"] = version
		}
		w.Document["configuration"] = text
		w.Document["modified"] = q.now().Format(time.RFC3339Nano)
		return updateRow(tx, w)
	})
}

func grafanaListVersions(q *request) (map[string]any, error) {
	versions, scope := grafanaVersions, ""
	if _, ok := q.input["workspaceId"]; ok {
		scope = q.grafanaARN()
		if err := q.authorizeAction("grafana:DescribeWorkspace", scope); err != nil {
			return nil, err
		}
		if err := q.authorize(scope); err != nil {
			return nil, err
		}
		w, err := grafanaFind(q.e.store.db, scope)
		if err != nil {
			return nil, err
		}
		if versions, err = grafanaUpgrades(w.Document["grafanaVersion"]); err != nil {
			return nil, err
		}
	} else if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.grafanaPage(scope)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"grafanaVersions": []any{}}
	listed := []any{}
	for i, version := range versions {
		if int64(i) < after {
			continue
		}
		if len(listed) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, int64(i))
			break
		}
		listed = append(listed, version)
	}
	out["grafanaVersions"] = listed
	return out, nil
}

func grafanaListPermissions(q *request) (map[string]any, error) {
	arn := q.grafanaARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	user, byUser := q.input["userId"].(string)
	group, byGroup := q.input["groupId"].(string)
	if byUser && byGroup {
		return nil, invalid("Specify only one userId or one groupId.")
	}
	kind, _ := q.input["userType"].(string)
	limit, after, err := q.grafanaPage(arn + "\x00" + kind + "\x00" + user + "\x00" + group)
	if err != nil {
		return nil, err
	}
	query := "SELECT seq,user_type,user_id,role FROM aws_grafana_permissions WHERE workspace_arn=? AND seq>?"
	args := []any{arn, after}
	for _, filter := range []struct {
		on           bool
		clause, bind string
	}{{kind != "", " AND user_type=?", kind}, {byUser, " AND user_type='SSO_USER' AND user_id=?", user}, {byGroup, " AND user_type='SSO_GROUP' AND user_id=?", group}} {
		if filter.on {
			query += filter.clause
			args = append(args, filter.bind)
		}
	}
	// One read transaction sees the workspace and its permissions together.
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := grafanaFind(tx, arn); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, query+" ORDER BY seq LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []any{}
	out := map[string]any{}
	for rows.Next() {
		var seq int64
		var userType, id, role string
		if err := rows.Scan(&seq, &userType, &id, &role); err != nil {
			return nil, err
		}
		if len(entries) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, arn+"\x00"+kind+"\x00"+user+"\x00"+group, after)
			break
		}
		entries = append(entries, map[string]any{"role": role, "user": map[string]any{"id": id, "type": userType}})
		after = seq
	}
	out["permissions"] = entries
	return out, rows.Err()
}

// grafanaInstruction applies one instruction to every user it names, or to
// none of them. It returns the code and message of the reported error.
func (q *request) grafanaInstruction(tx *sql.Tx, arn string, instruction map[string]any, count *int) (int64, string, error) {
	action, role := instruction["action"], instruction["role"].(string)
	users, _ := instruction["users"].([]any)
	held := map[[2]string]string{}
	var changed [][2]string
	for _, item := range users {
		user := item.(map[string]any)
		key := [2]string{user["type"].(string), user["id"].(string)}
		current, seen := held[key]
		if !seen {
			err := tx.QueryRowContext(q.ctx, "SELECT role FROM aws_grafana_permissions WHERE workspace_arn=? AND user_type=? AND user_id=?", arn, key[0], key[1]).Scan(&current)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, "", err
			}
		}
		switch {
		case action == "REVOKE" && seen:
			// A user named twice is revoked once, as a repeated ADD adds once.
		case action == "REVOKE" && current != role:
			return 404, key[0] + " " + key[1] + " does not have the " + role + " role in this workspace.", nil
		case action == "REVOKE":
			held[key] = ""
			changed = append(changed, key)
		case current == role:
			held[key] = role
		case current != "":
			return 409, key[0] + " " + key[1] + " already has the " + current + " role in this workspace; revoke it before adding another.", nil
		case *count+len(changed) >= grafanaPermissionLimit:
			return 400, "A workspace holds at most 10000 users and groups.", nil
		default:
			held[key] = role
			changed = append(changed, key)
		}
	}
	statement, delta := "DELETE FROM aws_grafana_permissions WHERE workspace_arn=? AND user_type=? AND user_id=? AND role=?", -1
	if action == "ADD" {
		statement, delta = "INSERT INTO aws_grafana_permissions(workspace_arn,user_type,user_id,role) VALUES(?,?,?,?)", 1
	}
	for _, key := range changed {
		if err := exactlyOne(tx.ExecContext(q.ctx, statement, arn, key[0], key[1], role)); err != nil {
			return 0, "", err
		}
		*count += delta
	}
	return 0, "", nil
}

func grafanaUpdatePermissions(q *request) (map[string]any, error) {
	arn := q.grafanaARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	batch, _ := q.input["updateInstructionBatch"].([]any)
	for _, item := range batch {
		users, _ := item.(map[string]any)["users"].([]any)
		for _, user := range users {
			if id := user.(map[string]any)["id"].(string); !grafanaUserID.MatchString(id) {
				return nil, invalid("User and group IDs are IAM Identity Center identifiers such as 1a2b3c4d5e-11112222-3333-4444-5555-666677778888.")
			}
		}
	}
	problems := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := grafanaFind(tx, arn); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_grafana_permissions WHERE workspace_arn=?", arn).Scan(&count); err != nil {
			return err
		}
		for _, item := range batch {
			code, message, err := q.grafanaInstruction(tx, arn, item.(map[string]any), &count)
			if err != nil {
				return err
			}
			if code != 0 {
				problems = append(problems, map[string]any{"causedBy": item, "code": code, "message": message})
			}
		}
		return nil
	})
	return map[string]any{"errors": problems}, err
}
