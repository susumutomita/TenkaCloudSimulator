package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// AWS Control Tower enabled controls are governance records of the team's
// SQLite database, beside the landing zone and the enabled baselines of
// controltower_landingzone.go and controltower_baselines.go. Enabling a control
// deploys nothing: no SCP, AWS Config rule, CloudFormation hook or Security Hub
// control is created, enforced or checked for drift. The controls come from the
// operator's Control Catalog file and the targets are organizational units of
// the team's native AWS Organizations store.

const ctSchema = `
CREATE TABLE IF NOT EXISTS aws_ct_enabled_controls(
 arn TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, control TEXT NOT NULL, target TEXT NOT NULL,
 parameters TEXT NOT NULL, allowed TEXT NOT NULL, last_operation TEXT NOT NULL,
 UNIQUE(region, control, target));
CREATE TABLE IF NOT EXISTS aws_ct_tags(
 arn TEXT NOT NULL REFERENCES aws_ct_enabled_controls(arn) ON DELETE CASCADE, key TEXT NOT NULL, value TEXT NOT NULL,
 PRIMARY KEY(arn, key));
CREATE TABLE IF NOT EXISTS aws_ct_operations(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, type TEXT NOT NULL, control TEXT NOT NULL,
 target TEXT NOT NULL, enabled_control TEXT NOT NULL, at_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_ct_operations_region ON aws_ct_operations(region, seq);
CREATE TABLE IF NOT EXISTS aws_ct_landing_zone_operations(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, type TEXT NOT NULL, failure TEXT NOT NULL, at_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_ct_landing_zone_operations_region ON aws_ct_landing_zone_operations(region, seq);
CREATE TABLE IF NOT EXISTS aws_ct_baseline_operations(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, type TEXT NOT NULL, failure TEXT NOT NULL, at_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_ct_baseline_operations_region ON aws_ct_baseline_operations(region, seq);`

const (
	// ctOperationRetention is the documented availability of an operation:
	// "The operation is available for 90 days."
	ctOperationRetention = 90 * 24 * time.Hour
	// Local limits: the simulator's choice, not AWS quotas.
	ctMaxEnabled      = 500
	ctMaxOperations   = 10000
	ctMaxTags         = 200
	ctMaxParameters   = 100
	ctMaxParamBytes   = 32 << 10
	ctDefaultPageSize = 100
	ctOperationsPage  = 100
)

