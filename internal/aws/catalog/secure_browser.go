package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// sbModel is the WorkSpaces Secure Browser (WorkSpaces Web) model name.
const sbModel = "workspaces-web"

// SecureBrowserNetwork names the native EC2 resources of one network settings
// write. The server composition checks them in the transaction that commits
// the write.
type SecureBrowserNetwork struct {
	Region           string
	VPCID            string
	SubnetIDs        []string
	SecurityGroupIDs []string
}

// sbSettingsARN matches a whole settings ARN of one kind; the group is the kind.
var sbSettingsARN = regexp.MustCompile(`^arn:aws:workspaces-web:[a-z0-9-]+:[0-9]{12}:(portal|userSettings|networkSettings)/[0-9a-fA-F-]{36}$`)

// sbAssociation describes one portal slot that Associate*/Disassociate* change.
type sbAssociation struct {
	kind   string // userSettings or networkSettings
	member string // the portal member and request member holding the settings ARN
}

var (
	sbUserSettings    = sbAssociation{kind: "userSettings", member: "userSettingsArn"}
	sbNetworkSettings = sbAssociation{kind: "networkSettings", member: "networkSettingsArn"}
	sbAssociations    = []sbAssociation{sbUserSettings, sbNetworkSettings}
)

// sbNotFound is the modeled ResourceNotFoundException with its resource members.
func sbNotFound(kind, arn string) *fault {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", kind, arn),
		fields: map[string]any{"resourceId": arn, "resourceType": kind}}
}

// sbConflict is the modeled ConflictException with its resource members.
func sbConflict(kind, arn, format string, args ...any) *fault {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": arn, "resourceType": kind}}
}

// sbARN checks that arn names a resource of kind. A well-formed ARN of
// another kind is a validation failure; the Region is checked on lookup.
func sbARN(arn, kind, member string) error {
	match := sbSettingsARN.FindStringSubmatch(arn)
	if match == nil || match[1] != kind {
		return invalid("%s must be the ARN of WorkSpaces Secure Browser %s.", member, kind)
	}
	return nil
}

// sbRow loads a row of kind in the request's Region. A row of another Region
// or kind is not found, so ARNs never reach across Regions.
func (q *request) sbRow(db querier, kind, arn string) (row, error) {
	r, err := findARN(db, sbModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, sbNotFound(kind, arn)
	}
	return r, err
}

func sbPortals(document map[string]any) []string {
	var out []string
	items, _ := document["associatedPortalArns"].([]any)
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func sbSetPortals(document map[string]any, portals []string) {
	items := make([]any, 0, len(portals))
	for _, p := range portals {
		items = append(items, p)
	}
	document["associatedPortalArns"] = items
}

// sbAssociate serves AssociateUserSettings and AssociateNetworkSettings. Both
// ARNs are authorized before either is read, as the service authorization
// reference lists the portal and the settings for these actions. A portal
// holds one settings resource of each kind; associating another one while a
// different one is associated is refused rather than replacing it.
func sbAssociate(a sbAssociation) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		portalARN, settingsARN := dataText(q.input["portalArn"]), dataText(q.input[a.member])
		if err := sbARN(portalARN, "portal", "portalArn"); err != nil {
			return nil, err
		}
		if err := sbARN(settingsARN, a.kind, a.member); err != nil {
			return nil, err
		}
		if err := q.authorize(portalARN); err != nil {
			return nil, err
		}
		if err := q.authorize(settingsARN); err != nil {
			return nil, err
		}
		err := q.commit(func(tx *sql.Tx) error {
			portal, err := q.sbRow(tx, "portal", portalARN)
			if err != nil {
				return err
			}
			settings, err := q.sbRow(tx, a.kind, settingsARN)
			if err != nil {
				return err
			}
			switch current := dataText(portal.Document[a.member]); current {
			case settingsARN:
				if slices.Contains(sbPortals(settings.Document), portalARN) {
					return nil
				}
				return fmt.Errorf("workspaces-web association of %s is one-sided; saved state preserved", portalARN)
			case "":
			default:
				return sbConflict("portal", portalARN, "The portal is associated with %s %s; disassociate it first.", a.kind, current)
			}
			portal.Document[a.member] = settingsARN
			sbSetPortals(settings.Document, append(sbPortals(settings.Document), portalARN))
			if err := updateRow(tx, portal); err != nil {
				return err
			}
			return updateRow(tx, settings)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"portalArn": portalARN, a.member: settingsARN}, nil
	}
}

// sbDisassociate serves DisassociateUserSettings and
// DisassociateNetworkSettings, authorized on the portal ARN alone as the
// service authorization reference lists. A portal without such settings is
// answered with ResourceNotFoundException.
func sbDisassociate(a sbAssociation) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		portalARN := dataText(q.input["portalArn"])
		if err := sbARN(portalARN, "portal", "portalArn"); err != nil {
			return nil, err
		}
		if err := q.authorize(portalARN); err != nil {
			return nil, err
		}
		err := q.commit(func(tx *sql.Tx) error {
			portal, err := q.sbRow(tx, "portal", portalARN)
			if err != nil {
				return err
			}
			current := dataText(portal.Document[a.member])
			if current == "" {
				return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The portal has no %s.", a.kind),
					fields: map[string]any{"resourceId": portalARN, "resourceType": a.kind}}
			}
			delete(portal.Document, a.member)
			if err := updateRow(tx, portal); err != nil {
				return err
			}
			return q.sbRelease(tx, a.kind, current, portalARN)
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	}
}

