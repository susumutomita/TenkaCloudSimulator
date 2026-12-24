package catalog

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// A landing zone is a governance record of the catalog store. The simulator
// sets up none of the accounts, stacks, roles or service integrations a
// manifest asks for, so what an operation may claim follows from the manifest
// alone: a landing zone that asks for nothing is ACTIVE and its operation
// SUCCEEDED; any other one is FAILED, and the operation names the missing parts.

// ctNewestLandingZone is the newest version with a published manifest schema.
const ctNewestLandingZone = "4.0"

var ctLandingZone = &Resource{
	Kind: "landingZone", Shape: "LandingZoneDetail", Summary: "LandingZoneSummary",
	ARN:       "arn:{partition}:controltower:{region}:{account}:landingzone/{id}",
	ARNMember: "arn", ID: "alnum:16", IdentityOnly: true, Limit: 1, TagOnCreate: "TagResource",
	// Version 4.0 needs no manifest; the output requires one.
	Generate:    map[string]any{"manifest": map[string]any{}},
	CheckCreate: ctLandingZoneAllowed,
	ProjectResponse: func(document map[string]any) {
		document["status"], document["latestAvailableVersion"] = "ACTIVE", ctNewestLandingZone
		if ctLandingZoneFailure(document) != "" {
			document["status"] = "FAILED"
		}
	},
}

var ctLandingZoneOps = []Op{
	{Name: "CreateLandingZone", Kind: Create, Resource: "landingZone", Record: ctRecordLandingZone,
		AuthorizeResource: func(*request, string) string { return "*" },
		Check:             func(input map[string]any) error { return ctLandingZoneValid(input, nil) }},
	{Name: "GetLandingZone", Kind: Read, Resource: "landingZone", Lookup: "landingZoneIdentifier"},
	{Name: "ListLandingZones", Kind: List, Resource: "landingZone", Described: true, Handle: ctListLandingZones},
	{Name: "UpdateLandingZone", Kind: Update, Resource: "landingZone", Lookup: "landingZoneIdentifier", Record: ctRecordLandingZone,
		Fields: []string{"version", "remediationTypes", "manifest"}, Merged: ctLandingZoneValid, CheckReplacement: ctLandingZoneNotOlder},
	{Name: "DeleteLandingZone", Kind: Delete, Resource: "landingZone", Lookup: "landingZoneIdentifier", Record: ctRecordLandingZone},
	{Name: "GetLandingZoneOperation", Kind: Native, Handle: ctFinishedOperation(ctZoneHistory, "operationDetails")},
	{Name: "ListLandingZoneOperations", Kind: Native, Handle: ctListLandingZoneOperations},
}

// ctManifestParts are the definitions that both published manifest schemas
// share (https://docs.aws.amazon.com/controltower/latest/userguide/landing-zone-schemas.html).
// Their "if enabled then required" rules are written as "Off or required".
const ctManifestParts = `{"type":"object","additionalProperties":false,"definitions":{
"Account":{"type":"string","pattern":"^[0-9]{12}$"},
"Key":{"type":"string","minLength":1,"maxLength":2048},
"Switch":{"type":"boolean"},
"Off":{"required":["enabled"],"properties":{"enabled":{"enum":[false]}}},
"Regions":{"type":"array","items":{"type":"string","minLength":1,"maxLength":24,"pattern":"^[a-z]{2}-[a-z-]*-[0-9]$"}},
"Bucket":{"type":"object","additionalProperties":false,"properties":{"retentionDays":{"type":"number","minimum":1}}},
"Owner":{"type":"object","additionalProperties":false,"required":["accountId"],"properties":{"accountId":{"$ref":"#/definitions/Account"}}},
"BackupSettings":{"type":"object","additionalProperties":false,"required":["backupAdmin","centralBackup","kmsKeyArn"],
 "properties":{"backupAdmin":{"$ref":"#/definitions/Owner"},"centralBackup":{"$ref":"#/definitions/Owner"},"kmsKeyArn":{"$ref":"#/definitions/Key"}}},
"Backup":{"type":"object","additionalProperties":false,"anyOf":[{"$ref":"#/definitions/Off"},{"required":["configurations"]}],
 "properties":{"configurations":{"$ref":"#/definitions/BackupSettings"},"enabled":{"$ref":"#/definitions/Switch"}}},
"AccessManagement":{"type":"object","additionalProperties":false,"required":["enabled"],"properties":{"enabled":{"$ref":"#/definitions/Switch"}}},`