var (
	ctTargetARN  = regexp.MustCompile(`^arn:aws:organizations::([0-9]{12}):ou/(o-[a-z0-9]{10,32})/(ou-[0-9a-z]{4,32}-[a-z0-9]{8,32})$`)
	ctIDAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

var controlTower = &Service{
	Model: "controltower", Title: "AWS Control Tower", IAMPrefix: "controltower", Issues: []int{195},
	Resources: []*Resource{ctLandingZone, ctBaseline, ctEnabledBaseline},
	Preflight: ctPreflight,
	Ops: slices.Concat([]Op{
		{Name: "EnableControl", Kind: Native, Handle: ctHandle},
		{Name: "DisableControl", Kind: Native, Handle: ctHandle},
		{Name: "GetEnabledControl", Kind: Native, Handle: ctHandle},
		{Name: "ListEnabledControls", Kind: Native, Handle: ctHandle},
		{Name: "UpdateEnabledControl", Kind: Native, Handle: ctHandle},
		{Name: "GetControlOperation", Kind: Native, Handle: ctHandle},
		{Name: "ListControlOperations", Kind: Native, Handle: ctHandle},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Handle: (*request).ctTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Handle: (*request).ctTags},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Handle: (*request).ctTags},
	}, ctLandingZoneOps, ctBaselineOps),
	Bounds: []string{
		"Enabled controls are governance records of the team's SQLite database (tables aws_ct_enabled_controls, aws_ct_tags and aws_ct_operations); enabling a control deploys nothing: no SCP, AWS Config rule, CloudFormation hook or Security Hub control is created or enforced, and no resource of a member account changes. Every operation completes when it is answered: the operation is SUCCEEDED with equal start and end times and the enabled control's status is SUCCEEDED, which here means only that the record was stored. The simulator does not check drift, so driftStatusSummary.driftStatus is UNKNOWN and drift types, parentIdentifier and targetRegions are not reported for a control.",
		"EnableControl takes a controlIdentifier in the Control Catalog ARN form that names a control of the operator's Control Catalog file (an unknown control answers ResourceNotFoundException; the Control Tower form arn:aws:controltower:<region>::control/<id> answers ValidationException because the simulator holds no mapping), deployable in the request Region (a REGIONAL control lists the Region in DeployableRegions). targetIdentifier is the ARN arn:aws:organizations::<account>:ou/<org>/<ou> of an organizational unit of the team's native organization whose management account is the simulator account; any other target answers ValidationException and an OU that does not exist ResourceNotFoundException. The landing zone and the registered OU that AWS requires first are not required, and the restriction to Strongly recommended and Elective controls is not checked because the catalog file has no guidance member. parameters keys must be parameter names of the control, appear once, and hold at most 32 KiB of JSON together (at most 100 parameters, local limits). A control already enabled on the target in the Region answers ValidationException with a message containing \"already enabled\": the API reference does not name the error, and the AWS SDK code library examples for EnableControl (https://docs.aws.amazon.com/code-library/latest/ug/controltower_example_controltower_EnableControl_section.html) treat a ValidationException whose message contains \"already enabled\" as this case. The control's parameter names are stored with the enabled control, so later updates do not need the file.",
		"DisableControl takes either enabledControlIdentifier or both controlIdentifier and targetIdentifier (mixing the forms answers ValidationException, a simulator choice) and removes the enabled control and its tags. UpdateEnabledControl replaces parameters; identical parameters answer ValidationException because the API reference says a SUCCEEDED control does not accept them. ResetEnabledControl is not served (HTTP 501): it repairs deployed resources, and there are none. At most 500 enabled controls per Region and 200 tags per enabled control (local limits answering ServiceQuotaExceededException and ValidationException).",
		"GetControlOperation and ListControlOperations report ENABLE_CONTROL, DISABLE_CONTROL and UPDATE_ENABLED_CONTROL operations of the Region for 90 days, as the API reference documents, evaluated against the engine clock on every read; older records are removed by later writes, and at most 10,000 records are kept per Region (older ones are removed first, a local limit). ListControlOperations lists the newest first. ListEnabledControls lists enabled controls of the Region ordered by creation, filtered by targetIdentifier (an existing OU; with includeChildren the OUs below it too), controlIdentifiers, statuses and driftStatuses; parentIdentifiers, inheritanceDriftStatuses and resourceDriftStatuses match nothing because the simulator reports none of them. Default page sizes are 100 (the simulator's choice). Page tokens are bound to the operation, Region and filter.",
		"IAM follows the operation list of the service authorization reference: EnableControl checks controltower:EnableControl on the new enabled control ARN, controltower:EnableGuardrail on * and, when tags are given, controltower:TagResource on the new ARN; DisableControl checks controltower:DisableGuardrail on * and controltower:DisableControl on the enabled control (by identifier pairs first on arn:aws:controltower:<region>:<account>:enabledcontrol/* and then on the found ARN); GetEnabledControl checks controltower:DescribeGuardrailForTarget on * and controltower:GetEnabledControl on the ARN; ListEnabledControls checks controltower:ListEnabledControls and controltower:ListGuardrailsForTarget on *; UpdateEnabledControl, TagResource, UntagResource and ListTagsForResource check their own action on the ARN; the operation reads check their own action on *. Authorization precedes every lookup. Condition keys are not evaluated. Enabled control ARNs are arn:aws:controltower:<region>:<account>:enabledcontrol/<16 uppercase letters or digits> (the identifier format is the simulator's choice) and Regions are isolated.",
		"A landing zone is a governance record; the simulator creates no account, organizational unit, role, stack, log bucket or service integration for it. Every operation ends when it is answered, and what it reports follows from the manifest: each part of the manifest except governedRegions whose enabled flag is not false is something AWS would set up and the simulator does not, so the operation is FAILED with a statusMessage that names those parts and the landing zone's status is FAILED. A version 4.0 landing zone with no manifest or with every integration disabled asks for no such part, so its operation is SUCCEEDED and its status ACTIVE, which means only that the record is stored: the trusted relationship with AWS Organizations for drift detection and account tracking is not established; a version 3 landing zone always asks for organizational units and security roles. DELETE is always SUCCEEDED: it removes the record, its tags and the enabled baselines of the Region, and leaves enabled controls as they are. PROCESSING and IN_PROGRESS are never reported and driftStatus is left out, because drift is not checked.",
		"CreateLandingZone serves versions 3.1, 3.2, 3.3 and 4.0, whose manifest schemas AWS publishes; another version answers ValidationException, as does a manifest that does not match its schema, a version 3 landing zone without a manifest, and a version 4.0 manifest that enables securityRoles without config, or accessManagement or backup without securityRoles. It needs a native organization whose management account is the simulator account (ValidationException). An account has one landing zone in all Regions (a second one answers ConflictException, the simulator's choice). The Region of the request is its home Region: GetLandingZone, UpdateLandingZone and DeleteLandingZone find it only there, and ListLandingZones lists it from every Region. UpdateLandingZone keeps the stored manifest and remediationTypes when the request leaves them out (the simulator's choice) and refuses a lower version (ValidationException). The simulator does not check the accounts, KMS keys and buckets that a manifest names. ResetLandingZone is not served (HTTP 501): it repairs deployed resources, and there are none.",
		"EnableBaseline registers an organizational unit with AWSControlTowerBaseline, the only baseline it enables (another published baseline answers ValidationException). The simulator puts no role, AWS Config recorder or control into the unit or an account, so EnableBaseline, UpdateEnabledBaseline and ResetEnabledBaseline end FAILED with a statusMessage that says so, and every enabled baseline has the status FAILED. What the records do say is which accounts of the team's organization are governed through which unit: each member account that is directly in the unit when one of these operations runs gets a child enabled baseline whose parentIdentifier is the enabled baseline of the unit. driftStatusSummary.types.inheritance is DRIFTED for a unit with an account that came in later (ResetEnabledBaseline enrolls it) and for an account that left its unit, which then has no parentIdentifier; otherwise driftStatusSummary is left out, because no account is inspected. The automatic enrollment that remediationTypes asks for is not carried out. ListEnabledBaselines returns children with includeChildren or when filter.targetIdentifiers is given, and the IdentityCenterBaseline of a landing zone that enables accessManagement; it does not list the other baselines of the landing zone. The guide describes sourceDriftStatuses, which the pinned model does not have. ListBaselines and GetBaseline return the seven baselines whose identifiers the user guide publishes.",
		"Enabling, updating or resetting AWSControlTowerBaseline needs a landing zone whose home Region is the request's, with the AWS Config integration (always part of version 3; config enabled in version 4.0). That landing zone is FAILED in the simulator, so its status is not a condition. baselineVersion is 3.0 for landing zone 3.1, 4.0 for 3.2 and 3.3, and 5.0 for 4.0; an update may keep the version the unit has. parameters must be IdentityCenterEnabledBaselineArn with the ARN of the enabled IdentityCenterBaseline when the landing zone enables accessManagement, and empty otherwise; an update that leaves them out keeps the stored ones, and an update or reset drops them when the landing zone no longer enables accessManagement (the simulator's choice). UpdateEnabledBaseline, ResetEnabledBaseline and DisableBaseline refuse the IdentityCenterBaseline, which the landing zone manages. The Security unit (the one that holds an account of securityRoles, centralizedLogging or config, or in version 3 the top-level unit that organizationStructure.security names), a unit under it and a unit whose parent unit is not registered are refused. All of these answer ValidationException, and a second EnableBaseline on a unit ConflictException. DisableBaseline ends SUCCEEDED and removes the record, its tags and the records of accounts that left the unit; while the unit holds member accounts, a registered child unit or enabled controls it answers ConflictException, where AWS starts an operation that fails. A child enabled baseline can be disabled only after its account left the unit, and UpdateEnabledBaseline and ResetEnabledBaseline refuse it (ValidationException). Deleting the unit in Organizations leaves its enabled baseline, which can be disabled. At most 500 enabled baselines per Region (a local limit). GetBaselineOperation keeps operations like the other histories. IAM: EnableBaseline, ListBaselines, ListEnabledBaselines and GetBaselineOperation check their own action on *, GetBaseline on the baseline ARN, the others on the enabled baseline ARN, EnableBaseline with tags also controltower:TagResource on the new ARN, and each operation the older actions that the service authorization reference lists for it (ManageOrganizationalUnit, DeregisterOrganizationalUnit, DescribeManagedAccount, DescribeManagedOrganizationalUnit, ListManagedAccounts, ListManagedOrganizationalUnits, DescribeRegisterOrganizationalUnitOperation) on *.",
		"GetLandingZoneOperation and ListLandingZoneOperations report CREATE, UPDATE and DELETE operations of the Region from table aws_ct_landing_zone_operations, with the 90 days, the 10,000 records, the order, the page size and the token rules of the control operations. A landing zone holds at most 200 tags. IAM: CreateLandingZone, ListLandingZones, GetLandingZoneOperation and ListLandingZoneOperations check their own action on *, GetLandingZone, UpdateLandingZone and DeleteLandingZone on the landing zone ARN, and CreateLandingZone with tags also controltower:TagResource on the new ARN. The legacy console actions that the service authorization reference also names for these operations (such as controltower:SetupLandingZone) are not checked, as the Control Tower user guide does not ask for them to call the APIs. Landing zone ARNs are arn:aws:controltower:<region>:<account>:landingzone/<16 lowercase letters or digits> (the identifier format is the simulator's choice).",
	},
}

