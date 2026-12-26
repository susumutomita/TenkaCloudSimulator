package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"unicode"
)

// AWS Mainframe Modernization application versions live in their own table,
// keyed by the ARN of the catalog application row, so deleting an
// application deletes its versions in the same transaction. Each row keeps
// the definition content the version was created with.
const m2Schema = `CREATE TABLE IF NOT EXISTS aws_m2_application_versions(
	application_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	version INTEGER NOT NULL CHECK(version >= 1),
	created TEXT NOT NULL,
	content TEXT NOT NULL CHECK(length(content) >= 1),
	description TEXT,
	PRIMARY KEY(application_arn, version))`

const (
	// m2MaxVersions is a simulator limit on the versions one application
	// keeps; the AWS Mainframe Modernization quotas page states none.
	m2MaxVersions = 25
	// m2DefaultPage is the simulator's page size when maxResults is omitted;
	// the pinned model documents no default.
	m2DefaultPage = 50
	// m2MaxHAInstances is the documented quota "Max Instances Per High
	// Availability Environment" (default 12, AWS General Reference, AWS
	// Mainframe Modernization endpoints and quotas).
	m2MaxHAInstances = 12
	// m2EnvironmentTokenLife is the documented lifetime of a CreateEnvironment
	// clientToken in seconds: "The token expires after one hour".
	m2EnvironmentTokenLife = 3600
)

// m2Wildcard authorizes CreateApplication and CreateEnvironment against "*":
// the service authorization reference lists no resource type for either.
func m2Wildcard(*request, string) string { return "*" }

// m2Text refuses control characters in a stored text member (a model pattern
// such as ^\S{1,80}$ does not, and SQLite stops at U+0000).
func m2Text(input map[string]any, member string) error {
	text, ok := input[member].(string)
	if !ok {
		return nil
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return invalid("%s must not contain control characters.", member)
		}
	}
	return nil
}

// m2Tags refuses tag keys that start with the reserved aws: prefix in any
// letter case. The model's TagKey pattern ^(?!aws:).+$ cannot be compiled by
// RE2, so the catalog does not apply it.
func m2Tags(input map[string]any, member string) error {
	tags, _ := input[member].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return invalid("Tag keys must not start with the reserved prefix aws:.")
		}
	}
	return nil
}

// m2TagResource validates TagResource.
func m2TagResource(input map[string]any) error { return m2Tags(input, "tags") }

// m2Definition applies the application definition union. Only inline JSON
// content is served: the simulator does not read definitions from Amazon S3.
// The content must be exactly one JSON object.
func m2Definition(input map[string]any) error {
	definition, ok := input["definition"].(map[string]any)
	if !ok {
		return nil
	}
	// Definition is a union: the decoder already refused none or both.
	if _, hasLocation := definition["s3Location"]; hasLocation {
		return invalid("The simulator does not read application definitions from Amazon S3; send the definition as content.")
	}
	content, _ := definition["content"].(string)
	decoder := json.NewDecoder(bytes.NewReader([]byte(content)))
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return invalid("The definition content must be a JSON object.")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return invalid("The definition content must be exactly one JSON object.")
	}
	return nil
}

// m2CreateApplication validates CreateApplication before authorization.
func m2CreateApplication(input map[string]any) error {
	if _, ok := input["kmsKeyId"]; ok {
		return invalid("The simulator does not encrypt applications with customer managed keys; omit kmsKeyId.")
	}
	if err := m2Text(input, "description"); err != nil {
		return err
	}
	if err := m2Tags(input, "tags"); err != nil {
		return err
	}
	return m2Definition(input)
}

// m2UpdateApplication validates UpdateApplication before authorization.
func m2UpdateApplication(input map[string]any) error {
	if err := m2Text(input, "description"); err != nil {
		return err
	}
	return m2Definition(input)
}

// m2NewVersion rotates the application version on every update and refuses a
// stale currentApplicationVersion.
func m2NewVersion(document, supplied map[string]any) error {
	current, _ := Number(supplied["currentApplicationVersion"])
	latest, _ := Number(document["applicationVersion"])
	if current != latest {
		return Failure("ConflictException", "The current application version is not the latest version of the application.")
	}
	next := int64(latest) + 1
	if next > m2MaxVersions {
		return invalid("The simulator keeps at most %d versions of an application.", m2MaxVersions)
	}
	document["applicationVersion"] = next
	document["latestVersion"] = map[string]any{"applicationVersion": next, "creationTime": document["updateTime"], "status": "Available"}
	delete(document, "updateTime")
	return nil
}

