package catalog

import (
	"cmp"
	"database/sql"
	"errors"
	"maps"
	"reflect"
	"slices"
	"time"
)

// AWS Lake Formation permissions on Data Catalog databases and tables.
//
// A grant is kept inside the stored Glue row it is about, in the official
// PrincipalResourcePermissions form. So a grant cannot name a missing object,
// and it leaves with the object, as AWS documents ("When you delete a Data
// Catalog object, all permissions that are associated with the object become
// invalid"). A row without the member was stored before the simulator kept
// permissions and has the documented state of existing Glue resources, ALL for
// IAM_ALLOWED_PRINCIPALS, so no database file needs a migration.
const (
	lakeFormationGrants    = "LakeFormationGrants"
	lakeFormationMaxGrants = 50 // on one database or table; a simulator limit
	lakeFormationEveryone  = "IAM_ALLOWED_PRINCIPALS"
)

// lakeFormationIAMOnly is the one non-empty value AWS permits for the default
// permissions of new databases and tables: IAM policies alone decide.
var lakeFormationIAMOnly = []any{map[string]any{"Principal": map[string]any{"DataLakePrincipalIdentifier": lakeFormationEveryone}, "Permissions": []any{"ALL"}}}

// lakeFormationInitialSettings are the settings of a Region that stored none.
var lakeFormationInitialSettings = map[string]any{
	"DataLakeAdmins": []any{}, "ReadOnlyAdmins": []any{}, "TrustedResourceOwners": []any{},
	"CreateDatabaseDefaultPermissions": lakeFormationIAMOnly,
	"CreateTableDefaultPermissions":    lakeFormationIAMOnly,
	"Parameters":                       map[string]any{"CROSS_ACCOUNT_VERSION": "4", "SET_CONTEXT": "TRUE"}}

// lakeFormationPermissions lists what AWS lets a principal hold on each
// supported member of the official Resource structure.
var lakeFormationPermissions = map[string][]any{
	"Database": {"ALL", "ALTER", "CREATE_TABLE", "DESCRIBE", "DROP"},
	"Table":    {"ALL", "ALTER", "DELETE", "DESCRIBE", "DROP", "INSERT", "SELECT"},
}

// lakeFormationObject is what a grant is about: a database, one table, or with
// an empty table name every table of the database.
type lakeFormationObject struct{ kind, database, table string }

func lakeFormationObjectOf(r row) lakeFormationObject {
	if r.Kind == "database" {
		return lakeFormationObject{"Database", r.Name, ""}
	}
	return lakeFormationObject{"Table", r.Parent, r.Name}
}

func (o lakeFormationObject) name() string { return cmp.Or(o.table, o.database) }

// resource is the official Resource structure that names the object.
func (o lakeFormationObject) resource(account string) map[string]any {
	named := map[string]any{"CatalogId": account}
	switch {
	case o.kind == "Database":
		named["Name"] = o.database
	case o.table == "":
		named["DatabaseName"], named["TableWildcard"] = o.database, map[string]any{}
	default:
		named["DatabaseName"], named["Name"] = o.database, o.table
	}
	return map[string]any{o.kind: named}
}

// lakeFormationTarget reads the Resource member of a request.
func (q *request) lakeFormationTarget() (lakeFormationObject, error) {
	var o lakeFormationObject
	resource, _ := q.input["Resource"].(map[string]any)
	for kind := range resource {
		o.kind = kind
	}
	if len(resource) != 1 || lakeFormationPermissions[o.kind] == nil {
		return o, Failure("InvalidInputException", "Resource must hold exactly one of Database and Table: the simulator keeps no permissions on other resources.")
	}
	named, _ := resource[o.kind].(map[string]any)
	if id, ok := named["CatalogId"]; ok && id != q.e.cfg.Account {
		return o, Failure("InvalidInputException", "CatalogId must be the simulator account "+q.e.cfg.Account+".")
	}
	if o.kind == "Database" {
		o.database = dataText(named["Name"])
		return o, nil
	}
	o.database, o.table = dataText(named["DatabaseName"]), dataText(named["Name"])
	if _, every := named["TableWildcard"]; every == (o.table != "") {
		return o, Failure("InvalidInputException", "A Table resource needs either Name or TableWildcard.")
	}
	return o, nil
}

