package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// StageFirewalls gives AWS Network Security Manager the REST API stages of the
// team and their AWS WAF web ACLs, in the transaction that the catalog commits.
// The web ACLs are ordinary ones: AWS WAF validates them, and an invocation of
// the stage meets them like any other.
type StageFirewalls struct{}

// Schema ends the association of a web ACL that the service made when its stage
// is deleted alone, with its API or with a stack. Such a stage would otherwise
// stay for as long as a deployment selects it. An association that a customer
// made still keeps the stage. The unused web ACL goes at the next evaluation.
func (StageFirewalls) Schema() string {
	return `CREATE TRIGGER IF NOT EXISTS aws_nsm_stage_deleted BEFORE DELETE ON aws_apigateway_stages BEGIN
		DELETE FROM aws_wafv2_associations WHERE region=OLD.region AND api_id=OLD.api_id AND stage_name=OLD.name
			AND EXISTS(SELECT 1 FROM aws_nsm_web_acls m WHERE m.region=OLD.region AND substr(m.arn,-36)=acl_id);
	END`
}

// Stages lists the stages of a Region in ARN order, each with the ARN of its
// web ACL or "".
func (StageFirewalls) Stages(ctx context.Context, tx *sql.Tx, region string) ([]catalog.FirewallStage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.api_id, s.name, coalesce(a.id,''), coalesce(a.name,'') FROM aws_apigateway_stages s
		LEFT JOIN aws_wafv2_associations b ON b.region=s.region AND b.api_id=s.api_id AND b.stage_name=s.name
		LEFT JOIN aws_wafv2_acls a ON a.region=b.region AND a.id=b.acl_id
		WHERE s.region=? ORDER BY s.api_id, s.name`, region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.FirewallStage
	for rows.Next() {
		var api, stage, id, name string
		if err := rows.Scan(&api, &stage, &id, &name); err != nil {
			return nil, err
		}
		found := catalog.FirewallStage{ARN: "arn:aws:apigateway:" + region + "::/restapis/" + api + "/stages/" + stage}
		if id != "" {
			found.WebACL = wafARN(region, name, id)
		}
		out = append(out, found)
	}
	return out, rows.Err()
}

// wafSettings are the members of a web ACL that a Network Security Manager
// configuration rule can set here.
type wafSettings struct {
	DefaultAction    *WAFAction     `json:"DefaultAction,omitempty"`
	VisibilityConfig *WAFVisibility `json:"VisibilityConfig,omitempty"`
	Description      *string        `json:"Description,omitempty"`
}

// apply lays the settings over a web ACL and leaves its other members alone.
func (s wafSettings) apply(acl *WAFWebACL) {
	if s.DefaultAction != nil {
		acl.DefaultAction = *s.DefaultAction
	}
	if s.VisibilityConfig != nil {
		acl.VisibilityConfig = *s.VisibilityConfig
	}
	if s.Description != nil {
		acl.Description = *s.Description
	}
}

func readWAFSettings(settings map[string]any) (out wafSettings, err error) {
	data, err := json.Marshal(settings)
	if err == nil {
		err = wafDecode(data, &out)
	}
	return out, err
}

// Check returns why AWS WAF here would refuse the settings, or "".
func (StageFirewalls) Check(region string, settings map[string]any) string {
	read, err := readWAFSettings(settings)
	if err == nil {
		acl := WAFWebACL{Name: "check", DefaultAction: WAFAction{Allow: &WAFEmpty{}}, VisibilityConfig: WAFVisibility{MetricName: "check"}}
		read.apply(&acl)
		err = wafValidate(region, &acl)
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// Settings returns the settings of a web ACL, or nil when it doesn't exist.
func (StageFirewalls) Settings(ctx context.Context, tx *sql.Tx, region, arn string) (map[string]any, error) {
	acl, _, err := wafByARN(ctx, tx, region, arn)
	if err != nil || acl == nil {
		return nil, err
	}
	data, err := json.Marshal(wafSettings{&acl.DefaultAction, &acl.VisibilityConfig, &acl.Description})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(data, &out)
}

// Create makes a web ACL without rules. A refusal by AWS WAF, such as its limit
// of web ACLs, is an answer and not an error: nothing was written.
func (StageFirewalls) Create(ctx context.Context, tx *sql.Tx, region, name string, settings map[string]any) (arn, refused string, err error) {
	read, err := readWAFSettings(settings)
	if err != nil {
		return "", "", err
	}
	acl := WAFWebACL{Name: name}
	read.apply(&acl)
	made, err := CreateWebACLTx(ctx, tx, region, acl)
	var refusal ssmFailure
	if errors.As(err, &refusal) {
		return "", refusal.message, nil
	}
	return made.ARN, "", err
}

// Update writes only a real difference, because a write changes the lock token
// that the owner of the web ACL holds.
func (StageFirewalls) Update(ctx context.Context, tx *sql.Tx, region, arn string, settings map[string]any, whole bool) (bool, error) {
	read, err := readWAFSettings(settings)
	if err != nil {
		return false, err
	}
	acl, token, err := wafByARN(ctx, tx, region, arn)
	if err != nil || acl == nil {
		return false, err
	}
	next := *acl
	if whole {
		next = WAFWebACL{Name: acl.Name, ID: acl.ID, ARN: acl.ARN, Rules: []WAFRule{}}
	}
	read.apply(&next)
	if err := wafValidate(region, &next); err != nil {
		return false, err
	}
	if reflect.DeepEqual(next, *acl) {
		return true, nil
	}
	_, err = updateWebACLTx(ctx, tx, region, next, token)
	return true, err
}

// Associate gives a stage a web ACL, or takes it away when arn is "".
func (StageFirewalls) Associate(ctx context.Context, tx *sql.Tx, region, stage, arn string) error {
	if arn == "" {
		return DisassociateWebACLTx(ctx, tx, region, stage)
	}
	return AssociateWebACLTx(ctx, tx, region, stage, arn)
}

// Delete removes a web ACL unless a resource uses it, such as a load balancer
// that somebody associated. It reports whether the web ACL is gone.
func (StageFirewalls) Delete(ctx context.Context, tx *sql.Tx, region, arn string) (bool, error) {
	acl, token, err := wafByARN(ctx, tx, region, arn)
	if err != nil || acl == nil {
		return err == nil, err
	}
	err = DeleteWebACLTx(ctx, tx, region, acl.ID, acl.Name, token)
	if refusal := (ssmFailure{}); errors.As(err, &refusal) && refusal.code == "WAFAssociatedItemException" {
		return false, nil
	}
	return err == nil, err
}

// wafByARN reads a web ACL with its lock token, or nil when it doesn't exist.
func wafByARN(ctx context.Context, tx *sql.Tx, region, arn string) (*WAFWebACL, string, error) {
	id, name, err := wafACLParts(region, arn)
	if err != nil {
		return nil, "", err
	}
	acl, token, err := wafRead(ctx, tx, region, id, name)
	if refusal := (ssmFailure{}); errors.As(err, &refusal) && refusal.code == "WAFNonexistentItemException" {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &acl, token, nil
}
