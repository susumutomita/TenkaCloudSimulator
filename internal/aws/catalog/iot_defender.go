package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS IoT Device Defender: security profile targets and on-demand audits.
// An audit reads the certificates and policies the simulator stores and runs
// to its end inside StartOnDemandAuditTask, so a stored audit is always a
// completed one. Alarms of security profiles are in iot_defender_detect.go.
//
// Every row that follows from a target hangs on it by foreign key: deleting a
// profile, a thing group, a membership or a thing, or detaching the profile,
// removes what was derived through it.
const iotDefenderSchema = `
CREATE TABLE IF NOT EXISTS aws_iot_profile_targets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL,
 profile TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 target TEXT NOT NULL, thing_group TEXT REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 UNIQUE(profile,target), CHECK(thing_group IS NULL OR thing_group=target));
CREATE INDEX IF NOT EXISTS aws_iot_profile_targets_group ON aws_iot_profile_targets(thing_group);
CREATE TABLE IF NOT EXISTS aws_iot_behavior_states(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, profile TEXT NOT NULL, target TEXT NOT NULL,
 thing TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 group_id TEXT, thing_id TEXT NOT NULL, behavior TEXT NOT NULL, definition TEXT NOT NULL,
 breaches INTEGER NOT NULL, clears INTEGER NOT NULL, violation TEXT NOT NULL,
 started INTEGER NOT NULL, last INTEGER NOT NULL, value TEXT NOT NULL,
 UNIQUE(profile,behavior,thing),
 FOREIGN KEY(profile,target) REFERENCES aws_iot_profile_targets(profile,target) ON DELETE CASCADE,
 FOREIGN KEY(region,group_id,thing_id) REFERENCES aws_iot_group_members(region,group_id,thing_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_iot_behavior_states_thing ON aws_iot_behavior_states(thing);
CREATE INDEX IF NOT EXISTS aws_iot_behavior_states_member ON aws_iot_behavior_states(region,group_id,thing_id);
CREATE TABLE IF NOT EXISTS aws_iot_violation_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('in-alarm','alarm-cleared')),
 thing TEXT NOT NULL, profile TEXT NOT NULL, definition TEXT NOT NULL, value TEXT NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_iot_audit_tasks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL,
 started INTEGER NOT NULL, checks TEXT NOT NULL, findings INTEGER NOT NULL, UNIQUE(region,id));
CREATE TABLE IF NOT EXISTS aws_iot_audit_findings(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL, task TEXT NOT NULL,
 name TEXT NOT NULL, code TEXT NOT NULL, reason TEXT NOT NULL, resource TEXT NOT NULL, UNIQUE(region,id),
 FOREIGN KEY(region,task) REFERENCES aws_iot_audit_tasks(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_iot_audit_findings_task ON aws_iot_audit_findings(region,task);
`

const (
	// Documented quotas of AWS IoT Device Defender.
	iotProfilesPerTarget = 5
	iotAuditRetention    = 90 * 24 * time.Hour
	iotEventRetention    = 30 * 24 * time.Hour
	// Simulator choices that bound the team's database; the oldest go first.
	iotMaxAudits   = 100   // per Region
	iotMaxFindings = 25000 // per Region, but never fewer than one whole audit
	iotMaxEvents   = 10000 // violation events per Region
)

// iotAnyResource authorizes the operations for which the service
// authorization reference lists no resource type.
func iotAnyResource(*request, string) string { return "*" }

// ---- Security profile targets ----

// iotProfileTarget reads the target of a security profile: a static thing
// group, or all registered things. all/things also names the unregistered
// devices of an account, of which the simulator can have none.
func (q *request) iotProfileTarget() (target string, group bool, err error) {
	target = dataText(q.input["securityProfileTargetArn"])
	if target == q.iotNamedARN("all", "things") || target == q.iotNamedARN("all", "registered-things") {
		return target, false, nil
	}
	if _, _, kind, _, ok := iotTarget(target); ok && kind == "thinggroup" {
		return target, true, nil
	}
	return "", false, iotRequest("securityProfileTargetArn must be the ARN of a static thing group, or %s or %s; MQTT clients are not observed as devices.", q.iotNamedARN("all", "things"), q.iotNamedARN("all", "registered-things"))
}

