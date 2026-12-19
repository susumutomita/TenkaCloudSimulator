package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// License Manager associations record which license configurations a caller
// attached to a named EC2 instance or AMI. The simulator never discovers or
// launches the resource: an association is the caller's own statement, and an
// associated instance is counted as one running instance.
//
// The foreign key keeps every association bound to a stored configuration;
// DeleteLicenseConfiguration refuses a configuration in use before it would
// reach the RESTRICT action.
const lmSchema = `
CREATE TABLE IF NOT EXISTS aws_license_manager_associations(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 configuration TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 resource TEXT NOT NULL,
 resource_type TEXT NOT NULL CHECK(resource_type IN ('EC2_INSTANCE','EC2_AMI')),
 owner TEXT NOT NULL,
 scope TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 UNIQUE(region, configuration, resource));
CREATE INDEX IF NOT EXISTS aws_license_manager_by_resource ON aws_license_manager_associations(region, resource);
`

const (
	// lmPerResource is the documented default quota "License configuration
	// associations per resource" (AWS General Reference, License Manager).
	lmPerResource = 10
	// lmRegionAssociations is a simulator storage bound, not an AWS quota.
	lmRegionAssociations = 10000
	// lmPage is the simulator's page size: the API reference states no
	// default or maximum for MaxResults of these operations.
	lmPage = 100
)

var (
	lmConfigARN = regexp.MustCompile(`^arn:aws:license-manager:([a-z0-9-]+):([0-9]{12}):license-configuration:lic-[0-9a-f]{32}$`)
	lmInstance  = regexp.MustCompile(`^arn:aws:ec2:([a-z0-9-]+):([0-9]{12}):instance/i-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
	lmAnyARN    = regexp.MustCompile(`^arn:aws:[a-z0-9-]+:[a-z0-9-]*:(?:[0-9]{12})?:.+$`)
	lmImage     = regexp.MustCompile(`^arn:aws:ec2:([a-z0-9-]+)::image/ami-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
)

// lmCheckConfigurationARNs refuses license configuration identifiers that are
// not license configuration ARNs, so a lookup never matches a name or an ID.
func lmCheckConfigurationARNs(input map[string]any) error {
	if text, ok := input["LicenseConfigurationArn"].(string); ok && !lmConfigARN.MatchString(text) {
		return invalid("LicenseConfigurationArn must be a license configuration ARN.")
	}
	if list, ok := input["LicenseConfigurationArns"].([]any); ok {
		for _, item := range list {
			if text, _ := item.(string); !lmConfigARN.MatchString(text) {
				return invalid("LicenseConfigurationArns must hold license configuration ARNs.")
			}
		}
	}
	return nil
}

// lmCheckResourceARN refuses a ResourceArn that is not an ARN. Any well-formed
// ARN may be read: a resource without associations has an empty list.
func lmCheckResourceARN(input map[string]any) error {
	if text, _ := input["ResourceArn"].(string); !lmAnyARN.MatchString(text) {
		return invalid("ResourceArn must be an ARN.")
	}
	return nil
}

// lmWildcard authorizes an action for which the service authorization
// reference lists no resource type.
func lmWildcard(*request, string) string { return "*" }

// lmResource classifies a resource ARN this Region can associate.
func (q *request) lmResource(arn string) (kind, owner string, err error) {
	if m := lmInstance.FindStringSubmatch(arn); m != nil {
		if m[1] != q.region || m[2] != q.e.cfg.Account {
			return "", "", invalid("The instance must be in this account and Region.")
		}
		return "EC2_INSTANCE", m[2], nil
	}
	if m := lmImage.FindStringSubmatch(arn); m != nil {
		if m[1] != q.region {
			return "", "", invalid("License Manager does not track an AMI across Regions.")
		}
		return "EC2_AMI", "", nil
	}
	return "", "", invalid("The simulator associates license configurations with EC2 instance and AMI ARNs only.")
}

type lmSpec struct {
	arn, scope string
}

func lmSpecs(value any) []lmSpec {
	items, _ := value.([]any)
	out := make([]lmSpec, 0, len(items))
	for _, item := range items {
		object, _ := item.(map[string]any)
		arn, _ := object["LicenseConfigurationArn"].(string)
		scope, _ := object["AmiAssociationScope"].(string)
		out = append(out, lmSpec{arn, scope})
	}
	return out
}

func lmOperation(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "UpdateLicenseSpecificationsForResource":
		return q.lmUpdateSpecifications()
	case "ListLicenseSpecificationsForResource":
		return q.lmListSpecifications()
	default: // ListAssociationsForLicenseConfiguration, ListUsageForLicenseConfiguration
		return q.lmListAssociations()
	}
}

