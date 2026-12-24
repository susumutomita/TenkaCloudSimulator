package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Enabling AWSControlTowerBaseline on an organizational unit registers it, and
// its member accounts appear as child enabled baselines. The simulator puts
// none of the baseline's roles, AWS Config recorders and controls into an
// account, so every operation that would deploy them is FAILED and says so.
// What is true, and what these records hold, is which accounts of the team's
// organization are under which registered unit.

const (
	ctUnitBaseline           = "17BSJV3IGJ2QSGA2" // AWSControlTowerBaseline
	ctIdentityCenterBaseline = "LN25R72TTG6IGPTQ"
	ctNothingDeployed        = "The simulator deploys no resources and enables no controls, so AWSControlTowerBaseline was not set up in the organizational unit or in its member accounts. The enabled baselines are stored as records only."
)

// ctBaselines are the baselines whose identifiers AWS publishes, as the user
// guide lists them (https://docs.aws.amazon.com/controltower/latest/userguide/baseline-api-examples.html).
var ctBaselines = []map[string]any{
	{"id": "4T4HA1KMO10S6311", "name": "AuditBaseline", "description": "Sets up resources to monitor security and compliance of accounts in your organization."},
	{"id": "J8HX46AHS5MIKQPD", "name": "LogArchiveBaseline", "description": "Sets up a central repository for logs of API activities and resource configurations from accounts in your organization."},
	{"id": ctIdentityCenterBaseline, "name": "IdentityCenterBaseline", "description": "Sets up shared resources for AWS Identity Center, which prepares the AWSControlTowerBaseline to set up Identity Center access for accounts."},
	{"id": ctUnitBaseline, "name": "AWSControlTowerBaseline", "description": "Sets up resources and mandatory controls for member accounts within the target OU, required for AWS Control Tower governance."},
	{"id": "3WPD0NA6TJ9AOMU2", "name": "BackupCentralVaultBaseline", "description": "Sets up central AWS Backup vault in your organization."},
	{"id": "H6C5JFCJJ3CPU3J5", "name": "BackupAdminBaseline", "description": "Sets up delegated admin and AWS Backup Audit Manager."},
	{"id": "APO9ATVPBKFRRGLK", "name": "BackupBaseline", "description": "Sets up local Backup vault and attach Backup policy."},
}

var ctBaseline = &Resource{
	Kind: "baseline", Shape: "BaselineSummary", ID: "name", IDMember: "id", ARNMember: "arn", NameMember: "name",
	ARN:      "arn:{partition}:controltower:{region}::baseline/{id}",
	Supplied: func(*Config) []map[string]any { return ctBaselines },
}

// ctEnabledBaseline is named after its target, so a unit or an account has one.
// The row of an account keeps the ARN of its unit's row as parentIdentifier.
var ctEnabledBaseline = &Resource{
	Kind: "enabledBaseline", Shape: "EnabledBaselineDetails", Summary: "EnabledBaselineSummary",
	ARN:       "arn:{partition}:controltower:{region}:{account}:enabledbaseline/{id}",
	ARNMember: "arn", NameMember: "targetIdentifier", Unique: true, ID: "alnum:16", IdentityOnly: true, Limit: 500, TagOnCreate: "TagResource",
}

var ctBaselineOps = []Op{
	{Name: "ListBaselines", Kind: List, Resource: "baseline", ListRequiresWildcard: true},
	{Name: "GetBaseline", Kind: Read, Resource: "baseline", Lookup: "baselineIdentifier"},
	{Name: "EnableBaseline", Kind: Create, Resource: "enabledBaseline", Record: ctBaselineChange("ENABLE_BASELINE"),
		AuthorizeResource: func(*request, string) string { return "*" }},
	{Name: "GetEnabledBaseline", Kind: Read, Resource: "enabledBaseline", Described: true, Lookup: "enabledBaselineIdentifier", Handle: ctGetEnabledBaseline},
	{Name: "ListEnabledBaselines", Kind: List, Resource: "enabledBaseline", Described: true, Handle: ctListEnabledBaselines},
	{Name: "UpdateEnabledBaseline", Kind: Update, Resource: "enabledBaseline", Lookup: "enabledBaselineIdentifier", Record: ctBaselineChange("UPDATE_ENABLED_BASELINE"),
		Fields: []string{"baselineVersion", "parameters"}, Guard: ctNotInherited},
	{Name: "ResetEnabledBaseline", Kind: Update, Resource: "enabledBaseline", Lookup: "enabledBaselineIdentifier", Record: ctBaselineChange("RESET_ENABLED_BASELINE"),
		Guard: ctNotInherited},
	{Name: "DisableBaseline", Kind: Delete, Resource: "enabledBaseline", Lookup: "enabledBaselineIdentifier", Record: ctBaselineChange("DISABLE_BASELINE")},
	{Name: "GetBaselineOperation", Kind: Native, Handle: ctFinishedOperation(ctBaselineHistory, "baselineOperation")},
}