// Versions 3.1, 3.2 and 3.3 publish the same schema.
const ctManifest3 = ctManifestParts + `
"Logs":{"type":"object","additionalProperties":false,"properties":{"accessLoggingBucket":{"$ref":"#/definitions/Bucket"},
 "loggingBucket":{"$ref":"#/definitions/Bucket"},"kmsKeyArn":{"$ref":"#/definitions/Key"}}},
"Unit":{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","minLength":1,"maxLength":120}}}},
"required":["centralizedLogging","organizationStructure","securityRoles"],"properties":{
"accessManagement":{"$ref":"#/definitions/AccessManagement"},"backup":{"$ref":"#/definitions/Backup"},"governedRegions":{"$ref":"#/definitions/Regions"},
"centralizedLogging":{"type":"object","additionalProperties":false,"required":["accountId"],"properties":{
 "accountId":{"$ref":"#/definitions/Account"},"configurations":{"$ref":"#/definitions/Logs"},"enabled":{"$ref":"#/definitions/Switch"}}},
"organizationStructure":{"type":"object","additionalProperties":false,"required":["security"],"properties":{
 "sandbox":{"$ref":"#/definitions/Unit"},"security":{"$ref":"#/definitions/Unit"}}},
"securityRoles":{"$ref":"#/definitions/Owner"}}}`

// customLoggingBucket and its exclusion come from the launch guide
// (https://docs.aws.amazon.com/controltower/latest/userguide/lz-api-launch.html).
const ctManifest4 = ctManifestParts + `
"Logs":{"type":"object","additionalProperties":false,"properties":{"accessLoggingBucket":{"$ref":"#/definitions/Bucket"},
 "loggingBucket":{"$ref":"#/definitions/Bucket"},"kmsKeyArn":{"$ref":"#/definitions/Key"},
 "customLoggingBucket":{"type":"object","additionalProperties":false,"required":["bucketArn","bucketAccountId"],
  "properties":{"bucketArn":{"type":"string","pattern":"^arn:aws:s3:::[a-z0-9.-]{3,63}$"},"bucketAccountId":{"$ref":"#/definitions/Account"}}}},
 "not":{"required":["customLoggingBucket"],"anyOf":[{"required":["loggingBucket"]},{"required":["accessLoggingBucket"]}]}},
"Logging":{"type":"object","additionalProperties":false,"required":["enabled"],"anyOf":[{"$ref":"#/definitions/Off"},{"required":["accountId"]}],"properties":{
 "accountId":{"$ref":"#/definitions/Account"},"configurations":{"$ref":"#/definitions/Logs"},"enabled":{"$ref":"#/definitions/Switch"}}}},
"properties":{
"accessManagement":{"$ref":"#/definitions/AccessManagement"},"governedRegions":{"$ref":"#/definitions/Regions"},
"backup":{"$ref":"#/definitions/Backup","required":["enabled"]},
"centralizedLogging":{"$ref":"#/definitions/Logging"},"config":{"$ref":"#/definitions/Logging"},
"securityRoles":{"type":"object","additionalProperties":false,"required":["enabled"],"anyOf":[{"$ref":"#/definitions/Off"},{"required":["accountId"]}],
 "properties":{"accountId":{"$ref":"#/definitions/Account"},"enabled":{"$ref":"#/definitions/Switch"}}}}}`

// ctVersion is a served landing zone version: the schema of its manifest and
// the newest version of AWSControlTowerBaseline it works with
// (https://docs.aws.amazon.com/controltower/latest/userguide/table-of-baselines.html).
type ctVersion struct {
	manifest *acSchema
	baseline string
}