func (q *request) lmUpdateSpecifications() (map[string]any, error) {
	resource, _ := q.input["ResourceArn"].(string)
	kind, owner, err := q.lmResource(resource)
	if err != nil {
		return nil, err
	}
	add, remove := lmSpecs(q.input["AddLicenseSpecifications"]), lmSpecs(q.input["RemoveLicenseSpecifications"])
	if len(add)+len(remove) == 0 {
		return nil, invalid("Name at least one license configuration to add or remove.")
	}
	seen := map[string]bool{}
	var targets []string
	for i, spec := range append(append([]lmSpec{}, remove...), add...) {
		if !lmConfigARN.MatchString(spec.arn) {
			return nil, invalid("LicenseConfigurationArn must be a license configuration ARN.")
		}
		if seen[spec.arn] {
			return nil, invalid("Each license configuration may appear once in a request.")
		}
		seen[spec.arn] = true
		targets = append(targets, spec.arn)
		if spec.scope == "" {
			continue
		}
		if i < len(remove) {
			return nil, invalid("AmiAssociationScope is not accepted when removing a license configuration.")
		}
		if kind != "EC2_AMI" || spec.scope != "cross-account" {
			return nil, invalid("AmiAssociationScope accepts cross-account for an AMI only.")
		}
	}
	// The service authorization reference lists the license configuration as
	// the resource of this action; every named configuration is checked.
	for _, arn := range targets {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	created := q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		for _, spec := range remove {
			n, err := exactlyAffected(tx.ExecContext(q.ctx, "DELETE FROM aws_license_manager_associations WHERE region=? AND configuration=? AND resource=?", q.region, spec.arn, resource))
			if err != nil {
				return err
			}
			if n == 0 {
				return invalid("The license configuration %s is not associated with this resource.", spec.arn)
			}
		}
		for _, spec := range add {
			config, err := q.lmConfiguration(tx, spec.arn)
			if err != nil {
				return err
			}
			if config.Document["Status"] == "DISABLED" {
				return invalid("The license configuration %s is deactivated and accepts no new resources.", spec.arn)
			}
			if kind == "EC2_INSTANCE" {
				if config.Document["LicenseCountingType"] != "Instance" {
					return invalid("The simulator counts instances only for the Instance counting type; it does not know the vCPUs, cores or sockets of an instance.")
				}
				if rules, _ := config.Document["LicenseRules"].([]any); len(rules) > 0 {
					return invalid("The simulator does not evaluate license rules, so it does not associate an instance with a configuration that has them.")
				}
			}
			var exists int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_license_manager_associations WHERE region=? AND configuration=? AND resource=?", q.region, spec.arn, resource).Scan(&exists); err != nil {
				return err
			}
			if exists > 0 {
				return invalid("The license configuration %s is already associated with this resource.", spec.arn)
			}
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_license_manager_associations(region,configuration,resource,resource_type,owner,scope,created_ms) VALUES(?,?,?,?,?,?,?)", q.region, spec.arn, resource, kind, owner, spec.scope, created); err != nil {
				return err
			}
			if kind == "EC2_INSTANCE" {
				if err := q.lmHardLimit(tx, config); err != nil {
					return err
				}
			}
		}
		var perResource, inRegion int
		if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_license_manager_associations WHERE region=? AND resource=?),(SELECT count(*) FROM aws_license_manager_associations WHERE region=?)", q.region, resource, q.region).Scan(&perResource, &inRegion); err != nil {
			return err
		}
		if perResource > lmPerResource {
			return invalid("A resource can be associated with at most %d license configurations.", lmPerResource)
		}
		if inRegion > lmRegionAssociations {
			return invalid("The simulator stores at most %d license configuration associations per Region.", lmRegionAssociations)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func exactlyAffected(result sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// lmConfiguration reads a license configuration of this Region inside the
// transaction that depends on it.
func (q *request) lmConfiguration(db querier, arn string) (row, error) {
	r, err := findARN(db, q.b.spec.Model, arn)
	if err == nil && (r.Region != q.region || r.Kind != "licenseConfiguration") {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, invalid("The license configuration %s does not exist in this Region.", arn)
	}
	return r, err
}

// lmHardLimit refuses an instance association that exceeds an enforced
// license count, counted from stored state in the write transaction.
func (q *request) lmHardLimit(tx *sql.Tx, config row) error {
	if hard, _ := config.Document["LicenseCountHardLimit"].(bool); !hard {
		return nil
	}
	limit, ok := lmInt(config.Document["LicenseCount"])
	if !ok {
		return nil
	}
	used, err := lmConsumed(q, tx, config.ARN)
	if err != nil {
		return err
	}
	if used > limit {
		return &fault{kind: "validation", code: "LicenseUsageException", message: fmt.Sprintf("The license configuration enforces a hard limit of %d licenses.", limit)}
	}
	return nil
}

// lmInt reads a stored number; stored documents decode numbers as json.Number.
func lmInt(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	v, err := n.Int64()
	return v, err == nil
}

func lmConsumed(q *request, db querier, configuration string) (int64, error) {
	var n int64
	err := db.QueryRow("SELECT count(*) FROM aws_license_manager_associations WHERE configuration=? AND resource_type='EC2_INSTANCE'", configuration).Scan(&n)
	return n, err
}

// lmDecorate derives the consumption members of a license configuration from
// its stored associations when it is read.
func (q *request) lmDecorate(arn string, doc map[string]any) {
	var instances, images int64
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT count(*) FILTER (WHERE resource_type='EC2_INSTANCE'), count(*) FILTER (WHERE resource_type='EC2_AMI') FROM aws_license_manager_associations WHERE configuration=?", arn).Scan(&instances, &images)
	if err != nil {
		q.useErr = err
		return
	}
	managed, summaries := []any{}, []any{}
	if images > 0 {
		managed = append(managed, map[string]any{"ResourceType": "EC2_AMI", "AssociationCount": images})
	}
	if instances > 0 {
		managed = append(managed, map[string]any{"ResourceType": "EC2_INSTANCE", "AssociationCount": instances})
		summaries = append(summaries, map[string]any{"ResourceType": "EC2_INSTANCE", "ConsumedLicenses": instances})
	}
	doc["ConsumedLicenses"] = instances
	doc["ConsumedLicenseSummaryList"] = summaries
	doc["ManagedResourceSummaryList"] = managed
}

// lmInUse refuses deleting a configuration that still has associations, as
// the API reference documents.
func lmInUse(q *request, db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_license_manager_associations WHERE configuration=?", r.ARN).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return Failure("InvalidParameterValueException", "The license configuration is associated with resources; disassociate them before deleting it.")
	}
	return nil
}

// lmCheckUpdate refuses deactivating a configuration attached to an instance:
// the user guide requires that a deactivated self-managed license is not
// attached to any running instance, and every associated instance counts as
// running here. It also refuses adding license rules that would apply to
// associated instances the simulator cannot evaluate them against.
func lmCheckUpdate(tx querier, previous, next row) error {
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM aws_license_manager_associations WHERE configuration=? AND resource_type='EC2_INSTANCE'", next.ARN).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if next.Document["Status"] == "DISABLED" && previous.Document["Status"] != "DISABLED" {
		return invalid("Disassociate every instance before deactivating the license configuration.")
	}
	if rules, _ := next.Document["LicenseRules"].([]any); len(rules) > 0 {
		return invalid("The simulator does not evaluate license rules, so it does not add them to a configuration with associated instances.")
	}
	return nil
}

