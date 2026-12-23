package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Application versions of AWS Resilience Hub. An application has at most one
// draft template, the JSON topology PutDraftAppVersionTemplate stored, and
// the published versions PublishAppVersion copied from it. Identifier 0 is
// the draft; published versions count from 1 and are never changed. Nothing
// resolves or imports the resources a template names. The column checks keep a
// value of another type out of the table, so the time filter of
// ListAppVersions never compares, and silently skips, a malformed row. An
// assessment is a row of the catalog table, so the tag operations reach it by
// ARN; the trigger removes it with its application in the deleting
// transaction.
const rhSchema = `
CREATE TABLE IF NOT EXISTS aws_resiliencehub_versions(
	app TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	identifier INTEGER NOT NULL CHECK(typeof(identifier) = 'integer' AND identifier >= 0),
	version_name TEXT,
	created_ms INTEGER NOT NULL CHECK(typeof(created_ms) = 'integer'),
	template TEXT NOT NULL CHECK(typeof(template) = 'text'),
	PRIMARY KEY(app, identifier));
CREATE TRIGGER IF NOT EXISTS aws_resiliencehub_app_assessments AFTER DELETE ON aws_catalog_resources
	WHEN old.service='resiliencehub' AND old.kind='app' BEGIN
	DELETE FROM aws_catalog_resources WHERE service='resiliencehub' AND kind='assessment' AND json_extract(document,'$.appArn')=old.arn; END;
`

const (
	// Service quotas of the "AWS Resilience Hub endpoints and quotas" page.
	rhTemplateBytes         = 51200
	rhResources             = 400
	rhComponents            = 200
	rhComponentsPerResource = 5
	// Simulator limits; AWS documents no quota for either.
	rhPublishedVersions = 100
	rhTemplateBudget    = 32 << 20
	rhDefaultPage       = 100
)

const (
	rhDraft   = "draft"
	rhRelease = "release"
)

// rhARN is the model's Arn pattern. Go's regexp refuses a repeat count above
// 1000, so the catalog drops the model pattern whole; here its final
// {0,1023} is written as {0,1000} followed by {0,23}, which matches the same
// strings.
var rhARN = regexp.MustCompile(`^arn:(aws|aws-cn|aws-iso|aws-iso-[a-z]{1}|aws-us-gov):[A-Za-z0-9][A-Za-z0-9_/.-]{0,62}:([a-z]{2}-((iso[a-z]{0,1}-)|(gov-)){0,1}[a-z]+-[0-9]):[0-9]{12}:[A-Za-z0-9/][A-Za-z0-9:_/+.-]{0,1000}[A-Za-z0-9:_/+.-]{0,23}$`)

// rhARNMembers are the input members of the bound operations whose shape is Arn.
var rhARNMembers = []string{"appArn", "assessmentArn", "awsApplicationArn", "policyArn", "resourceArn"}

// rhARNs validates every Arn member of a request before authorization and
// lookup, then runs the operation's own check. Without it a name or any other
// text would reach the lookup, which also matches stored names.
func rhARNs(next func(map[string]any) error) func(map[string]any) error {
	return func(input map[string]any) error {
		for _, member := range rhARNMembers {
			if text, sent := input[member].(string); sent && !rhARN.MatchString(text) {
				return invalid("%s must be an Amazon Resource Name.", member)
			}
		}
		subscriptions, _ := input["eventSubscriptions"].([]any)
		for _, item := range subscriptions {
			subscription, _ := item.(map[string]any)
			if text, sent := subscription["snsTopicArn"].(string); sent && !rhARN.MatchString(text) {
				return invalid("snsTopicArn must be an Amazon Resource Name.")
			}
		}
		if next == nil {
			return nil
		}
		return next(input)
	}
}

// rhPassRole runs CreateApp and UpdateApp. The service authorization
// reference lists iam:PassRole beside both, for the invoker role a RoleBased
// permission model hands to the service; it is checked on that role before
// anything is looked up or stored.
func rhPassRole(q *request) (map[string]any, error) {
	model, _ := q.input["permissionModel"].(map[string]any)
	if role, named := model["invokerRoleName"].(string); named {
		if err := q.authorizeAction("iam:PassRole", "arn:aws:iam::"+q.e.cfg.Account+":role/"+role); err != nil {
			return nil, err
		}
	}
	return q.executeKind()
}

// rhAppDefaults reports the documented default of a member the caller left
// out. It is applied to the answer only, so rows of the previous release,
// which stored no default, read the same way.
func rhAppDefaults(document map[string]any) {
	if _, set := document["assessmentSchedule"]; !set {
		document["assessmentSchedule"] = "Disabled"
	}
}

var errRHJSON = invalid("appTemplateBody must be exactly one JSON value without repeated object keys.")