// iotRegistered requires a registry resource by its ARN.
func iotRegistered(db querier, arn string) error {
	_, err := findARN(db, "iot", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return iotNotFound(arn + " does not exist.")
	}
	return err
}

// iotProfileChange attaches a security profile to a target or detaches it.
func iotProfileChange(q *request) (map[string]any, error) {
	target, group, err := q.iotProfileTarget()
	if err != nil {
		return nil, err
	}
	profile := q.iotNamedARN("securityprofile", dataText(q.input["securityProfileName"]))
	if err := q.authorize(profile); err != nil {
		return nil, err
	}
	var thingGroup any
	if group {
		thingGroup = target
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if err := iotRegistered(tx, profile); err != nil {
			return err
		}
		if group {
			if _, err := iotRow(q, tx, target, "thingGroup"); err != nil {
				return err
			}
		}
		if q.op.Name == "DetachSecurityProfile" {
			_, err := tx.Exec("DELETE FROM aws_iot_profile_targets WHERE profile=? AND target=?", profile, target)
			return err
		}
		var others int
		if err := tx.QueryRow("SELECT count(*) FROM aws_iot_profile_targets WHERE region=? AND target=? AND profile<>?", q.region, target, profile).Scan(&others); err != nil {
			return err
		}
		if others >= iotProfilesPerTarget {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("At most %d security profiles can be attached to a target.", iotProfilesPerTarget)}
		}
		_, err := tx.Exec("INSERT INTO aws_iot_profile_targets(region,profile,target,thing_group) VALUES(?,?,?,?) ON CONFLICT(profile,target) DO NOTHING", q.region, profile, target, thingGroup)
		return err
	})
}

func iotListProfileTargets(q *request) (map[string]any, error) {
	profile := q.iotNamedARN("securityprofile", dataText(q.input["securityProfileName"]))
	if err := q.authorize(profile); err != nil {
		return nil, err
	}
	db := q.e.store.db
	if err := iotRegistered(db, profile); err != nil {
		return nil, err
	}
	items, err := iotRows(db, "SELECT seq,target,'' FROM aws_iot_profile_targets WHERE profile=? ORDER BY seq", profile)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		items[i].value = map[string]any{"arn": item.value.([2]string)[0]}
	}
	return q.iotListed(items, profile, true, "securityProfileTargets")
}

// iotListTargetProfiles accepts recursive because thing groups have no parents.
func iotListTargetProfiles(q *request) (map[string]any, error) {
	target, group, err := q.iotProfileTarget()
	if err != nil {
		return nil, err
	}
	resource := "*"
	if group {
		resource = target
	}
	if err := q.authorize(resource); err != nil {
		return nil, err
	}
	db := q.e.store.db
	if group {
		if err := iotRegistered(db, target); err != nil {
			return nil, err
		}
	}
	items, err := iotRows(db, "SELECT t.seq,r.name,r.arn FROM aws_iot_profile_targets t JOIN aws_catalog_resources r ON r.arn=t.profile WHERE t.region=? AND t.target=? ORDER BY t.seq", q.region, target)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		pair := item.value.([2]string)
		items[i].value = map[string]any{"securityProfileIdentifier": map[string]any{"name": pair[0], "arn": pair[1]}, "target": map[string]any{"arn": target}}
	}
	return q.iotListed(items, target, true, "securityProfileTargetMappings")
}