func lakeFormationID(principal any) string {
	named, _ := principal.(map[string]any)
	return dataText(named["DataLakePrincipalIdentifier"])
}

// lakeFormationPrincipal reads the Principal member of a request.
func (q *request) lakeFormationPrincipal() (string, error) {
	id := lakeFormationID(q.input["Principal"])
	if m := eksPrincipal.FindStringSubmatch(id); id != lakeFormationEveryone && (m == nil || m[1] != q.e.cfg.Account) {
		return "", Failure("InvalidInputException", "Principal must be "+lakeFormationEveryone+" or the ARN of an IAM user or role of the simulator account.")
	}
	return id, nil
}

// lakeFormationIs reports whether a principal identifier names the calling
// simulator identity, as an IAM user or as an IAM role.
func (q *request) lakeFormationIs(id string) bool {
	m := eksPrincipal.FindStringSubmatch(id)
	return id == q.cpCaller() || m != nil && m[1] == q.e.cfg.Account && m[3] == q.principal
}

func lakeFormationSettingsOf(db querier, region string) (map[string]any, error) {
	r, err := find(db, "lakeformation", region, "dataLakeSettings", "", "default")
	if errors.Is(err, sql.ErrNoRows) {
		return lakeFormationInitialSettings, nil
	}
	settings, _ := r.Document["DataLakeSettings"].(map[string]any)
	return settings, err
}

// lakeFormationAdministers reports whether the caller is on one of the named
// administrator lists of the data lake settings. The simulator's local
// administrator always is: it can write those lists itself.
func (q *request) lakeFormationAdministers(db querier, lists ...string) (bool, error) {
	if q.principal == q.e.cfg.DefaultPrincipal {
		return true, nil
	}
	settings, err := lakeFormationSettingsOf(db, q.region)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(lists, func(list string) bool {
		return slices.ContainsFunc(anyList(settings[list]), func(p any) bool { return q.lakeFormationIs(lakeFormationID(p)) })
	}), nil
}

func (q *request) lakeFormationGrant(id string, o lakeFormationObject, permissions, grantable []any) map[string]any {
	return map[string]any{"Principal": map[string]any{"DataLakePrincipalIdentifier": id}, "Resource": o.resource(q.e.cfg.Account),
		"Permissions": permissions, "PermissionsWithGrantOption": grantable}
}

// lakeFormationDefaults are the grants a default-permissions list gives r.
func (q *request) lakeFormationDefaults(r row, defaults any) []any {
	grants := []any{}
	for _, item := range anyList(defaults) {
		given, _ := item.(map[string]any)
		grants = append(grants, q.lakeFormationGrant(lakeFormationID(given["Principal"]), lakeFormationObjectOf(r), anyList(given["Permissions"]), []any{}))
	}
	return grants
}

// lakeFormationStored returns the grants kept on a database or table.
func (q *request) lakeFormationStored(r row) []any {
	if grants, ok := r.Document[lakeFormationGrants].([]any); ok {
		return grants
	}
	return q.lakeFormationDefaults(r, lakeFormationIAMOnly)
}

