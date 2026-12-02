package organizations

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

func (s *Store) Invoke(ctx context.Context, who, region, op string, in map[string]any) (map[string]any, string, error) {
	out, err := s.invoke(ctx, who, region, op, in)
	var f fault
	if errors.As(err, &f) {
		return nil, f.code, f
	}
	return out, "", err
}
func (s *Store) invoke(ctx context.Context, who, region, op string, in map[string]any) (map[string]any, error) {
	decide, err := s.auth(ctx, who)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("empty Organizations IAM evaluator")
	}
	if region != homeRegion {
		return nil, bad("The local global Organizations endpoint uses us-east-1.")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q := request{ctx: ctx, tx: tx, store: s, directory: directory{management: s.management}, in: in, op: op, principal: who, decide: decide, now: s.now().UnixMilli()}
	var memberEmail string
	err = tx.QueryRowContext(ctx, "SELECT email FROM aws_org_principals WHERE principal=?", who).Scan(&memberEmail)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if memberEmail != "" && op != "DescribeOrganization" && op != "DescribeAccount" {
		return nil, deny()
	}
	if op != "CreateOrganization" {
		if err := q.load(); err != nil {
			if memberEmail != "" {
				return nil, deny()
			}
			if denied := q.allow("*"); denied != nil {
				return nil, denied
			}
			return nil, err
		}
	}
	if memberEmail != "" {
		if err := q.checkMember(memberEmail); err != nil {
			return nil, err
		}
	}
	if _, sent := in["Tags"]; sent {
		return nil, bad("Tag operations are unsupported in the local organization.")
	}
	out, err := q.run()
	if err != nil {
		return nil, err
	}
	if err := q.commit(); err != nil {
		return nil, err
	}
	if op == "CreateAccount" {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return out, nil
}
func (q *request) run() (map[string]any, error) {
	switch q.op {
	case "CreateOrganization":
		return q.createOrg()
	case "DescribeOrganization":
		if e := q.allow("*"); e != nil {
			return nil, e
		}
		return map[string]any{"Organization": q.organization()}, nil
	case "DeleteOrganization":
		return q.post(q.deleteOrg)
	case "CreateOrganizationalUnit":
		return q.createUnit()
	case "DescribeOrganizationalUnit":
		uid := q.str("OrganizationalUnitId")
		if e := q.allow(q.arn("ou", uid)); e != nil {
			return nil, e
		}
		u, e := q.unit(uid)
		return map[string]any{"OrganizationalUnit": u}, e
	case "DeleteOrganizationalUnit":
		return q.post(q.deleteUnit)
	case "MoveAccount":
		return q.post(q.move)
	case "RemoveAccountFromOrganization":
		return q.post(q.leave)
	case "CreateAccount":
		return q.createAccount()
	case "DescribeCreateAccountStatus":
		return q.describeCreation()
	case "DescribeAccount":
		a := q.str("AccountId")
		if err := q.allow(q.arn("account", a)); err != nil {
			return nil, err
		}
		doc, err := q.account(a)
		return map[string]any{"Account": doc}, err
	case "CreatePolicy":
		return q.createPolicy()
	case "DescribePolicy":
		id := q.str("PolicyId")
		if err := q.allow(q.arn("policy", id)); err != nil {
			return nil, err
		}
		doc, err := q.policy(id)
		return map[string]any{"Policy": doc}, err
	case "DeletePolicy":
		return q.post(q.deletePolicy)
	case "AttachPolicy", "DetachPolicy":
		return q.post(q.attach)
	default:
		return q.list()
	}
}
func (q *request) organization() map[string]any {
	return map[string]any{"Id": q.org, "Arn": q.arn("organization", q.org), "FeatureSet": "ALL", "MasterAccountId": q.management, "MasterAccountArn": q.arn("account", q.management)}
}
func (q *request) createOrg() (map[string]any, error) {
	if err := q.allow("*"); err != nil {
		return nil, err
	}
	if v, ok := q.in["FeatureSet"]; ok && v != "ALL" {
		return nil, bad("Only ALL organization features are supported.")
	}
	exists, e := q.number("SELECT count(*) FROM aws_org_directory")
	if e != nil {
		return nil, e
	}
	if exists != 0 {
		return nil, fail("AlreadyInOrganizationException", "The management account already belongs to an organization.")
	}
	org, e := id("o-", 6)
	if e != nil {
		return nil, e
	}
	root, e := id("r-", 3)
	if e != nil {
		return nil, e
	}
	q.org, q.root = org, root
	gen, e := id("", 16)
	if e != nil {
		return nil, e
	}
	if _, e = q.tx.ExecContext(q.ctx, "INSERT OR IGNORE INTO aws_org_accounts(id,generation,created) VALUES(?,?,?)", q.management, gen, q.now); e != nil {
		return nil, e
	}
	if e = q.one("INSERT INTO aws_org_directory VALUES(1,?,?,?)", org, root, q.management); e != nil {
		return nil, e
	}
	if e = q.one("INSERT INTO aws_org_policies VALUES(?,?,?,?,?,1)", managedPolicy, org, "FullAWSAccess", "Allows access to every operation.", managedContent); e != nil {
		return nil, e
	}
	if e = q.one("INSERT INTO aws_org_attached VALUES(?,?)", managedPolicy, root); e != nil {
		return nil, e
	}
	if e = q.join(q.management); e != nil {
		return nil, e
	}
	return map[string]any{"Organization": q.organization()}, nil
}
func (q *request) join(account string) error {
	if e := q.one("INSERT INTO aws_org_members VALUES(?,?,?,?,?)", account, q.org, q.root, q.now, q.now); e != nil {
		return e
	}
	if e := q.one("INSERT INTO aws_org_attached VALUES(?,?)", managedPolicy, account); e != nil {
		return e
	}
	return q.logEvent(account, q.root, "JOIN")
}
func (q *request) deleteOrg() error {
	if e := q.allow("*"); e != nil {
		return e
	}
	n, e := q.number(`SELECT (SELECT count(*) FROM aws_org_members WHERE account<>?)+(SELECT count(*) FROM aws_org_units)+(SELECT count(*) FROM aws_org_policies WHERE managed=0)+(SELECT count(*) FROM aws_org_requests WHERE completed IS NULL)`, q.management)
	if e != nil {
		return e
	}
	if n != 0 {
		return fail("OrganizationNotEmptyException", "Remove member accounts, organizational units and customer policies first.")
	}
	if e := q.logEvent(q.management, q.root, "LEAVE"); e != nil {
		return e
	}
	return q.one("DELETE FROM aws_org_directory WHERE id=?", q.org)
}
func label(s string, min, max int) bool {
	return utf8.ValidString(s) && len(s) >= min && len(s) <= max && s == strings.TrimSpace(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}
func (q *request) parent(id string) (int, error) {
	depth := 0
	for id != q.root {
		if depth >= 5 {
			return 0, fail("ParentNotFoundException", "Unknown or invalid organization parent.")
		}
		err := q.tx.QueryRowContext(q.ctx, "SELECT parent FROM aws_org_units WHERE org=? AND id=?", q.org, id).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fail("ParentNotFoundException", "The parent does not exist.")
		}
		if err != nil {
			return 0, err
		}
		depth++
	}
	return depth, nil
}
func (q *request) unit(id string) (map[string]any, error) {
	var name string
	err := q.tx.QueryRowContext(q.ctx, "SELECT name FROM aws_org_units WHERE org=? AND id=?", q.org, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("OrganizationalUnitNotFoundException", "The organizational unit does not exist.")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"Id": id, "Arn": q.arn("ou", id), "Name": name}, nil
}
func (q *request) parentARN(id string) string {
	if strings.HasPrefix(id, "r-") {
		return q.arn("root", id)
	}
	return q.arn("ou", id)
}
func (q *request) createUnit() (map[string]any, error) {
	parent, name := q.str("ParentId"), q.str("Name")
	if e := q.allow(q.parentARN(parent)); e != nil {
		return nil, e
	}
	d, e := q.parent(parent)
	if e != nil {
		return nil, e
	}
	if d >= 5 {
		return nil, limit("The maximum OU depth is five.")
	}
	if !label(name, 1, 128) {
		return nil, bad("Supply an organizational unit name.")
	}
	count, e := q.number("SELECT count(*) FROM aws_org_units WHERE org=? AND parent=? AND name=?", q.org, parent, name)
	if e != nil {
		return nil, e
	}
	if count > 0 {
		return nil, fail("DuplicateOrganizationalUnitException", "This parent already has an organizational unit with that name.")
	}
	if e := q.max("SELECT count(*) FROM aws_org_units WHERE org=?", 64, q.org); e != nil {
		return nil, e
	}
	id, e := id("ou-"+strings.TrimPrefix(q.root, "r-")+"-", 5)
	if e != nil {
		return nil, e
	}
	if e := q.one("INSERT INTO aws_org_units VALUES(?,?,?,?)", id, q.org, parent, name); e != nil {
		return nil, e
	}
	if e := q.one("INSERT INTO aws_org_attached VALUES(?,?)", managedPolicy, id); e != nil {
		return nil, e
	}
	u, e := q.unit(id)
	return map[string]any{"OrganizationalUnit": u}, e
}
func (q *request) deleteUnit() error {
	id := q.str("OrganizationalUnitId")
	if e := q.allow(q.arn("ou", id)); e != nil {
		return e
	}
	if _, e := q.unit(id); e != nil {
		return e
	}
	n, e := q.number("SELECT (SELECT count(*) FROM aws_org_units WHERE parent=?)+(SELECT count(*) FROM aws_org_members WHERE parent=?)", id, id)
	if e != nil {
		return e
	}
	if n > 0 {
		return fail("OrganizationalUnitNotEmptyException", "Move or remove the children before deleting this unit.")
	}
	if e = q.removeAttachments(id); e != nil {
		return e
	}
	return q.one("DELETE FROM aws_org_units WHERE id=?", id)
}
func (q *request) move() error {
	account, from, to := q.str("AccountId"), q.str("SourceParentId"), q.str("DestinationParentId")
	if e := q.allow(q.arn("account", account), q.parentARN(from), q.parentARN(to)); e != nil {
		return e
	}
	if account == q.management {
		return bad("The management account stays at the root.")
	}
	if from == to {
		return fail("DuplicateAccountException", "The source and destination are the same.")
	}
	for _, parent := range []struct{ id, missing string }{{from, "SourceParentNotFoundException"}, {to, "DestinationParentNotFoundException"}} {
		if _, err := q.parent(parent.id); err != nil {
			var f fault
			if errors.As(err, &f) && f.code == "ParentNotFoundException" {
				return fail(parent.missing, f.msg)
			}
			return err
		}
	}
	var current string
	e := q.tx.QueryRowContext(q.ctx, "SELECT parent FROM aws_org_members WHERE org=? AND account=?", q.org, account).Scan(&current)
	if errors.Is(e, sql.ErrNoRows) {
		return fail("AccountNotFoundException", "Unknown member account.")
	}
	if e != nil {
		return e
	}
	if current != from {
		return fail("SourceParentNotFoundException", "The account is not in the specified source parent.")
	}
	moves, e := q.number("SELECT count(*) FROM aws_org_events WHERE event='MOVE' AND org=?", q.org)
	if e != nil {
		return e
	}
	if moves >= 4096 {
		return bad("The local move history has reached its limit.")
	}
	if e = q.one("UPDATE aws_org_members SET parent=?,changed=? WHERE account=? AND parent=?", to, q.now, account, from); e != nil {
		return e
	}
	return q.logEvent(account, to, "MOVE")
}
func (q *request) leave() error {
	account := q.str("AccountId")
	if e := q.allow(q.arn("account", account)); e != nil {
		return e
	}
	if account == q.management {
		return fail("MasterCannotLeaveOrganizationException", "The management account cannot be removed.")
	}
	var parent string
	e := q.tx.QueryRowContext(q.ctx, "SELECT parent FROM aws_org_members WHERE account=? AND org=?", account, q.org).Scan(&parent)
	if errors.Is(e, sql.ErrNoRows) {
		return fail("AccountNotFoundException", "Unknown member account.")
	}
	if e != nil {
		return e
	}
	if e = q.removeAttachments(account); e != nil {
		return e
	}
	if e = q.one("DELETE FROM aws_org_members WHERE account=?", account); e != nil {
		return e
	}
	return q.logEvent(account, parent, "LEAVE")
}
