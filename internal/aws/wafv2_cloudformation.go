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

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	stackWebACL            = "AWS::WAFv2::WebACL"
	stackWebACLAssociation = "AWS::WAFv2::WebACLAssociation"
)

// The native association's primary key identifies a stage, not an incarnation.
// Cascading deletion and invalidation on reassignment ensure a stack cannot
// remove a subsequently recreated native binding, even to the original ACL.
func initStackWAF(db *sql.DB) error {
	if _, err := NewWAFStore(db); err != nil {
		return err
	}
	_, err := db.Exec(catalog.NetworkSecurityManagerSchema + `;
	CREATE TABLE IF NOT EXISTS aws_cfn_waf_bindings (
		region TEXT NOT NULL, resource_arn TEXT NOT NULL, stack_id TEXT NOT NULL REFERENCES aws_cfn_stacks(id),
		PRIMARY KEY(region, resource_arn),
		FOREIGN KEY(region, resource_arn) REFERENCES aws_wafv2_associations(region, resource_arn) ON DELETE CASCADE
	);
	CREATE TRIGGER IF NOT EXISTS aws_cfn_waf_reassigned AFTER UPDATE OF acl_id ON aws_wafv2_associations
	WHEN OLD.acl_id <> NEW.acl_id BEGIN
		DELETE FROM aws_cfn_waf_bindings WHERE region=OLD.region AND resource_arn=OLD.resource_arn;
	END;`)
	return err
}

// CloudFormation accepts plain or pre-encoded byte matches. Its template
// reader also retains scalar priorities as strings. Convert those differences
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
		if key == "Priority" {
			n, err := strconv.ParseInt(v, 10, 32)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid WAF priority")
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
		if _, _, err = wafStageParts(region, physical); err != nil {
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
	existing, err := wafForResource(ctx, tx, region, r.PhysicalID)
	if err != nil {
		return err
	}
	if existing != nil {
		return ssmFailure{"AlreadyExistsException", "Stage already has a Web ACL association."}
	}
	if err = AssociateWebACLTx(ctx, tx, region, r.PhysicalID, stringValue(r.Properties["WebACLArn"])); err != nil {
		return stackWAFError(err)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO aws_cfn_waf_bindings(region,resource_arn,stack_id) VALUES(?,?,?)", region, r.PhysicalID, record.ID)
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
	acl, err := wafForResource(ctx, tx, record.Region, r.PhysicalID)
	if err != nil || acl == nil {
		return false, err
	}
	var owned, replaced bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_cfn_waf_bindings WHERE region=? AND resource_arn=? AND stack_id=?),
		EXISTS(SELECT 1 FROM aws_nsm_web_acls WHERE region=? AND arn=?)`,
		record.Region, r.PhysicalID, record.ID, record.Region, acl.ARN).Scan(&owned, &replaced)
	if err != nil {
		return false, err
	}
	if owned && acl.ARN == stringValue(r.Properties["WebACLArn"]) {
		return true, nil
	}
	if replaced {
		// AWS Network Security Manager replaced the association, so the stack has none
		// left. Its deployment must not keep the stack.
		return false, nil
	}
	return false, ssmFailure{"ValidationError", "Stage association changed ownership."}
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
	err = DeleteWebACLTx(ctx, tx, record.Region, id, name, r.StateParts["LockToken"])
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

func stackWAFPermissions(r StackResource, deleting bool, authorize func(string, string) error) error {
	if r.Type == stackWebACLAssociation {
		if err := authorize("apigateway:SetWebACL", r.PhysicalID); err != nil {
			return err
		}
		action := "wafv2:AssociateWebACL"
		if deleting {
			action = "wafv2:DisassociateWebACL"
		}
		return authorize(action, stringValue(r.Properties["WebACLArn"]))
	}
	if deleting {
		return authorize("wafv2:DeleteWebACL", r.PhysicalID)
	}
	return authorize("wafv2:CreateWebACL", "*")
}
