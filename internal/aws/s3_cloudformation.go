package aws

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// stackS3Settings are the properties of a bucket that a stack writes.
type stackS3Settings struct {
	status    string
	access    *publicAccessBlock
	tags      []S3Tag
	lifecycle []s3LifecycleRule
}

func cfnS3Settings(properties map[string]any) (settings stackS3Settings, err error) {
	invalid := func(message string) (stackS3Settings, error) {
		return stackS3Settings{}, ssmFailure{"ValidationError", message}
	}
	for k := range properties {
		switch k {
		case "BucketName", "VersioningConfiguration", "PublicAccessBlockConfiguration", "Tags":
		case "BucketEncryption":
			if !stackS3DefaultEncryption(properties[k]) {
				return invalid("BucketEncryption supports one rule with the SSEAlgorithm AES256, the encryption that every bucket has.")
			}
		case "LifecycleConfiguration":
			if settings.lifecycle, err = stackS3Lifecycle(properties[k]); err != nil {
				return invalid(err.Error())
			}
		default:
			return invalid("Unsupported S3 bucket property: " + k)
		}
	}
	status := ""
	if raw, ok := properties["VersioningConfiguration"]; ok {
		conf, valid := raw.(map[string]any)
		if !valid || len(conf) != 1 {
			return invalid("VersioningConfiguration requires only Status.")
		}
		status = stringValue(conf["Status"])
		if status != "Enabled" && status != "Suspended" {
			return invalid("S3 versioning Status must be Enabled or Suspended.")
		}
	}
	var access *publicAccessBlock
	if raw, ok := properties["PublicAccessBlockConfiguration"]; ok {
		conf, valid := raw.(map[string]any)
		if !valid {
			return invalid("PublicAccessBlockConfiguration must be an object.")
		}
		access = &publicAccessBlock{}
		fields := map[string]*bool{"BlockPublicAcls": &access.BlockPublicAcls, "IgnorePublicAcls": &access.IgnorePublicAcls, "BlockPublicPolicy": &access.BlockPublicPolicy, "RestrictPublicBuckets": &access.RestrictPublicBuckets}
		for key, value := range conf {
			target, known := fields[key]
			b, valid := value.(bool)
			if !known || !valid {
				return invalid("Public access block requires supported boolean fields.")
			}
			*target = b
		}
	}
	tags := []S3Tag{}
	if raw, ok := properties["Tags"]; ok {
		list, valid := raw.([]any)
		if !valid {
			return invalid("S3 Tags must be an array.")
		}
		for _, item := range list {
			tag, valid := item.(map[string]any)
			if !valid || len(tag) != 2 {
				return invalid("Each S3 tag requires Key and Value.")
			}
			key, k := tag["Key"].(string)
			value, v := tag["Value"].(string)
			if !k || !v {
				return invalid("S3 tag Key and Value must be strings.")
			}
			tags = append(tags, S3Tag{Key: key, Value: value})
		}
		if err := validateS3Tags(tags); err != nil {
			return invalid(err.Error())
		}
	}
	settings.status, settings.access, settings.tags = status, access, tags
	return settings, nil
}