// ctDB is a database or transaction the Control Tower reads run on.
type ctDB interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type ctItem struct {
	seq   int64
	value map[string]any
}

// ctPage pages items ordered by seq (descending when newest is true) with a
// token bound to the operation, Region and filter scope.
func (q *request) ctPage(items []ctItem, scope, member, tokenMember, limitMember string, defaultSize int64, newest bool, out map[string]any) error {
	limit := defaultSize
	if n, ok := q.input[limitMember].(int64); ok {
		limit = n
	}
	var after int64
	has := false
	if token, ok := q.input[tokenMember].(string); ok && token != "" {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return Failure("ValidationException", "The pagination token does not match this request.")
		}
		has = true
	}
	page := []any{}
	var last int64
	more := false
	for _, item := range items {
		if has && (!newest && item.seq <= after || newest && item.seq >= after) {
			continue
		}
		if int64(len(page)) == limit {
			more = true
			break
		}
		page = append(page, item.value)
		last = item.seq
	}
	out[member] = page
	if more {
		out[tokenMember] = pageToken(q.op.Name, q.region, scope, last)
	}
	return nil
}

func (q *request) ctOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode the Control Tower output")
	}
	return raw.(map[string]any), nil
}

func ctMissing(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: what + " does not exist."}
}

func ctRandomID(n int) (string, error) {
	var b strings.Builder
	for range n {
		i, err := rand.Int(rand.Reader, big.NewInt(int64(len(ctIDAlphabet))))
		if err != nil {
			return "", err
		}
		b.WriteByte(ctIDAlphabet[i.Int64()])
	}
	return b.String(), nil
}

