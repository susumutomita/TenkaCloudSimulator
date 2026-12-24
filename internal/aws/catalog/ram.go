package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// AWS Resource Access Manager associations and invitations. The simulator has
// one account and no AWS Organizations: every resource share is owned by that
// account, a principal is a 12-digit account ID, and an invitation is addressed
// to its principal account. The account can answer only the invitations
// addressed to itself. A resource association is a record: no request comes from
// another account that could use the resource. The database removes it together
// with the resource, so it never names a resource that is gone.
const ramSchema = `
CREATE TABLE IF NOT EXISTS aws_ram_associations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 share TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 principal TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(share, principal));
CREATE TABLE IF NOT EXISTS aws_ram_invitations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 share TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 receiver TEXT NOT NULL, sent_ms INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('PENDING','ACCEPTED','REJECTED')),
 UNIQUE(share, receiver));
CREATE TABLE IF NOT EXISTS aws_ram_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 share TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 resource TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 UNIQUE(share, resource));
CREATE INDEX IF NOT EXISTS aws_ram_resources_resource ON aws_ram_resources(resource);
CREATE TABLE IF NOT EXISTS aws_ram_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
`

const (
	// Service quotas page, the same numbers for principals and for resources:
	// associations per resource share (not adjustable) and per Region.
	ramMaxShareAssociations  = 5000
	ramMaxRegionAssociations = 25000
	// Service quotas page: pending invitations per Region (default).
	ramMaxPendingInvitations = 250
	// ResourceShareLimitExceededException in the API reference: "You can
	// associate up to 100 resources per call."
	ramMaxResourcesPerCall = 100
	ramDefaultPage         = 500
	ramShareKind           = "resourceShare"
	ramInvitationARNFormat = "arn:aws:ram:%s:%s:resource-share-invitation/%s"
	// ramNoConsumer is the statusMessage of a shared resource.
	ramNoConsumer = "Recorded only. The simulator serves one account, which owns the resource, so no principal of another account can use it."
)

// ramSide is one side of a resource share: the principals it is shared with, or
// the resources it holds. Both follow the same rules and quotas.
type ramSide struct {
	// kind is the associationType, and member the member of a write request.
	kind, member  string
	table, column string
	// join prepares a transaction that adds to the share. The function it
	// returns refuses an entity that may not join, and stores what comes with it.
	join func(q *request, tx *sql.Tx, share row) (func(entity string) error, error)
}

var (
	ramPrincipalSide = &ramSide{kind: "PRINCIPAL", member: "principals", table: "aws_ram_associations", column: "principal", join: (*request).ramInvite}
	ramResourceSide  = &ramSide{kind: "RESOURCE", member: "resourceArns", table: "aws_ram_resources", column: "resource", join: (*request).ramHold}
	ramSides         = []*ramSide{ramPrincipalSide, ramResourceSide}
)

// noun names an entity of the side in a refusal.
func (s *ramSide) noun() string { return strings.ToLower(s.kind) }