// stackS3DefaultEncryption tells whether BucketEncryption asks for what every
// bucket has: encryption with keys that Amazon S3 manages.
func stackS3DefaultEncryption(raw any) bool {
	conf := object(raw)
	rules, _ := conf["ServerSideEncryptionConfiguration"].([]any)
	if len(conf) != 1 || len(rules) != 1 {
		return false
	}
	rule := object(rules[0])
	standard := object(rule["ServerSideEncryptionByDefault"])
	key, exists := rule["BucketKeyEnabled"]
	return len(standard) == 1 && standard["SSEAlgorithm"] == "AES256" && (len(rule) == 1 || len(rule) == 2 && exists && key == false)
}
func compileS3Bucket(stack, stackID, logical string, properties map[string]any) (string, error) {
	if _, err := cfnS3Settings(properties); err != nil {
		return "", err
	}
	name := ""
	if raw, exists := properties["BucketName"]; exists {
		var valid bool
		name, valid = raw.(string)
		if !valid || !ValidBucket(name) {
			return "", ssmFailure{"ValidationError", "Invalid explicit S3 BucketName."}
		}
	} else {
		base := strings.ToLower(stack + "-" + logical)
		if len(base) > 46 {
			base = base[:46]
		}
		base = strings.Trim(base, "-")
		hash := sha256.Sum256([]byte(stackID + "\x00" + logical))
		name = base + "-" + hex.EncodeToString(hash[:8])
		if !ValidBucket(name) {
			return "", ssmFailure{"ValidationError", "Cannot generate a DNS-compatible S3 bucket name."}
		}
	}
	return name, nil
}
func createStackBucket(tx *sql.Tx, region string, r StackResource) error {
	settings, err := cfnS3Settings(r.Properties)
	if err != nil {
		return err
	}
	if err = s3CreateBucket(tx, r.PhysicalID, region); err != nil {
		switch core.Code(err) {
		case "BucketAlreadyExists", "BucketAlreadyOwnedByYou":
			return ssmFailure{"AlreadyExistsException", "S3 bucket already exists; stack adoption is unsupported."}
		case "ServiceUnavailable":
			return ssmFailure{"LimitExceededException", err.Error()}
		default:
			return err
		}
	}
	if settings.status != "" {
		if _, err = tx.Exec("UPDATE aws_s3_config SET status=? WHERE bucket=?", settings.status, r.PhysicalID); err != nil {
			return err
		}
	}
	if settings.access != nil {
		raw, _ := json.Marshal(settings.access)
		if _, err = tx.Exec("UPDATE aws_s3_config SET public_access=? WHERE bucket=?", string(raw), r.PhysicalID); err != nil {
			return err
		}
	}
	if settings.lifecycle != nil {
		if err = s3WriteLifecycle(tx, r.PhysicalID, settings.lifecycle); err != nil {
			return err
		}
	}
	return s3WriteTags(tx, r.PhysicalID, settings.tags)
}
func stackResourceNamespace(region, kind string) string {
	if kind == stackWebACL || kind == stackWebACLAssociation {
		return "wafv2:" + region
	}
	if kind == stackVpcOrigin {
		return "cloudfront-vpc-origin"
	}
	if stackELBKind(kind) {
		return "elasticloadbalancing:" + region
	}
	if stackRDSKind(kind) {
		return "rds:" + region
	}
	if kind == stackRepository {
		return "ecr:" + region
	}
	if kind == "AWS::EC2::Instance" {
		return "ec2-instance:" + region
	}
	if stackNetworkKind(kind) {
		return "ec2-network:" + region
	}
	if kind == stackLogGroup {
		return "logs:" + region
	}
	if kind == "AWS::Lambda::Function" {
		return "lambda:" + region
	} // Older readers must fail ownership validation, never interpret a function as an IAM role.

	if kind == "AWS::IAM::InstanceProfile" {
		return "iam-instance-profile"
	}
	if kind == stackManagedPolicy {
		return "iam-managed-policy"
	}
	if kind == "AWS::IAM::Role" || kind == "AWS::S3::Bucket" {
		return ""
	}
	return region
}