// m2ReadUpdate reads the batch sources of an update, after it refused one that
// could not become a version.
func m2ReadUpdate(q *request, app row, _ *row) error {
	if err := m2NewVersion(maps.Clone(app.Document), q.input); err != nil {
		return err
	}
	return q.m2Load(app.Document["engineType"])
}

var m2Days = map[string]int{"mon": 0, "tue": 1, "wed": 2, "thu": 3, "fri": 4, "sat": 5, "sun": 6}

// m2WindowPoint parses ddd:hh24:mi into minutes from Monday 00:00.
func m2WindowPoint(text string) (int, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return 0, false
	}
	day, ok := m2Days[strings.ToLower(parts[0])]
	hour, errHour := strconv.Atoi(parts[1])
	minute, errMinute := strconv.Atoi(parts[2])
	if !ok || errHour != nil || errMinute != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, false
	}
	return day*24*60 + hour*60 + minute, true
}

// m2Window applies the documented maintenance window format
// ddd:hh24:mi-ddd:hh24:mi, which must be less than 24 hours.
func m2Window(input map[string]any) error {
	window, ok := input["preferredMaintenanceWindow"].(string)
	if !ok {
		return nil
	}
	start, end, found := strings.Cut(window, "-")
	from, okFrom := m2WindowPoint(start)
	to, okTo := m2WindowPoint(end)
	if !found || !okFrom || !okTo {
		return invalid("The maintenance window must have the format ddd:hh24:mi-ddd:hh24:mi, for example sun:23:45-mon:00:15.")
	}
	length := (to - from + 7*24*60) % (7 * 24 * 60)
	if length == 0 || length >= 24*60 {
		return invalid("The maintenance window must be longer than zero and less than 24 hours.")
	}
	return nil
}

func m2Strings(value any) []string {
	var out []string
	items, _ := value.([]any)
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// UpdateEnvironment accepts engineVersion only during a maintenance window.
// The simulator has no scheduler and never forces a running application to stop.
func m2UpdateEnvironment(input map[string]any) error {
	if input["applyDuringMaintenanceWindow"] == true || input["engineVersion"] != nil || input["forceUpdate"] == true {
		return invalid("Scheduled changes, engine upgrades and forced updates are not supported.")
	}
	if input["instanceType"] == nil && input["desiredCapacity"] == nil && input["preferredMaintenanceWindow"] == nil {
		return invalid("Specify instanceType, desiredCapacity or preferredMaintenanceWindow.")
	}
	return m2Window(input)
}

func m2ResizeEnvironment(document, supplied map[string]any) error {
	value, sent := supplied["desiredCapacity"]
	if !sent {
		return nil
	}
	config, ok := document["highAvailabilityConfig"].(map[string]any)
	if !ok {
		return invalid("Changing desiredCapacity requires an existing high availability configuration.")
	}
	if err := m2CheckCapacity(value, 0); err != nil {
		return err
	}
	config["desiredCapacity"] = value
	return nil
}

// Creation requires a positive desired capacity. UpdateEnvironment also allows zero.
func m2CheckCapacity(value any, minimum int64) error {
	capacity, ok := Number(value)
	if !ok || capacity < float64(minimum) || capacity > 100 {
		return invalid("The desired capacity must be between %d and 100.", minimum)
	}
	if capacity > m2MaxHAInstances {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A high availability environment has at most %d instances.", m2MaxHAInstances)}
	}
	return nil
}

// m2CreateEnvironment validates CreateEnvironment before authorization.
func m2CreateEnvironment(input map[string]any) error {
	for _, member := range []string{"kmsKeyId", "storageConfigurations"} {
		if _, ok := input[member]; ok {
			return invalid("The simulator does not serve %s for runtime environments.", member)
		}
	}
	if _, ok := input["engineVersion"].(string); !ok {
		return invalid("The simulator has no engine version catalog; give engineVersion.")
	}
	for _, member := range []string{"subnetIds", "securityGroupIds"} {
		ids := m2Strings(input[member])
		if len(ids) == 0 {
			return invalid("The simulator does not choose a default VPC; give %s from the native EC2 store.", member)
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				return invalid("%s lists %s more than once.", member, id)
			}
			seen[id] = true
		}
	}
	if config, ok := input["highAvailabilityConfig"].(map[string]any); ok {
		if err := m2CheckCapacity(config["desiredCapacity"], 1); err != nil {
			return err
		}
	}
	if err := m2Window(input); err != nil {
		return err
	}
	if err := m2Text(input, "description"); err != nil {
		return err
	}
	return m2Tags(input, "tags")
}