var (
	ramAccountID    = regexp.MustCompile(`^[0-9]{12}$`)
	ramShareARN     = regexp.MustCompile(`^arn:aws:ram:([a-z0-9-]*):([0-9]{12}):resource-share/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
	ramInvitationID = regexp.MustCompile(`^arn:aws:ram:([a-z0-9-]*):([0-9]{12}):resource-share-invitation/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
)

func ramFault(kind, code, format string, args ...any) *fault {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func ramMalformed(what, value string) *fault {
	return ramFault("validation", "MalformedArnException", "The %s %q is not a valid ARN.", what, value)
}

func ramSent(input map[string]any, member string) []any {
	list, _ := input[member].([]any)
	return list
}

// ramCheckPrincipals runs before authorization and looks only at the request:
// the principals of a write must be account IDs the simulator can address.
func ramCheckPrincipals(input map[string]any) error {
	principals := ramSent(input, "principals")
	for _, value := range principals {
		text, _ := value.(string)
		if !ramAccountID.MatchString(text) {
			return ramFault("validation", "InvalidParameterException", "Principal %q is not supported: only 12-digit Amazon Web Services account IDs are accepted. Organization, organizational unit, IAM role and IAM user principals are not supported.", text)
		}
	}
	if allow, ok := input["allowExternalPrincipals"].(bool); ok && !allow && len(principals) > 0 {
		return ramFault("validation", "InvalidParameterException", "The simulator account is not a member of an organization, so with allowExternalPrincipals false no account principal can be associated.")
	}
	return nil
}

// ramType is a resource type that a resource share can hold: a kind of a
// catalog service whose specification declares it Shareable. prefix is the ARN
// of its resources in the Region and account of the request, without the ID.
type ramType struct {
	Shareable
	service, kind, prefix string
}

// ramTypes lists the shareable types of the services this engine has, by code.
func (q *request) ramTypes() []ramType {
	types := []ramType{}
	for _, b := range q.e.bindings {
		for _, res := range b.spec.Resources {
			if res.Shareable != nil {
				types = append(types, ramType{*res.Shareable, b.spec.Model, res.Kind, q.formatARN(res, "", "", nil)})
			}
		}
	}
	slices.SortFunc(types, func(a, b ramType) int { return strings.Compare(a.Type, b.Type) })
	return types
}

// ramTypeOf is the type of what arn names. An ARN of another type, Region or
// account has none.
func ramTypeOf(types []ramType, arn string) (ramType, bool) {
	for _, t := range types {
		if id, ok := strings.CutPrefix(arn, t.prefix); ok && id != "" && !strings.ContainsAny(id, "/:") {
			return t, true
		}
	}
	return ramType{}, false
}

// ramTypeFilter is the code of the resourceType filter, which is
// case-insensitive, or "" without one. A type that ListResourceTypes does not
// return is refused with the exception that the operation models.
func ramTypeFilter(types []ramType, input map[string]any, exception string) (string, error) {
	code, _ := input["resourceType"].(string)
	if code == "" {
		return "", nil
	}
	at := slices.IndexFunc(types, func(t ramType) bool { return strings.EqualFold(t.Type, code) })
	if at < 0 {
		return "", ramFault("validation", exception, "The resource type %q is not one that ListResourceTypes returns.", clip(code))
	}
	return types[at].Type, nil
}

// ramCheckResources refuses the resourceArns that no share can hold. Whether
// the resources exist is read in the transaction that changes the share.
func (q *request) ramCheckResources() error {
	sent := ramSent(q.input, ramResourceSide.member)
	if len(sent) > ramMaxResourcesPerCall {
		return ramFault("limit", "ResourceShareLimitExceededException", "A request names at most %d resources.", ramMaxResourcesPerCall)
	}
	types := q.ramTypes()
	for _, value := range sent {
		arn, _ := value.(string)
		if err := ramCheckARN("resourceArns", arn); err != nil {
			return err
		}
		if _, ok := ramTypeOf(types, arn); !ok {
			codes := make([]string, len(types))
			for i, t := range types {
				codes[i] = t.Type
			}
			return ramFault("validation", "InvalidParameterException", "The resource %s cannot be shared. The simulator shares only resources that the account %s owns in %s, of the types: %s.", clip(arn), q.e.cfg.Account, q.region, strings.Join(codes, ", "))
		}
	}
	return nil
}

// ramAuthorizeResources checks what AWS asks of a caller who adds resources to a
// share besides the ram: action. It reads no resource: a caller who is refused
// does not learn whether the resource exists.
func (q *request) ramAuthorizeResources() error {
	types := q.ramTypes()
	allowed := map[string]bool{}
	for _, arn := range ramNamed(q.input, ramResourceSide.member) {
		t, _ := ramTypeOf(types, arn)
		if t.AnyResource {
			arn = "*"
		}
		if allowed[t.Action+arn] {
			continue
		}
		if err := q.authorizeAction(t.Action, arn); err != nil {
			return err
		}
		allowed[t.Action+arn] = true
	}
	return nil
}

func ramCheckARN(member, arn string) error {
	if _, ok := parseREARN(arn); !ok {
		return ramMalformed(member, clip(arn))
	}
	return nil
}

// ramRefuseUnsupported refuses members the simulator would otherwise ignore.
// It runs after authorization so a denied caller learns nothing from it.
func (q *request) ramRefuseUnsupported() error {
	for _, member := range []string{"permissionArns", "sources"} {
		if len(ramSent(q.input, member)) > 0 {
			return ramFault("validation", "InvalidParameterException", "%s is not supported: managed permissions and service-principal sources are not simulated.", member)
		}
	}
	return q.ramCheckResources()
}

// ramNamed is the distinct values of a list member, in request order.
func ramNamed(input map[string]any, member string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range ramSent(input, member) {
		text, _ := value.(string)
		if !seen[text] {
			seen[text] = true
			out = append(out, text)
		}
	}
	return out
}

func ramTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (e *Engine) initRAM() error {
	_, err := e.store.db.Exec(ramSchema)
	return err
}

func ramOperation(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateResourceShare":
		// The generic output is already projected onto the official shape.
		return q.ramCreate()
	case "AssociateResourceShare", "DisassociateResourceShare":
		out, err = q.ramAssociation()
	case "AcceptResourceShareInvitation", "RejectResourceShareInvitation":
		out, err = q.ramRespond()
	default:
		out, err = q.ramRead()
	}
	if err != nil {
		return nil, err
	}
	return q.ramProject(out)
}

// ramProject sends a native output through the official output shape, as the
// generic operations do, so only modeled members and wire types leave.
func (q *request) ramProject(out map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid resource access manager output")
	}
	return value.(map[string]any), nil
}

