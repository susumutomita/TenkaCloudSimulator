package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

func shieldTimes(seconds int64) time.Time { return time.Unix(seconds, 0).UTC() }

// shieldLimits renders the documented per-type protection limits.
func shieldLimits() []any {
	out := []any{}
	for _, kind := range shieldTypes {
		out = append(out, map[string]any{"Type": kind, "Max": int64(shieldResourceQuota)})
	}
	return out
}

func shieldSubscriptionDescription(q *request, s *shieldSub) map[string]any {
	start, end := s.term(q.now())
	out := map[string]any{
		"StartTime": shieldTimes(start), "EndTime": shieldTimes(end), "TimeCommitmentInSeconds": int64(shieldTerm),
		"AutoRenew": s.autoRenew, "Limits": shieldLimits(), "SubscriptionArn": q.shieldARN("subscription", s.id),
		"SubscriptionLimits": map[string]any{
			"ProtectionLimits": map[string]any{"ProtectedResourceTypeLimits": shieldLimits()},
			"ProtectionGroupLimits": map[string]any{"MaxProtectionGroups": int64(shieldGroupQuota),
				"PatternTypeLimits": map[string]any{"ArbitraryPatternLimits": map[string]any{"MaxMembers": int64(shieldMemberLimit)}}},
		},
	}
	if s.proactive != "" {
		out["ProactiveEngagementStatus"] = s.proactive
	}
	return out
}

// shieldClear removes every protection, protection group and tag of the
// account together with the subscription row.
func shieldClear(tx *sql.Tx) error {
	if _, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service='shield'"); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_shield_subscription")
	return err
}

func shieldCreateSubscription(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if s, err := shieldLoad(tx); err == nil {
			if s.active(q.now()) {
				return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The account already has a Shield Advanced subscription."}
			}
			if err := shieldClear(tx); err != nil {
				return err
			}
		} else if err != errShieldNoSubscription {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_shield_subscription VALUES(1,?,?,'ENABLED','','[]','','[]')", id, q.now().Unix()))
	})
}

func shieldDescribeSubscription(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	s, err := q.shieldCurrent(q.e.store.db)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Subscription": shieldSubscriptionDescription(q, s)}, nil
}

func shieldGetSubscriptionState(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	state := "INACTIVE"
	if _, err := q.shieldCurrent(q.e.store.db); err == nil {
		state = "ACTIVE"
	} else if err != errShieldNoSubscription {
		return nil, err
	}
	return map[string]any{"SubscriptionState": state}, nil
}

func shieldUpdateSubscription(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		s, err := q.shieldCurrent(tx)
		if err != nil {
			return err
		}
		renew, sent := q.input["AutoRenew"].(string)
		if !sent {
			return nil
		}
		if _, end := s.term(q.now()); q.now().Unix() < end-shieldRenewWindow {
			return &fault{kind: "conflict", code: "LockedSubscriptionException", message: "AutoRenew can be changed only during the last 30 days of the subscription term."}
		}
		// The term that is current stays the term when AutoRenew changes: a
		// subscription that renewed keeps ending at the end of its current term.
		s.start, _ = s.term(q.now())
		s.autoRenew = renew
		return shieldSave(tx, s)
	})
}

func shieldDeleteSubscription(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		s, err := shieldLoad(tx)
		if err != nil {
			return err
		}
		if s.active(q.now()) {
			return &fault{kind: "conflict", code: "LockedSubscriptionException", message: "The one-year subscription commitment has not completed."}
		}
		return shieldClear(tx)
	})
}

// shieldCreateProtection stores a protection for a resource that exists in
// the native store of its type, inside one transaction with the subscription
// and quota reads.
func shieldCreateProtection(q *request) (map[string]any, error) {
	r, parent, err := q.prepareCreate(0)
	if err != nil {
		return nil, err
	}
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	arn, _ := r.Document["ResourceArn"].(string)
	kind, err := q.shieldChecked(arn)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.shieldCurrent(tx); err != nil {
			return err
		}
		existing, err := shieldProtections(tx, q.region)
		if err != nil {
			return err
		}
		used := 0
		for _, p := range existing {
			other, _ := p.Document["ResourceArn"].(string)
			if other == arn {
				return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The resource is already protected."}
			}
			if otherKind, _ := shieldClassify(other); otherKind == kind {
				used++
			}
		}
		if used >= shieldResourceQuota {
			return &fault{kind: "limit", code: "LimitsExceededException", message: "The account already protects the maximum number of resources of this type."}
		}
		exists, err := q.shieldResourceExists(tx, kind, arn)
		if err != nil {
			return err
		}
		if !exists {
			return shieldResourceFault("The %s %s does not exist in the simulator.", kind, arn)
		}
		return insertNewResource(tx, q.resource(), &r, parent)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProtectionId": r.ID}, nil
}