// lakeFormationCreating is the Record of the Glue operations that create a
// database or table. It gives the object its first grants: the default
// permissions in force, and ALL with the grant option for its creator. A table
// follows the defaults its database took from the settings.
func lakeFormationCreating(q *request, tx *sql.Tx, r *row) error {
	var defaults any = lakeFormationIAMOnly
	if r.Kind == "database" {
		settings, err := lakeFormationSettingsOf(tx, r.Region)
		if err != nil {
			return err
		}
		defaults = settings["CreateDatabaseDefaultPermissions"]
		r.Document["CreateTableDefaultPermissions"] = append([]any{}, anyList(settings["CreateTableDefaultPermissions"])...)
	} else {
		database, err := find(tx, "glue", r.Region, "database", "", r.Parent)
		if errors.Is(err, sql.ErrNoRows) {
			return lakeFormationMissing(lakeFormationObject{"Database", r.Parent, ""})
		}
		if err != nil {
			return err
		}
		if kept, ok := database.Document["CreateTableDefaultPermissions"]; ok {
			defaults = kept
		}
	}
	r.Document[lakeFormationGrants] = append(q.lakeFormationDefaults(*r, defaults),
		q.lakeFormationGrant(q.cpCaller(), lakeFormationObjectOf(*r), []any{"ALL"}, []any{"ALL"}))
	return nil
}

// lakeFormationReach collects the grants on an object of the kind from the rows
// that keep them: its own row and, for a table, its database, whose Table
// grants are those on every table.
func (q *request) lakeFormationReach(kind string, rows ...row) []any {
	var reach []any
	for _, r := range rows {
		for _, item := range q.lakeFormationStored(r) {
			grant, _ := item.(map[string]any)
			if resource, _ := grant["Resource"].(map[string]any); resource[kind] != nil {
				reach = append(reach, item)
			}
		}
	}
	return reach
}

// lakeFormationHeld collects what the grants give the caller in a member:
// Permissions or PermissionsWithGrantOption.
func (q *request) lakeFormationHeld(member string, grants []any) []any {
	var held []any
	for _, item := range grants {
		grant, _ := item.(map[string]any)
		if id := lakeFormationID(grant["Principal"]); id == lakeFormationEveryone || q.lakeFormationIs(id) {
			held = append(held, anyList(grant[member])...)
		}
	}
	return held
}

func lakeFormationWithin(wanted, set []any) bool {
	return !slices.ContainsFunc(wanted, func(p any) bool { return !slices.Contains(set, p) })
}

// lakeFormationCovers reports whether held permits everything wanted; ALL does.
func lakeFormationCovers(held []any, wanted ...any) bool {
	return slices.Contains(held, any("ALL")) || lakeFormationWithin(wanted, held)
}

func lakeFormationRefusal(required, name string) error {
	return &fault{kind: "denied", message: "Insufficient Lake Formation permission(s): Required " + required + " on " + name}
}

// lakeFormationDescribe is the Guard of a Data Catalog read. Any permission on
// the object implies DESCRIBE, and administrators can describe every object.
func lakeFormationDescribe(q *request, target row, parent *row) error {
	o, rows := lakeFormationObjectOf(target), []row{target}
	if parent != nil {
		rows = append(rows, *parent)
	}
	if len(q.lakeFormationHeld("Permissions", q.lakeFormationReach(o.kind, rows...))) > 0 {
		return nil
	}
	admin, err := q.lakeFormationAdministers(q.e.store.db, "DataLakeAdmins", "ReadOnlyAdmins")
	if err != nil || admin {
		return err
	}
	return lakeFormationRefusal("Describe", o.name())
}

// lakeFormationRows reads the row that keeps the grants on o, followed for one
// table by its database.
func (q *request) lakeFormationRows(db querier, o lakeFormationObject) ([]row, error) {
	database, err := findBy(db, "glue", q.region, "database", "", o.database, "name")
	if err != nil || o.table == "" {
		return []row{database}, err
	}
	table, err := findBy(db, "glue", q.region, "table", database.ID, o.table, "name")
	return []row{table, database}, err
}

func lakeFormationMissing(o lakeFormationObject) error {
	return &fault{kind: "notfound", message: "The " + o.kind + " " + o.name() + " does not exist in the Data Catalog."}
}