func ctOperationID() (string, error) {
	id, err := newID("uuid", "")
	return strings.ToLower(id), err
}

func (q *request) ctEnabledARN(id string) string {
	return "arn:aws:controltower:" + q.region + ":" + q.e.cfg.Account + ":enabledcontrol/" + id
}

// ctTarget checks the form of an OU target ARN.
func (q *request) ctTarget(arn string) ([]string, error) {
	m := ctTargetARN.FindStringSubmatch(arn)
	if m == nil {
		return nil, Failure("ValidationException", "targetIdentifier must be the ARN of an organizational unit, arn:aws:organizations::<account>:ou/<organization>/<ou>.")
	}
	if m[1] != q.e.cfg.Account {
		return nil, Failure("ValidationException", "targetIdentifier must name an organizational unit of the organization managed by account "+q.e.cfg.Account+".")
	}
	return m, nil
}

// ctUnitExists reads the native Organizations store inside tx: the OU must be
// a live unit of the organization the ARN names, managed by this account.
func (q *request) ctUnitExists(tx *sql.Tx, m []string) error {
	var org, management string
	err := tx.QueryRowContext(q.ctx, `SELECT d.id, d.management FROM aws_org_units u JOIN aws_org_directory d ON d.id=u.org WHERE u.id=?`, m[3]).Scan(&org, &management)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (org != m[2] || management != m[1]) {
		return ctMissing("The organizational unit " + m[0])
	}
	return err
}