func (q *request) shieldGroupCheck(tx *sql.Tx, members []any) error {
	if len(members) > shieldMemberLimit {
		return &fault{kind: "limit", code: "LimitsExceededException", message: "A protection group holds at most 1000 members."}
	}
	seen := map[string]bool{}
	for _, m := range members {
		arn, _ := m.(string)
		if kind, account := shieldClassify(arn); kind == "" || account != "" && account != q.e.cfg.Account {
			return Failure("InvalidParameterException", "Members must name protectable resources of this account: "+arn)
		}
		if seen[arn] {
			return Failure("InvalidParameterException", "Members lists a resource more than once: "+arn)
		}
		seen[arn] = true
	}
	return nil
}

func shieldCreateProtectionGroup(q *request) (map[string]any, error) {
	r, parent, err := q.prepareCreate(0)
	if err != nil {
		return nil, err
	}
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	members, _ := r.Document["Members"].([]any)
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.shieldCurrent(tx); err != nil {
			return err
		}
		if err := q.shieldGroupCheck(tx, members); err != nil {
			return err
		}
		count, err := countKind(tx, "shield", q.region, "protectionGroup", "")
		if err != nil {
			return err
		}
		if count >= shieldGroupQuota {
			return &fault{kind: "limit", code: "LimitsExceededException", message: "The account already has the maximum number of protection groups."}
		}
		return insertNewResource(tx, q.resource(), &r, parent)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func shieldUpdateProtectionGroup(q *request) (map[string]any, error) {
	id, _ := q.input["ProtectionGroupId"].(string)
	arn := q.shieldARN("protection-group", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	members, _ := q.input["Members"].([]any)
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := q.shieldCurrent(tx); err != nil {
			return err
		}
		r, err := findARN(tx, "shield", arn)
		if err == sql.ErrNoRows {
			return shieldMissing("The protection group " + id + " does not exist.")
		}
		if err != nil {
			return err
		}
		if err := q.shieldGroupCheck(tx, members); err != nil {
			return err
		}
		doc := map[string]any{"ProtectionGroupId": id, "ProtectionGroupArn": arn, "Members": []any{}}
		if members != nil {
			doc["Members"] = members
		}
		for _, key := range []string{"Aggregation", "Pattern", "ResourceType"} {
			if value, sent := q.input[key]; sent {
				doc[key] = value
			}
		}
		r.Document = doc
		return updateRow(tx, r)
	})
}

func shieldDescribeProtection(q *request) (map[string]any, error) {
	id, byID := q.input["ProtectionId"].(string)
	arn, byARN := q.input["ResourceArn"].(string)
	if byID == byARN {
		return nil, Failure("InvalidParameterException", "Specify exactly one of ProtectionId and ResourceArn.")
	}
	if byID {
		if err := q.authorize(q.shieldARN("protection", id)); err != nil {
			return nil, err
		}
	} else if err := q.authorize(q.shieldARN("protection", "*")); err != nil {
		return nil, err
	}
	rows, err := shieldProtections(q.e.store.db, q.region)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if byID && r.ID == id || byARN && r.Document["ResourceArn"] == arn {
			if byARN {
				if err := q.authorize(r.ARN); err != nil {
					return nil, err
				}
			}
			return map[string]any{"Protection": q.responseDocument(q.resource(), r, "Protection")}, nil
		}
	}
	return nil, shieldMissing("The protection does not exist.")
}

