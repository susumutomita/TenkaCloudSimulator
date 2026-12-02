package organizations

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

type item struct {
	id  string
	doc map[string]any
}
type cursor struct {
	After, Scope string
	Until        int64
}

func (q *request) ids(query string, args ...any) ([]string, error) {
	rows, e := q.tx.QueryContext(q.ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if e := rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (q *request) pages(field string, items []item) (map[string]any, error) {
	n := int64(20)
	if supplied, ok := q.in["MaxResults"].(int64); ok {
		n = supplied
	}
	if n < 1 || n > 20 {
		return nil, bad("MaxResults must be 1 through 20.")
	}
	in := maps.Clone(q.in)
	delete(in, "NextToken")
	scopeBytes, e := json.Marshal([]any{"organizations-page-v1", q.org, q.principal, q.op, in})
	if e != nil {
		return nil, e
	}
	digest := sha256.Sum256(scopeBytes)
	scope := base64.RawURLEncoding.EncodeToString(digest[:])
	var key []byte
	if e = q.tx.QueryRowContext(q.ctx, "SELECT secret FROM aws_org_key WHERE id=1").Scan(&key); e != nil {
		return nil, e
	}
	sign := func(data []byte) []byte { h := hmac.New(sha256.New, key); h.Write(data); return h.Sum(nil) }
	after := ""
	if token, present := q.in["NextToken"].(string); present {
		raw, e := base64.RawURLEncoding.Strict().DecodeString(token)
		var c cursor
		if e != nil || len(raw) <= sha256.Size || len(raw) > 1024 {
			return nil, bad("Invalid pagination token.")
		}
		data := raw[sha256.Size:]
		if !hmac.Equal(raw[:sha256.Size], sign(data)) || json.Unmarshal(data, &c) != nil || c.Scope != scope || c.After == "" || c.Until <= q.now {
			return nil, bad("Invalid or expired pagination token.")
		}
		after = c.After
	}
	slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.id, b.id) })
	i := sort.Search(len(items), func(i int) bool { return items[i].id > after })
	items = items[i:]
	out := map[string]any{}
	if int64(len(items)) > n {
		items = items[:n]
		raw, e := json.Marshal(cursor{items[n-1].id, scope, q.now + int64(time.Hour/time.Millisecond)})
		if e != nil {
			return nil, e
		}
		out["NextToken"] = base64.RawURLEncoding.EncodeToString(append(sign(raw), raw...))
	}
	docs := make([]any, 0, len(items))
	for _, entry := range items {
		docs = append(docs, entry.doc)
	}
	out[field] = docs
	return out, nil
}
func (q *request) rootDoc() map[string]any {
	return map[string]any{"Id": q.root, "Name": "Root", "Arn": q.arn("root", q.root), "PolicyTypes": []any{map[string]any{"Type": policyType, "Status": "ENABLED"}}}
}
func (q *request) list() (map[string]any, error) {
	var ids []string
	var field, kind string
	var e error
	switch q.op {
	case "ListRoots":
		if e = q.allow("*"); e != nil {
			return nil, e
		}
		return q.pages("Roots", []item{{q.root, q.rootDoc()}})
	case "ListAccounts":
		if e = q.allow("*"); e != nil {
			return nil, e
		}
		ids, e = q.ids("SELECT account FROM aws_org_members WHERE org=?", q.org)
		field, kind = "Accounts", "account"
	case "ListParents":
		child := q.str("ChildId")
		k := q.kind(child)
		if k != "account" && k != "ou" {
			return nil, bad("ListParents expects an account or OU.")
		}
		if e = q.allow(q.arn(k, child)); e != nil {
			return nil, e
		}
		var parent string
		if k == "account" {
			e = q.tx.QueryRowContext(q.ctx, "SELECT parent FROM aws_org_members WHERE account=? AND org=?", child, q.org).Scan(&parent)
		} else {
			e = q.tx.QueryRowContext(q.ctx, "SELECT parent FROM aws_org_units WHERE id=? AND org=?", child, q.org).Scan(&parent)
		}
		if errors.Is(e, sql.ErrNoRows) {
			return nil, fail("ChildNotFoundException", "The child does not belong to this organization.")
		}
		if e != nil {
			return nil, e
		}
		typ := "ORGANIZATIONAL_UNIT"
		if parent == q.root {
			typ = "ROOT"
		}
		return q.pages("Parents", []item{{parent, map[string]any{"Id": parent, "Type": typ}}})
	case "ListChildren", "ListAccountsForParent", "ListOrganizationalUnitsForParent":
		p := q.str("ParentId")
		if e = q.allow(q.parentARN(p)); e != nil {
			return nil, e
		}
		if _, e = q.parent(p); e != nil {
			return nil, e
		}
		if q.op == "ListAccountsForParent" || q.op == "ListChildren" && q.str("ChildType") == "ACCOUNT" {
			ids, e = q.ids("SELECT account FROM aws_org_members WHERE parent=? AND org=?", p, q.org)
			field, kind = "Accounts", "account"
		} else if q.op == "ListOrganizationalUnitsForParent" || q.op == "ListChildren" && q.str("ChildType") == "ORGANIZATIONAL_UNIT" {
			ids, e = q.ids("SELECT id FROM aws_org_units WHERE parent=? AND org=?", p, q.org)
			field, kind = "OrganizationalUnits", "ou"
		} else {
			return nil, bad("Supply ACCOUNT or ORGANIZATIONAL_UNIT.")
		}
		if q.op == "ListChildren" {
			field = "Children"
			kind = "child"
		}
	case "ListPolicies":
		if e = q.allow("*"); e != nil {
			return nil, e
		}
		if q.str("Filter") != policyType {
			return nil, bad("Only SERVICE_CONTROL_POLICY is supported.")
		}
		ids, e = q.ids("SELECT id FROM aws_org_policies WHERE org=?", q.org)
		field, kind = "Policies", "policy"
	case "ListPoliciesForTarget":
		t := q.str("TargetId")
		k := q.kind(t)
		if k == "" {
			return nil, bad("Invalid target ID.")
		}
		if e = q.allow(q.arn(k, t)); e != nil {
			return nil, e
		}
		if q.str("Filter") != policyType {
			return nil, bad("Only SERVICE_CONTROL_POLICY is supported.")
		}
		if _, e = q.target(t); e != nil {
			return nil, e
		}
		ids, e = q.ids("SELECT policy FROM aws_org_attached WHERE target=?", t)
		field, kind = "Policies", "policy"
	case "ListTargetsForPolicy":
		id := q.str("PolicyId")
		if e = q.allow(q.arn("policy", id)); e != nil {
			return nil, e
		}
		if _, e = q.policy(id); e != nil {
			return nil, e
		}
		ids, e = q.ids("SELECT target FROM aws_org_attached WHERE policy=?", id)
		field, kind = "Targets", "target"
	default:
		return nil, bad("Unknown Organizations operation.")
	}
	if e != nil {
		return nil, e
	}
	items := make([]item, 0, len(ids))
	for _, id := range ids {
		var doc map[string]any
		switch kind {
		case "account":
			doc, e = q.account(id)
		case "ou":
			doc, e = q.unit(id)
		case "policy":
			var policy map[string]any
			policy, e = q.policy(id)
			if e == nil {
				doc = policy["PolicySummary"].(map[string]any)
			}
		case "child":
			doc = map[string]any{"Id": id, "Type": q.str("ChildType")}
		case "target":
			k := q.kind(id)
			var source map[string]any
			var typ string
			switch k {
			case "root":
				typ = "ROOT"
				source = q.rootDoc()
			case "account":
				typ = "ACCOUNT"
				source, e = q.account(id)
			case "ou":
				typ = "ORGANIZATIONAL_UNIT"
				source, e = q.unit(id)
			default:
				e = errors.New("invalid persisted policy target")
			}
			doc = map[string]any{"TargetId": id, "Arn": q.arn(k, id), "Type": typ}
			if v, ok := source["Name"]; ok {
				doc["Name"] = v
			}
		}
		if e != nil {
			return nil, e
		}
		items = append(items, item{id, doc})
	}
	return q.pages(field, items)
}