// ramToken returns the stored result of a request that already used this
// client token, or the token to remember once the new result is known.
func (q *request) ramToken(tx *sql.Tx) (token, print string, replay map[string]any, err error) {
	token, _ = q.input["clientToken"].(string)
	print = fingerprint(q.input, "clientToken")
	if token == "" {
		return "", print, nil, nil
	}
	var saved, raw string
	err = tx.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_ram_tokens WHERE region=? AND operation=? AND token=? AND created>?", q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&saved, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return token, print, nil, nil
	}
	if err != nil {
		return "", "", nil, err
	}
	if saved != print {
		return "", "", nil, ramFault("mismatch", "IdempotentParameterMismatchException", "The client token was already used with different parameters.")
	}
	if err := json.Unmarshal([]byte(raw), &replay); err != nil {
		return "", "", nil, err
	}
	return token, print, replay, nil
}

func (q *request) ramRemember(tx *sql.Tx, token, print string, out map[string]any) error {
	if token == "" {
		return nil
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ram_tokens WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_ram_tokens").Scan(&n); err != nil {
		return err
	}
	if n >= maxIdempotencyRows {
		return ramFault("limit", "ResourceShareLimitExceededException", "The simulator client-token budget is exhausted.")
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ram_tokens VALUES(?,?,?,?,?,?)", q.region, q.op.Name, token, print, string(raw), q.now().Unix()))
}

// ramClientToken is the token echoed in the output: the caller's, or a
// generated one when the caller sent none.
func (q *request) ramClientToken(token string) (string, error) {
	if token != "" {
		return token, nil
	}
	return newID("uuid", "")
}

func (q *request) ramShareName(r row) string {
	name, _ := r.Document["name"].(string)
	return name
}

func (q *request) ramAssociationView(share row, side *ramSide, entity string, created, updated int64, status string) map[string]any {
	view := map[string]any{
		"resourceShareArn": share.ARN, "resourceShareName": q.ramShareName(share), "associatedEntity": entity,
		"associationType": side.kind, "status": status, "creationTime": ramTime(created), "lastUpdatedTime": ramTime(updated),
		// The simulator account belongs to no organization, so no principal
		// shares one with it. AWS reports false for a resource.
		"external": side == ramPrincipalSide,
	}
	if side == ramResourceSide && status == "ASSOCIATED" {
		view["statusMessage"] = ramNoConsumer
	}
	return view
}

func (q *request) ramCreate() (map[string]any, error) {
	supplied := q.input
	rest := map[string]any{}
	for key, value := range supplied {
		switch key {
		case "principals", "clientToken", "resourceArns", "permissionArns", "sources":
		default:
			rest[key] = value
		}
	}
	q.input = rest
	r, parent, err := q.prepareCreate(0)
	q.input = supplied
	if err != nil {
		return nil, err
	}
	if err := q.authorizeTarget(r.ARN, parent); err != nil {
		return nil, err
	}
	// The service authorization reference lists ram:TagResource for tags sent with a create.
	if len(r.Tags) > 0 {
		if err := q.authorizeAction("ram:TagResource", r.ARN); err != nil {
			return nil, err
		}
	}
	if err := q.ramRefuseUnsupported(); err != nil {
		return nil, err
	}
	if err := q.ramAuthorizeResources(); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	token, print, replay, err := q.ramToken(tx)
	if err != nil || replay != nil {
		return replay, err
	}
	if err := insertNewResource(tx, q.resource(), &r, parent); err != nil {
		return nil, err
	}
	if _, err := q.ramEach(tx, r, q.ramAdd); err != nil {
		return nil, err
	}
	out := q.output(r, parent)
	if out["clientToken"], err = q.ramClientToken(token); err != nil {
		return nil, err
	}
	if err := q.ramRemember(tx, token, print, out); err != nil {
		return nil, err
	}
	return out, q.commitMutation(tx)
}

// ramEach changes both sides of a share by what the request names, and returns
// the association of every named entity.
func (q *request) ramEach(tx *sql.Tx, share row, change func(*sql.Tx, row, *ramSide, []string) ([]any, error)) ([]any, error) {
	views := []any{}
	for _, side := range ramSides {
		entities := ramNamed(q.input, side.member)
		if len(entities) == 0 {
			continue
		}
		changed, err := change(tx, share, side, entities)
		if err != nil {
			return nil, err
		}
		views = append(views, changed...)
	}
	return views, nil
}

// ramAdd associates each entity that is not yet associated, and returns the
// association of every requested one.
func (q *request) ramAdd(tx *sql.Tx, share row, side *ramSide, entities []string) ([]any, error) {
	now := q.now().UnixMilli()
	views := []any{}
	var count, regional int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM "+side.table+" WHERE share=?", share.ARN).Scan(&count); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM "+side.table+" a JOIN aws_catalog_resources s ON s.arn=a.share WHERE s.service='ram' AND s.region=?", share.Region).Scan(&regional); err != nil {
		return nil, err
	}
	join, err := side.join(q, tx, share)
	if err != nil {
		return nil, err
	}
	for _, entity := range entities {
		var created, updated int64
		err := tx.QueryRowContext(q.ctx, "SELECT created_ms,updated_ms FROM "+side.table+" WHERE share=? AND "+side.column+"=?", share.ARN, entity).Scan(&created, &updated)
		if err == nil {
			views = append(views, q.ramAssociationView(share, side, entity, created, updated, "ASSOCIATED"))
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if count++; count > ramMaxShareAssociations {
			return nil, ramFault("limit", "ResourceShareLimitExceededException", "A resource share holds at most %d %ss.", ramMaxShareAssociations, side.noun())
		}
		if regional++; regional > ramMaxRegionAssociations {
			return nil, ramFault("limit", "ResourceShareLimitExceededException", "A Region holds at most %d %s associations.", ramMaxRegionAssociations, side.noun())
		}
		if err := join(entity); err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO "+side.table+"(share,"+side.column+",created_ms,updated_ms) VALUES(?,?,?,?)", share.ARN, entity, now, now)); err != nil {
			return nil, err
		}
		views = append(views, q.ramAssociationView(share, side, entity, now, now, "ASSOCIATED"))
	}
	return views, nil
}

