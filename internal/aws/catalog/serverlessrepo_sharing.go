package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

// Nested applications and organization unsharing of the Serverless Application
// Repository. A version records the applications its template nests
// (AWS::Serverless::Application resources whose Location names an
// application and a semantic version); versions stored by the earlier release
// have no such record (dependencies IS NULL) and ListApplicationDependencies
// refuses them instead of reporting an empty list. aws_sar_unshared keeps the
// organizations an application was unshared from, because the developer guide
// says such an application cannot be shared with that organization again.
const sarSharingSchema = `
CREATE TABLE IF NOT EXISTS aws_sar_unshared(
	application TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	org TEXT NOT NULL,
	PRIMARY KEY(application, org));
`

// sarMigrate creates the version tables and adds the dependency column to a
// version table written by the earlier release. Existing rows keep NULL.
func sarMigrate(db *sql.DB) error {
	if _, err := db.Exec(sarSchema); err != nil {
		return err
	}
	if _, err := db.Exec(sarSharingSchema); err != nil {
		return err
	}
	var present int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('aws_sar_versions') WHERE name='dependencies'").Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		if _, err := db.Exec("ALTER TABLE aws_sar_versions ADD COLUMN dependencies TEXT"); err != nil {
			return err
		}
	}
	return nil
}

const (
	sarDependencyVersionChars = 255
	sarDependenciesPage       = 100
)

var (
	// The application ARN of the service authorization reference:
	// arn:${Partition}:serverlessrepo:${Region}:${Account}:applications/${ResourceId},
	// with the documented application name rule.
	sarApplicationARN = regexp.MustCompile(`^arn:aws(-[a-z]+)*:serverlessrepo:[a-z]{2}(-[a-z]+)+-[0-9]:[0-9]{12}:applications/[a-zA-Z0-9-]{1,140}$`)
	// The documented AWS Organizations ID pattern (Organization.Id).
	sarOrganizationID = regexp.MustCompile(`^o-[a-z0-9]{10,32}$`)
)

// sarDependencies reads the Location of every AWS::Serverless::Application
// resource, in logical-ID order, and returns each named application and
// version once. A Location given as text (a template URL or path) names no
// repository application. A Location the simulator cannot read exactly is
// refused rather than reported as no dependency.
func sarDependencies(types map[string]string, resources map[string]*yaml.Node) ([]any, error) {
	out, seen := []any{}, map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(types)) {
		if types[id] != "AWS::Serverless::Application" {
			continue
		}
		properties, err := sarEntries(mustEntries(resources[id])["Properties"], "Properties of nested application "+id)
		if err != nil {
			return nil, err
		}
		location := properties["Location"]
		if location == nil {
			return nil, invalid("The nested application %s needs a Location.", id)
		}
		if location.Kind == yaml.ScalarNode {
			if _, ok := sarScalar(location); !ok || location.Tag != "!!str" {
				return nil, invalid("The Location of nested application %s must be text or a mapping of ApplicationId and SemanticVersion.", id)
			}
			continue
		}
		entries, err := sarEntries(location, "The Location of nested application "+id)
		if err != nil {
			return nil, err
		}
		if len(entries) != 2 || entries["ApplicationId"] == nil || entries["SemanticVersion"] == nil {
			return nil, invalid("The Location of nested application %s must hold exactly ApplicationId and SemanticVersion.", id)
		}
		application, ok := sarScalar(entries["ApplicationId"])
		if !ok || !sarApplicationARN.MatchString(application) {
			return nil, invalid("The ApplicationId of nested application %s must be an application ARN.", id)
		}
		version, ok := sarScalar(entries["SemanticVersion"])
		if !ok || version == "" || utf8.RuneCountInString(version) > sarDependencyVersionChars || strings.ContainsFunc(version, unicode.IsControl) {
			return nil, invalid("The SemanticVersion of nested application %s must be 1 to %d characters without control characters.", id, sarDependencyVersionChars)
		}
		key := application + "\x00" + version
		if !seen[key] {
			seen[key] = true
			out = append(out, map[string]any{"ApplicationId": application, "SemanticVersion": version})
		}
	}
	return out, nil
}

// sarListDependencies lists the nested applications recorded for one version,
// the most recently created one unless SemanticVersion names another.
func sarListDependencies(q *request) (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"MaxItems": true, "NextToken": true, "SemanticVersion": true}); err != nil {
		return nil, err
	}
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	semver, named := q.input["SemanticVersion"].(string)
	// One query reads the application and its version, so an application
	// deleted after the lookup answers NotFoundException, not an empty list.
	query := `SELECT v.id, v.semver, v.dependencies FROM aws_catalog_resources a
		LEFT JOIN aws_sar_versions v ON v.id=(SELECT id FROM aws_sar_versions WHERE application=a.arn ORDER BY id DESC LIMIT 1)
		WHERE a.service='serverlessrepo' AND a.arn=? AND a.seq=?`
	args := []any{r.ARN, r.Seq}
	if named {
		query = `SELECT v.id, v.semver, v.dependencies FROM aws_catalog_resources a
			LEFT JOIN aws_sar_versions v ON v.application=a.arn AND v.semver=?
			WHERE a.service='serverlessrepo' AND a.arn=? AND a.seq=?`
		args = []any{semver, r.ARN, r.Seq}
	}
	var id sql.NullInt64
	var stored, recorded sql.NullString
	err = q.e.store.db.QueryRowContext(q.ctx, query, args...).Scan(&id, &stored, &recorded)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, q.missingResource("application", r.ARN, "The application "+r.ARN+" does not exist.")
	case err != nil:
		return nil, err
	case !id.Valid && named:
		return nil, q.missingResource("version", semver, "Version "+semver+" of this application does not exist.")
	}
	dependencies := []any{}
	if id.Valid {
		if !recorded.Valid {
			return nil, invalid("Version %s was stored by an earlier release of the simulator, which did not record its nested applications; publish a new version to list them.", stored.String)
		}
		if json.Unmarshal([]byte(recorded.String), &dependencies) != nil || dependencies == nil {
			return nil, fmt.Errorf("stored dependencies of application version %s are damaged", stored.String)
		}
	}
	limit := sarDependenciesPage
	if n, sent := q.input["MaxItems"].(int64); sent {
		limit = int(n)
	}
	scope := r.ARN + "\x00" + strconv.FormatInt(r.Seq, 10) + "\x00" + strconv.FormatInt(id.Int64, 10)
	after := int64(0)
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok || after > int64(len(dependencies)) {
			return nil, &fault{kind: "token", message: "The NextToken does not belong to this ListApplicationDependencies request."}
		}
	}
	// Positions stay int64: after is at most len(dependencies) and limit at most 100.
	total := int64(len(dependencies))
	end := min(after+int64(limit), total)
	out := map[string]any{"Dependencies": dependencies[after:end]}
	if end < total {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, end)
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	result, _ := projected.(map[string]any)
	return result, nil
}