// ctConsoleActions are the older actions that the service authorization
// reference lists for a baseline operation beside its own; all are on "*".
var ctConsoleActions = map[string][]string{
	"EnableBaseline": {"ManageOrganizationalUnit"}, "UpdateEnabledBaseline": {"ManageOrganizationalUnit"}, "ResetEnabledBaseline": {"ManageOrganizationalUnit"},
	"DisableBaseline":      {"DeregisterOrganizationalUnit"},
	"GetEnabledBaseline":   {"DescribeManagedAccount", "DescribeManagedOrganizationalUnit"},
	"ListEnabledBaselines": {"ListManagedAccounts", "ListManagedOrganizationalUnits"},
	"GetBaselineOperation": {"DescribeRegisterOrganizationalUnitOperation"},
}

// ctPreflight checks the older actions, and refuses to change the enabled
// baseline that is part of the landing zone and has no row of its own.
func ctPreflight(q *request) error {
	for _, action := range ctConsoleActions[q.op.Name] {
		if err := q.authorizeAction("controltower:"+action, "*"); err != nil {
			return err
		}
	}
	if q.op.Resource != ctEnabledBaseline.Kind || q.op.Kind != Update && q.op.Kind != Delete {
		return nil
	}
	if err := q.authorize(q.identifier()); err != nil {
		return err
	}
	zone, err := q.ctZone(q.e.store.db)
	if err != nil || zone == nil || q.identifier() != ctIdentityCenter(zone) {
		return err
	}
	return Failure("ValidationException", "The landing zone manages this enabled IdentityCenterBaseline. Change accessManagement in the manifest of the landing zone instead.")
}

// ctInherited reports the row of a member account.
func ctInherited(r row) bool { return strings.Contains(r.Name, ":account/") }

// ctNotInherited keeps the writes of a unit away from the row of an account.
func ctNotInherited(_ *request, target row, _ *row) error {
	if ctInherited(target) {
		return Failure("ValidationException", "A child enabled baseline is changed only through the enabled baseline of its organizational unit.")
	}
	return nil
}