var ctVersions = func() map[string]ctVersion {
	compile := func(text string) *acSchema {
		schema, err := acCompileSchema(text)
		if err != nil {
			panic(err)
		}
		return schema
	}
	three := compile(ctManifest3)
	return map[string]ctVersion{"3.1": {three, "3.0"}, "3.2": {three, "4.0"}, "3.3": {three, "4.0"}, ctNewestLandingZone: {compile(ctManifest4), "5.0"}}
}()

// ctManifestReasons words the two combined rules of the schemas above.
var ctManifestReasons = map[string]string{
	"anyOf": "an enabled part needs its accountId, and backup its configurations",
	"not":   "customLoggingBucket cannot be combined with loggingBucket or accessLoggingBucket",
}

// ctDeploys reports whether AWS would set up the named part of a valid
// manifest: any part but the list of governed Regions, unless its flag is
// off. The backup part of version 3 is the only one that is off by default.
func ctDeploys(manifest map[string]any, name string) bool {
	part, ok := manifest[name].(map[string]any)
	enabled, given := part["enabled"].(bool)
	return ok && (enabled || !given && name != "backup")
}

// ctLandingZoneFailure says what the landing zone asks for and does not have,
// or nothing when its manifest asks for no deployment.
func ctLandingZoneFailure(document map[string]any) string {
	manifest, _ := document["manifest"].(map[string]any)
	var parts []string
	for name := range manifest {
		if ctDeploys(manifest, name) {
			parts = append(parts, name)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return "The simulator deploys no accounts, stacks or service integrations, so these parts of the manifest were not set up: " +
		strings.Join(parts, ", ") + ". The landing zone is stored as a record only."
}

// ctLandingZoneValid checks the version and manifest of a new landing zone or
// of the document an update leaves behind.
func ctLandingZoneValid(document, _ map[string]any) error {
	version, _ := document["version"].(string)
	schema := ctVersions[version].manifest
	if schema == nil {
		return Failure("ValidationException", "The simulator serves the landing zone versions whose manifest schema AWS publishes: 3.1, 3.2, 3.3 and 4.0.")
	}
	raw, given := document["manifest"]
	if !given {
		if version == ctNewestLandingZone {
			return nil
		}
		return Failure("ValidationException", "Landing zone version "+version+" requires a manifest.")
	}
	var problems []string
	for _, v := range schema.validate(raw) {
		reason := v.Reason
		if text, combined := ctManifestReasons[v.Constraint]; combined {
			reason = text
		}
		problems = append(problems, v.Location+": "+reason)
	}
	if len(problems) > 0 {
		return Failure("ValidationException", "The manifest does not match the schema of landing zone version "+version+": "+strings.Join(problems, "; ")+".")
	}
	if version != ctNewestLandingZone {
		return nil
	}
	manifest := raw.(map[string]any)
	for _, need := range [][2]string{{"securityRoles", "config"}, {"accessManagement", "securityRoles"}, {"backup", "securityRoles"}} {
		if ctDeploys(manifest, need[0]) && !ctDeploys(manifest, need[1]) {
			return Failure("ValidationException", fmt.Sprintf("The manifest enables %s, which requires %s to be enabled too.", need[0], need[1]))
		}
	}
	return nil
}

// ctLandingZoneNotOlder refuses a downgrade. Every served version has one
// digit on each side of the point, so text order is version order.
func ctLandingZoneNotOlder(previous, next map[string]any) error {
	if fmt.Sprint(next["version"]) < fmt.Sprint(previous["version"]) {
		return Failure("ValidationException", fmt.Sprintf("A landing zone cannot return from version %v to version %v.", previous["version"], next["version"]))
	}
	return nil
}

// ctLandingZoneAllowed requires an organization managed by this account and
// keeps the one landing zone an account has, whatever its home Region.
func ctLandingZoneAllowed(tx querier, r row) error {
	var managed, exists bool
	account := strings.Split(r.ARN, ":")[4]
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_org_directory WHERE management=?), EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service=? AND kind=?)`,
		account, r.Service, r.Kind).Scan(&managed, &exists); err != nil {
		return err
	}
	if !managed {
		return Failure("ValidationException", "A landing zone needs an AWS Organizations organization whose management account is "+account+".")
	}
	if exists {
		return &fault{kind: "conflict", code: "ConflictException", message: "This account already has a landing zone; an account has one, in its home Region."}
	}
	return nil
}

// ctRecordLandingZone stores the finished operation of a landing zone write in
// the transaction of that write. The enabled baselines go with their landing
// zone: AWS deletes its records of the organizational units it governed.
func ctRecordLandingZone(q *request, tx *sql.Tx, r *row) error {
	failure := ""
	if q.op.Kind != Delete {
		failure = ctLandingZoneFailure(r.Document)
	} else if err := deleteChildren(tx, r.Service, r.Region, "", []string{ctEnabledBaseline.Kind}); err != nil {
		return err
	}
	id, err := q.ctKeepOperation(tx, ctZoneHistory, "type, failure", strings.ToUpper(string(q.op.Kind)), failure)
	r.Document["operationIdentifier"] = id
	return err
}

// ctListLandingZones answers from every Region: AWS returns the one landing
// zone of the account whatever its home Region is.
func ctListLandingZones(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := listKind(mskReader{q.ctx, q.e.store.db}, q.b.spec.Model, "landingZone")
	if err != nil {
		return nil, err
	}
	items := []ctItem{}
	for _, r := range rows {
		items = append(items, ctItem{seq: r.Seq, value: map[string]any{"arn": r.ARN}})
	}
	out := map[string]any{}
	if err := q.ctPage(items, "", "landingZones", "nextToken", "maxResults", 1, false, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}

// Tables of finished operations with the columns type and failure.
const (
	ctZoneHistory     = "aws_ct_landing_zone_operations"
	ctBaselineHistory = "aws_ct_baseline_operations"
)

// ctHistory reads the operations of the Region that are still available in a
// history table, newest first.
func (q *request) ctHistory(table string) ([]ctItem, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT id, seq, type, failure, at_ms FROM `+table+` WHERE region=? AND at_ms >= ? ORDER BY seq DESC`,
		q.region, q.now().Add(-ctOperationRetention).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ctItem{}
	for rows.Next() {
		var id, kind, failure string
		var seq, at int64
		if err := rows.Scan(&id, &seq, &kind, &failure, &at); err != nil {
			return nil, err
		}
		when := time.UnixMilli(at).UTC()
		value := map[string]any{"operationIdentifier": id, "operationType": kind, "status": "SUCCEEDED", "startTime": when, "endTime": when}
		if failure != "" {
			value["status"], value["statusMessage"] = "FAILED", failure
		}
		items = append(items, ctItem{seq: seq, value: value})
	}
	return items, rows.Err()
}

// ctFinishedOperation answers with one operation of a history table in the
// named output member.
func ctFinishedOperation(table, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		items, err := q.ctHistory(table)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.value["operationIdentifier"] == q.input["operationIdentifier"] {
				return q.ctOutput(map[string]any{member: item.value})
			}
		}
		return nil, ctMissing(fmt.Sprintf("The operation %v", q.input["operationIdentifier"]))
	}
}

func ctListLandingZoneOperations(q *request) (map[string]any, error) {
	all, err := q.ctHistory(ctZoneHistory)
	if err != nil {
		return nil, err
	}
	types, statuses := spStrings(lookupPath(q.input, "filter.types")), spStrings(lookupPath(q.input, "filter.statuses"))
	items := []ctItem{}
	for _, item := range all {
		if ctMatches(types, item.value["operationType"].(string)) && ctMatches(statuses, item.value["status"].(string)) {
			items = append(items, item)
		}
	}
	out := map[string]any{}
	if err := q.ctPage(items, fmt.Sprintf("%q\x00%q", types, statuses), "landingZoneOperations", "nextToken", "maxResults", ctOperationsPage, true, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}