// ramInvite sends each account that joins the share an invitation.
func (q *request) ramInvite(tx *sql.Tx, share row) (func(string) error, error) {
	var pending int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_ram_invitations i JOIN aws_catalog_resources s ON s.arn=i.share WHERE s.service='ram' AND s.region=? AND i.status='PENDING'", share.Region).Scan(&pending); err != nil {
		return nil, err
	}
	return func(principal string) error {
		if pending++; pending > ramMaxPendingInvitations {
			return ramFault("limit", "ResourceShareLimitExceededException", "A Region holds at most %d pending invitations.", ramMaxPendingInvitations)
		}
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ram_invitations(id,share,receiver,sent_ms,status) VALUES(?,?,?,?,'PENDING')", id, share.ARN, principal, q.now().UnixMilli()))
	}, nil
}

// ramHold refuses a resource that does not exist. ramCheckResources found that
// its ARN is one of this account and Region, and so is every stored resource.
func (q *request) ramHold(tx *sql.Tx, _ row) (func(string) error, error) {
	types := q.ramTypes()
	return func(arn string) error {
		t, _ := ramTypeOf(types, arn)
		found, err := findARN(tx, t.service, arn)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.Kind != t.kind {
			return ramFault("notfound", "UnknownResourceException", "The resource %s does not exist.", clip(arn))
		}
		return err
	}, nil
}