// rhDecode reads one JSON value and refuses repeated keys, which
// encoding/json would otherwise resolve silently, and anything after the
// value. Numbers stay exact.
func rhDecode(body string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	value, err := rhValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errRHJSON
	}
	return value, nil
}

func rhValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, errRHJSON
	}
	switch token {
	case json.Delim('{'):
		object := map[string]any{}
		for decoder.More() {
			key, err := decoder.Token()
			name, isText := key.(string)
			if err != nil || !isText {
				return nil, errRHJSON
			}
			if _, repeated := object[name]; repeated {
				return nil, errRHJSON
			}
			if object[name], err = rhValue(decoder); err != nil {
				return nil, err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return nil, errRHJSON
		}
		return object, nil
	case json.Delim('['):
		list := []any{}
		for decoder.More() {
			item, err := rhValue(decoder)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
		}
		if _, err := decoder.Token(); err != nil {
			return nil, errRHJSON
		}
		return list, nil
	}
	return token, nil
}

// rhMembers returns the object at where and refuses members the documented
// template structure does not list.
func rhMembers(value any, where string, allowed ...string) (map[string]any, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, invalid("%s of appTemplateBody must be a JSON object.", where)
	}
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if !slices.Contains(allowed, name) {
			return nil, invalid("%s of appTemplateBody has the unsupported member %q.", where, name)
		}
	}
	return object, nil
}

func rhList(object map[string]any, name, where string, most int) ([]any, error) {
	value, sent := object[name]
	if !sent {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, invalid("%s of appTemplateBody must be an array.", where)
	}
	if len(list) > most {
		return nil, invalid("%s of appTemplateBody holds %d items; the quota is %d.", where, len(list), most)
	}
	return list, nil
}

func rhRequiredText(object map[string]any, name, where string) (string, error) {
	text, ok := object[name].(string)
	if !ok || text == "" {
		return "", invalid("%s.%s of appTemplateBody must be a non-empty string.", where, name)
	}
	return text, nil
}

// rhAdditionalInfo accepts the documented key-value mapping: each value is a
// string, as the template documentation shows, or a list of strings, as the
// AdditionalInfoMap shape of the API has it.
func rhAdditionalInfo(object map[string]any, where string) error {
	value, sent := object["additionalInfo"]
	if !sent {
		return nil
	}
	info, ok := value.(map[string]any)
	if !ok {
		return invalid("%s.additionalInfo of appTemplateBody must be a JSON object.", where)
	}
	for _, key := range slices.Sorted(maps.Keys(info)) {
		items, isList := info[key].([]any)
		if !isList {
			items = []any{info[key]}
		}
		for _, item := range items {
			if _, isText := item.(string); !isText {
				return invalid("%s.additionalInfo.%s of appTemplateBody must be a string or a list of strings.", where, key)
			}
		}
	}
	return nil
}

var rhSources = []string{"logicalStackName", "resourceGroupName", "terraformSourceName", "eksSourceName"}

// rhLogicalID checks a logical resource identifier. An excluded resource may
// name only one source, as the documentation of excludedResources states.
func rhLogicalID(value any, where string, oneSource bool) error {
	id, err := rhMembers(value, where, append([]string{"identifier"}, rhSources...)...)
	if err != nil {
		return err
	}
	if _, err := rhRequiredText(id, "identifier", where); err != nil {
		return err
	}
	named := 0
	for _, source := range rhSources {
		switch text := id[source].(type) {
		case nil:
		case string:
			if text != "" {
				named++
			}
		default:
			return invalid("%s.%s of appTemplateBody must be a string or null.", where, source)
		}
	}
	if oneSource && named > 1 {
		return invalid("%s of appTemplateBody may name only one of %s.", where, strings.Join(rhSources, ", "))
	}
	return nil
}