// iotListed answers a Device Defender list, which all page by nextToken and maxResults.
func (q *request) iotListed(items []iotItem, scope string, ascending bool, member string) (map[string]any, error) {
	out := map[string]any{}
	if err := q.iotPage(items, scope, ascending, "nextToken", "maxResults", member, "nextToken", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

// ---- Audit checks ----

// iotAuditScope is what a check may read besides the stored resources.
type iotAuditScope struct {
	region, account string
	now             time.Time
	days            int
}

type iotAuditFinding struct {
	code, reason string
	resource     map[string]any
}

// iotAuditCheck is one official audit check. run counts the resources it
// looked at and returns the noncompliant ones; a check without run cannot be
// enabled, for the reason in unsupported.
type iotAuditCheck struct {
	severity, resource string
	threshold          string
	days               int
	run                func(querier, iotAuditScope) (int, []iotAuditFinding, error)
	unsupported        string
}

// Names, severities, reason codes and thresholds are those of the audit check
// pages of the AWS IoT Device Defender Developer Guide.
var iotAuditChecks = map[string]iotAuditCheck{
	"IOT_POLICY_OVERLY_PERMISSIVE_CHECK": {severity: "CRITICAL", resource: "IOT_POLICY", run: iotAuditPolicies},
	"DEVICE_CERTIFICATE_EXPIRING_CHECK": {severity: "MEDIUM", resource: "DEVICE_CERTIFICATE", threshold: "CERT_EXPIRATION_THRESHOLD_IN_DAYS", days: 30,
		run: iotAuditCertificates(func(s iotAuditScope, notAfter, _ time.Time) (string, string) {
			switch {
			case notAfter.Before(s.now):
				return "CERTIFICATE_PAST_EXPIRATION", "The certificate expired at " + notAfter.Format(time.RFC3339) + "."
			case !notAfter.After(s.now.AddDate(0, 0, s.days)):
				return "CERTIFICATE_APPROACHING_EXPIRATION", fmt.Sprintf("The certificate expires at %s, within %d days.", notAfter.Format(time.RFC3339), s.days)
			}
			return "", ""
		})},
	"DEVICE_CERTIFICATE_AGE_CHECK": {severity: "LOW", resource: "DEVICE_CERTIFICATE", threshold: "CERT_AGE_THRESHOLD_IN_DAYS", days: 365,
		run: iotAuditCertificates(func(s iotAuditScope, _, active time.Time) (string, string) {
			if active.After(s.now.AddDate(0, 0, -s.days)) {
				return "", ""
			}
			return "CERTIFICATE_PAST_AGE_THRESHOLD", fmt.Sprintf("The certificate has been ACTIVE since %s, for %d days or more.", active.Format(time.RFC3339), s.days)
		})},
	"IOT_POLICY_POTENTIAL_MISCONFIGURATION_CHECK":                  {unsupported: "its rules are not implemented"},
	"DEVICE_CERTIFICATE_KEY_QUALITY_CHECK":                         {unsupported: "it holds no list of known weak keys"},
	"DEVICE_CERTIFICATE_SHARED_CHECK":                              {unsupported: "no device connects with a certificate"},
	"CONFLICTING_CLIENT_IDS_CHECK":                                 {unsupported: "the client IDs of MQTT connections are not recorded"},
	"REVOKED_DEVICE_CERTIFICATE_STILL_ACTIVE_CHECK":                {unsupported: "it reads no certificate revocation list of an issuer"},
	"INTERMEDIATE_CA_REVOKED_FOR_ACTIVE_DEVICE_CERTIFICATES_CHECK": {unsupported: "it reads no certificate revocation list of an issuer"},
	"REVOKED_CA_CERTIFICATE_STILL_ACTIVE_CHECK":                    {unsupported: "no CA certificate can be registered"},
	"CA_CERTIFICATE_EXPIRING_CHECK":                                {unsupported: "no CA certificate can be registered"},
	"CA_CERTIFICATE_KEY_QUALITY_CHECK":                             {unsupported: "no CA certificate can be registered"},
	"IOT_ROLE_ALIAS_OVERLY_PERMISSIVE_CHECK":                       {unsupported: "no role alias can be created"},
	"IOT_ROLE_ALIAS_ALLOWS_ACCESS_TO_UNUSED_SERVICES_CHECK":        {unsupported: "no role alias can be created"},
	"AUTHENTICATED_COGNITO_ROLE_OVERLY_PERMISSIVE_CHECK":           {unsupported: "Amazon Cognito identity pools are not audited"},
	"UNAUTHENTICATED_COGNITO_ROLE_OVERLY_PERMISSIVE_CHECK":         {unsupported: "Amazon Cognito identity pools are not audited"},
	"LOGGING_DISABLED_CHECK":                                       {unsupported: "AWS IoT logging does not exist"},
}

// iotAuditCertificates judges every ACTIVE certificate by its end of validity
// and by when it became ACTIVE: only a status change moves updated.
func iotAuditCertificates(judge func(s iotAuditScope, notAfter, active time.Time) (code, reason string)) func(querier, iotAuditScope) (int, []iotAuditFinding, error) {
	return func(db querier, s iotAuditScope) (int, []iotAuditFinding, error) {
		rows, err := db.Query("SELECT id,not_after,updated FROM aws_iot_certificates WHERE region=? AND status='ACTIVE' ORDER BY seq", s.region)
		if err != nil {
			return 0, nil, err
		}
		defer rows.Close()
		total, found := 0, []iotAuditFinding{}
		for ; rows.Next(); total++ {
			var id string
			var notAfter, updated int64
			if err := rows.Scan(&id, &notAfter, &updated); err != nil {
				return 0, nil, err
			}
			if code, reason := judge(s, iotMillis(notAfter), iotMillis(updated)); code != "" {
				found = append(found, iotAuditFinding{code, reason, map[string]any{
					"deviceCertificateId": id, "deviceCertificateArn": "arn:aws:iot:" + s.region + ":" + s.account + ":cert/" + id}})
			}
		}
		return total, found, rows.Err()
	}
}

func iotAuditPolicies(db querier, s iotAuditScope) (int, []iotAuditFinding, error) {
	policies, err := list(db, "iot", s.region, "policy", "")
	found := []iotAuditFinding{}
	for _, p := range policies {
		if broad := iotFleetActions(s, dataText(p.Document["policyDocument"])); len(broad) > 0 {
			found = append(found, iotAuditFinding{"ALLOWS_BROAD_ACCESS_TO_IOT_DATA_PLANE_ACTIONS",
				"Simulator rule: an Allow statement gives " + strings.Join(broad, ", ") + " on a resource whose wildcard covers every device.",
				map[string]any{"policyVersionIdentifier": map[string]any{"policyName": p.Name, "policyVersionId": dataText(p.Document["defaultVersionId"])}}})
		}
	}
	return len(policies), found, err
}

// iotDeviceActions are the data plane actions of the official page "AWS IoT
// policies overly permissive", with the start of the resources that name one
// device and the characters that are wildcards there. iot:Receive is absent
// because the page calls its wildcards compliant: a device receives only
// what it may subscribe to.
var iotDeviceActions = []struct {
	device, wildcards string
	actions           []string
}{
	{"client/", "*?", []string{"iot:Connect"}},
	{"topic/$aws/things/", "*?", []string{"iot:Publish"}},
	{"topicfilter/$aws/things/", "*?+#", []string{"iot:Subscribe"}},
	{"thing/", "*?", []string{"iot:DeleteThingShadow", "iot:GetThingShadow", "iot:UpdateThingShadow", "iotjobsdata:DescribeJobExecution",
		"iotjobsdata:GetPendingJobExecutions", "iotjobsdata:StartNextPendingJobExecution", "iotjobsdata:UpdateJobExecution"}},
}

// iotFleetActions lists the data plane actions that the Allow statements of a
// policy document give for every device. An Allow statement without Action or
// Resource (NotAction, NotResource) counts as "*"; Deny statements are not
// weighed against it.
func iotFleetActions(s iotAuditScope, document string) []string {
	var policy struct{ Statement any }
	_ = json.Unmarshal([]byte(document), &policy) // CreatePolicy stores only JSON objects
	statements, many := policy.Statement.([]any)
	if !many {
		statements = []any{policy.Statement}
	}
	var broad []string
	for _, item := range statements {
		statement, _ := item.(map[string]any)
		if statement["Effect"] != "Allow" {
			continue
		}
		patterns, resources := iotPatterns(statement["Action"]), iotPatterns(statement["Resource"])
		attached := iotThingAttached(statement["Condition"])
		for _, group := range iotDeviceActions {
			if !slices.ContainsFunc(resources, func(r string) bool { return iotCoversFleet(s, r, group.device, group.wildcards, attached) }) {
				continue
			}
			for _, action := range group.actions {
				if !slices.Contains(broad, action) && slices.ContainsFunc(patterns, func(p string) bool { return latticeGlob(strings.ToLower(p), strings.ToLower(action)) }) {
					broad = append(broad, action)
				}
			}
		}
	}
	return broad
}

// iotPatterns reads an Action or Resource element: a string or a list of them.
func iotPatterns(value any) []string {
	switch v := value.(type) {
	case nil:
		return []string{"*"}
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, dataText(item))
		}
		return out
	}
	return nil
}