// ramShareIn finds a resource share of this Region inside a transaction.
func (q *request) ramShareIn(tx *sql.Tx, arn string) (row, error) {
	found, err := findARN(tx, "ram", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (found.Region != q.region || found.Kind != ramShareKind) {
		return row{}, ramFault("notfound", "UnknownResourceException", "The resource share %s does not exist.", arn)
	}
	return found, err
}

func (q *request) ramAssociation() (map[string]any, error) {
	arn, _ := q.input["resourceShareArn"].(string)
	if !ramShareARN.MatchString(arn) {
		return nil, ramMalformed("resourceShareArn", arn)
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.ramRefuseUnsupported(); err != nil {
		return nil, err
	}
	external := len(ramSent(q.input, ramPrincipalSide.member)) > 0
	if !external && len(ramSent(q.input, ramResourceSide.member)) == 0 {
		return nil, ramFault("validation", "InvalidParameterException", "At least one principal or resource is required.")
	}
	// AWS documents no action of another service for taking a resource out.
	associate := q.op.Name == "AssociateResourceShare"
	if associate {
		if err := q.ramAuthorizeResources(); err != nil {
			return nil, err
		}
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	token, print, replay, err := q.ramToken(tx)
	if err != nil || replay != nil {
		return replay, err
	}
	share, err := q.ramShareIn(tx, arn)
	if err != nil {
		return nil, err
	}
	change := q.ramRemove
	if associate {
		if allow, _ := share.Document["allowExternalPrincipals"].(bool); external && !allow {
			return nil, ramFault("validation", "InvalidParameterException", "The resource share does not allow external principals and the simulator account is not a member of an organization.")
		}
		change = q.ramAdd
	}
	views, err := q.ramEach(tx, share, change)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"resourceShareAssociations": views}
	if out["clientToken"], err = q.ramClientToken(token); err != nil {
		return nil, err
	}
	if err := q.ramRemember(tx, token, print, out); err != nil {
		return nil, err
	}
	return out, q.commitMutation(tx)
}

// ramRemove deletes associations, and the invitation of a principal. What is
// disassociated is not kept: it is reported once, as DISASSOCIATED.
func (q *request) ramRemove(tx *sql.Tx, share row, side *ramSide, entities []string) ([]any, error) {
	now := q.now().UnixMilli()
	views := []any{}
	for _, entity := range entities {
		var created int64
		err := tx.QueryRowContext(q.ctx, "SELECT created_ms FROM "+side.table+" WHERE share=? AND "+side.column+"=?", share.ARN, entity).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ramFault("notfound", "UnknownResourceException", "The %s %s is not associated with the resource share.", side.noun(), clip(entity))
		}
		if err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM "+side.table+" WHERE share=? AND "+side.column+"=?", share.ARN, entity)); err != nil {
			return nil, err
		}
		if side == ramPrincipalSide {
			if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ram_invitations WHERE share=? AND receiver=?", share.ARN, entity); err != nil {
				return nil, err
			}
		}
		views = append(views, q.ramAssociationView(share, side, entity, created, now, "DISASSOCIATED"))
	}
	return views, nil
}

type ramInvitation struct {
	seq              int64
	id, shareARN     string
	shareName        string
	receiver, status string
	sent             int64
}

func (q *request) ramInvitationView(i ramInvitation) map[string]any {
	return map[string]any{
		"resourceShareInvitationArn": fmt.Sprintf(ramInvitationARNFormat, q.region, q.e.cfg.Account, i.id),
		"resourceShareName":          i.shareName, "resourceShareArn": i.shareARN,
		"senderAccountId": q.e.cfg.Account, "receiverAccountId": i.receiver,
		"invitationTimestamp": ramTime(i.sent), "status": i.status,
	}
}

type ramQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ramInvitations reads the invitations of this Region that are addressed to
// the simulator account, the only receiver whose answers it can act for.
func (q *request) ramInvitations(db ramQuerier, where string, args ...any) ([]ramInvitation, error) {
	rows, err := db.QueryContext(q.ctx, `SELECT i.seq,i.id,i.share,i.receiver,i.sent_ms,i.status,s.document
		FROM aws_ram_invitations i JOIN aws_catalog_resources s ON s.arn=i.share
		WHERE s.service='ram' AND s.region=? AND i.receiver=? `+where+` ORDER BY i.seq`, append([]any{q.region, q.e.cfg.Account}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ramInvitation{}
	for rows.Next() {
		var i ramInvitation
		var document string
		if err := rows.Scan(&i.seq, &i.id, &i.shareARN, &i.receiver, &i.sent, &i.status, &document); err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(document), &doc); err != nil {
			return nil, err
		}
		i.shareName, _ = doc["name"].(string)
		out = append(out, i)
	}
	return out, rows.Err()
}

// ramRespond accepts or rejects an invitation addressed to the simulator
// account. An invitation addressed to any other account is not visible.
func (q *request) ramRespond() (map[string]any, error) {
	arn, _ := q.input["resourceShareInvitationArn"].(string)
	match := ramInvitationID.FindStringSubmatch(arn)
	if match == nil {
		return nil, ramMalformed("resourceShareInvitationArn", arn)
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	token, print, replay, err := q.ramToken(tx)
	if err != nil || replay != nil {
		return replay, err
	}
	missing := ramFault("notfound", "ResourceShareInvitationArnNotFoundException", "The invitation %s does not exist.", arn)
	if match[1] != q.region || match[2] != q.e.cfg.Account {
		return nil, missing
	}
	found, err := q.ramInvitations(tx, "AND i.id=?", match[3])
	if err != nil {
		return nil, err
	}
	if len(found) != 1 {
		return nil, missing
	}
	invitation := found[0]
	switch invitation.status {
	case "ACCEPTED":
		return nil, ramFault("conflict", "ResourceShareInvitationAlreadyAcceptedException", "The invitation was already accepted.")
	case "REJECTED":
		return nil, ramFault("conflict", "ResourceShareInvitationAlreadyRejectedException", "The invitation was already rejected.")
	}
	invitation.status = map[string]string{"AcceptResourceShareInvitation": "ACCEPTED", "RejectResourceShareInvitation": "REJECTED"}[q.op.Name]
	invitation.sent = q.now().UnixMilli()
	if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_ram_invitations SET status=?, sent_ms=? WHERE id=? AND status='PENDING'", invitation.status, invitation.sent, invitation.id)); err != nil {
		return nil, err
	}
	out := map[string]any{"resourceShareInvitation": q.ramInvitationView(invitation)}
	if out["clientToken"], err = q.ramClientToken(token); err != nil {
		return nil, err
	}
	if err := q.ramRemember(tx, token, print, out); err != nil {
		return nil, err
	}
	return out, q.commitMutation(tx)
}

// ramShares resolves the resourceShareArns filter to share ARNs of this Region.
func (q *request) ramShares(db ramQuerier) ([]string, error) {
	filter := []string{}
	for _, value := range ramSent(q.input, "resourceShareArns") {
		arn, _ := value.(string)
		if !ramShareARN.MatchString(arn) {
			return nil, ramMalformed("resourceShareArns", arn)
		}
		filter = append(filter, arn)
	}
	for _, arn := range filter {
		rows, err := db.QueryContext(q.ctx, "SELECT 1 FROM aws_catalog_resources WHERE service='ram' AND region=? AND kind=? AND arn=?", q.region, ramShareKind, arn)
		if err != nil {
			return nil, err
		}
		found := rows.Next()
		rows.Close()
		if !found {
			return nil, ramFault("notfound", "UnknownResourceException", "The resource share %s does not exist.", arn)
		}
	}
	return filter, nil
}

// ramPage selects one page of rows ordered by sequence and returns the token
// of the next one. The token is bound to the operation, Region and filters.
func (q *request) ramPage(count int, seqAt func(int) int64) (from, to int, next string, err error) {
	limit := ramDefaultPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	scope := fingerprint(q.input, "nextToken", "maxResults")
	after := int64(0)
	if text, _ := q.input["nextToken"].(string); text != "" {
		var ok bool
		if after, ok = pageAfter(text, q.op.Name, q.region, scope); !ok {
			return 0, 0, "", ramFault("token", "InvalidNextTokenException", "The pagination token does not match this request.")
		}
	}
	for from < count && seqAt(from) <= after {
		from++
	}
	to = min(from+limit, count)
	if to < count {
		next = pageToken(q.op.Name, q.region, scope, seqAt(to-1))
	}
	return from, to, next, nil
}

func (q *request) ramRead() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	db := q.e.store.db
	shares, err := q.ramShares(db)
	if err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetResourceShareInvitations":
		return q.ramReadInvitations(shares)
	case "GetResourceShareAssociations":
		return q.ramReadAssociations(shares)
	case "ListResources":
		return q.ramReadResources(shares)
	case "ListResourceTypes":
		return q.ramReadTypes()
	}
	return q.ramReadPrincipals(shares)
}

type ramEdge struct {
	seq              int64
	share, shareName string
	entity           string
	created, updated int64
}