// m2PassRole checks iam:PassRole on the role an application is created with,
// a dependent action of CreateApplication in the service authorization
// reference, and reads the batch sources of its definition.
func (q *request) m2PassRole(r row) error {
	if r.Kind != "application" {
		return nil
	}
	if role, ok := r.Document["roleArn"].(string); ok {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return err
		}
	}
	// A repeated client token answers with the application that it created,
	// whatever became of the sources in the bucket.
	var known bool
	if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_catalog_idempotency WHERE service='m2' AND region=? AND operation=? AND token=? AND created>?)",
		r.Region, q.op.Name, dataText(q.input["clientToken"]), q.now().Unix()-tokenLifetime("m2", q.op.Name)).Scan(&known); err != nil || known {
		return err
	}
	return q.m2Load(r.Document["engineType"])
}

// m2Created completes a new application or environment in the creating
// transaction: an application stores version 1 with its definition; an
// environment has an account-wide unique name and resolves its networking in
// the native EC2 store.
func (q *request) m2Created(tx *sql.Tx, r *row) error {
	switch r.Kind {
	case "application":
		definition, _ := q.input["definition"].(map[string]any)
		created, _ := r.Document["creationTime"].(string)
		content, _ := definition["content"].(string)
		if err := m2StoreVersion(tx, r.ARN, 1, created, content, r.Document["description"]); err != nil {
			return err
		}
		return q.m2StoreMembers(tx, r.ARN, 1, r.Document["engineType"])
	case "environment":
		var others int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_resources WHERE service='m2' AND kind='environment' AND name=? AND arn<>?", r.Name, r.ARN).Scan(&others); err != nil {
			return err
		}
		if others > 0 {
			return &fault{kind: "conflict", message: fmt.Sprintf("The environment name %s is already used in this account.", r.Name)}
		}
		if q.e.cfg.M2Network == nil {
			return invalid("The native EC2 store that runtime environments are checked against is not connected.")
		}
		vpc, err := q.e.cfg.M2Network(q.ctx, tx, q.region, m2Strings(r.Document["subnetIds"]), m2Strings(r.Document["securityGroupIds"]))
		if err != nil {
			return err
		}
		r.Document["vpcId"] = vpc
		r.Generation = 1
		if err := updateRow(tx, *r); err != nil {
			return err
		}
		r.Generation = 2
	}
	return nil
}

// m2Versioned stores the version an UpdateApplication creates: the new
// definition, or the latest stored version's definition when the request
// changes only the description.
func (q *request) m2Versioned(tx *sql.Tx, r row) error {
	version, _ := Number(r.Document["applicationVersion"])
	latest, _ := r.Document["latestVersion"].(map[string]any)
	content := ""
	if definition, ok := q.input["definition"].(map[string]any); ok {
		content, _ = definition["content"].(string)
	} else {
		err := tx.QueryRowContext(q.ctx, "SELECT content FROM aws_m2_application_versions WHERE application_arn=? AND version=?", r.ARN, int64(version)-1).Scan(&content)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("The previous version of this application was stored by an earlier simulator release without its definition; give a definition.")
		}
		if err != nil {
			return err
		}
	}
	created, _ := latest["creationTime"].(string)
	if err := m2StoreVersion(tx, r.ARN, int64(version), created, content, r.Document["description"]); err != nil {
		return err
	}
	return q.m2StoreMembers(tx, r.ARN, int64(version), r.Document["engineType"])
}