// ctUnitTree lists the target ARN and, with children, every OU below it.
func (q *request) ctUnitTree(db ctDB, m []string, children bool) ([]string, error) {
	if !children {
		return []string{m[0]}, nil
	}
	rows, err := db.QueryContext(q.ctx, `WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT u.id FROM aws_org_units u JOIN tree ON u.parent=tree.id WHERE u.org=?) SELECT id FROM tree`, m[3], m[2])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, "arn:aws:organizations::"+m[1]+":ou/"+m[2]+"/"+id)
	}
	return out, rows.Err()
}

// ctParameters validates EnabledControlParameters against the control's
// parameter names and returns their canonical JSON.
func ctParameters(raw any, allowed []string) (string, error) {
	list, _ := raw.([]any)
	if len(list) > ctMaxParameters {
		return "", Failure("ValidationException", fmt.Sprintf("At most %d parameters are accepted.", ctMaxParameters))
	}
	seen := map[string]bool{}
	out := make([]any, 0, len(list))
	for _, item := range list {
		p := item.(map[string]any)
		key, _ := p["key"].(string)
		if !slices.Contains(allowed, key) {
			return "", Failure("ValidationException", fmt.Sprintf("The control has no parameter %q.", key))
		}
		if seen[key] {
			return "", Failure("ValidationException", fmt.Sprintf("The parameter %q appears twice.", key))
		}
		seen[key] = true
		out = append(out, map[string]any{"key": key, "value": stored(p["value"])})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].(map[string]any)["key"].(string) < out[j].(map[string]any)["key"].(string)
	})
	data, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	if len(data) > ctMaxParamBytes {
		return "", Failure("ValidationException", "The parameters exceed 32 KiB of JSON.")
	}
	return string(data), nil
}

type ctEnabled struct {
	arn, control, target, parameters, allowed, lastOperation string
	seq                                                      int64
}

const ctEnabledColumns = "arn, seq, control, target, parameters, allowed, last_operation"

func ctScanEnabled(scan func(...any) error) (ctEnabled, error) {
	var r ctEnabled
	err := scan(&r.arn, &r.seq, &r.control, &r.target, &r.parameters, &r.allowed, &r.lastOperation)
	return r, err
}

func (r ctEnabled) summary() map[string]any {
	return map[string]any{
		"arn": r.arn, "controlIdentifier": r.control, "targetIdentifier": r.target,
		"statusSummary":      map[string]any{"status": "SUCCEEDED", "lastOperationIdentifier": r.lastOperation},
		"driftStatusSummary": map[string]any{"driftStatus": "UNKNOWN"},
	}
}

func (r ctEnabled) details() (map[string]any, error) {
	out := r.summary()
	params, err := decodeStoredJSON(r.parameters)
	if err != nil {
		return nil, fmt.Errorf("stored parameters of %s: %w", r.arn, err)
	}
	out["parameters"] = params
	return out, nil
}

func decodeStoredJSON(text string) (any, error) {
	reader := json.NewDecoder(strings.NewReader(text))
	reader.UseNumber()
	var value any
	if err := reader.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func (q *request) ctFind(db ctDB, arn string) (ctEnabled, error) {
	r, err := ctScanEnabled(db.QueryRowContext(q.ctx, "SELECT "+ctEnabledColumns+" FROM aws_ct_enabled_controls WHERE arn=? AND region=?", arn, q.region).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ctMissing("The enabled control " + arn)
	}
	return r, err
}

// ctRecord stores one completed control operation.
func (q *request) ctRecord(tx *sql.Tx, kind, control, target, enabled string) (string, error) {
	return q.ctKeepOperation(tx, "aws_ct_operations", "type, control, target, enabled_control", kind, control, target, enabled)
}

// ctKeepOperation stores one completed operation in its history table, whose
// own columns take values, and applies the retention bounds.
func (q *request) ctKeepOperation(tx *sql.Tx, table, columns string, values ...any) (string, error) {
	id, err := ctOperationID()
	if err != nil {
		return "", err
	}
	now := q.now()
	if _, err := tx.ExecContext(q.ctx, `DELETE FROM `+table+` WHERE at_ms < ?`, now.Add(-ctOperationRetention).UnixMilli()); err != nil {
		return "", err
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO `+table+`(id, region, at_ms, seq, `+columns+`)
		VALUES(?, ?, ?, (SELECT coalesce(max(seq), 0) + 1 FROM `+table+`)`+strings.Repeat(", ?", len(values))+`)`, append([]any{id, q.region, now.UnixMilli()}, values...)...)); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(q.ctx, `DELETE FROM `+table+` WHERE region=? AND seq <= (SELECT seq FROM `+table+` WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?)`, q.region, q.region, ctMaxOperations)
	return id, err
}

func ctTagInput(raw any) map[string]string {
	tags := map[string]string{}
	if m, ok := raw.(map[string]any); ok {
		for k, v := range m {
			tags[k], _ = v.(string)
		}
	}
	return tags
}

func (q *request) ctPutTags(tx *sql.Tx, arn string, tags map[string]string) error {
	for k, v := range tags {
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_ct_tags(arn, key, value) VALUES(?, ?, ?) ON CONFLICT(arn, key) DO UPDATE SET value=excluded.value`, arn, k, v); err != nil {
			return err
		}
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, `SELECT count(*) FROM aws_ct_tags WHERE arn=?`, arn).Scan(&n); err != nil {
		return err
	}
	if n > ctMaxTags {
		return Failure("ValidationException", fmt.Sprintf("An enabled control holds at most %d tags.", ctMaxTags))
	}
	return nil
}