// rhTemplateCheck validates the template of PutDraftAppVersionTemplate before
// authorization. It sees only the request.
func rhTemplateCheck(input map[string]any) error {
	body := dataText(input["appTemplateBody"])
	if len(body) > rhTemplateBytes {
		return invalid("appTemplateBody is %d bytes; the template size quota is %d bytes.", len(body), rhTemplateBytes)
	}
	root, err := rhDecode(body)
	if err != nil {
		return err
	}
	template, err := rhMembers(root, "The root", "resources", "appComponents", "excludedResources", "version", "additionalInfo")
	if err != nil {
		return err
	}
	resources, err := rhList(template, "resources", "resources", rhResources)
	if err != nil {
		return err
	}
	for i, item := range resources {
		where := fmt.Sprintf("resources[%d]", i)
		resource, err := rhMembers(item, where, "logicalResourceId", "type", "name", "additionalInfo")
		if err != nil {
			return err
		}
		if err := rhLogicalID(resource["logicalResourceId"], where+".logicalResourceId", false); err != nil {
			return err
		}
		for _, name := range []string{"type", "name"} {
			if _, err := rhRequiredText(resource, name, where); err != nil {
				return err
			}
		}
		if err := rhAdditionalInfo(resource, where); err != nil {
			return err
		}
	}
	components, err := rhList(template, "appComponents", "appComponents", rhComponents)
	if err != nil {
		return err
	}
	memberships := map[string]int{}
	for i, item := range components {
		where := fmt.Sprintf("appComponents[%d]", i)
		component, err := rhMembers(item, where, "name", "type", "resourceNames", "additionalInfo")
		if err != nil {
			return err
		}
		for _, name := range []string{"name", "type"} {
			if _, err := rhRequiredText(component, name, where); err != nil {
				return err
			}
		}
		names, err := rhList(component, "resourceNames", where+".resourceNames", rhResources)
		if err != nil {
			return err
		}
		listed := map[string]bool{}
		for _, item := range names {
			name, ok := item.(string)
			if !ok || name == "" {
				return invalid("%s.resourceNames of appTemplateBody must hold non-empty strings.", where)
			}
			if !listed[name] {
				listed[name] = true
				memberships[name]++
			}
		}
		if err := rhAdditionalInfo(component, where); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(memberships)) {
		if memberships[name] > rhComponentsPerResource {
			return invalid("Resource %q of appTemplateBody belongs to %d Application Components; the quota is %d.", name, memberships[name], rhComponentsPerResource)
		}
	}
	if value, sent := template["excludedResources"]; sent {
		excluded, err := rhMembers(value, "excludedResources", "logicalResourceIds")
		if err != nil {
			return err
		}
		ids, err := rhList(excluded, "logicalResourceIds", "excludedResources.logicalResourceIds", rhResources)
		if err != nil {
			return err
		}
		for i, id := range ids {
			if err := rhLogicalID(id, fmt.Sprintf("excludedResources.logicalResourceIds[%d]", i), true); err != nil {
				return err
			}
		}
	}
	if value, sent := template["version"]; sent {
		if _, isNumber := value.(json.Number); !isNumber {
			return invalid("version of appTemplateBody must be a number.")
		}
	}
	return rhAdditionalInfo(template, "The root")
}

func (q *request) rhOutput(document map[string]any) map[string]any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, document, 0)
	out, _ := projected.(map[string]any)
	return out
}

// rhLive requires, inside the write transaction, that the application the
// request was authorized for is still stored. Application ARNs are never
// reused, so the ARN and the creation sequence name exactly that row.
func (q *request) rhLive(tx *sql.Tx, app row) error {
	var present int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND arn=? AND seq=?", app.Service, app.ARN, app.Seq).Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		return q.missingResource("app", app.ARN, "The app "+app.ARN+" does not exist.")
	}
	return nil
}

// rhWithinBudget bounds the bytes of all stored templates after a write, in
// its transaction, so the write rolls back when it does not fit.
func (q *request) rhWithinBudget(tx *sql.Tx) error {
	var total int64
	if err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(sum(length(CAST(template AS BLOB))), 0) FROM aws_resiliencehub_versions").Scan(&total); err != nil {
		return err
	}
	if total > rhTemplateBudget {
		return invalid("The simulator stores at most %d bytes of application templates across all applications.", rhTemplateBudget)
	}
	return nil
}

