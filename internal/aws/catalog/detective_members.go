package catalog

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Amazon Detective behavior graph members. The process hosts one account, the
// administrator account of its behavior graph. The only other accounts it
// knows are the identities in the local AWS Organizations ledger, so an
// invitation is verified against that ledger and nothing else.

const detectiveSchema = `CREATE TABLE IF NOT EXISTS aws_detective_members(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	graph_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	account_id TEXT NOT NULL CHECK(length(account_id)=12 AND account_id NOT GLOB '*[^0-9]*'),
	email TEXT NOT NULL CHECK(length(email) BETWEEN 1 AND 64),
	status TEXT NOT NULL CHECK(status IN ('INVITED','VERIFICATION_FAILED')),
	invited_ms INTEGER CHECK((status='INVITED')=(invited_ms IS NOT NULL)),
	updated_ms INTEGER NOT NULL,
	UNIQUE(graph_arn,account_id));`

const (
	// detectiveMemberQuota is the documented quota "Number of member accounts"
	// (Amazon Detective Regions and quotas): 1,200 per behavior graph.
	detectiveMemberQuota = 1200
	// detectiveMemberPage is the page size of ListMembers without MaxResults.
	// The documentation states no default; 200 is the documented maximum.
	detectiveMemberPage = 200

	detectiveReasonAdministrator = "The account is the administrator account of the behavior graph."
	detectiveReasonExists        = "The account is already a member account of the behavior graph."
	detectiveReasonMissing       = "The account is not a member account of the behavior graph."
)

// detectiveTagKey applies the official TagKey pattern
// ^(?!aws:)[a-zA-Z+-=._:/]+$, whose lookahead the engine cannot compile. In
// the class, +-= is the range from + to =: + , - . / 0-9 : ; < =.
func detectiveTagKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "aws:") {
		return false
	}
	for _, c := range []byte(key) {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && c != '_' && (c < '+' || c > '=') {
			return false
		}
	}
	return true
}

// detectiveCheckTags validates the tag keys of CreateGraph and TagResource
// before authorization. UntagResource is not checked: the previous release
// stored any key, and such a key must stay removable.
func detectiveCheckTags(input map[string]any) error {
	tags, _ := input["Tags"].(map[string]any)
	for key := range tags {
		if !detectiveTagKey(key) {
			return invalid("Tag keys must match ^(?!aws:)[a-zA-Z+-=._:/]+$.")
		}
	}
	return nil
}