func sarUnshareCheck(input map[string]any) error {
	if id, _ := input["ApplicationId"].(string); !strings.HasPrefix(id, "arn:") {
		return invalid("ApplicationId must be the application ARN.")
	}
	if org, _ := input["OrganizationId"].(string); !sarOrganizationID.MatchString(org) {
		return invalid("OrganizationId must be an AWS Organizations ID (o- followed by 10 to 32 lowercase letters or digits).")
	}
	return nil
}

// sarUnshare removes an organization from the application policy and records
// that the application cannot be shared with it again. Only the management
// account of that organization may call it; in the simulator that is the
// team's own account when the team's Organizations ledger manages the named
// organization.
func sarUnshare(q *request) (map[string]any, error) {
	if err := q.rejectUnconsumed(map[string]bool{"OrganizationId": true}); err != nil {
		return nil, err
	}
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	org := dataText(q.input["OrganizationId"])
	if err := q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, q.b.spec.Model, r.ARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != r.Seq {
			return q.missingResource("application", r.ARN, "The application "+r.ARN+" does not exist.")
		}
		if err != nil {
			return err
		}
		member, err := organizations.ReadAccountMembership(q.ctx, tx, q.e.cfg.Account)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || !member.Active || !member.Management || member.OrganizationID != org {
			return invalid("UnshareApplication can be called only from the management account of organization %s.", org)
		}
		policy, err := findARN(tx, q.b.spec.Model, r.ARN+"/policy")
		if errors.Is(err, sql.ErrNoRows) {
			return q.missingResource("policy", org, "The application is not shared with organization "+org+".")
		}
		if err != nil {
			return err
		}
		statements, removed, err := sarWithoutOrganization(policy.Document["Statements"], org)
		if err != nil {
			return err
		}
		if !removed {
			return q.missingResource("policy", org, "The application is not shared with organization "+org+".")
		}
		policy.Document["Statements"] = statements
		if err := updateRow(tx, policy); err != nil {
			return err
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_sar_unshared(application, org) VALUES(?,?) ON CONFLICT DO NOTHING", r.ARN, org)
		return err
	}); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// sarWithoutOrganization removes org from every statement's PrincipalOrgIDs.
// A statement left without any organization is removed as a whole, because
// keeping its Principals alone would share the application more widely than
// before (Principals * with an organization condition would become public).
func sarWithoutOrganization(value any, org string) ([]any, bool, error) {
	statements, ok := value.([]any)
	if !ok && value != nil {
		return nil, false, errors.New("stored application policy is damaged")
	}
	out, removed := []any{}, false
	for _, item := range statements {
		statement, ok := item.(map[string]any)
		if !ok {
			return nil, false, errors.New("stored application policy is damaged")
		}
		orgs, has := statement["PrincipalOrgIDs"]
		if !has {
			out = append(out, statement)
			continue
		}
		list, ok := orgs.([]any)
		if !ok {
			return nil, false, errors.New("stored application policy is damaged")
		}
		kept := []any{}
		for _, id := range list {
			if id == org {
				removed = true
			} else {
				kept = append(kept, id)
			}
		}
		if len(kept) == len(list) {
			out = append(out, statement)
			continue
		}
		if len(kept) > 0 {
			copied := map[string]any{}
			for key, member := range statement {
				copied[key] = member
			}
			copied["PrincipalOrgIDs"] = kept
			out = append(out, copied)
		}
	}
	return out, removed, nil
}

// sarRefuseUnsharedOrganizations refuses a policy that names an organization
// the application was unshared from. It runs inside the PutApplicationPolicy
// transaction.
func (q *request) sarRefuseUnsharedOrganizations(db querier, res *Resource, document map[string]any) error {
	if q.b.spec.Model != "serverlessrepo" || res.Kind != "policy" {
		return nil
	}
	application := dataText(q.input["ApplicationId"])
	statements, _ := document["Statements"].([]any)
	for _, item := range statements {
		statement, _ := item.(map[string]any)
		orgs, _ := statement["PrincipalOrgIDs"].([]any)
		for _, id := range orgs {
			org, _ := id.(string)
			var unshared int
			if err := db.QueryRow("SELECT count(*) FROM aws_sar_unshared WHERE application=? AND org=?", application, org).Scan(&unshared); err != nil {
				return err
			}
			if unshared > 0 {
				return invalid("The application was unshared from organization %s and cannot be shared with it again.", org)
			}
		}
	}
	return nil
}