func rhPutDraftTemplate(q *request) (map[string]any, error) {
	app, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if err := q.rhLive(tx, app); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_resiliencehub_versions(app, identifier, created_ms, template) VALUES(?, 0, ?, ?)
			ON CONFLICT(app, identifier) DO UPDATE SET created_ms=excluded.created_ms, template=excluded.template`,
			app.ARN, q.now().UnixMilli(), dataText(q.input["appTemplateBody"])); err != nil {
			return err
		}
		return q.rhWithinBudget(tx)
	}); err != nil {
		return nil, err
	}
	return q.rhOutput(map[string]any{"appArn": app.ARN, "appVersion": rhDraft}), nil
}

func rhPublishVersion(q *request) (map[string]any, error) {
	app, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	out := map[string]any{"appArn": app.ARN, "appVersion": rhRelease}
	var name any
	if text, sent := q.input["versionName"].(string); sent {
		name, out["versionName"] = text, text
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if err := q.rhLive(tx, app); err != nil {
			return err
		}
		// The draft and the next identifier are read in the transaction that
		// writes the version, so concurrent publishes cannot share either.
		var template string
		err := tx.QueryRowContext(q.ctx, "SELECT template FROM aws_resiliencehub_versions WHERE app=? AND identifier=0", app.ARN).Scan(&template)
		if errors.Is(err, sql.ErrNoRows) {
			return invalid("The app has no draft template to publish; store one with PutDraftAppVersionTemplate first.")
		}
		if err != nil {
			return err
		}
		var latest int64
		if err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(max(identifier), 0) FROM aws_resiliencehub_versions WHERE app=?", app.ARN).Scan(&latest); err != nil {
			return err
		}
		if latest >= rhPublishedVersions {
			return invalid("The simulator keeps at most %d published versions per app.", rhPublishedVersions)
		}
		out["identifier"] = latest + 1
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_resiliencehub_versions(app, identifier, version_name, created_ms, template) VALUES(?,?,?,?,?)",
			app.ARN, latest+1, name, q.now().UnixMilli(), template); err != nil {
			return err
		}
		return q.rhWithinBudget(tx)
	}); err != nil {
		return nil, err
	}
	return q.rhOutput(out), nil
}

// rhPublishedNumber reads the decimal identifier of a published version, the
// form ListAppVersions gives a superseded version. "0", signs and leading
// zeros name nothing, so the draft row is reachable only as "draft".
func rhPublishedNumber(version string) (int64, bool) {
	n, err := strconv.ParseInt(version, 10, 64)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == version
}

// rhStored is one stored version; the draft has identifier 0 and no name.
type rhStored struct {
	identifier     int64
	name, template string
}

// rhVersion reads the version an appVersion names: draft, release (the latest
// published version) or the decimal identifier of a published version.
func rhVersion(db querier, app, version string) (rhStored, error) {
	var stored rhStored
	where, number := "identifier=?", int64(0)
	n, numbered := rhPublishedNumber(version)
	if numbered {
		number = n
	} else if version == rhRelease {
		where = "identifier>?"
	}
	err := sql.ErrNoRows
	if numbered || version == rhRelease || version == rhDraft {
		err = db.QueryRow("SELECT identifier, COALESCE(version_name, ''), template FROM aws_resiliencehub_versions WHERE app=? AND "+where+" ORDER BY identifier DESC LIMIT 1", app, number).Scan(&stored.identifier, &stored.name, &stored.template)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return stored, &fault{kind: "notfound", message: "The app has no " + version + " version template."}
	}
	return stored, err
}

func rhDescribeTemplate(q *request) (map[string]any, error) {
	app, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	version := dataText(q.input["appVersion"])
	stored, err := rhVersion(mskReader{q.ctx, q.e.store.db}, app.ARN, version)
	if err != nil {
		return nil, err
	}
	return q.rhOutput(map[string]any{"appArn": app.ARN, "appVersion": version, "appTemplateBody": stored.template}), nil
}

// rhPage reads the page members of a list request: its size, and the position
// its token continues after within the scope the list covers.
func (q *request) rhPage(scope string) (limit int, after int64, err error) {
	limit = rhDefaultPage
	if n, sent := q.input["maxResults"].(int64); sent {
		limit = int(n)
	}
	if token, sent := q.input["nextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok || after > math.MaxInt32 {
			return 0, 0, invalid("The nextToken does not belong to this %s request.", q.op.Name)
		}
	}
	return limit, after, nil
}

func rhListVersions(q *request) (map[string]any, error) {
	app, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	// Stored times have millisecond precision; a finer bound is truncated to
	// it, so a returned creationTime selects its own version as either bound.
	from, until := int64(0), int64(1<<62)
	if t, sent := q.input["startTime"].(time.Time); sent {
		from = t.Truncate(time.Millisecond).UnixMilli()
	}
	if t, sent := q.input["endTime"].(time.Time); sent {
		until = t.Truncate(time.Millisecond).UnixMilli()
	}
	scope := fmt.Sprintf("%s\x00%d\x00%d", app.ARN, from, until)
	limit, after, err := q.rhPage(scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT identifier, version_name, created_ms,
		(SELECT max(identifier) FROM aws_resiliencehub_versions WHERE app=?1)
		FROM aws_resiliencehub_versions WHERE app=?1 AND identifier>?2 AND created_ms>=?3 AND created_ms<=?4 ORDER BY identifier LIMIT ?5`,
		app.ARN, after, from, until, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions, out := []any{}, map[string]any{}
	for rows.Next() {
		var identifier, created, latest int64
		var name sql.NullString
		if err := rows.Scan(&identifier, &name, &created, &latest); err != nil {
			return nil, err
		}
		if len(versions) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		item := map[string]any{"appVersion": strconv.FormatInt(identifier, 10), "identifier": identifier, "creationTime": time.UnixMilli(created).UTC()}
		if identifier == latest {
			item["appVersion"] = rhRelease
		}
		if name.Valid {
			item["versionName"] = name.String
		}
		versions, after = append(versions, item), identifier
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["appVersions"] = versions
	return q.rhOutput(out), nil
}