// iotThingAttached reports the condition that ties a connection to the thing
// the client certificate is attached to.
func iotThingAttached(condition any) bool {
	operators, _ := condition.(map[string]any)
	keys, _ := operators["Bool"].(map[string]any)
	for key, value := range keys {
		if strings.EqualFold(key, "iot:Connection.Thing.IsAttached") {
			return slices.Contains([]string{"true", "[true]"}, strings.ToLower(fmt.Sprint(value)))
		}
	}
	return false
}

// iotCoversFleet reports whether a policy resource names every device of this
// Region and account: its first wildcard stands at, or before, the place of
// the device name. ${iot:ClientId} is whatever the client sends, so without
// the thing-attached condition the official page equates it with "*".
func iotCoversFleet(s iotAuditScope, resource, device, wildcards string, attached bool) bool {
	target := "arn:aws:iot:" + s.region + ":" + s.account + ":" + device
	have, want := strings.SplitN(resource, ":", 6), strings.SplitN(target, ":", 6)
	if len(have) == 6 {
		for i := range 5 {
			if !latticeGlob(have[i], want[i]) {
				return false
			}
		}
		resource, target = have[5], want[5]
		if device == "client/" && resource == "client/${iot:ClientId}" {
			return !attached
		}
	}
	at := strings.IndexAny(resource, wildcards)
	return at >= 0 && strings.HasPrefix(target, resource[:at])
}