func ctHandle(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "EnableControl":
		return q.ctEnable()
	case "DisableControl":
		return q.ctDisable()
	case "UpdateEnabledControl":
		return q.ctUpdate()
	case "GetEnabledControl":
		return q.ctGet()
	case "ListEnabledControls":
		return q.ctList()
	case "GetControlOperation":
		return q.ctGetOperation()
	}
	return q.ctListOperations()
}

func (q *request) ctEnable() (map[string]any, error) {
	controlID, _ := q.input["controlIdentifier"].(string)
	targetID, _ := q.input["targetIdentifier"].(string)
	tags := ctTagInput(q.input["tags"])
	id, err := ctRandomID(16)
	if err != nil {
		return nil, err
	}
	arn := q.ctEnabledARN(id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("controltower:EnableGuardrail", "*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("controltower:TagResource", arn); err != nil {
			return nil, err
		}
	}
	if !controlCatalogARN.MatchString(controlID) {
		return nil, Failure("ValidationException", "controlIdentifier must be a Control Catalog ARN, arn:aws:controlcatalog:::control/<id>; the simulator holds no mapping from Control Tower control identifiers.")
	}
	m, err := q.ctTarget(targetID)
	if err != nil {
		return nil, err
	}
	control := q.e.cfg.ControlCatalog.control(controlID)
	if control == nil {
		return nil, ctMissing("The control " + controlID + " of the operator's Control Catalog file")
	}
	if !controlDeployableIn(control, q.region) {
		return nil, Failure("ValidationException", "The control "+controlID+" is not deployable in "+q.region+".")
	}
	allowed := controlParameterNames(control)
	params, err := ctParameters(q.input["parameters"], allowed)
	if err != nil {
		return nil, err
	}
	allowedJSON, err := json.Marshal(allowed)
	if err != nil {
		return nil, err
	}
	var operation string
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.ctUnitExists(tx, m); err != nil {
			return err
		}
		var dup, live int
		if err := tx.QueryRowContext(q.ctx, `SELECT coalesce(sum(control=? AND target=?), 0), count(*) FROM aws_ct_enabled_controls WHERE region=?`, controlID, targetID, q.region).Scan(&dup, &live); err != nil {
			return err
		}
		if dup > 0 {
			return Failure("ValidationException", "The control is already enabled on this organizational unit.")
		}
		if live >= ctMaxEnabled {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("At most %d controls can be enabled per Region (a simulator limit).", ctMaxEnabled)}
		}
		operation, err = q.ctRecord(tx, "ENABLE_CONTROL", controlID, targetID, arn)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_ct_enabled_controls(arn, region, seq, control, target, parameters, allowed, last_operation)
			VALUES(?, ?, (SELECT coalesce(max(seq), 0) + 1 FROM aws_ct_enabled_controls), ?, ?, ?, ?, ?)`, arn, q.region, controlID, targetID, params, string(allowedJSON), operation)); err != nil {
			return err
		}
		return q.ctPutTags(tx, arn, tags)
	})
	if err != nil {
		return nil, err
	}
	return q.ctOutput(map[string]any{"operationIdentifier": operation, "arn": arn})
}

func (q *request) ctDisable() (map[string]any, error) {
	enabledID, byARN := q.input["enabledControlIdentifier"].(string)
	controlID, hasControl := q.input["controlIdentifier"].(string)
	targetID, hasTarget := q.input["targetIdentifier"].(string)
	if byARN == (hasControl || hasTarget) || !byARN && !(hasControl && hasTarget) {
		return nil, Failure("ValidationException", "Name the enabled control either by enabledControlIdentifier or by both controlIdentifier and targetIdentifier.")
	}
	if err := q.authorizeAction("controltower:DisableGuardrail", "*"); err != nil {
		return nil, err
	}
	if !byARN {
		if err := q.authorize(q.ctEnabledARN("*")); err != nil {
			return nil, err
		}
		err := q.e.store.db.QueryRowContext(q.ctx, `SELECT arn FROM aws_ct_enabled_controls WHERE region=? AND control=? AND target=?`, q.region, controlID, targetID).Scan(&enabledID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ctMissing("The control " + controlID + " on " + targetID)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := q.authorize(enabledID); err != nil {
		return nil, err
	}
	var operation string
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.ctFind(tx, enabledID)
		if err != nil {
			return err
		}
		if operation, err = q.ctRecord(tx, "DISABLE_CONTROL", r.control, r.target, r.arn); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, `DELETE FROM aws_ct_enabled_controls WHERE arn=? AND region=?`, r.arn, q.region))
	})
	if err != nil {
		return nil, err
	}
	return q.ctOutput(map[string]any{"operationIdentifier": operation})
}

func (q *request) ctUpdate() (map[string]any, error) {
	arn, _ := q.input["enabledControlIdentifier"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var operation string
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.ctFind(tx, arn)
		if err != nil {
			return err
		}
		var allowed []string
		if err := json.Unmarshal([]byte(r.allowed), &allowed); err != nil {
			return fmt.Errorf("stored parameter names of %s: %w", arn, err)
		}
		params, err := ctParameters(q.input["parameters"], allowed)
		if err != nil {
			return err
		}
		if params == r.parameters {
			return Failure("ValidationException", "The enabled control already has these parameters; supply parameters that differ from the current ones.")
		}
		if operation, err = q.ctRecord(tx, "UPDATE_ENABLED_CONTROL", r.control, r.target, r.arn); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, `UPDATE aws_ct_enabled_controls SET parameters=?, last_operation=? WHERE arn=? AND region=?`, params, operation, arn, q.region))
	})
	if err != nil {
		return nil, err
	}
	return q.ctOutput(map[string]any{"operationIdentifier": operation})
}

func (q *request) ctGet() (map[string]any, error) {
	arn, _ := q.input["enabledControlIdentifier"].(string)
	if err := q.authorizeAction("controltower:DescribeGuardrailForTarget", "*"); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.ctFind(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	details, err := r.details()
	if err != nil {
		return nil, err
	}
	return q.ctOutput(map[string]any{"enabledControlDetails": details})
}

func ctMatches(filter []string, value string) bool {
	return len(filter) == 0 || slices.Contains(filter, value)
}

func (q *request) ctList() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("controltower:ListGuardrailsForTarget", "*"); err != nil {
		return nil, err
	}
	targetID, hasTarget := q.input["targetIdentifier"].(string)
	children, _ := q.input["includeChildren"].(bool)
	var m []string
	if hasTarget {
		var err error
		if m, err = q.ctTarget(targetID); err != nil {
			return nil, err
		}
	}
	controls := spStrings(lookupPath(q.input, "filter.controlIdentifiers"))
	statuses := spStrings(lookupPath(q.input, "filter.statuses"))
	drifts := spStrings(lookupPath(q.input, "filter.driftStatuses"))
	unreported := len(spStrings(lookupPath(q.input, "filter.parentIdentifiers")))+len(spStrings(lookupPath(q.input, "filter.inheritanceDriftStatuses")))+len(spStrings(lookupPath(q.input, "filter.resourceDriftStatuses"))) > 0
	scope := fmt.Sprintf("%s\x00%t\x00%q\x00%q\x00%q\x00%t", targetID, children, controls, statuses, drifts, unreported)
	items := []ctItem{}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var targets []string
	if hasTarget {
		if err := q.ctUnitExists(tx, m); err != nil {
			return nil, err
		}
		if targets, err = q.ctUnitTree(tx, m, children); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT "+ctEnabledColumns+" FROM aws_ct_enabled_controls WHERE region=? ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := ctScanEnabled(rows.Scan)
		if err != nil {
			return nil, err
		}
		if unreported || hasTarget && !slices.Contains(targets, r.target) || !ctMatches(controls, r.control) || !ctMatches(statuses, "SUCCEEDED") || !ctMatches(drifts, "UNKNOWN") {
			continue
		}
		items = append(items, ctItem{seq: r.seq, value: r.summary()})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := q.ctPage(items, scope, "enabledControls", "nextToken", "maxResults", ctDefaultPageSize, false, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}

type ctOperation struct {
	id, kind, control, target, enabled string
	seq, at                            int64
}

func (o ctOperation) view() map[string]any {
	at := time.UnixMilli(o.at).UTC()
	return map[string]any{
		"operationIdentifier": o.id, "operationType": o.kind, "status": "SUCCEEDED", "startTime": at, "endTime": at,
		"controlIdentifier": o.control, "targetIdentifier": o.target, "enabledControlIdentifier": o.enabled,
	}
}

const ctOperationColumns = "id, seq, type, control, target, enabled_control, at_ms"

func ctScanOperation(scan func(...any) error) (ctOperation, error) {
	var o ctOperation
	err := scan(&o.id, &o.seq, &o.kind, &o.control, &o.target, &o.enabled, &o.at)
	return o, err
}

func (q *request) ctGetOperation() (map[string]any, error) {
	id, _ := q.input["operationIdentifier"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	o, err := ctScanOperation(q.e.store.db.QueryRowContext(q.ctx, "SELECT "+ctOperationColumns+" FROM aws_ct_operations WHERE id=? AND region=? AND at_ms >= ?",
		id, q.region, q.now().Add(-ctOperationRetention).UnixMilli()).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ctMissing("The control operation " + id)
	}
	if err != nil {
		return nil, err
	}
	return q.ctOutput(map[string]any{"controlOperation": o.view()})
}

func (q *request) ctListOperations() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	controls := spStrings(lookupPath(q.input, "filter.controlIdentifiers"))
	targets := spStrings(lookupPath(q.input, "filter.targetIdentifiers"))
	enabled := spStrings(lookupPath(q.input, "filter.enabledControlIdentifiers"))
	statuses := spStrings(lookupPath(q.input, "filter.statuses"))
	kinds := spStrings(lookupPath(q.input, "filter.controlOperationTypes"))
	scope := fmt.Sprintf("%q\x00%q\x00%q\x00%q\x00%q", controls, targets, enabled, statuses, kinds)
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+ctOperationColumns+" FROM aws_ct_operations WHERE region=? AND at_ms >= ? ORDER BY seq DESC",
		q.region, q.now().Add(-ctOperationRetention).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ctItem{}
	for rows.Next() {
		o, err := ctScanOperation(rows.Scan)
		if err != nil {
			return nil, err
		}
		if !ctMatches(controls, o.control) || !ctMatches(targets, o.target) || !ctMatches(enabled, o.enabled) || !ctMatches(statuses, "SUCCEEDED") || !ctMatches(kinds, o.kind) {
			continue
		}
		items = append(items, ctItem{seq: o.seq, value: o.view()})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := q.ctPage(items, scope, "controlOperations", "nextToken", "maxResults", ctOperationsPage, true, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}

// ctTags serves the tags of enabled controls; every other ARN is a landing
// zone or an enabled baseline of the catalog store or does not exist.
func (q *request) ctTags() (map[string]any, error) {
	arn, _ := q.input["resourceArn"].(string)
	if !strings.Contains(arn, ":enabledcontrol/") {
		return q.executeKind()
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.ctFind(tx, arn); err != nil {
			return err
		}
		switch q.op.Name {
		case "TagResource":
			return q.ctPutTags(tx, arn, ctTagInput(q.input["tags"]))
		case "UntagResource":
			for _, key := range spStrings(q.input["tagKeys"]) {
				if _, err := tx.ExecContext(q.ctx, `DELETE FROM aws_ct_tags WHERE arn=? AND key=?`, arn, key); err != nil {
					return err
				}
			}
			return nil
		}
		rows, err := tx.QueryContext(q.ctx, `SELECT key, value FROM aws_ct_tags WHERE arn=?`, arn)
		if err != nil {
			return err
		}
		defer rows.Close()
		tags := map[string]any{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				return err
			}
			tags[k] = v
		}
		out["tags"] = tags
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}