// ramAny reports whether a list filter selects value; an empty one selects all.
func ramAny(filter []string, value string) bool {
	return len(filter) == 0 || slices.Contains(filter, value)
}

// ramEdges lists the associations of one side in this Region that keep selects.
func (q *request) ramEdges(side *ramSide, keep func(ramEdge) bool) ([]ramEdge, error) {
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT a.seq,a.share,s.document,a.`+side.column+`,a.created_ms,a.updated_ms
		FROM `+side.table+` a JOIN aws_catalog_resources s ON s.arn=a.share
		WHERE s.service='ram' AND s.region=? ORDER BY a.seq`, q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ramEdge{}
	for rows.Next() {
		var e ramEdge
		var document string
		if err := rows.Scan(&e.seq, &e.share, &document, &e.entity, &e.created, &e.updated); err != nil {
			return nil, err
		}
		if !keep(e) {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(document), &doc); err != nil {
			return nil, err
		}
		e.shareName, _ = doc["name"].(string)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ramSharesWith is the filter for the shares that hold an association keep
// selects. A request that does not filter selects every share.
func (q *request) ramSharesWith(filters bool, side *ramSide, keep func(ramEdge) bool) (func(share string) bool, error) {
	if !filters {
		return func(string) bool { return true }, nil
	}
	edges, err := q.ramEdges(side, keep)
	shares := map[string]bool{}
	for _, e := range edges {
		shares[e.share] = true
	}
	return func(share string) bool { return shares[share] }, err
}

// ramList answers one page of edges in the list member of the output.
func (q *request) ramList(member string, edges []ramEdge, view func(ramEdge) map[string]any) (map[string]any, error) {
	from, to, next, err := q.ramPage(len(edges), func(i int) int64 { return edges[i].seq })
	if err != nil {
		return nil, err
	}
	views := []any{}
	for _, e := range edges[from:to] {
		views = append(views, view(e))
	}
	out := map[string]any{member: views}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func (q *request) ramReadAssociations(shares []string) (map[string]any, error) {
	kind, _ := q.input["associationType"].(string)
	principal, _ := q.input["principal"].(string)
	resource, _ := q.input["resourceArn"].(string)
	status, _ := q.input["associationStatus"].(string)
	if kind == "PRINCIPAL" && resource != "" {
		return nil, ramFault("validation", "InvalidParameterException", "resourceArn cannot be specified when associationType is PRINCIPAL.")
	}
	if kind == "RESOURCE" && principal != "" {
		return nil, ramFault("validation", "InvalidParameterException", "principal cannot be specified when associationType is RESOURCE.")
	}
	if resource != "" {
		if err := ramCheckARN("resourceArn", resource); err != nil {
			return nil, err
		}
	}
	edges := []ramEdge{}
	at := slices.IndexFunc(ramSides, func(side *ramSide) bool { return side.kind == kind })
	// No share has a SOURCE association, and a stored association is always
	// ASSOCIATED: another status selects nothing.
	if at >= 0 && (status == "" || status == "ASSOCIATED") {
		var err error
		if edges, err = q.ramEdges(ramSides[at], func(e ramEdge) bool {
			return ramAny(shares, e.share) && (principal+resource == "" || principal+resource == e.entity)
		}); err != nil {
			return nil, err
		}
	}
	return q.ramList("resourceShareAssociations", edges, func(e ramEdge) map[string]any {
		return q.ramAssociationView(row{ARN: e.share, Document: map[string]any{"name": e.shareName}}, ramSides[at], e.entity, e.created, e.updated, "ASSOCIATED")
	})
}

func (q *request) ramReadPrincipals(shares []string) (map[string]any, error) {
	resource, _ := q.input["resourceArn"].(string)
	if resource != "" {
		if err := ramCheckARN("resourceArn", resource); err != nil {
			return nil, err
		}
	}
	types := q.ramTypes()
	code, err := ramTypeFilter(types, q.input, "InvalidParameterException")
	if err != nil {
		return nil, err
	}
	edges := []ramEdge{}
	// Shares owned by other accounts do not exist, so OTHER-ACCOUNTS lists nothing.
	if q.input["resourceOwner"] == "SELF" {
		holds, err := q.ramSharesWith(resource+code != "", ramResourceSide, func(e ramEdge) bool {
			t, _ := ramTypeOf(types, e.entity)
			return (resource == "" || resource == e.entity) && (code == "" || code == t.Type)
		})
		if err != nil {
			return nil, err
		}
		principals := ramNamed(q.input, "principals")
		if edges, err = q.ramEdges(ramPrincipalSide, func(e ramEdge) bool {
			return ramAny(shares, e.share) && ramAny(principals, e.entity) && holds(e.share)
		}); err != nil {
			return nil, err
		}
	}
	return q.ramList("principals", edges, func(e ramEdge) map[string]any {
		return map[string]any{"id": e.entity, "resourceShareArn": e.share, "creationTime": ramTime(e.created), "lastUpdatedTime": ramTime(e.updated), "external": true}
	})
}

func (q *request) ramReadResources(shares []string) (map[string]any, error) {
	principal, _ := q.input["principal"].(string)
	resources := ramNamed(q.input, "resourceArns")
	for _, arn := range resources {
		if err := ramCheckARN("resourceArns", arn); err != nil {
			return nil, err
		}
	}
	types := q.ramTypes()
	code, err := ramTypeFilter(types, q.input, "InvalidResourceTypeException")
	if err != nil {
		return nil, err
	}
	edges := []ramEdge{}
	// Every shareable kind is regional, and no other account shares anything.
	if q.input["resourceOwner"] == "SELF" && q.input["resourceRegionScope"] != "GLOBAL" {
		reaches, err := q.ramSharesWith(principal != "", ramPrincipalSide, func(e ramEdge) bool { return e.entity == principal })
		if err != nil {
			return nil, err
		}
		if edges, err = q.ramEdges(ramResourceSide, func(e ramEdge) bool {
			t, _ := ramTypeOf(types, e.entity)
			return ramAny(shares, e.share) && ramAny(resources, e.entity) && (code == "" || code == t.Type) && reaches(e.share)
		}); err != nil {
			return nil, err
		}
	}
	return q.ramList("resources", edges, func(e ramEdge) map[string]any {
		t, _ := ramTypeOf(types, e.entity)
		return map[string]any{"arn": e.entity, "type": t.Type, "resourceShareArn": e.share, "resourceRegionScope": "REGIONAL",
			"status": "UNAVAILABLE", "statusMessage": ramNoConsumer, "creationTime": ramTime(e.created), "lastUpdatedTime": ramTime(e.updated)}
	})
}

func (q *request) ramReadTypes() (map[string]any, error) {
	edges := []ramEdge{}
	if q.input["resourceRegionScope"] != "GLOBAL" {
		for i, t := range q.ramTypes() {
			edges = append(edges, ramEdge{seq: int64(i) + 1, entity: t.Type})
		}
	}
	return q.ramList("resourceTypes", edges, func(e ramEdge) map[string]any {
		service, _, _ := strings.Cut(e.entity, ":")
		return map[string]any{"resourceType": e.entity, "serviceName": service, "resourceRegionScope": "REGIONAL"}
	})
}

func (q *request) ramReadInvitations(shares []string) (map[string]any, error) {
	wanted := map[string]bool{}
	for _, value := range ramSent(q.input, "resourceShareInvitationArns") {
		arn, _ := value.(string)
		match := ramInvitationID.FindStringSubmatch(arn)
		if match == nil {
			return nil, ramMalformed("resourceShareInvitationArns", arn)
		}
		if match[1] != q.region || match[2] != q.e.cfg.Account {
			return nil, ramFault("notfound", "ResourceShareInvitationArnNotFoundException", "The invitation %s does not exist.", arn)
		}
		wanted[match[3]] = true
	}
	all, err := q.ramInvitations(q.e.store.db, "")
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, i := range all {
		known[i.id] = true
	}
	for id := range wanted {
		if !known[id] {
			return nil, ramFault("notfound", "ResourceShareInvitationArnNotFoundException", "The invitation %s does not exist.", fmt.Sprintf(ramInvitationARNFormat, q.region, q.e.cfg.Account, id))
		}
	}
	selected := []ramInvitation{}
	for _, i := range all {
		if len(wanted) > 0 && !wanted[i.id] || len(shares) > 0 && !slices.Contains(shares, i.shareARN) {
			continue
		}
		selected = append(selected, i)
	}
	from, to, next, err := q.ramPage(len(selected), func(i int) int64 { return selected[i].seq })
	if err != nil {
		return nil, err
	}
	views := []any{}
	for _, i := range selected[from:to] {
		views = append(views, q.ramInvitationView(i))
	}
	out := map[string]any{"resourceShareInvitations": views}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}