// sbRelease removes portalARN from the portals of one settings resource.
func (q *request) sbRelease(tx *sql.Tx, kind, settingsARN, portalARN string) error {
	settings, err := q.sbRow(tx, kind, settingsARN)
	if err != nil {
		return fmt.Errorf("workspaces-web %s %s of portal %s is missing; saved state preserved", kind, settingsARN, portalARN)
	}
	portals := sbPortals(settings.Document)
	if !slices.Contains(portals, portalARN) {
		return fmt.Errorf("workspaces-web association of %s is one-sided; saved state preserved", portalARN)
	}
	sbSetPortals(settings.Document, slices.DeleteFunc(portals, func(p string) bool { return p == portalARN }))
	return updateRow(tx, settings)
}

// sbPortalDeleting releases the settings of a portal in its delete transaction.
func (q *request) sbPortalDeleting(tx *sql.Tx, portal row) error {
	for _, a := range sbAssociations {
		if current := dataText(portal.Document[a.member]); current != "" {
			if err := q.sbRelease(tx, a.kind, current, portal.ARN); err != nil {
				return err
			}
		}
	}
	return nil
}

// sbInUse refuses deleting settings that a portal still uses.
func sbInUse(_ *request, _ querier, r row) error {
	if portals := sbPortals(r.Document); len(portals) > 0 {
		return sbConflict(r.Kind, r.ARN, "The %s is associated with %d portal(s), including %s; disassociate it first.", r.Kind, len(portals), portals[0])
	}
	return nil
}

// sbNetworkReferences checks the VPC, subnets and security groups of a
// network settings document in the native EC2 store.
func (q *request) sbNetworkReferences(tx *sql.Tx, document map[string]any) error {
	if q.e.cfg.SecureBrowserNetwork == nil {
		return invalid("The native EC2 store that network settings are checked against is not connected.")
	}
	return q.e.cfg.SecureBrowserNetwork(q.ctx, tx, SecureBrowserNetwork{
		Region: q.region, VPCID: dataText(document["vpcId"]),
		SubnetIDs: pcsStrings(document["subnetIds"]), SecurityGroupIDs: pcsStrings(document["securityGroupIds"]),
	})
}

// sbNetworkChanged reports whether an update names a network member.
func (q *request) sbNetworkChanged() bool {
	for _, member := range []string{"vpcId", "subnetIds", "securityGroupIds"} {
		if _, ok := q.input[member]; ok {
			return true
		}
	}
	return false
}

// sbUpdateToken records the client token of an update for the same lifetime
// as create tokens, which is also the age the shared purge uses. A replay with
// the same parameters answers the current resource without writing; another
// request with the token is refused.
func (q *request) sbUpdateToken(tx *sql.Tx, r row) (replay bool, current row, err error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return false, r, nil
	}
	request := fingerprint(q.input, "clientToken")
	var previous string
	err = tx.QueryRowContext(q.ctx, "SELECT fingerprint FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?", r.Service, r.Region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous)
	if err == nil {
		if previous != request {
			return false, r, &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
		}
		current, err = findARN(tx, r.Service, r.ARN)
		return true, current, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, r, err
	}
	if _, err = tx.ExecContext(q.ctx, "DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return false, r, err
	}
	var rows int
	if err = tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return false, r, err
	}
	if rows >= maxIdempotencyRows {
		return false, r, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", r.Service, r.Region, q.op.Name, token, request, r.ARN, q.now().Unix()))
	return false, r, err
}

// sbNoCustomerKey refuses customer managed keys: the simulator does not
// encrypt portal or user settings data with them.
func sbNoCustomerKey(input map[string]any) error {
	for _, member := range []string{"customerManagedKey", "additionalEncryptionContext"} {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported: the simulator does not encrypt WorkSpaces Secure Browser data with customer managed keys.", member)
		}
	}
	return nil
}

// sbReservedTags refuses tag keys that start with aws: in any letter case,
// which AWS reserves for its own tags. A stored key stays removable through
// UntagResource.
func sbReservedTags(input map[string]any) error {
	tags, _ := input["tags"].([]any)
	for _, tag := range tags {
		item, _ := tag.(map[string]any)
		if key := dataText(item["Key"]); strings.HasPrefix(strings.ToLower(key), "aws:") {
			return invalid("The tag key %s uses the reserved prefix aws:.", key)
		}
	}
	return nil
}

// sbChecks runs sbReservedTags and then each further check.
func sbChecks(checks ...func(map[string]any) error) func(map[string]any) error {
	return func(input map[string]any) error {
		if err := sbReservedTags(input); err != nil {
			return err
		}
		for _, check := range checks {
			if err := check(input); err != nil {
				return err
			}
		}
		return nil
	}
}
