package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// AWS Resource Access Manager principal associations and invitations. The
// simulator has one account and no AWS Organizations: every resource share is
// owned by that account, a principal is a 12-digit account ID, and an
// invitation is addressed to its principal account. The account can answer
// only the invitations addressed to itself.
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
CREATE TABLE IF NOT EXISTS aws_ram_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(region, operation, token));
`

const (
	// Service quotas page: principals per resource share (not adjustable) and
	// pending invitations per Region (default).
	ramMaxPrincipals         = 5000
	ramMaxPendingInvitations = 250
	// Service quotas page: principal associations per Region.
	ramMaxRegionAssociations  = 25000
	ramDefaultPage            = 500
	ramShareKind              = "resourceShare"
	ramInvitationARNFormat    = "arn:aws:ram:%s:%s:resource-share-invitation/%s"
	ramUnsupportedAssociation = "The simulator cannot verify that a resource exists, belongs to the account and is shareable, so resourceArns are not accepted; only account principals can be associated."
)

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

// ramCheckNoResources refuses the ListPrincipals filters that name resources.
func ramCheckNoResources(input map[string]any) error {
	for _, member := range []string{"resourceArn", "resourceType"} {
		if text, _ := input[member].(string); text != "" {
			return ramFault("validation", "InvalidParameterException", "%s is not supported: no resource can be associated with a resource share.", member)
		}
	}
	return nil
}

// ramRefuseUnsupported refuses members the simulator would otherwise ignore.
// It runs after authorization so a denied caller learns nothing from it.
func (q *request) ramRefuseUnsupported() error {
	if len(ramSent(q.input, "resourceArns")) > 0 {
		return ramFault("validation", "InvalidParameterException", "%s", ramUnsupportedAssociation)
	}
	for _, member := range []string{"permissionArns", "sources"} {
		if len(ramSent(q.input, member)) > 0 {
			return ramFault("validation", "InvalidParameterException", "%s is not supported: managed permissions and service-principal sources are not simulated.", member)
		}
	}
	return nil
}

func ramPrincipals(input map[string]any) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range ramSent(input, "principals") {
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

func (q *request) ramAssociationView(share row, principal string, created, updated int64, status string) map[string]any {
	return map[string]any{
		"resourceShareArn": share.ARN, "resourceShareName": q.ramShareName(share), "associatedEntity": principal,
		"associationType": "PRINCIPAL", "status": status, "creationTime": ramTime(created), "lastUpdatedTime": ramTime(updated),
		// The simulator account belongs to no organization, so no principal shares one with it.
		"external": true,
	}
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
	principals := ramPrincipals(q.input)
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
	if _, err := q.ramAdd(tx, r, principals); err != nil {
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

// ramAdd associates each account that is not yet associated and sends it an
// invitation, and returns the association of every requested principal.
func (q *request) ramAdd(tx *sql.Tx, share row, principals []string) ([]any, error) {
	now := q.now().UnixMilli()
	views := []any{}
	var count, pending int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_ram_associations WHERE share=?", share.ARN).Scan(&count); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_ram_invitations i JOIN aws_catalog_resources s ON s.arn=i.share WHERE s.service='ram' AND s.region=? AND i.status='PENDING'", share.Region).Scan(&pending); err != nil {
		return nil, err
	}
	var regional int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_ram_associations a JOIN aws_catalog_resources s ON s.arn=a.share WHERE s.service='ram' AND s.region=?", share.Region).Scan(&regional); err != nil {
		return nil, err
	}
	for _, principal := range principals {
		var created, updated int64
		err := tx.QueryRowContext(q.ctx, "SELECT created_ms,updated_ms FROM aws_ram_associations WHERE share=? AND principal=?", share.ARN, principal).Scan(&created, &updated)
		if err == nil {
			views = append(views, q.ramAssociationView(share, principal, created, updated, "ASSOCIATED"))
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if count++; count > ramMaxPrincipals {
			return nil, ramFault("limit", "ResourceShareLimitExceededException", "A resource share holds at most %d principals.", ramMaxPrincipals)
		}
		if regional++; regional > ramMaxRegionAssociations {
			return nil, ramFault("limit", "ResourceShareLimitExceededException", "A Region holds at most %d principal associations.", ramMaxRegionAssociations)
		}
		if pending++; pending > ramMaxPendingInvitations {
			return nil, ramFault("limit", "ResourceShareLimitExceededException", "A Region holds at most %d pending invitations.", ramMaxPendingInvitations)
		}
		id, err := newID("uuid", "")
		if err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ram_associations(share,principal,created_ms,updated_ms) VALUES(?,?,?,?)", share.ARN, principal, now, now)); err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ram_invitations(id,share,receiver,sent_ms,status) VALUES(?,?,?,?,'PENDING')", id, share.ARN, principal, now)); err != nil {
			return nil, err
		}
		views = append(views, q.ramAssociationView(share, principal, now, now, "ASSOCIATED"))
	}
	return views, nil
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
	principals := ramPrincipals(q.input)
	if len(principals) == 0 {
		return nil, ramFault("validation", "InvalidParameterException", "At least one principal is required.")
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
	var views []any
	if q.op.Name == "AssociateResourceShare" {
		if allow, _ := share.Document["allowExternalPrincipals"].(bool); !allow {
			return nil, ramFault("validation", "InvalidParameterException", "The resource share does not allow external principals and the simulator account is not a member of an organization.")
		}
		if views, err = q.ramAdd(tx, share, principals); err != nil {
			return nil, err
		}
	} else if views, err = q.ramRemove(tx, share, principals); err != nil {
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

// ramRemove deletes the associations and their invitations. A disassociated
// principal is not kept: it is reported once, as DISASSOCIATED.
func (q *request) ramRemove(tx *sql.Tx, share row, principals []string) ([]any, error) {
	now := q.now().UnixMilli()
	views := []any{}
	for _, principal := range principals {
		var created int64
		err := tx.QueryRowContext(q.ctx, "SELECT created_ms FROM aws_ram_associations WHERE share=? AND principal=?", share.ARN, principal).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ramFault("notfound", "UnknownResourceException", "The principal %s is not associated with the resource share.", principal)
		}
		if err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_ram_associations WHERE share=? AND principal=?", share.ARN, principal)); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ram_invitations WHERE share=? AND receiver=?", share.ARN, principal); err != nil {
			return nil, err
		}
		views = append(views, q.ramAssociationView(share, principal, created, now, "DISASSOCIATED"))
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
	}
	return q.ramReadPrincipals(shares)
}

type ramEdge struct {
	seq              int64
	share, shareName string
	principal        string
	created, updated int64
}

// ramEdges lists the associations of this Region that match the filters.
func (q *request) ramEdges(shares []string, principals []string) ([]ramEdge, error) {
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT a.seq,a.share,s.document,a.principal,a.created_ms,a.updated_ms
		FROM aws_ram_associations a JOIN aws_catalog_resources s ON s.arn=a.share
		WHERE s.service='ram' AND s.region=? ORDER BY a.seq`, q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ramEdge{}
	for rows.Next() {
		var e ramEdge
		var document string
		if err := rows.Scan(&e.seq, &e.share, &document, &e.principal, &e.created, &e.updated); err != nil {
			return nil, err
		}
		if len(shares) > 0 && !slices.Contains(shares, e.share) || len(principals) > 0 && !slices.Contains(principals, e.principal) {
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
	edges := []ramEdge{}
	// A resource share holds no resource association, and a principal
	// association is always ASSOCIATED: the other filters select nothing.
	if kind == "PRINCIPAL" && (status == "" || status == "ASSOCIATED") {
		var filter []string
		if principal != "" {
			filter = []string{principal}
		}
		var err error
		if edges, err = q.ramEdges(shares, filter); err != nil {
			return nil, err
		}
	}
	from, to, next, err := q.ramPage(len(edges), func(i int) int64 { return edges[i].seq })
	if err != nil {
		return nil, err
	}
	views := []any{}
	for _, e := range edges[from:to] {
		views = append(views, q.ramAssociationView(row{ARN: e.share, Document: map[string]any{"name": e.shareName}}, e.principal, e.created, e.updated, "ASSOCIATED"))
	}
	out := map[string]any{"resourceShareAssociations": views}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func (q *request) ramReadPrincipals(shares []string) (map[string]any, error) {
	edges := []ramEdge{}
	// Shares owned by other accounts do not exist, so OTHER-ACCOUNTS lists nothing.
	if q.input["resourceOwner"] == "SELF" {
		var err error
		if edges, err = q.ramEdges(shares, ramPrincipals(q.input)); err != nil {
			return nil, err
		}
	}
	from, to, next, err := q.ramPage(len(edges), func(i int) int64 { return edges[i].seq })
	if err != nil {
		return nil, err
	}
	views := []any{}
	for _, e := range edges[from:to] {
		views = append(views, map[string]any{"id": e.principal, "resourceShareArn": e.share, "creationTime": ramTime(e.created), "lastUpdatedTime": ramTime(e.updated), "external": true})
	}
	out := map[string]any{"principals": views}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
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