// CFN without a service RoleArn uses the caller's permissions for underlying
// resource actions too. CAPABILITY_IAM acknowledges risk; it grants no rights.
func stackResourcePermissions(record StackRecord, deleting bool, authorize func(string, string) error) error {
	for _, r := range record.Resources {
		if r.Type == "AWS::EC2::Instance" {
			if err := stackInstancePermissions(record, r, deleting, authorize); err != nil {
				return err
			}
			continue
		}
		if r.Custom != nil {
			// CloudFormation calls the function for the caller, for Create and Delete.
			if err := authorize("lambda:InvokeFunction", r.Custom.Function); err != nil {
				return err
			}
			continue
		}
		if stackNetworkKind(r.Type) {
			if err := stackNetworkPermissions(record, r, deleting, authorize); err != nil {
				return err
			}
			continue
		}
		if stackRDSKind(r.Type) {
			if err := stackRDSPermissions(record, r, deleting, authorize); err != nil {
				return err
			}
			continue
		}
		if r.Type == stackRepository {
			if err := stackRepositoryPermissions(record, r, deleting, authorize); err != nil {
				return err
			}
			continue
		}
		if stackELBKind(r.Type) {
			if err := stackELBPermissions(r, deleting, authorize); err != nil {
				return err
			}
			continue
		}
		actions := []string{}
		resource := ""
		switch r.Type {
		case "AWS::ApiGateway::RestApi", "AWS::ApiGateway::Resource", "AWS::ApiGateway::Method", "AWS::ApiGateway::Deployment", "AWS::ApiGateway::Stage":
			resource = stackAPIPermissionARN(record.Region, r, deleting)
			if deleting {
				actions = []string{"apigateway:DELETE"}
			} else {
				actions = []string{"apigateway:POST"}
				if r.Type == "AWS::ApiGateway::Method" {
					actions = []string{"apigateway:PUT"}
					if err := authorize("apigateway:PUT", resource+"/integration"); err != nil {
						return err
					}
				}
			}
		case "AWS::Lambda::Permission":
			resource = lambdaARN(record.Region, stackPermissionFunction(record.Region, stringValue(r.Properties["FunctionName"])))
			if deleting {
				actions = []string{"lambda:RemovePermission"}
			} else {
				actions = []string{"lambda:AddPermission"}
			}
		case stackLambdaURL:
			resource = r.PhysicalID
			if deleting {
				actions = []string{"lambda:DeleteFunctionUrlConfig"}
			} else {
				actions = []string{"lambda:CreateFunctionUrlConfig"}
			}
		case stackWebACL, stackWebACLAssociation:
			if err := stackWAFPermissions(record.Region, r, deleting, authorize); err != nil {
				return err
			}
			continue
		case stackVpcOrigin:
			resource = cloudFrontARNPrefix + r.PhysicalID
			if deleting {
				actions = []string{"cloudfront:GetVpcOrigin", "cloudfront:DeleteVpcOrigin"}
			} else {
				if err := authorize("cloudfront:CreateVpcOrigin", "*"); err != nil {
					return err
				}
				actions = []string{"cloudfront:GetVpcOrigin"}
				if tags, ok := r.Properties["Tags"].([]any); ok && len(tags) > 0 {
					actions = append(actions, "cloudfront:TagResource")
				}
			}
		case "AWS::SSM::Parameter":
			resource = "arn:aws:ssm:" + record.Region + ":000000000000:parameter/" + trimParameterSlash(r.PhysicalID)
			if deleting {
				actions = []string{"ssm:DeleteParameter"}
			} else {
				actions = []string{"ssm:PutParameter"}
			}
		case stackLogGroup:
			resource = logsGroupARN(record.Region, r.PhysicalID)
			actions = []string{"logs:CreateLogGroup"}
			if _, ok := r.Properties["RetentionInDays"]; ok {
				actions = append(actions, "logs:PutRetentionPolicy")
			}
			if deleting {
				actions = []string{"logs:DeleteLogGroup"}
			}
		case "AWS::IAM::InstanceProfile":
			if r.NativeIAM == nil {
				return fmt.Errorf("native instance profile marker missing")
			}
			resource = iamInstanceProfileARN + r.PhysicalID
			if deleting {
				actions = []string{"iam:DeleteInstanceProfile"}
			} else {
				actions = []string{"iam:CreateInstanceProfile"}
			}
			if r.NativeIAM.RoleName != "" {
				if deleting {
					actions = append(actions, "iam:RemoveRoleFromInstanceProfile")
				} else {
					actions = append(actions, "iam:AddRoleToInstanceProfile")
					if err := authorize("iam:PassRole", "arn:aws:iam::000000000000:role/"+r.NativeIAM.RoleName); err != nil {
						return err
					}
				}
			}
		case stackManagedPolicy:
			resource, actions = r.PhysicalID, []string{"iam:CreatePolicy"}
			if deleting {
				actions = []string{"iam:DeletePolicy"}
			}
		case "AWS::IAM::Role":
			resource = "arn:aws:iam::000000000000:role/" + r.PhysicalID
			if deleting {
				actions = []string{"iam:DeleteRolePolicy", "iam:DeleteRole"}
			} else {
				actions = []string{"iam:CreateRole", "iam:PutRolePolicy"}
			}
			if r.NativeIAM != nil {
				if deleting {
					actions = []string{"iam:DeleteRole"}
				} else {
					actions = []string{"iam:CreateRole"}
				}
				if policies, ok := r.Properties["Policies"].([]any); ok && len(policies) > 0 {
					if deleting {
						actions = append(actions, "iam:DeleteRolePolicy")
					} else {
						actions = append(actions, "iam:PutRolePolicy")
					}
				}
			}
			if managed, ok := r.Properties["ManagedPolicyArns"].([]any); ok && len(managed) > 0 {
				if deleting {
					actions = append(actions, "iam:DetachRolePolicy")
				} else {
					actions = append(actions, "iam:AttachRolePolicy")
				}
			}
			if tags, ok := r.Properties["Tags"].([]any); !deleting && ok && len(tags) > 0 {
				actions = append(actions, "iam:TagRole")
			}
		case stackTaskDefinition:
			if deleting {
				if r.Retain {
					continue
				}
				resource = r.PhysicalID
				actions = []string{"ecs:DeregisterTaskDefinition"}
			} else {
				task, err := plannedStackECSTask(record.Region, r)
				if err != nil {
					return err
				}
				if err = task.Authorize(authorize); err != nil {
					return err
				}
				continue
			}
		case "AWS::Lambda::Function":
			resource = lambdaARN(record.Region, r.PhysicalID)
			if deleting {
				actions = []string{"lambda:DeleteFunction"}
			} else {
				actions = []string{"lambda:CreateFunction"}
				if tags, ok := r.Properties["Tags"].([]any); ok && len(tags) > 0 {
					actions = append(actions, "lambda:TagResource")
				}
				if err := authorize("iam:PassRole", stringValue(r.Properties["Role"])); err != nil {
					return err
				}
			}
		case "AWS::S3::Bucket":
			resource = "arn:aws:s3:::" + r.PhysicalID
			if deleting {
				actions = []string{"s3:DeleteBucket"}
			} else {
				actions = []string{"s3:CreateBucket"}
				for _, pair := range [][2]string{{"VersioningConfiguration", "s3:PutBucketVersioning"}, {"PublicAccessBlockConfiguration", "s3:PutBucketPublicAccessBlock"}, {"Tags", "s3:PutBucketTagging"}, {"BucketEncryption", "s3:PutEncryptionConfiguration"}, {"LifecycleConfiguration", "s3:PutLifecycleConfiguration"}} {
					if _, ok := r.Properties[pair[0]]; ok {
						actions = append(actions, pair[1])
					}
				}
			}
		default:
			return ssmFailure{"ValidationError", "Unsupported stored stack resource type."}
		}
		for _, action := range actions {
			if err := authorize(action, resource); err != nil {
				return err
			}
		}
	}
	return nil
}
