package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/s3tags"
)

// reNetworkTypes maps the kind column of aws_ec2_network_resources to the
// Resource Explorer resource type. Routes, route table associations and
// gateway attachments are stored there too but are not Resource Explorer
// resource types, so they are never reported.
var reNetworkTypes = map[string]string{
	"AWS::EC2::VPC":             "vpc",
	"AWS::EC2::Subnet":          "subnet",
	"AWS::EC2::SecurityGroup":   "security-group",
	"AWS::EC2::InternetGateway": "internet-gateway",
	"AWS::EC2::RouteTable":      "route-table",
	"AWS::EC2::NetworkAcl":      "network-acl",
}

// reInventorySource is one store outside the catalog: its table, the query
// that lists it and the conversion of one row.
type reInventorySource struct {
	table string
	query string
	row   func(scan func(...any) error) (catalog.InventoryResource, bool, error)
}

func reStringColumns(n int) ([]string, []any) {
	values := make([]string, n)
	targets := make([]any, n)
	for i := range values {
		targets[i] = &values[i]
	}
	return values, targets
}

// reSimple builds a source whose query returns region and name; arn derives
// the ARN from them. Resources without a tag store report no tags.
func reSimple(table, query, resourceType string, arn func(region, name string) string) reInventorySource {
	return reInventorySource{table: table, query: query, row: func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
		values, targets := reStringColumns(2)
		if err := scan(targets...); err != nil {
			return catalog.InventoryResource{}, false, err
		}
		return catalog.InventoryResource{ARN: arn(values[0], values[1]), ResourceType: resourceType, Region: values[0]}, true, nil
	}}
}

func reJSONTags(raw string) (map[string]string, error) {
	var holder struct{ Tags map[string]string }
	if err := json.Unmarshal([]byte(raw), &holder); err != nil {
		return nil, errors.New("stored resource document is corrupt; preserved for explicit repair")
	}
	return holder.Tags, nil
}

// reARNRow converts a row of region and stored ARN.
func reARNRow(resourceType string) func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
	return func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
		values, targets := reStringColumns(2)
		if err := scan(targets...); err != nil {
			return catalog.InventoryResource{}, false, err
		}
		return catalog.InventoryResource{ARN: values[1], ResourceType: resourceType, Region: values[0]}, true, nil
	}
}

// reDocumentRow converts a row of region, identifier and a JSON document
// whose Tags member is a map.
func reDocumentRow(resourceType string, arn func(region, id string) string) func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
	return func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
		values, targets := reStringColumns(3)
		if err := scan(targets...); err != nil {
			return catalog.InventoryResource{}, false, err
		}
		tags, err := reJSONTags(values[2])
		if err != nil {
			return catalog.InventoryResource{}, false, err
		}
		return catalog.InventoryResource{ARN: arn(values[0], values[1]), ResourceType: resourceType, Region: values[0], Tags: tags}, true, nil
	}
}

// reARN is for rows whose identifier is the ARN.
func reARN(_, arn string) string { return arn }