// ---- Audit configuration ----

// iotAuditDefaults lists every official check as disabled.
func iotAuditDefaults() map[string]any {
	checks := map[string]any{}
	for name := range iotAuditChecks {
		checks[name] = map[string]any{"enabled": false}
	}
	return checks
}

// iotAuditSettings refuses checks the simulator cannot evaluate, thresholds
// outside the documented 30 to 3652 days, and notifications.
func iotAuditSettings(input map[string]any) error {
	if err := iotRefuse(input, map[string]string{"auditNotificationTargetConfigurations": "no audit notification is published"}); err != nil {
		return err
	}
	sent, _ := input["auditCheckConfigurations"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(sent)) {
		check, known := iotAuditChecks[name]
		if !known {
			return iotRequest("%s is not an AWS IoT Device Defender audit check.", name)
		}
		setting, _ := sent[name].(map[string]any)
		if enabled, _ := setting["enabled"].(bool); enabled && check.run == nil {
			return iotRequest("The simulator cannot evaluate %s: %s.", name, check.unsupported)
		}
		thresholds, _ := setting["configuration"].(map[string]any)
		for key, value := range thresholds {
			if days, err := strconv.Atoi(dataText(value)); key != check.threshold || err != nil || days < 30 || days > 3652 {
				return iotRequest("%s takes no %s of %v; a threshold is a whole number of days from 30 to 3652.", name, key, value)
			}
		}
	}
	return nil
}

// iotMergeAuditSettings keeps the checks, and the members of a check, that an
// update did not send.
func iotMergeAuditSettings(previous, document map[string]any) error {
	before, _ := previous["auditCheckConfigurations"].(map[string]any)
	sent, _ := document["auditCheckConfigurations"].(map[string]any)
	merged, enabled := iotAuditDefaults(), false
	maps.Copy(merged, before)
	for name, value := range sent {
		check := map[string]any{}
		for _, part := range []any{merged[name], value} {
			members, _ := part.(map[string]any)
			maps.Copy(check, members)
		}
		merged[name] = check
		on, _ := check["enabled"].(bool)
		enabled = enabled || on
	}
	if previous["roleArn"] == nil && (document["roleArn"] == nil || !enabled) {
		return iotRequest("The first UpdateAccountAuditConfiguration must send roleArn and enable at least one check.")
	}
	document["auditCheckConfigurations"] = merged
	return nil
}

// ---- Audits ----

// iotAuditCount is the stored result of one check of an audit. The official
// statuses and statistics follow from it.
type iotAuditCount struct{ Total, NonCompliant int }

func (q *request) iotAuditCutoff() int64 { return q.now().Add(-iotAuditRetention).UnixMilli() }

