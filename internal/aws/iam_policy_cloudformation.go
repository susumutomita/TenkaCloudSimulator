package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// stackManagedPolicy is a customer managed policy that a stack owns. Its physical
// ID and its Ref are the ARN. The roles of a template do not attach it yet; the
// roles that a participant makes can use it as their permissions boundary.
// https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-iam-managedpolicy.html
const stackManagedPolicy = "AWS::IAM::ManagedPolicy"

func compileStackManagedPolicy(stackName, stackID, logical, capability string, p map[string]any) (string, *stackNativeIAM, error) {
	if capability != "CAPABILITY_IAM" && capability != "CAPABILITY_NAMED_IAM" {
		return "", nil, fmt.Errorf("Acknowledge CAPABILITY_IAM for native IAM resources.")
	}
	for key, value := range p {
		switch key {
		case "ManagedPolicyName", "Description":
			if text, ok := value.(string); !ok || text == "" && key == "ManagedPolicyName" {
				return "", nil, fmt.Errorf("%s must be a string.", key)
			}
		case "Path":
			if value != "/" {
				return "", nil, fmt.Errorf("Only root-path native IAM resources are supported.")
			}
		case "PolicyDocument":
		default:
			return "", nil, fmt.Errorf("Unsupported managed policy property: %s", key)
		}
	}
	name := stringValue(p["ManagedPolicyName"])
	if name == "" {
		sum := sha256.Sum256([]byte(stackID + "\x00" + logical))
		name = stackName + "-" + logical
		name = name[:min(len(name), 128-17)] + "-" + hex.EncodeToString(sum[:8])
	} else if capability != "CAPABILITY_NAMED_IAM" {
		return "", nil, fmt.Errorf("Explicit IAM names require CAPABILITY_NAMED_IAM.")
	}
	if !iamManagedName.MatchString(name) || !iamManagedText(stringValue(p["Description"]), 1000) {
		return "", nil, fmt.Errorf("Use a valid customer policy name and description.")
	}
	document, err := json.Marshal(p["PolicyDocument"])
	if err == nil {
		err = iamManagedDocument(string(document))
	}
	return iamManagedPrefix + name, &stackNativeIAM{}, err
}

func createStackManagedPolicy(ctx context.Context, tx *sql.Tx, stackID string, r *StackResource) error {
	document, err := json.Marshal(r.Properties["PolicyDocument"])
	if err != nil {
		return err
	}
	policy, err := iamCreateManagedPolicyTx(ctx, tx, strings.TrimPrefix(r.PhysicalID, iamManagedPrefix), "/", stringValue(r.Properties["Description"]), string(document), stackID)
	r.NativeIAM.Generation = policy.PolicyID
	return err
}

// stackManagedPolicyState returns what identifies the policy, what the stack
// wrote into it, and whether it is deleted. Its uses belong to the roles.
func stackManagedPolicyState(ctx context.Context, tx *sql.Tx, r StackResource) (metadata any, state []any, deleted bool, err error) {
	var name, id, path, description, created string
	err = tx.QueryRowContext(ctx, "SELECT name,policy_id,path,description,created,deleted FROM aws_iam_managed_policies WHERE name=?", strings.TrimPrefix(r.PhysicalID, iamManagedPrefix)).Scan(&name, &id, &path, &description, &created, &deleted)
	if err != nil {
		return nil, nil, false, err
	}
	if iamManagedPrefix+name != r.PhysicalID || id != r.NativeIAM.Generation {
		return nil, nil, false, iamManagedBad()
	}
	metadata = []string{name, id, path, description, created}
	if deleted {
		return metadata, nil, true, nil
	}
	policy, err := iamManagedRead(ctx, tx, r.PhysicalID)
	for _, version := range policy.versions {
		state = append(state, []any{version.VersionID, version.IsDefaultVersion, version.Document})
	}
	return metadata, state, false, err
}