var reInventorySources = []reInventorySource{
	{table: "aws_s3_tags", query: `SELECT b.name, b.region, t.document FROM buckets b LEFT JOIN aws_s3_tags t ON t.bucket=b.name ORDER BY b.name`,
		row: func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
			var name, region string
			var document sql.NullString
			if err := scan(&name, &region, &document); err != nil {
				return catalog.InventoryResource{}, false, err
			}
			var tags map[string]string
			if document.Valid {
				stored, err := s3tags.DecodeStored(document.String)
				if err != nil {
					return catalog.InventoryResource{}, false, errors.New("stored S3 bucket tags are corrupt; preserved for explicit repair")
				}
				tags = map[string]string{}
				for _, tag := range stored {
					tags[tag.Key] = tag.Value
				}
			}
			// The S3 bucket ARN has no Region; the bucket's own Region is reported.
			return catalog.InventoryResource{ARN: "arn:aws:s3:::" + name, ResourceType: "s3:bucket", Region: region, Tags: tags}, true, nil
		}},
	reSimple("aws_dynamodb_tables", `SELECT region, name FROM aws_dynamodb_tables`, "dynamodb:table", func(region, name string) string {
		return fmt.Sprintf("arn:aws:dynamodb:%s:000000000000:table/%s", region, name)
	}),
	reSimple("aws_iam_roles", `SELECT '', name FROM aws_iam_roles WHERE deleted=0`, "iam:role", func(_, name string) string {
		return "arn:aws:iam::000000000000:role/" + name
	}),
	// The table also holds the built-in AWS managed policy under a key that
	// starts with "/"; only customer managed policies belong to the account.
	reSimple("aws_iam_managed_policies", `SELECT '', name FROM aws_iam_managed_policies WHERE deleted=0 AND substr(name,1,1)<>'/'`, "iam:policy", func(_, name string) string {
		return iamManagedPrefix + name
	}),
	reSimple("aws_iam_instance_profiles", `SELECT '', name FROM aws_iam_instance_profiles WHERE deleted=0`, "iam:instance-profile", func(_, name string) string {
		return iamInstanceProfileARN + name
	}),
	{table: "aws_ec2_network_resources", query: `SELECT region, id, kind, document FROM aws_ec2_network_resources`,
		row: func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
			values, targets := reStringColumns(4)
			if err := scan(targets...); err != nil {
				return catalog.InventoryResource{}, false, err
			}
			kind, ok := reNetworkTypes[values[2]]
			if !ok {
				return catalog.InventoryResource{}, false, nil
			}
			tags, err := reJSONTags(values[3])
			if err != nil {
				return catalog.InventoryResource{}, false, err
			}
			return catalog.InventoryResource{ARN: networkARN(values[0], kind, values[1]), ResourceType: "ec2:" + kind, Region: values[0], Tags: tags}, true, nil
		}},
	{table: "aws_ebs_resources", query: `SELECT region, id, kind, document FROM aws_ebs_resources WHERE json_extract(document,'$.Bin') IS NULL`,
		row: func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
			values, targets := reStringColumns(4)
			if err := scan(targets...); err != nil {
				return catalog.InventoryResource{}, false, err
			}
			tags, err := reJSONTags(values[3])
			return catalog.InventoryResource{ARN: networkARN(values[0], values[2], values[1]), ResourceType: "ec2:" + values[2], Region: values[0], Tags: tags}, err == nil, err
		}},
	{table: "aws_lambda_functions", query: `SELECT region, name, document FROM aws_lambda_functions`, row: reDocumentRow("lambda:function", lambdaARN)},
	reSimple("aws_sqs_queues", `SELECT region, name FROM aws_sqs_queues`, "sqs:queue", func(region, name string) string {
		return fmt.Sprintf("arn:aws:sqs:%s:000000000000:%s", region, name)
	}),
	{table: "aws_sns_topics", query: `SELECT region, arn FROM aws_sns_topics`, row: reARNRow("sns:topic")},
	reSimple("aws_kms_keys", `SELECT region, key_id FROM aws_kms_keys`, "kms:key", kmsARN),
	{table: "aws_secrets", query: `SELECT region, arn FROM aws_secrets`, row: reARNRow("secretsmanager:secret")},
	reSimple("aws_logs_groups", `SELECT region, name FROM aws_logs_groups`, "logs:log-group", func(region, name string) string {
		return fmt.Sprintf("arn:aws:logs:%s:000000000000:log-group:%s", region, name)
	}),
	reSimple("aws_ssm_parameters", `SELECT region, name FROM aws_ssm_parameters`, "ssm:parameter", func(region, name string) string {
		return fmt.Sprintf("arn:aws:ssm:%s:000000000000:parameter/%s", region, trimParameterSlash(name))
	}),
	{table: "aws_elb_load_balancers", query: "SELECT region, arn, document FROM aws_elb_load_balancers WHERE " + elbApplicationRows, row: reDocumentRow("elasticloadbalancing:loadbalancer/app", reARN)},
	{table: "aws_elb_load_balancers", query: `SELECT region, arn, document FROM aws_elb_load_balancers WHERE instr(arn,':loadbalancer/net/')>0`, row: reDocumentRow("elasticloadbalancing:loadbalancer/net", reARN)},
	{table: "aws_elb_target_groups", query: `SELECT region, arn, document FROM aws_elb_target_groups`, row: reDocumentRow("elasticloadbalancing:targetgroup", reARN)},
	reSimple("aws_route53_zones", `SELECT '', id FROM aws_route53_zones`, "route53:hostedzone", func(_, id string) string {
		return "arn:aws:route53:::hostedzone/" + id
	}),
	reSimple("aws_cloudfront_distributions", `SELECT '', id FROM aws_cloudfront_distributions`, "cloudfront:distribution", func(_, id string) string {
		return cfDistributionARN + id
	}),
	{table: "aws_apigateway_apis", query: `SELECT region, id, document FROM aws_apigateway_apis`, row: reDocumentRow("apigateway:restapis", func(region, id string) string {
		return "arn:aws:apigateway:" + region + "::/restapis/" + id
	})},
	{table: "aws_cfn_stacks", query: `SELECT region, id, document FROM aws_cfn_stacks`, row: reDocumentRow("cloudformation:stack", reARN)},
	{table: "aws_cognito_user_pools", query: `SELECT region, 'arn:aws:cognito-idp:' || region || ':' || account || ':userpool/' || pool_id FROM aws_cognito_user_pools`, row: reARNRow("cognito-idp:userpool")},
	reSimple("aws_cloudwatch_alarms", `SELECT region, name FROM aws_cloudwatch_alarms`, "cloudwatch:alarm", func(region, name string) string {
		return "arn:aws:cloudwatch:" + region + ":000000000000:alarm:" + name
	}),
	{table: "aws_wafv2_acls", query: `SELECT a.region, a.id, a.name, coalesce((SELECT json_group_object(t.key, t.value) FROM aws_wafv2_tags t WHERE t.region=a.region AND t.acl_id=a.id), '{}') FROM aws_wafv2_acls a`,
		row: func(scan func(...any) error) (catalog.InventoryResource, bool, error) {
			values, targets := reStringColumns(4)
			if err := scan(targets...); err != nil {
				return catalog.InventoryResource{}, false, err
			}
			tags := map[string]string{}
			if err := json.Unmarshal([]byte(values[3]), &tags); err != nil {
				return catalog.InventoryResource{}, false, err
			}
			return catalog.InventoryResource{ARN: fmt.Sprintf("arn:aws:wafv2:%s:000000000000:regional/webacl/%s/%s", values[0], values[2], values[1]), ResourceType: "wafv2:webacl", Region: values[0], Tags: tags}, true, nil
		}},
	reSimple("aws_ssm_documents", `SELECT region, name FROM aws_ssm_documents`, "ssm:document", func(region, name string) string {
		return fmt.Sprintf("arn:aws:ssm:%s:000000000000:document/%s", region, name)
	}),
}