// ctZone returns the landing zone whose home Region is the request's, or nil.
func (q *request) ctZone(tx querier) (*row, error) {
	rows, err := listRegion(tx, q.b.spec.Model, q.region, ctLandingZone.Kind)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// ctIdentityCenter is the ARN of the IdentityCenterBaseline that a landing zone
// with accessManagement enables, or "" without it.
func ctIdentityCenter(zone *row) string {
	manifest, _ := zone.Document["manifest"].(map[string]any)
	if !ctDeploys(manifest, "accessManagement") {
		return ""
	}
	return strings.Replace(zone.ARN, ":landingzone/", ":enabledbaseline/", 1)
}

// ctAccounts maps the ARN of every account of the team's organization to the
// identifier of the root or unit that holds it now. The management account
// never leaves the root, so an account in a unit is a member account.
func (q *request) ctAccounts(tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(q.ctx, `SELECT 'arn:aws:organizations::'||d.management||':account/'||d.id||'/'||m.account, m.parent
		FROM aws_org_members m JOIN aws_org_directory d ON d.id=m.org WHERE d.management=?`, q.e.cfg.Account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var arn, holder string
		if err := rows.Scan(&arn, &holder); err != nil {
			return nil, err
		}
		out[arn] = holder
	}
	return out, rows.Err()
}

// ctBaselineChange stores a finished baseline operation in the transaction of
// its write, together with what the write means for the member accounts.
func ctBaselineChange(kind string) func(*request, *sql.Tx, *row) error {
	return func(q *request, tx *sql.Tx, r *row) error {
		check, failure := q.ctMayGovern, ctNothingDeployed
		if q.op.Kind == Delete {
			check, failure = q.ctMayRelease, ""
		}
		if err := check(tx, r); err != nil {
			return err
		}
		id, err := q.ctKeepOperation(tx, ctBaselineHistory, "type, failure", kind, failure)
		if err != nil {
			return err
		}
		r.Document["operationIdentifier"] = id
		if q.op.Kind == Delete {
			return q.ctForget(tx, r)
		}
		r.Document["statusSummary"] = map[string]any{"status": "FAILED", "lastOperationIdentifier": id}
		return q.ctInherit(tx, r)
	}
}

// ctMayGovern applies the documented conditions for registering a unit.
func (q *request) ctMayGovern(tx *sql.Tx, r *row) error {
	refuse := func(format string, args ...any) error {
		return Failure("ValidationException", fmt.Sprintf(format, args...))
	}
	identifier := dataText(r.Document["baselineIdentifier"])
	baseline, err := suppliedRow(q.current(ctBaseline, nil), func(b row) bool { return b.ARN == identifier })
	if err != nil {
		return ctMissing("The baseline " + identifier)
	}
	if baseline.ID != ctUnitBaseline {
		return refuse("The simulator enables AWSControlTowerBaseline only, not %s.", baseline.Name)
	}
	unit, err := q.ctTarget(r.Name)
	if err != nil {
		return err
	}
	if err := q.ctUnitExists(tx, unit); err != nil {
		return err
	}
	zone, err := q.ctZone(tx)
	if err != nil {
		return err
	}
	if zone == nil {
		return refuse("An organizational unit is registered with a landing zone, and none has its home Region in %s.", q.region)
	}
	version := dataText(zone.Document["version"])
	manifest, _ := zone.Document["manifest"].(map[string]any)
	if version == ctNewestLandingZone && !ctDeploys(manifest, "config") {
		return refuse("AWSControlTowerBaseline requires the AWS Config integration: enable config in the manifest of the landing zone.")
	}
	if err := q.ctUnitPlace(tx, unit, manifest); err != nil {
		return err
	}
	previous, err := findARN(tx, r.Service, r.ARN)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	newest := ctVersions[version].baseline
	if wanted := r.Document["baselineVersion"]; wanted != newest && wanted != previous.Document["baselineVersion"] {
		return refuse("Landing zone version %s needs AWSControlTowerBaseline version %s.", version, newest)
	}
	arn := ctIdentityCenter(zone)
	if arn == "" && q.input["parameters"] == nil {
		delete(r.Document, "parameters") // Stored while the landing zone had accessManagement.
	}
	if q.op.Name == "ResetEnabledBaseline" {
		return nil
	}
	given, _ := r.Document["parameters"].([]any)
	if arn == "" && len(given) > 0 {
		return refuse("The landing zone does not manage IAM Identity Center, so AWSControlTowerBaseline takes no parameters.")
	} else if arn != "" && !reflect.DeepEqual(given, []any{map[string]any{"key": "IdentityCenterEnabledBaselineArn", "value": arn}}) {
		return refuse("The landing zone manages IAM Identity Center, so parameters must hold IdentityCenterEnabledBaselineArn with the value %s and nothing else.", arn)
	}
	return nil
}

// ctUnitPlace refuses the Security unit, everything under it, and a unit whose
// parent unit is not registered.
func (q *request) ctUnitPlace(tx *sql.Tx, unit []string, manifest map[string]any) error {
	accounts, err := q.ctAccounts(tx)
	if err != nil {
		return err
	}
	// The Security unit holds the accounts of the service integrations.
	security := map[string]bool{}
	for _, part := range []string{"securityRoles", "centralizedLogging", "config"} {
		if ctDeploys(manifest, part) {
			security[accounts[fmt.Sprintf("arn:aws:organizations::%s:account/%s/%v", unit[1], unit[2], lookupPath(manifest, part+".accountId"))]] = true
		}
	}
	rows, err := tx.QueryContext(q.ctx, `WITH RECURSIVE up(id, name, parent, height) AS (
		SELECT id, name, parent, 0 FROM aws_org_units WHERE id=? UNION ALL
		SELECT u.id, u.name, u.parent, height+1 FROM aws_org_units u JOIN up ON u.id=up.parent)
		SELECT id, name FROM up ORDER BY height`, unit[3])
	if err != nil {
		return err
	}
	defer rows.Close()
	var above []string
	top := ""
	for rows.Next() {
		var id string
		if err := rows.Scan(&id, &top); err != nil {
			return err
		}
		above = append(above, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if slices.ContainsFunc(above, func(id string) bool { return security[id] }) || top == lookupPath(manifest, "organizationStructure.security.name") {
		return Failure("ValidationException", "AWSControlTowerBaseline does not apply to the Security organizational unit of the landing zone or to a unit under it.")
	}
	if len(above) == 1 {
		return nil
	}
	parent := strings.TrimSuffix(unit[0], unit[3]) + above[1]
	registered, err := nameTaken(tx, q.b.spec.Model, q.region, ctEnabledBaseline.Kind, "", parent)
	if err == nil && !registered {
		err = Failure("ValidationException", "The parent organizational unit "+parent+" is not registered. Register it first.")
	}
	return err
}

// ctInherit gives every account that is in the unit now the configuration of
// the unit's row. An account that came from another registered unit keeps its
// row and changes the parent.
func (q *request) ctInherit(tx *sql.Tx, parent *row) error {
	accounts, err := q.ctAccounts(tx)
	if err != nil {
		return err
	}
	for _, account := range slices.Sorted(maps.Keys(accounts)) {
		if accounts[account] != chainID(parent.Name) {
			continue
		}
		child, err := findBy(tx, parent.Service, parent.Region, parent.Kind, "", account, "name")
		known := err == nil
		if errors.Is(err, sql.ErrNoRows) {
			child = row{Service: parent.Service, Region: parent.Region, Kind: parent.Kind, Name: account, Tags: map[string]string{}}
			child.ID, err = newID(ctEnabledBaseline.ID, "")
			child.ARN = q.formatARN(ctEnabledBaseline, child.ID, account, nil)
		}
		if err != nil {
			return err
		}
		child.Document = maps.Clone(parent.Document)
		child.Document["arn"], child.Document["targetIdentifier"], child.Document["parentIdentifier"] = child.ARN, account, parent.ARN
		// The write of the unit's row checks the metadata budget for all.
		if known {
			err = updateUnchecked(tx, child)
		} else if err = admitNewResource(tx, ctEnabledBaseline, &child, nil); err == nil {
			err = insertUnchecked(tx, child)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ctMayRelease applies the documented conditions for deregistering a unit, and
// for disabling the row of an account: only one that has left its unit.
func (q *request) ctMayRelease(tx *sql.Tx, r *row) error {
	refuse := func(message string) error {
		return &fault{kind: "conflict", code: "ConflictException", message: message}
	}
	accounts, err := q.ctAccounts(tx)
	if err != nil {
		return err
	}
	if ctInherited(*r) {
		parent, err := findARN(tx, r.Service, dataText(r.Document["parentIdentifier"]))
		if err == nil && accounts[r.Name] == chainID(parent.Name) {
			return refuse("A child enabled baseline cannot be disabled while its account is in the registered organizational unit.")
		}
		return err
	}
	unit := chainID(r.Name)
	if slices.Contains(slices.Collect(maps.Values(accounts)), unit) {
		return refuse("The organizational unit still holds member accounts. Move them out before you disable its baseline.")
	}
	var nested, controls bool
	if err := tx.QueryRowContext(q.ctx, `SELECT
		EXISTS(SELECT 1 FROM aws_org_units u JOIN aws_catalog_resources g ON g.service=? AND g.region=? AND g.kind=? AND g.parent='' AND g.name=?||u.id WHERE u.parent=?),
		EXISTS(SELECT 1 FROM aws_ct_enabled_controls WHERE region=? AND target=?)`,
		r.Service, r.Region, r.Kind, strings.TrimSuffix(r.Name, unit), unit, r.Region, r.Name).Scan(&nested, &controls); err != nil {
		return err
	}
	if nested {
		return refuse("Can't perform DisableBaseline on a parent target with governed child OUs.")
	}
	if controls {
		return refuse("The organizational unit still has enabled controls. Disable them before you disable its baseline.")
	}
	return nil
}

// ctForget removes the rows of accounts that left the unit and were not
// enrolled in another one: nothing of the baseline stayed in them.
func (q *request) ctForget(tx *sql.Tx, parent *row) error {
	rows, err := listRegion(tx, parent.Service, parent.Region, parent.Kind)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Document["parentIdentifier"] == parent.ARN {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// ctEnabledBaselines reads the enabled baselines of the Region as they stand
// against the organization now. Inheritance is DRIFTED for a unit with an
// account that its row does not cover, and for an account that left its unit,
// which then has no parent. IN_SYNC is never claimed: no account is inspected.
func (q *request) ctEnabledBaselines() ([]row, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	zone, err := q.ctZone(tx)
	if err != nil || zone == nil {
		return nil, err // Enabled baselines are deleted with their landing zone.
	}
	accounts, err := q.ctAccounts(tx)
	if err != nil {
		return nil, err
	}
	rows, err := listRegion(tx, zone.Service, zone.Region, ctEnabledBaseline.Kind)
	if err != nil {
		return nil, err
	}
	units := map[string]string{}
	for _, r := range rows {
		if !ctInherited(r) {
			units[r.ARN] = chainID(r.Name)
		}
	}
	drift := func(r row) {
		r.Document["driftStatusSummary"] = map[string]any{"types": map[string]any{"inheritance": map[string]any{"status": "DRIFTED"}}}
	}
	uncovered := maps.Clone(accounts)
	for _, r := range rows {
		if !ctInherited(r) {
			continue
		}
		if accounts[r.Name] == units[dataText(r.Document["parentIdentifier"])] {
			delete(uncovered, r.Name)
			continue
		}
		drift(r)
		delete(r.Document, "parentIdentifier")
	}
	behind := slices.Collect(maps.Values(uncovered))
	for _, r := range rows {
		if unit := units[r.ARN]; unit != "" && slices.Contains(behind, unit) {
			drift(r)
		}
	}
	if arn := ctIdentityCenter(zone); arn != "" {
		for account := range accounts {
			if strings.HasSuffix(account, "/"+q.e.cfg.Account) {
				rows = append([]row{{ARN: arn, Kind: ctEnabledBaseline.Kind, Seq: zone.Seq, Document: map[string]any{
					"arn": arn, "baselineIdentifier": q.formatARN(ctBaseline, ctIdentityCenterBaseline, "", nil), "targetIdentifier": account,
					"statusSummary": map[string]any{"status": "FAILED"}}}}, rows...)
			}
		}
	}
	return rows, nil
}

func ctGetEnabledBaseline(q *request) (map[string]any, error) {
	arn := q.identifier()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	rows, err := q.ctEnabledBaselines()
	if err != nil {
		return nil, err
	}
	r, err := suppliedRow(rows, func(r row) bool { return r.ARN == arn })
	if err != nil {
		return nil, ctMissing("The enabled baseline " + arn)
	}
	return q.output(r, nil), nil
}

func ctListEnabledBaselines(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.ctEnabledBaselines()
	if err != nil {
		return nil, err
	}
	selects := func(member string, value any) bool {
		return ctMatches(spStrings(lookupPath(q.input, "filter."+member)), dataText(value))
	}
	// A request that names its targets gets them, accounts too.
	accounts := q.input["includeChildren"] == true || lookupPath(q.input, "filter.targetIdentifiers") != nil
	items := []ctItem{}
	for _, r := range rows {
		if (accounts || !ctInherited(r)) && selects("targetIdentifiers", r.Document["targetIdentifier"]) && selects("baselineIdentifiers", r.Document["baselineIdentifier"]) &&
			selects("parentIdentifiers", r.Document["parentIdentifier"]) && selects("statuses", lookupPath(r.Document, "statusSummary.status")) &&
			selects("inheritanceDriftStatuses", lookupPath(r.Document, "driftStatusSummary.types.inheritance.status")) {
			items = append(items, ctItem{seq: r.Seq, value: r.Document})
		}
	}
	out := map[string]any{}
	if err := q.ctPage(items, fingerprint(q.input, "nextToken", "maxResults"), "enabledBaselines", "nextToken", "maxResults", ctDefaultPageSize, false, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}
