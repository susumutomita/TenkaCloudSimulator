package aws

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

const (
	stackWebACL            = "AWS::WAFv2::WebACL"
	stackWebACLAssociation = "AWS::WAFv2::WebACLAssociation"
)

// The native association's primary key identifies a resource, not an incarnation.
// Cascading deletion and invalidation on reassignment ensure a stack cannot
// remove a subsequently recreated native binding, even to the original ACL.
func initStackWAF(db *sql.DB) error {
	if _, err := NewWAFStore(db); err != nil {
		return err
	}
	for _, t := range []struct{ bindings, trigger, associations string }{
		{"aws_cfn_waf_bindings", "aws_cfn_waf_reassigned", "aws_wafv2_associations"},
		{"aws_cfn_waf_balancer_bindings", "aws_cfn_waf_balancer_reassigned", "aws_wafv2_balancer_associations"},
	} {
		_, err := db.Exec(fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %[1]s (
			region TEXT NOT NULL, resource_arn TEXT NOT NULL, stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id),
			PRIMARY KEY(region, resource_arn),
			FOREIGN KEY(region, resource_arn) REFERENCES %[3]s(region, resource_arn) ON DELETE CASCADE
		);
		CREATE TRIGGER IF NOT EXISTS %[2]s AFTER UPDATE OF acl_id ON %[3]s
		WHEN OLD.acl_id <> NEW.acl_id BEGIN
			DELETE FROM %[1]s WHERE region=OLD.region AND resource_arn=OLD.resource_arn;
		END;`, t.bindings, t.trigger, t.associations))
		if err != nil {
			return err
		}
	}
	return nil
}

// bindings is the table that holds the stack that made the association.
func (r wafResource) bindings() string {
	if r.balancer() {
		return "aws_cfn_waf_balancer_bindings"
	}
	return "aws_cfn_waf_bindings"
}

// CloudFormation accepts plain or pre-encoded byte matches. Its template
// reader also retains scalar numbers as strings. Convert those differences
// before applying the exact native request schema and rule validation.
func stackWAFRuleValue(key string, value any) (any, error) {
	switch v := value.(type) {
	case []any:
		items := make([]any, len(v))
		for i, item := range v {
			converted, err := stackWAFRuleValue("", item)
			if err != nil {
				return nil, err
			}
			items[i] = converted
		}
		return items, nil
	case map[string]any:
		fields := make(map[string]any, len(v))
		for field, item := range v {
			if key == "ByteMatchStatement" && (field == "SearchString" || field == "SearchStringBase64") {
				s, ok := item.(string)
				if _, supplied := fields["SearchString"]; supplied || !ok {
					return nil, fmt.Errorf("provide one string search value per ByteMatchStatement")
				}
				if field == "SearchString" {
					s = base64.StdEncoding.EncodeToString([]byte(s))
				}
				fields["SearchString"] = s
				continue
			}
			converted, err := stackWAFRuleValue(field, item)
			if err != nil {
				return nil, err
			}
			fields[field] = converted
		}
		return fields, nil
	case string:
		if key == "Priority" || key == "Limit" || key == "EvaluationWindowSec" {
			n, err := strconv.ParseInt(v, 10, 32)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid WAF %s", key)
			}
			return n, nil
		}
	}
	return value, nil
}

func stackWAFACL(region, name string, p map[string]any) (WAFWebACL, error) {
	var acl WAFWebACL
	for k := range p {
		if !slices.Contains([]string{"Name", "Scope", "Description", "DefaultAction", "Rules", "VisibilityConfig", "Tags"}, k) {
			return acl, fmt.Errorf("unsupported WebACL property %s", k)
		}
	}
	if p["Scope"] != "REGIONAL" {
		return acl, fmt.Errorf("WebACL requires REGIONAL scope")
	}
	fields, err := stackWAFRuleValue("", p)
	if err != nil {
		return acl, err
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return acl, err
	}
	var q wafRequest
	if err = wafDecode(data, &q); err != nil {
		return acl, err
	}
	acl = WAFWebACL{Name: name, Description: q.Description, DefaultAction: q.DefaultAction, Rules: q.Rules, VisibilityConfig: q.VisibilityConfig, Tags: q.Tags}
	err = wafValidate(region, &acl)
	return acl, err
}

func stackWAFAttribute(kind, field string) bool {
	return kind == stackWebACL && slices.Contains([]string{"Arn", "Id", "Capacity", "LabelNamespace"}, field)
}

func compileStackWAF(region, stackID, logical, kind string, p map[string]any, attrs map[string]string) (physical, ref string, err error) {
	var id, name string
	if kind == stackWebACL {
		name = stringValue(p["Name"])
		if _, provided := p["Name"]; !provided {
			name = logical[:min(len(logical), 117)] + "-" + stackGeneratedID(stackID, logical)
		}
		acl, err := stackWAFACL(region, name, p)
		if err != nil {
			return "", "", err
		}
		id = wafNewID()
		physical = wafARN(region, name, id)
		attrs[logical+".Arn"] = physical
		attrs[logical+".Id"] = id
		attrs[logical+".Capacity"] = strconv.Itoa(acl.Capacity)
		attrs[logical+".LabelNamespace"] = "awswaf:000000000000:webacl:" + name + ":"
	} else {
		if len(p) != 2 {
			return "", "", fmt.Errorf("WebACLAssociation requires only ResourceArn and WebACLArn")
		}
		physical = stringValue(p["ResourceArn"])
		if _, err = wafResourceOf(region, physical); err != nil {
			return "", "", err
		}
		id, name, err = wafACLParts(region, stringValue(p["WebACLArn"]))
		if err != nil {
			return "", "", err
		}
	}
	return physical, name + "|" + id + "|REGIONAL", nil
}

func createStackWAF(ctx context.Context, tx *sql.Tx, record StackRecord, r *StackResource) error {
	region := record.Region
	_, err := tx.ExecContext(ctx, "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
		stackResourceNamespace(region, r.Type), r.Type, r.PhysicalID, record.ID)
	if err != nil {
		return err
	}
	if r.Type == stackWebACL {
		id, name, err := wafACLParts(region, r.PhysicalID)
		if err != nil {
			return err
		}
		acl, err := stackWAFACL(region, name, r.Properties)
		if err != nil {
			return err
		}
		summary, err := CreateWebACLWithIDTx(ctx, tx, region, acl, id)
		if err != nil {
			return stackWAFError(err)
		}
		r.StateParts = map[string]string{"LockToken": summary.LockToken}
		return nil
	}
	target, err := wafResourceOf(region, r.PhysicalID)
	if err != nil {
		return err
	}
	existing, _, err := wafProtecting(ctx, tx, region, target)
	if err != nil {
		return err
	}
	if existing != nil {
		return ssmFailure{"AlreadyExistsException", "The resource already has a Web ACL association."}
	}
	if err = AssociateWebACLTx(ctx, tx, region, r.PhysicalID, stringValue(r.Properties["WebACLArn"])); err != nil {
		return stackWAFError(err)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO "+target.bindings()+"(region,resource_arn,stack_id) VALUES(?,?,?)", region, r.PhysicalID, record.ID)
	return err
}

func stackWAFError(err error) error {
	var failure ssmFailure
	if errors.As(err, &failure) {
		return ssmFailure{"ValidationError", failure.message}
	}
	return err
}

func stackWAFBinding(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource) (bool, error) {
	target, err := wafResourceOf(record.Region, r.PhysicalID)
	if err != nil {
		return false, err
	}
	acl, _, err := wafProtecting(ctx, tx, record.Region, target)
	if err != nil || acl == nil {
		return false, err
	}
	var owned bool
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+target.bindings()+" WHERE region=? AND resource_arn=? AND stack_id=?)",
		record.Region, r.PhysicalID, record.ID).Scan(&owned)
	if err == nil && (!owned || acl.ARN != stringValue(r.Properties["WebACLArn"])) {
		return false, ssmFailure{"ValidationError", "The Web ACL association changed ownership."}
	}
	return true, err
}

func deleteStackWAF(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource) error {
	if r.Type == stackWebACLAssociation {
		present, err := stackWAFBinding(ctx, tx, record, r)
		if err != nil || !present {
			return err
		}
		return DisassociateWebACLTx(ctx, tx, record.Region, r.PhysicalID)
	}
	id, name, err := wafACLParts(record.Region, r.PhysicalID)
	if err != nil {
		return err
	}
	// A load balancer of the stack goes in this transaction too, before or after
	// its ACL, and takes the association that somebody gave it since.
	if _, err = tx.ExecContext(ctx, "DELETE FROM aws_wafv2_balancer_associations WHERE region=? AND acl_id=? AND resource_arn IN (SELECT physical_id FROM aws_cfn_ownership WHERE stack_id=? AND kind=?)", record.Region, id, record.ID, stackLoadBalancer); err != nil {
		return err
	}
	// The stack owns this ACL by its name and ID, whatever rules it has now: like
	// the provider's delete handler, take the token of the present version. An
	// ACL that was created again has another ID.
	_, token, err := wafRead(ctx, tx, record.Region, id, name)
	if err == nil {
		err = DeleteWebACLTx(ctx, tx, record.Region, id, name, token)
	}
	var f ssmFailure
	if errors.As(err, &f) && f.code == "WAFNonexistentItemException" {
		return nil
	}
	return stackWAFError(err)
}

func checkStackWAF(ctx context.Context, tx *sql.Tx, record StackRecord, deleted bool) error {
	for _, r := range record.Resources {
		var present bool
		switch r.Type {
		case stackWebACL:
			id, name, err := wafACLParts(record.Region, r.PhysicalID)
			if err != nil {
				return err
			}
			var token string
			err = tx.QueryRowContext(ctx, "SELECT lock_token FROM aws_wafv2_acls WHERE region=? AND id=? AND name=?", record.Region, id, name).Scan(&token)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			present = err == nil
			if present && !deleted && (token == "" || token != r.StateParts["LockToken"]) {
				return fmt.Errorf("stack Web ACL version changed during creation")
			}
		case stackWebACLAssociation:
			var err error
			present, err = stackWAFBinding(ctx, tx, record, r)
			if err != nil {
				return err
			}
		default:
			continue
		}
		if present == deleted {
			return fmt.Errorf("stack WAF resource postcondition failed")
		}
	}
	return nil
}

func stackWAFPermissions(region string, r StackResource, deleting bool, authorize func(string, string) error) error {
	if r.Type == stackWebACLAssociation {
		action, change := "wafv2:AssociateWebACL", "Create"
		if deleting {
			action, change = "wafv2:DisassociateWebACL", "Delete"
		}
		target, err := wafResourceOf(region, r.PhysicalID)
		if err != nil {
			return err
		}
		if !target.permits(change, func(action, resource string) bool { err = authorize(action, resource); return err == nil }) {
			return err
		}
		return authorize(action, stringValue(r.Properties["WebACLArn"]))
	}
	if deleting {
		if err := authorize("wafv2:GetWebACL", r.PhysicalID); err != nil {
			return err
		}
		return authorize("wafv2:DeleteWebACL", r.PhysicalID)
	}
	return authorize("wafv2:CreateWebACL", "*")
}