// lakeFormationChange serves GrantPermissions and RevokePermissions.
func lakeFormationChange(q *request) (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"Principal": true, "Resource": true, "Permissions": true, "PermissionsWithGrantOption": true}); err != nil {
		return nil, err
	}
	o, err := q.lakeFormationTarget()
	if err != nil {
		return nil, err
	}
	id, err := q.lakeFormationPrincipal()
	if err != nil {
		return nil, err
	}
	permissions, grantable := anyList(q.input["Permissions"]), anyList(q.input["PermissionsWithGrantOption"])
	named, allowed, revoke := slices.Concat(permissions, grantable), lakeFormationPermissions[o.kind], q.op.Name == "RevokePermissions"
	switch {
	case !lakeFormationWithin(named, allowed):
		return nil, Failure("InvalidInputException", "A permission is not one that Lake Formation defines for a "+o.kind+".")
	case id == lakeFormationEveryone && (len(grantable) > 0 || !lakeFormationWithin(permissions, []any{"ALL"})):
		return nil, Failure("InvalidInputException", lakeFormationEveryone+" can only hold ALL, without the grant option.")
	case len(named) == 0 || !revoke && !lakeFormationWithin(grantable, permissions):
		return nil, Failure("InvalidInputException", "Name at least one permission; PermissionsWithGrantOption must be a subset of the granted Permissions.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// AWS also requires the Glue read of the object named in a grant.
	action, target := "glue:GetDatabase", "database/"+o.database
	if o.kind == "Table" {
		action, target = "glue:GetTable", "table/"+o.database+"/"+cmp.Or(o.table, "*")
	}
	if err := q.authorizeAction(action, "arn:aws:glue:"+q.region+":"+q.e.cfg.Account+":"+target); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		rows, err := q.lakeFormationRows(tx, o)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return err
		}
		admin, err := q.lakeFormationAdministers(tx, "DataLakeAdmins")
		if err != nil {
			return err
		}
		if !admin && (missing || !lakeFormationCovers(q.lakeFormationHeld("PermissionsWithGrantOption", q.lakeFormationReach(o.kind, rows...)), named...)) {
			return lakeFormationRefusal("a data lake administrator, or the permissions with the grant option,", o.name())
		}
		if missing {
			return lakeFormationMissing(o)
		}
		grants := slices.Clone(q.lakeFormationStored(rows[0]))
		var held, options []any
		at := slices.IndexFunc(grants, func(item any) bool {
			grant, _ := item.(map[string]any)
			return lakeFormationID(grant["Principal"]) == id && reflect.DeepEqual(grant["Resource"], o.resource(q.e.cfg.Account))
		})
		if at < 0 {
			at, grants = len(grants), append(grants, nil)
		} else if grant, ok := grants[at].(map[string]any); ok {
			held, options = anyList(grant["Permissions"]), anyList(grant["PermissionsWithGrantOption"])
		}
		if revoke && (!lakeFormationWithin(permissions, held) || !lakeFormationWithin(grantable, options)) {
			return Failure("InvalidInputException", "No permissions revoked. The grantee does not hold every permission named on "+o.name()+".")
		}
		keep := func(old, named []any) []any {
			return slices.DeleteFunc(slices.Clone(allowed), func(p any) bool {
				return !slices.Contains(old, p) && (revoke || !slices.Contains(named, p)) || revoke && slices.Contains(named, p)
			})
		}
		if held = keep(held, permissions); revoke {
			// Revoking a permission also takes its grant option.
			options = keep(options, named)
		} else {
			options = keep(options, grantable)
		}
		if len(held) == 0 {
			grants = slices.Delete(grants, at, at+1)
		} else {
			grant := q.lakeFormationGrant(id, o, held, options)
			grant["LastUpdated"], grant["LastUpdatedBy"] = q.now().Format(time.RFC3339Nano), q.cpCaller()
			grants[at] = grant
		}
		if len(grants) > lakeFormationMaxGrants {
			return &fault{kind: "limit", message: "The simulator keeps at most 50 grants on one database or table."}
		}
		rows[0].Document[lakeFormationGrants] = grants
		return updateRow(tx, rows[0])
	})
}