// iotStartAudit runs the named checks and stores their findings in one
// transaction, so the counts and the findings describe the same state.
func iotStartAudit(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	names, _ := q.input["targetCheckNames"].([]any)
	if len(names) == 0 {
		return nil, iotRequest("targetCheckNames must name at least one audit check.")
	}
	id, err := iotGeneration()
	if err != nil {
		return nil, err
	}
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		settings, err := find(tx, "iot", q.region, "auditConfiguration", "", "default")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		configured, _ := settings.Document["auditCheckConfigurations"].(map[string]any)
		counts, findings := map[string]iotAuditCount{}, map[string][]iotAuditFinding{}
		stored := 0
		for _, item := range names {
			name := dataText(item)
			check := iotAuditChecks[name]
			setting, _ := configured[name].(map[string]any)
			if enabled, _ := setting["enabled"].(bool); !enabled || check.run == nil {
				return iotRequest("The audit check %s is not enabled; enable it with UpdateAccountAuditConfiguration.", name)
			}
			if _, done := counts[name]; done {
				continue
			}
			scope := iotAuditScope{region: q.region, account: q.e.cfg.Account, now: now, days: check.days}
			if days, err := strconv.Atoi(dataText(lookupPath(setting, "configuration."+check.threshold))); err == nil {
				scope.days = days
			}
			total, found, err := check.run(tx, scope)
			if err != nil {
				return err
			}
			counts[name], findings[name] = iotAuditCount{total, len(found)}, found
			stored += len(found)
		}
		document, err := json.Marshal(counts)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_iot_audit_tasks(region,id,started,checks,findings) VALUES(?,?,?,?,?)", q.region, id, now.UnixMilli(), string(document), stored); err != nil {
			return err
		}
		n := 0
		for _, name := range slices.Sorted(maps.Keys(findings)) {
			for _, f := range findings[name] {
				resource, err := json.Marshal(f.resource)
				if err != nil {
					return err
				}
				n++
				if _, err := tx.Exec("INSERT INTO aws_iot_audit_findings(region,id,task,name,code,reason,resource) VALUES(?,?,?,?,?,?,?)", q.region, fmt.Sprintf("%s-%d", id, n), id, name, f.code, f.reason, string(resource)); err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(`DELETE FROM aws_iot_audit_tasks WHERE seq IN (SELECT seq FROM (
			SELECT seq, started, row_number() OVER newest AS place, sum(findings) OVER newest AS kept
			FROM aws_iot_audit_tasks WHERE region=? WINDOW newest AS (ORDER BY seq DESC))
			WHERE started<? OR place>? OR place>1 AND kept>?)`, q.region, q.iotAuditCutoff(), iotMaxAudits, iotMaxFindings)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.iotProject(map[string]any{"taskId": id})
}

func iotDescribeAudit(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id := dataText(q.input["taskId"])
	var started int64
	var document string
	err := q.e.store.db.QueryRow("SELECT started,checks FROM aws_iot_audit_tasks WHERE region=? AND id=? AND started>=?", q.region, id, q.iotAuditCutoff()).Scan(&started, &document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, iotNotFound("The audit " + id + " does not exist.")
	}
	if err != nil {
		return nil, err
	}
	var counts map[string]iotAuditCount
	if err := json.Unmarshal([]byte(document), &counts); err != nil {
		return nil, err
	}
	details, compliant := map[string]any{}, 0
	for name, count := range counts {
		status := "COMPLETED_NON_COMPLIANT"
		if count.NonCompliant == 0 {
			status = "COMPLETED_COMPLIANT"
			compliant++
		}
		details[name] = map[string]any{"checkRunStatus": status, "checkCompliant": count.NonCompliant == 0,
			"totalResourcesCount": count.Total, "nonCompliantResourcesCount": count.NonCompliant, "suppressedNonCompliantResourcesCount": 0}
	}
	return q.iotProject(map[string]any{"taskStatus": "COMPLETED", "taskType": "ON_DEMAND_AUDIT_TASK", "taskStartTime": iotMillis(started), "auditDetails": details,
		"taskStatistics": map[string]any{"totalChecks": len(counts), "compliantChecks": compliant, "nonCompliantChecks": len(counts) - compliant,
			"inProgressChecks": 0, "waitingForDataCollectionChecks": 0, "failedChecks": 0, "canceledChecks": 0}})
}

// iotPeriod reads the startTime and endTime of a list request.
func (q *request) iotPeriod() (start, end int64, err error) {
	from, _ := q.input["startTime"].(time.Time)
	to, _ := q.input["endTime"].(time.Time)
	if to.Before(from) {
		return 0, 0, iotRequest("endTime must not be earlier than startTime.")
	}
	return from.UnixMilli(), to.UnixMilli(), nil
}

// iotOnly reports whether a filter on a member with one possible value here
// lets the stored items through.
func (q *request) iotOnly(member, value string) bool {
	sent, ok := q.input[member].(string)
	return !ok || sent == value
}

func iotListAudits(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	start, end, err := q.iotPeriod()
	if err != nil {
		return nil, err
	}
	if start < q.iotAuditCutoff() {
		return nil, iotRequest("startTime must not be earlier than 90 days ago, the time audits are retained.")
	}
	var items []iotItem
	if q.iotOnly("taskType", "ON_DEMAND_AUDIT_TASK") && q.iotOnly("taskStatus", "COMPLETED") {
		if items, err = iotRows(q.e.store.db, "SELECT seq,id,'' FROM aws_iot_audit_tasks WHERE region=? AND started BETWEEN ? AND ? ORDER BY seq DESC", q.region, start, end); err != nil {
			return nil, err
		}
	}
	for i, item := range items {
		items[i].value = map[string]any{"taskId": item.value.([2]string)[0], "taskStatus": "COMPLETED", "taskType": "ON_DEMAND_AUDIT_TASK"}
	}
	return q.iotListed(items, fingerprint(q.input, "nextToken", "maxResults"), false, "tasks")
}

// iotFindings reads retained findings, newest first.
func (q *request) iotFindings(where string, args ...any) ([]iotItem, error) {
	rows, err := q.e.store.db.Query(`SELECT f.seq,f.id,f.name,f.code,f.reason,f.resource,t.id,t.started FROM aws_iot_audit_findings f
		JOIN aws_iot_audit_tasks t ON t.region=f.region AND t.id=f.task WHERE t.region=? AND t.started>=?`+where+" ORDER BY f.seq DESC", append([]any{q.region, q.iotAuditCutoff()}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []iotItem
	for rows.Next() {
		var seq, started int64
		var id, name, code, reason, resource, task string
		if err := rows.Scan(&seq, &id, &name, &code, &reason, &resource, &task, &started); err != nil {
			return nil, err
		}
		identifier, err := decodeJSONObject([]byte(resource))
		if err != nil {
			return nil, err
		}
		check := iotAuditChecks[name]
		items = append(items, iotItem{seq, map[string]any{"findingId": id, "taskId": task, "checkName": name, "taskStartTime": iotMillis(started), "findingTime": iotMillis(started),
			"severity": check.severity, "nonCompliantResource": map[string]any{"resourceType": check.resource, "resourceIdentifier": identifier},
			"relatedResources": []any{}, "reasonForNonCompliance": reason, "reasonForNonComplianceCode": code, "isSuppressed": false}})
	}
	return items, rows.Err()
}

func iotDescribeFinding(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id := dataText(q.input["findingId"])
	items, err := q.iotFindings(" AND f.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, iotNotFound("The audit finding " + id + " does not exist.")
	}
	return q.iotProject(map[string]any{"finding": items[0].value})
}

func iotListFindings(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	task, byTask := q.input["taskId"].(string)
	_, from := q.input["startTime"]
	_, to := q.input["endTime"]
	if byTask == (from || to) || from != to {
		return nil, iotRequest("Specify either taskId, or startTime and endTime.")
	}
	start, end, err := q.iotPeriod()
	if err != nil {
		return nil, err
	}
	where, args := " AND t.started BETWEEN ? AND ?", []any{start, end}
	if byTask {
		where, args = " AND t.id=?", []any{task}
	}
	if name, ok := q.input["checkName"].(string); ok {
		where, args = where+" AND f.name=?", append(args, name)
	}
	if suppressed, _ := q.input["listSuppressedFindings"].(bool); suppressed {
		where += " AND 0" // no suppression can be created
	}
	var match func(at string, members map[string]any)
	match = func(at string, members map[string]any) {
		for name, value := range members {
			if nested, ok := value.(map[string]any); ok {
				match(at+"."+name, nested)
				continue
			}
			where, args = where+" AND json_extract(f.resource,?)=?", append(args, at+"."+name, value)
		}
	}
	resource, _ := q.input["resourceIdentifier"].(map[string]any)
	match("$", resource)
	items, err := q.iotFindings(where, args...)
	if err != nil {
		return nil, err
	}
	return q.iotListed(items, fingerprint(q.input, "nextToken", "maxResults"), false, "findings")
}