// lmPageSize reads MaxResults; the simulator serves at most lmPage items.
func (q *request) lmPageSize() (int, error) {
	n, ok := q.input["MaxResults"].(int64)
	if !ok {
		return lmPage, nil
	}
	if n < 1 {
		return 0, invalid("MaxResults must be at least 1.")
	}
	return int(min(n, lmPage)), nil
}

type lmAssociation struct {
	id                      int64
	configuration, resource string
	kind, owner, scope      string
	created                 int64
}

func (q *request) lmPage(items []lmAssociation, member string, render func(lmAssociation) map[string]any) (map[string]any, error) {
	limit, err := q.lmPageSize()
	if err != nil {
		return nil, err
	}
	scope := fingerprint(q.input, "NextToken", "MaxResults")
	start := int64(0)
	if text, ok := q.input["NextToken"].(string); ok {
		after, ok := pageAfter(text, q.op.Name, q.region, scope)
		if !ok {
			return nil, invalid("Invalid pagination token for this request.")
		}
		start = after
	}
	page := []lmAssociation{}
	for _, item := range items {
		if item.id > start {
			page = append(page, item)
		}
	}
	out := map[string]any{}
	if len(page) > limit {
		page = page[:limit]
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, page[len(page)-1].id)
	}
	rendered := make([]any, 0, len(page))
	for _, item := range page {
		rendered = append(rendered, render(item))
	}
	// The items are built above from typed columns, so the projection of the
	// official list shape only converts timestamps and drops nothing.
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out[member], _ = enc.project(q.b.model.shape(q.official.Output).Members[member].Shape, rendered, 0)
	return out, nil
}