// LocalResourceExplorerInventory lists, inside the caller's read transaction,
// the resources that the simulator's own native stores hold (S3 buckets,
// DynamoDB tables, IAM roles, customer managed policies and instance
// profiles, EC2 network resources, Lambda functions, SQS queues, SNS topics,
// KMS keys, Secrets Manager secrets, CloudWatch Logs log groups and Systems
// Manager parameters and documents, Application Load Balancers and target
// groups, Route 53 hosted zones, CloudFront distributions, API Gateway REST
// APIs, CloudFormation stacks, Cognito user pools, CloudWatch alarms and WAF
// web ACLs). A store whose table was never opened in
// this database holds no resources. Tags are reported for the stores that
// keep them (S3 buckets, EC2 network resources, Lambda functions, API Gateway
// REST APIs, CloudFormation stacks and WAF web ACLs).
func LocalResourceExplorerInventory(ctx context.Context, tx *sql.Tx) ([]catalog.InventoryResource, error) {
	var names string
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(group_concat(name, char(10)), '') FROM sqlite_master WHERE type='table'`).Scan(&names); err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, name := range strings.Split(names, "\n") {
		present[name] = true
	}
	var out []catalog.InventoryResource
	for _, source := range reInventorySources {
		if !present[source.table] {
			continue
		}
		listed, err := reReadSource(ctx, tx, source)
		if err != nil {
			return nil, err
		}
		out = append(out, listed...)
	}
	return out, nil
}

func reReadSource(ctx context.Context, tx *sql.Tx, source reInventorySource) ([]catalog.InventoryResource, error) {
	rows, err := tx.QueryContext(ctx, source.query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.InventoryResource
	for rows.Next() {
		resource, ok, err := source.row(rows.Scan)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, resource)
		}
	}
	return out, rows.Err()
}
