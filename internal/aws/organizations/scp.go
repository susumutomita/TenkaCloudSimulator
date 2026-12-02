package organizations

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
)

const managedContent = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`

type statement struct {
	Sid      string
	Effect   string
	Action   json.RawMessage
	Resource string
}
type scp struct {
	Version   string
	Statement json.RawMessage
}

func strictJSON(data []byte, out any) error {
	// Reject duplicate keys, including within a nested statement. A policy must
	// have the same meaning to the writer, evaluator and read-back client.
	check := json.NewDecoder(bytes.NewReader(data))
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 10 {
			return errors.New("policy nesting too deep")
		}
		t, e := check.Token()
		if e != nil {
			return e
		}
		delim, container := t.(json.Delim)
		if !container {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for check.More() {
				t, e := check.Token()
				if e != nil {
					return e
				}
				k, ok := t.(string)
				if !ok || seen[k] || !slices.Contains([]string{"Version", "Statement", "Effect", "Action", "Resource", "Sid"}, k) {
					return errors.New("unknown or duplicate policy field")
				}
				seen[k] = true
				if e = walk(depth + 1); e != nil {
					return e
				}
			}
		case '[':
			for check.More() {
				if e := walk(depth + 1); e != nil {
					return e
				}
			}
		default:
			return errors.New("invalid JSON delimiter")
		}
		_, e = check.Token()
		return e
	}
	if err := walk(0); err != nil {
		return err
	}
	if _, err := check.Token(); err != io.EOF {
		return errors.New("extra JSON value")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

type rule struct {
	effect  string
	actions []string
}

func parsePolicy(content string) ([]rule, error) {
	invalid := fail("MalformedPolicyDocumentException", "Supply an SCP with supported actions, Resource *, and explicit Allow/Deny statements.")
	if len(content) == 0 || len(content) > 5120 {
		return nil, invalid
	}
	var doc scp
	if strictJSON([]byte(content), &doc) != nil || doc.Version != "2012-10-17" {
		return nil, invalid
	}
	var statements []statement
	if len(doc.Statement) > 0 && doc.Statement[0] == '{' {
		var one statement
		if err := strictJSON(doc.Statement, &one); err != nil {
			return nil, invalid
		}
		statements = []statement{one}
	} else if strictJSON(doc.Statement, &statements) != nil {
		return nil, invalid
	}
	if len(statements) == 0 || len(statements) > 32 {
		return nil, invalid
	}
	rules := make([]rule, 0, len(statements))
	for _, s := range statements {
		if (s.Effect != "Allow" && s.Effect != "Deny") || s.Resource != "*" {
			return nil, invalid
		}
		var actions []string
		if len(s.Action) > 0 && s.Action[0] == '"' {
			var one string
			if json.Unmarshal(s.Action, &one) != nil {
				return nil, invalid
			}
			actions = []string{one}
		} else if json.Unmarshal(s.Action, &actions) != nil {
			return nil, invalid
		}
		if len(actions) == 0 || len(actions) > 16 {
			return nil, invalid
		}
		for i, a := range actions {
			a = strings.ToLower(a)
			if !slices.Contains([]string{"*", "organizations:*", "organizations:describeorganization", "organizations:describeaccount"}, a) {
				return nil, invalid
			}
			actions[i] = a
		}
		rules = append(rules, rule{s.Effect, actions})
	}
	return rules, nil
}
func (q *request) policy(id string) (map[string]any, error) {
	var name, desc, content string
	var managed bool
	err := q.tx.QueryRowContext(q.ctx, "SELECT name,description,content,managed FROM aws_org_policies WHERE org=? AND id=?", q.org, id).Scan(&name, &desc, &content, &managed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("PolicyNotFoundException", "The policy does not exist.")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"PolicySummary": map[string]any{"Id": id, "Arn": q.arn("policy", id), "Name": name, "Description": desc, "Type": policyType, "AwsManaged": managed}, "Content": content}, nil
}
func (q *request) createPolicy() (map[string]any, error) {
	uid, e := id("p-", 6)
	if e != nil {
		return nil, e
	}
	if e = q.allow(q.arn("policy", uid)); e != nil {
		return nil, e
	}
	name, desc, content := q.str("Name"), q.str("Description"), q.str("Content")
	if !label(name, 1, 128) || len(desc) > 512 || q.str("Type") != policyType {
		return nil, bad("Supply a named SERVICE_CONTROL_POLICY and bounded description.")
	}
	if _, e := parsePolicy(content); e != nil {
		return nil, e
	}
	if e := q.max("SELECT count(*) FROM aws_org_policies WHERE org=? AND managed=0", 32, q.org); e != nil {
		return nil, e
	}
	n, e := q.number("SELECT count(*) FROM aws_org_policies WHERE org=? AND name=?", q.org, name)
	if e != nil {
		return nil, e
	}
	if n > 0 {
		return nil, fail("DuplicatePolicyException", "The policy name is already in use.")
	}
	if e = q.one("INSERT INTO aws_org_policies VALUES(?,?,?,?,?,0)", uid, q.org, name, desc, content); e != nil {
		return nil, e
	}
	doc, e := q.policy(uid)
	return map[string]any{"Policy": doc}, e
}
func (q *request) deletePolicy() error {
	id := q.str("PolicyId")
	if e := q.allow(q.arn("policy", id)); e != nil {
		return e
	}
	if _, e := q.policy(id); e != nil {
		return e
	}
	if id == managedPolicy {
		return bad("AWS managed policies cannot be deleted.")
	}
	n, e := q.number("SELECT count(*) FROM aws_org_attached WHERE policy=?", id)
	if e != nil {
		return e
	}
	if n > 0 {
		return fail("PolicyInUseException", "Detach the policy before deleting it.")
	}
	return q.one("DELETE FROM aws_org_policies WHERE id=?", id)
}

// Attachments have polymorphic targets. SQLite cannot supply an ON DELETE
// foreign key from target to both account membership and organizational units.
func (q *request) removeAttachments(target string) error {
	const where = " FROM aws_org_attached WHERE target=?"
	before, err := q.number("SELECT count(*)"+where, target)
	if err != nil {
		return err
	}
	if before < 1 || before > 5 {
		return errors.New("invalid stored Organizations policy attachment count")
	}
	result, err := q.tx.ExecContext(q.ctx, "DELETE"+where, target)
	if err != nil {
		return err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if removed != int64(before) {
		return errors.New("Organizations did not remove every target attachment")
	}
	return nil
}

func (q *request) target(id string) (string, error) {
	k := q.kind(id)
	var n int
	var e error
	switch k {
	case "root":
		return k, nil
	case "ou":
		n, e = q.number("SELECT count(*) FROM aws_org_units WHERE org=? AND id=?", q.org, id)
	case "account":
		n, e = q.number("SELECT count(*) FROM aws_org_members WHERE org=? AND account=?", q.org, id)
	}
	if e != nil {
		return "", e
	}
	if n != 1 {
		return "", fail("TargetNotFoundException", "This target does not belong to the organization.")
	}
	return k, nil
}
func (q *request) attach() error {
	pid, tid := q.str("PolicyId"), q.str("TargetId")
	kind := q.kind(tid)
	if kind == "" {
		return bad("Invalid policy target ID.")
	}
	if e := q.allow(q.arn("policy", pid), q.arn(kind, tid)); e != nil {
		return e
	}
	if _, e := q.target(tid); e != nil {
		return e
	}
	if _, e := q.policy(pid); e != nil {
		return e
	}
	old, e := q.number("SELECT count(*) FROM aws_org_attached WHERE policy=? AND target=?", pid, tid)
	if e != nil {
		return e
	}
	count, e := q.number("SELECT count(*) FROM aws_org_attached WHERE target=?", tid)
	if e != nil {
		return e
	}
	if q.op == "AttachPolicy" {
		if old != 0 {
			return fail("DuplicatePolicyAttachmentException", "This policy is already attached.")
		}
		if count >= 5 {
			return limit("The target already has five SCPs.")
		}
		return q.one("INSERT INTO aws_org_attached VALUES(?,?)", pid, tid)
	}
	if old == 0 {
		return fail("PolicyNotAttachedException", "The policy is not attached.")
	}
	if count <= 1 {
		return limit("Every target must retain at least one SCP.")
	}
	return q.one("DELETE FROM aws_org_attached WHERE policy=? AND target=?", pid, tid)
}
func (q *request) checkMember(email string) error {
	var acct, parent string
	e := q.tx.QueryRowContext(q.ctx, `SELECT a.id,m.parent FROM aws_org_accounts a JOIN aws_org_members m ON m.account=a.id WHERE a.email=? AND m.org=?`, email, q.org).Scan(&acct, &parent)
	if errors.Is(e, sql.ErrNoRows) {
		return deny()
	}
	if e != nil {
		return e
	}
	if q.op == "DescribeAccount" && q.str("AccountId") != acct {
		return deny()
	}
	levels := []string{acct}
	for parent != q.root {
		if len(levels) > 5 {
			return errors.New("invalid stored OU depth")
		}
		levels = append(levels, parent)
		if e := q.tx.QueryRowContext(q.ctx, "SELECT parent FROM aws_org_units WHERE id=? AND org=?", parent, q.org).Scan(&parent); e != nil {
			return e
		}
	}
	levels = append(levels, q.root)
	action := strings.ToLower("organizations:" + q.op)
	for _, target := range levels {
		permitted, e := q.permittedAt(target, action)
		if e != nil {
			return e
		}
		if !permitted {
			return deny()
		}
	}
	return nil
}
func (q *request) permittedAt(target, action string) (bool, error) {
	rows, e := q.tx.QueryContext(q.ctx, `SELECT p.content FROM aws_org_attached a JOIN aws_org_policies p ON p.id=a.policy WHERE p.org=? AND a.target=?`, q.org, target)
	if e != nil {
		return false, e
	}
	defer rows.Close()
	allowed := false
	for rows.Next() {
		var c string
		if e = rows.Scan(&c); e != nil {
			return false, e
		}
		rules, e := parsePolicy(c)
		if e != nil {
			return false, errors.New("invalid persisted Organizations SCP")
		}
		for _, r := range rules {
			if slices.Contains(r.actions, "*") || slices.Contains(r.actions, "organizations:*") || slices.Contains(r.actions, action) {
				if r.effect == "Deny" {
					return false, nil
				}
				allowed = true
			}
		}
	}
	return allowed, rows.Err()
}