func shieldListProtections(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	rows, err := shieldProtections(q.e.store.db, q.region)
	if err != nil {
		return nil, err
	}
	arn, byARN := q.shieldFilter("ResourceArns")
	name, byName := q.shieldFilter("ProtectionNames")
	kind, byKind := q.shieldFilter("ResourceTypes")
	rows = slices.DeleteFunc(rows, func(r row) bool {
		resource, _ := r.Document["ResourceArn"].(string)
		resourceKind, _ := shieldClassify(resource)
		return byARN && resource != arn || byName && r.Document["Name"] != name || byKind && resourceKind != kind
	})
	scope := fingerprint(map[string]any{"a": arn, "n": name, "k": kind}, "")
	page, next, err := q.shieldPage(rows, scope)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, r := range page {
		out = append(out, q.responseDocument(q.resource(), r, "Protection"))
	}
	result := map[string]any{"Protections": out}
	if next != "" {
		result["NextToken"] = next
	}
	return result, nil
}

func shieldListProtectionGroups(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "shield", q.region, "protectionGroup", "")
	if err != nil {
		return nil, err
	}
	filters := map[string]string{}
	for member, field := range map[string]string{"ProtectionGroupIds": "ProtectionGroupId", "Patterns": "Pattern", "ResourceTypes": "ResourceType", "Aggregations": "Aggregation"} {
		if value, sent := q.shieldFilter(member); sent {
			filters[field] = value
		}
	}
	rows = slices.DeleteFunc(rows, func(r row) bool {
		for field, value := range filters {
			if r.Document[field] != value {
				return true
			}
		}
		return false
	})
	encoded, _ := json.Marshal(filters)
	page, next, err := q.shieldPage(rows, string(encoded))
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, r := range page {
		out = append(out, q.responseDocument(q.resource(), r, "ProtectionGroup"))
	}
	result := map[string]any{"ProtectionGroups": out}
	if next != "" {
		result["NextToken"] = next
	}
	return result, nil
}

func shieldListResourcesInGroup(q *request) (map[string]any, error) {
	id, _ := q.input["ProtectionGroupId"].(string)
	arn := q.shieldARN("protection-group", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	group, err := findARN(q.e.store.db, "shield", arn)
	if err == sql.ErrNoRows {
		return nil, shieldMissing("The protection group " + id + " does not exist.")
	}
	if err != nil {
		return nil, err
	}
	protections, err := shieldProtections(q.e.store.db, q.region)
	if err != nil {
		return nil, err
	}
	members := shieldMembers(group, protections)
	// Pages are positions in the computed list, carried as the row sequence.
	rows := make([]row, len(members))
	for i, m := range members {
		rows[i] = row{Seq: int64(i + 1), Name: m.(string)}
	}
	page, next, err := q.shieldPage(rows, id)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, r := range page {
		out = append(out, r.Name)
	}
	result := map[string]any{"ResourceArns": out}
	if next != "" {
		result["NextToken"] = next
	}
	return result, nil
}

// shieldDescribeGroup answers DescribeProtectionGroup.
func shieldDescribeGroup(q *request) (map[string]any, error) {
	id, _ := q.input["ProtectionGroupId"].(string)
	arn := q.shieldARN("protection-group", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	group, err := findARN(q.e.store.db, "shield", arn)
	if err == sql.ErrNoRows {
		return nil, shieldMissing("The protection group " + id + " does not exist.")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProtectionGroup": q.responseDocument(q.resource(), group, "ProtectionGroup")}, nil
}

// shieldDelete removes one protection or protection group. The members of a
// group are computed, so deleting a protection leaves nothing to update.
func shieldDelete(kind, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		id, _ := q.input[member].(string)
		arn := q.shieldARN(strings.ToLower(kind[:1])+kind[1:], id)
		if kind == "ProtectionGroup" {
			arn = q.shieldARN("protection-group", id)
		}
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		return map[string]any{}, q.commit(func(tx *sql.Tx) error {
			r, err := findARN(tx, "shield", arn)
			if err == sql.ErrNoRows {
				return shieldMissing("The " + kind + " " + id + " does not exist.")
			}
			if err != nil {
				return err
			}
			return deleteRow(tx, r)
		})
	}
}

// shieldOp projects a handler's result onto the official output shape, which
// renders timestamps and integers as the wire format requires and drops every
// member the shape does not model.
func shieldOp(handle func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		out, err := handle(q)
		if err != nil || q.official.Output == "" {
			return out, err
		}
		enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
		projected, ok := enc.project(q.official.Output, out, 0)
		if !ok {
			return nil, errors.New("Shield result does not match its official response shape")
		}
		return projected.(map[string]any), nil
	}
}