// lakeFormationList serves ListPermissions. An administrator sees every grant;
// another caller sees only the permissions it holds itself on that object.
func lakeFormationList(q *request) (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"Principal": true, "Resource": true, "ResourceType": true, "NextToken": true, "MaxResults": true}); err != nil {
		return nil, err
	}
	var err error
	var id string
	if _, ok := q.input["Principal"]; ok {
		if id, err = q.lakeFormationPrincipal(); err != nil {
			return nil, err
		}
	}
	kinds := []string{"Database", "Table"}
	if kind, ok := q.input["ResourceType"].(string); ok {
		at := slices.Index([]string{"DATABASE", "TABLE"}, kind)
		if at < 0 {
			return nil, Failure("InvalidInputException", "ResourceType must be DATABASE or TABLE: the simulator keeps no permissions on other resources.")
		}
		kinds = kinds[at : at+1]
	}
	var o lakeFormationObject
	var wanted []any
	if _, ok := q.input["Resource"]; ok {
		if o, err = q.lakeFormationTarget(); err != nil {
			return nil, err
		}
		wanted = append(wanted, o.resource(q.e.cfg.Account))
		if id != "" && o.table != "" {
			// A principal and a resource ask for the effective permissions, which
			// a grant on every table of the database is part of.
			wanted = append(wanted, lakeFormationObject{o.kind, o.database, ""}.resource(q.e.cfg.Account))
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	scope, after := q.principal+"\x00"+fingerprint(q.input, "NextToken", "MaxResults"), int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
	}
	limit := 100
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	db := q.e.store.db
	admin, err := q.lakeFormationAdministers(db, "DataLakeAdmins", "ReadOnlyAdmins")
	if err != nil {
		return nil, err
	}
	var rows []row
	if wanted != nil {
		if rows, err = q.lakeFormationRows(db, o); errors.Is(err, sql.ErrNoRows) {
			err = lakeFormationMissing(o)
		}
	} else if rows, err = listKind(db, "glue", "database"); err == nil {
		var tables []row
		tables, err = listKind(db, "glue", "table")
		rows = slices.DeleteFunc(append(rows, tables...), func(r row) bool { return r.Region != q.region })
	}
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.Seq, b.Seq) })
	databases := map[string]row{}
	for _, r := range rows {
		if r.Kind == "database" {
			databases[r.ID] = r
		}
	}
	page, last, next := []any{}, int64(0), ""
	for _, r := range rows {
		keepers := []row{r}
		if r.Kind == "table" {
			keepers = append(keepers, databases[r.Parent])
		}
		for i, item := range q.lakeFormationStored(r) {
			grant, _ := item.(map[string]any)
			resource, _ := grant["Resource"].(map[string]any)
			at, kind := r.Seq*lakeFormationMaxGrants+int64(i), "Table"
			if resource["Database"] != nil {
				kind = "Database"
			}
			if at <= after || !slices.Contains(kinds, kind) || id != "" && id != lakeFormationID(grant["Principal"]) ||
				wanted != nil && !slices.ContainsFunc(wanted, func(w any) bool { return reflect.DeepEqual(w, any(resource)) }) {
				continue
			}
			if !admin {
				held := q.lakeFormationHeld("Permissions", q.lakeFormationReach(kind, keepers...))
				visible := func(member string) []any {
					return slices.DeleteFunc(slices.Clone(anyList(grant[member])), func(p any) bool { return !lakeFormationCovers(held, p) })
				}
				grant = maps.Clone(grant)
				grant["Permissions"], grant["PermissionsWithGrantOption"] = visible("Permissions"), visible("PermissionsWithGrantOption")
				if len(anyList(grant["Permissions"])) == 0 {
					continue
				}
			}
			if len(page) == limit {
				next = pageToken(q.op.Name, q.region, scope, last)
				break
			}
			page, last = append(page, grant), at
		}
		if next != "" {
			break
		}
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	listed, _ := enc.project("PrincipalResourcePermissionsList", page, 0)
	out := map[string]any{"PrincipalResourcePermissions": listed}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