func m2StoreVersion(tx *sql.Tx, arn string, version int64, created, content string, description any) error {
	return exactlyOne(tx.Exec("INSERT INTO aws_m2_application_versions VALUES(?,?,?,?,?)", arn, version, created, content, description))
}

// m2Authorize authorizes the request on the ARN of the application named by
// applicationId before anything about it is read, so a denied caller learns
// nothing. It runs outside any transaction: the authorizer reads the store,
// which has one connection.
func (q *request) m2Authorize() (string, error) {
	id, _ := q.input["applicationId"].(string)
	arn := q.formatARN(q.b.spec.resource("application"), id, "", nil)
	return arn, q.authorize(arn)
}

// m2Application reads the authorized application in this Region.
func (q *request) m2Application(db querier, arn string) (row, error) {
	r, err := findARN(db, "m2", arn)
	if errors.Is(err, sql.ErrNoRows) {
		id, _ := q.input["applicationId"].(string)
		return r, &fault{kind: "notfound", message: fmt.Sprintf("The application %s does not exist in this Region.", id)}
	}
	return r, err
}

// m2Read runs a read in one read-only transaction, so an application and its
// versions are seen together.
func (q *request) m2Read(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

type m2Version struct {
	Version     int64
	Created     string
	Content     string
	Description sql.NullString
}

// m2ListApplicationVersions lists the stored versions of an application in
// version order.
func m2ListApplicationVersions(q *request) (map[string]any, error) {
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		n, err := strconv.ParseInt(token, 10, 64)
		if err != nil || n < 1 || strconv.FormatInt(n, 10) != token {
			return nil, invalid("The nextToken was not returned by ListApplicationVersions.")
		}
		after = n
	}
	size := int64(m2DefaultPage)
	if n, ok := Number(q.input["maxResults"]); ok {
		size = int64(n)
	}
	arn, err := q.m2Authorize()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.m2Read(func(tx *sql.Tx) error {
		app, err := q.m2Application(tx, arn)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT version, created FROM aws_m2_application_versions WHERE application_arn=? AND version>? ORDER BY version LIMIT ?", app.ARN, after, size+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []any{}
		last := int64(0)
		for rows.Next() {
			var v m2Version
			if err := rows.Scan(&v.Version, &v.Created); err != nil {
				return err
			}
			if int64(len(items)) == size {
				out = map[string]any{"nextToken": strconv.FormatInt(last, 10)}
				break
			}
			items = append(items, map[string]any{"applicationVersion": v.Version, "creationTime": v.Created, "status": "Available"})
			last = v.Version
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if out == nil {
			out = map[string]any{}
		}
		out["applicationVersions"] = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.m2Project(out)
}

// m2GetApplicationVersion returns one stored version with its definition.
func m2GetApplicationVersion(q *request) (map[string]any, error) {
	number, _ := Number(q.input["applicationVersion"])
	arn, err := q.m2Authorize()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.m2Read(func(tx *sql.Tx) error {
		app, err := q.m2Application(tx, arn)
		if err != nil {
			return err
		}
		var v m2Version
		err = tx.QueryRowContext(q.ctx, "SELECT version, created, content, description FROM aws_m2_application_versions WHERE application_arn=? AND version=?", app.ARN, int64(number)).Scan(&v.Version, &v.Created, &v.Content, &v.Description)
		if errors.Is(err, sql.ErrNoRows) {
			latest, _ := Number(app.Document["applicationVersion"])
			if number <= latest {
				return &fault{kind: "notfound", message: fmt.Sprintf("Version %d of application %s was created by an earlier simulator release, which did not keep its definition.", int64(number), app.ID)}
			}
			return &fault{kind: "notfound", message: fmt.Sprintf("Version %d of application %s does not exist.", int64(number), app.ID)}
		}
		if err != nil {
			return err
		}
		out = map[string]any{"applicationVersion": v.Version, "creationTime": v.Created, "definitionContent": v.Content, "name": app.Name, "status": "Available"}
		if v.Description.Valid {
			out["description"] = v.Description.String
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.m2Project(out)
}

// m2Project passes a native output through the official output shape.
func (q *request) m2Project(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode AWS Mainframe Modernization output")
	}
	return out.(map[string]any), nil
}