// detectiveEmail applies the official EmailAddress pattern
// ^.+@(?:(?:(?!-)[A-Za-z0-9-]{1,62})?[A-Za-z0-9]{1}\.)+[A-Za-z]{2,63}$,
// whose lookahead the engine cannot compile: a local part without a line
// break (CR, LF, U+0085, U+2028 or U+2029, the characters a Java "." does
// not match), then labels of 1 to 63 letters, digits or hyphens that do not start
// with a hyphen and end with a letter or digit, then a top-level label of 2
// to 63 letters. ASCII control characters are refused as well.
func detectiveEmail(address string) bool {
	at := strings.LastIndexByte(address, '@')
	if at < 1 {
		return false
	}
	// The pattern's "." excludes line breaks. The simulator also refuses the
	// other ASCII control characters, U+0000 among them: an address is stored
	// and compared as text.
	for _, c := range address[:at] {
		if c < 0x20 || c == 0x7f || c == 0x85 || c == 0x2028 || c == 0x2029 {
			return false
		}
	}
	labels := strings.Split(address[at+1:], ".")
	if len(labels) < 2 {
		return false
	}
	top := labels[len(labels)-1]
	if len(top) < 2 || len(top) > 63 {
		return false
	}
	for _, c := range []byte(top) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	for _, label := range labels[:len(labels)-1] {
		if len(label) < 1 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range []byte(label) {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// detectiveCheckCreateMembers refuses what the simulator would ignore: it
// sends no invitation email, so the caller must disable the notification and
// cannot supply a message for it.
func detectiveCheckCreateMembers(input map[string]any) error {
	if _, sent := input["Message"]; sent {
		return invalid("Message is not supported: the simulator sends no invitation email.")
	}
	if disabled, _ := input["DisableEmailNotification"].(bool); !disabled {
		return invalid("The simulator sends no invitation email: set DisableEmailNotification to true.")
	}
	accounts, _ := input["Accounts"].([]any)
	for _, item := range accounts {
		account, _ := item.(map[string]any)
		if email, _ := account["EmailAddress"].(string); !detectiveEmail(email) {
			return invalid("EmailAddress must be an email address with a domain name.")
		}
	}
	return nil
}

// detectiveCreateGraph enables Detective in the Region. As the operation
// documents, a repeated call returns the ARN of the existing behavior graph
// and creates nothing. Both decisions are taken before anything is read.
func detectiveCreateGraph(q *request) (map[string]any, error) {
	r, _, err := q.prepareCreate(0)
	if err != nil {
		return nil, err
	}
	if err := q.authorizeAction(q.b.spec.IAMPrefix+":CreateGraph", "*"); err != nil {
		return nil, err
	}
	if len(r.Tags) > 0 {
		// The service authorization reference lists TagResource beside
		// CreateGraph; it applies to the graph the call would create.
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", r.ARN); err != nil {
			return nil, err
		}
	}
	arn := r.ARN
	err = q.commit(func(tx *sql.Tx) error {
		existing, err := list(tx, r.Service, r.Region, r.Kind, "")
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			arn = existing[0].ARN
			return nil
		}
		return insertNewResource(tx, q.resource(), &r, nil)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"GraphArn": arn}, nil
}

// detectiveAuthorize authorizes the operation on the supplied behavior graph
// ARN before anything is read.
func (q *request) detectiveAuthorize() (string, error) {
	arn, _ := q.input["GraphArn"].(string)
	return arn, q.authorize(arn)
}

// detectiveGraph resolves a behavior graph of the request's Region by ARN.
func detectiveGraph(db querier, region, arn string) (row, error) {
	graph, err := findARN(db, "detective", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && graph.Region != region {
		return row{}, &fault{kind: "notfound", message: "The behavior graph " + arn + " does not exist."}
	}
	return graph, err
}

type detectiveMember struct {
	seq             int64
	account, email  string
	status          string
	invited         sql.NullInt64
	updated         int64
	administratorID string
	graph           string
}

func (m detectiveMember) detail() map[string]any {
	out := map[string]any{
		"AccountId": m.account, "EmailAddress": m.email, "GraphArn": m.graph,
		"MasterId": m.administratorID, "AdministratorId": m.administratorID,
		"Status": m.status, "InvitationType": "INVITATION",
		"UpdatedTime": time.UnixMilli(m.updated).UTC(),
	}
	if m.invited.Valid {
		out["InvitedTime"] = time.UnixMilli(m.invited.Int64).UTC()
	}
	return out
}

const detectiveMemberColumns = "seq,account_id,email,status,invited_ms,updated_ms"

func (q *request) detectiveScan(s scanner, graph string) (detectiveMember, error) {
	m := detectiveMember{graph: graph, administratorID: q.e.cfg.Account}
	err := s.Scan(&m.seq, &m.account, &m.email, &m.status, &m.invited, &m.updated)
	return m, err
}

// detectiveProject passes a result through the official output shape, so
// only modeled members leave and timestamps take the wire form.
func (q *request) detectiveProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid Detective output")
	}
	return value.(map[string]any), nil
}

func detectiveUnprocessed(account, reason string) map[string]any {
	return map[string]any{"AccountId": account, "Reason": reason}
}

// detectiveAccountIDs returns the requested account IDs once each, in
// request order.
func detectiveAccountIDs(input map[string]any) []string {
	values, _ := input["AccountIds"].([]any)
	var out []string
	seen := map[string]bool{}
	for _, value := range values {
		id, _ := value.(string)
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// detectiveVerified reports whether the local AWS Organizations ledger holds
// an account with this identifier and email address. The ledger compares
// email addresses without regard to case.
func (q *request) detectiveVerified(tx *sql.Tx, account, email string) (bool, error) {
	var ledger, match bool
	if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_org_accounts')").Scan(&ledger); err != nil || !ledger {
		return false, err
	}
	err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_org_accounts WHERE id=? AND email=?)", account, email).Scan(&match)
	return match, err
}

// detectiveCreateMembers verifies and invites accounts. The whole request is
// refused when it would take the behavior graph past the member quota.
func detectiveCreateMembers(q *request) (map[string]any, error) {
	arn, err := q.detectiveAuthorize()
	if err != nil {
		return nil, err
	}
	accounts, _ := q.input["Accounts"].([]any)
	members, unprocessed := []any{}, []any{}
	err = q.commit(func(tx *sql.Tx) error {
		members, unprocessed = []any{}, []any{}
		if _, err := detectiveGraph(tx, q.region, arn); err != nil {
			return err
		}
		present := map[string]bool{}
		rows, err := tx.QueryContext(q.ctx, "SELECT account_id FROM aws_detective_members WHERE graph_arn=?", arn)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			present[id] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
		stored := len(present)
		var invite []detectiveMember
		for _, item := range accounts {
			account, _ := item.(map[string]any)
			id, _ := account["AccountId"].(string)
			email, _ := account["EmailAddress"].(string)
			switch {
			case id == q.e.cfg.Account:
				unprocessed = append(unprocessed, detectiveUnprocessed(id, detectiveReasonAdministrator))
			case present[id]:
				unprocessed = append(unprocessed, detectiveUnprocessed(id, detectiveReasonExists))
			default:
				present[id] = true
				invite = append(invite, detectiveMember{account: id, email: email, graph: arn, administratorID: q.e.cfg.Account})
			}
		}
		if stored+len(invite) > detectiveMemberQuota {
			return &fault{kind: "limit", message: "A behavior graph cannot have more than 1,200 member accounts."}
		}
		now := q.now().UnixMilli()
		for _, m := range invite {
			verified, err := q.detectiveVerified(tx, m.account, m.email)
			if err != nil {
				return err
			}
			m.status, m.updated = "VERIFICATION_FAILED", now
			if verified {
				m.status, m.invited = "INVITED", sql.NullInt64{Int64: now, Valid: true}
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_detective_members(graph_arn,account_id,email,status,invited_ms,updated_ms)
				VALUES(?,?,?,?,?,?)`, arn, m.account, m.email, m.status, m.invited, m.updated)); err != nil {
				return err
			}
			members = append(members, m.detail())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.detectiveProject(map[string]any{"Members": members, "UnprocessedAccounts": unprocessed})
}

// detectiveGetMembers returns the stored members among the requested
// accounts. The graph and its members are read in one transaction.
func detectiveGetMembers(q *request) (map[string]any, error) {
	arn, err := q.detectiveAuthorize()
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := detectiveGraph(tx, q.region, arn); err != nil {
		return nil, err
	}
	details, unprocessed := []any{}, []any{}
	for _, id := range detectiveAccountIDs(q.input) {
		m, err := q.detectiveScan(tx.QueryRowContext(q.ctx, "SELECT "+detectiveMemberColumns+" FROM aws_detective_members WHERE graph_arn=? AND account_id=?", arn, id), arn)
		if errors.Is(err, sql.ErrNoRows) {
			reason := detectiveReasonMissing
			if id == q.e.cfg.Account {
				reason = detectiveReasonAdministrator
			}
			unprocessed = append(unprocessed, detectiveUnprocessed(id, reason))
			continue
		}
		if err != nil {
			return nil, err
		}
		details = append(details, m.detail())
	}
	return q.detectiveProject(map[string]any{"MemberDetails": details, "UnprocessedAccounts": unprocessed})
}

// detectiveListMembers lists members in invitation order.
func detectiveListMembers(q *request) (map[string]any, error) {
	arn, err := q.detectiveAuthorize()
	if err != nil {
		return nil, err
	}
	var after int64
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, arn); !ok {
			return nil, &fault{kind: "token", message: "The NextToken is not valid for this request."}
		}
	}
	limit := detectiveMemberPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := detectiveGraph(tx, q.region, arn); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT "+detectiveMemberColumns+" FROM aws_detective_members WHERE graph_arn=? AND seq>? ORDER BY seq LIMIT ?", arn, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	details := []any{}
	out := map[string]any{}
	for rows.Next() {
		m, err := q.detectiveScan(rows, arn)
		if err != nil {
			return nil, err
		}
		if len(details) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, arn, after)
			break
		}
		details = append(details, m.detail())
		after = m.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["MemberDetails"] = details
	return q.detectiveProject(out)
}

// detectiveDeleteMembers removes members. An account that is not a member,
// and the administrator account itself, are reported as unprocessed.
func detectiveDeleteMembers(q *request) (map[string]any, error) {
	arn, err := q.detectiveAuthorize()
	if err != nil {
		return nil, err
	}
	ids := detectiveAccountIDs(q.input)
	var removed, unprocessed []any
	err = q.commit(func(tx *sql.Tx) error {
		removed, unprocessed = nil, []any{}
		if _, err := detectiveGraph(tx, q.region, arn); err != nil {
			return err
		}
		for _, id := range ids {
			result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_detective_members WHERE graph_arn=? AND account_id=?", arn, id)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			switch {
			case n == 1:
				removed = append(removed, id)
			case id == q.e.cfg.Account:
				unprocessed = append(unprocessed, detectiveUnprocessed(id, detectiveReasonAdministrator))
			default:
				unprocessed = append(unprocessed, detectiveUnprocessed(id, detectiveReasonMissing))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"UnprocessedAccounts": unprocessed}
	if len(removed) > 0 {
		// The official AccountIdList holds at least one identifier.
		out["AccountIds"] = removed
	}
	return q.detectiveProject(out)
}