func (q *request) lmQuery(where string, args ...any) ([]lmAssociation, error) {
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT id,configuration,resource,resource_type,owner,scope,created_ms FROM aws_license_manager_associations WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lmAssociation
	for rows.Next() {
		var a lmAssociation
		if err := rows.Scan(&a.id, &a.configuration, &a.resource, &a.kind, &a.owner, &a.scope, &a.created); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (q *request) lmListSpecifications() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	resource, _ := q.input["ResourceArn"].(string)
	items, err := q.lmQuery("region=? AND resource=?", q.region, resource)
	if err != nil {
		return nil, err
	}
	return q.lmPage(items, "LicenseSpecifications", func(a lmAssociation) map[string]any {
		out := map[string]any{"LicenseConfigurationArn": a.configuration}
		if a.scope != "" {
			out["AmiAssociationScope"] = a.scope
		}
		return out
	})
}

var lmUsageFilters = map[string]bool{"resourceArn": true, "resourceType": true, "resourceAccount": true}

func (q *request) lmListAssociations() (map[string]any, error) {
	arn, _ := q.input["LicenseConfigurationArn"].(string)
	usage := q.op.Name == "ListUsageForLicenseConfiguration"
	filters := map[string]string{}
	if list, ok := q.input["Filters"].([]any); ok {
		for _, item := range list {
			object, _ := item.(map[string]any)
			name, _ := object["Name"].(string)
			values, _ := object["Values"].([]any)
			if !lmUsageFilters[name] {
				return nil, invalid("Supported filters are resourceArn, resourceType and resourceAccount.")
			}
			if len(values) != 1 {
				return nil, &fault{kind: "validation", code: "FilterLimitExceededException", message: "Each filter takes exactly one value."}
			}
			if _, dup := filters[name]; dup {
				return nil, &fault{kind: "validation", code: "FilterLimitExceededException", message: "Each filter may appear once."}
			}
			filters[name], _ = values[0].(string)
		}
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if _, err := q.lmConfiguration(q.e.store.db, arn); err != nil {
		return nil, err
	}
	where, args := "region=? AND configuration=?", []any{q.region, arn}
	if usage {
		where += " AND resource_type='EC2_INSTANCE'"
	}
	items, err := q.lmQuery(where, args...)
	if err != nil {
		return nil, err
	}
	kept := items[:0]
	for _, a := range items {
		if v, ok := filters["resourceArn"]; ok && v != a.resource {
			continue
		}
		if v, ok := filters["resourceType"]; ok && v != a.kind {
			continue
		}
		if v, ok := filters["resourceAccount"]; ok && v != a.owner {
			continue
		}
		kept = append(kept, a)
	}
	member := "LicenseConfigurationAssociations"
	if usage {
		member = "LicenseConfigurationUsageList"
	}
	return q.lmPage(kept, member, func(a lmAssociation) map[string]any {
		out := map[string]any{"ResourceArn": a.resource, "ResourceType": a.kind, "AssociationTime": time.UnixMilli(a.created).UTC()}
		if a.owner != "" {
			out["ResourceOwnerId"] = a.owner
		}
		if a.scope != "" && !usage {
			out["AmiAssociationScope"] = a.scope
		}
		if usage {
			out["ConsumedLicenses"] = int64(1)
		}
		return out
	})
}
