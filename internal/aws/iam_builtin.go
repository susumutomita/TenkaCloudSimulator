// Copyright (c) 2026 TenkaCloudSimulator contributors
// SPDX-License-Identifier: MIT
package aws

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Pinned from the official AWS reference on 2026-11-09; see docs/iam-ssm-managed-policy.md.
// These permissions are not implementations of SSM agent or session APIs.
const iamSSMCoreARN = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
const iamSSMCoreName = "AmazonSSMManagedInstanceCore"

// Slash cannot occur in a customer policy name. Keep both namespaces distinct,
// including customer policies that have the same display name as this builtin.
const iamSSMCoreKey = "/aws/AmazonSSMManagedInstanceCore"
const iamSSMCoreID = "ANPA0000000000000001" // Stable synthetic simulator ID, not an AWS policy ID.
const iamSSMCoreCreated = "2019-03-15T17:22:00Z"
const iamSSMCoreUpdated = "2019-05-23T16:54:00Z"
const iamSSMCoreDescription = "The policy for Amazon EC2 Role to enable AWS Systems Manager service core functionality."
const iamSSMCoreDocument = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["ssm:DescribeAssociation","ssm:GetDeployablePatchSnapshotForInstance","ssm:GetDocument","ssm:DescribeDocument","ssm:GetManifest","ssm:GetParameter","ssm:GetParameters","ssm:ListAssociations","ssm:ListInstanceAssociations","ssm:PutInventory","ssm:PutComplianceItems","ssm:PutConfigurePackageResult","ssm:UpdateAssociationStatus","ssm:UpdateInstanceAssociationStatus","ssm:UpdateInstanceInformation"],"Resource":"*"},{"Effect":"Allow","Action":["ssmmessages:CreateControlChannel","ssmmessages:CreateDataChannel","ssmmessages:OpenControlChannel","ssmmessages:OpenDataChannel"],"Resource":"*"},{"Effect":"Allow","Action":["ec2messages:AcknowledgeMessage","ec2messages:DeleteMessage","ec2messages:FailMessage","ec2messages:GetEndpoint","ec2messages:GetMessages","ec2messages:SendReply"],"Resource":"*"}]}`

// AWS-managed policies are immutable, explicit pins. Never accept an AWS ARN
// merely because it has a recognized prefix.
type iamBuiltinPolicy struct {
	arn, name, path, key, id, description, created, updated, document string
	version                                                           int64
}

// AWS Managed Policy Reference: CloudWatchLambdaInsightsExecutionRolePolicy (v1).
const iamLambdaInsightsARN = "arn:aws:iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy"
const iamLambdaInsightsName = "CloudWatchLambdaInsightsExecutionRolePolicy"
const iamLambdaInsightsDocument = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"logs:CreateLogGroup","Resource":"*"},{"Effect":"Allow","Action":["logs:CreateLogStream","logs:PutLogEvents"],"Resource":"arn:aws:logs:*:*:log-group:/aws/lambda-insights:*"}]}`

// AWS Managed Policy Reference: AWSLambdaBasicExecutionRole (v1).
const iamLambdaBasicARN = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
const iamLambdaBasicName = "AWSLambdaBasicExecutionRole"
const iamLambdaBasicDocument = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["logs:CreateLogGroup","logs:CreateLogStream","logs:PutLogEvents"],"Resource":"*"}]}`

var iamBuiltinPolicies = [...]iamBuiltinPolicy{
	{arn: iamSSMCoreARN, name: iamSSMCoreName, path: "/", key: iamSSMCoreKey, id: iamSSMCoreID, description: iamSSMCoreDescription, created: iamSSMCoreCreated, updated: iamSSMCoreUpdated, document: iamSSMCoreDocument, version: 2},
	{arn: iamLambdaInsightsARN, name: iamLambdaInsightsName, path: "/", key: "/aws/" + iamLambdaInsightsName, id: "ANPA0000000000000002", description: "Policy required for the Lambda Insights Extension", created: "2020-10-07T19:27:00Z", updated: "2020-10-07T19:27:00Z", document: iamLambdaInsightsDocument, version: 1},
	{arn: iamLambdaBasicARN, name: iamLambdaBasicName, path: "/service-role/", key: "/aws/" + iamLambdaBasicName, id: "ANPA0000000000000003", description: "Provides write permissions to CloudWatch Logs.", created: "2015-04-09T15:03:43Z", updated: "2015-04-09T15:03:43Z", document: iamLambdaBasicDocument, version: 1},
}

// ManagedPolicyPins lists the AWS-managed policies that a role can attach.
func ManagedPolicyPins() []map[string]any {
	pins := []map[string]any{}
	for _, pin := range iamBuiltinPolicies {
		pins = append(pins, map[string]any{"arn": pin.arn, "defaultVersionId": fmt.Sprintf("v%d", pin.version), "readOnly": true})
	}
	return pins
}

func iamBuiltinByARN(arn string) (iamBuiltinPolicy, bool) {
	for _, pin := range iamBuiltinPolicies {
		if pin.arn == arn {
			return pin, true
		}
	}
	return iamBuiltinPolicy{}, false
}

func iamBuiltinMarker(key string) bool {
	for _, pin := range iamBuiltinPolicies {
		if strings.ToLower(pin.key) == key {
			return true
		}
	}
	return false
}

func iamManagedKey(p iamManagedRecord) string {
	if pin, ok := iamBuiltinByARN(p.Arn); ok {
		return pin.key
	}
	return p.PolicyName
}

func iamManagedKeyARN(key string) string {
	for _, pin := range iamBuiltinPolicies {
		if key == pin.key {
			return pin.arn
		}
	}
	return iamManagedPrefix + key
}

func iamManagedReadOnly(arn string) error {
	if _, ok := iamBuiltinByARN(arn); ok {
		return ssmFailure{"UnmodifiableEntity", "The pinned AWS-managed policy is read-only."}
	}
	return nil
}

// Initialize missing pins atomically without repairing invalid persisted state.
func iamBuiltinSchema(db *sql.DB) error {
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, pin := range iamBuiltinPolicies {
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_iam_managed_policies WHERE name=?", pin.key).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if err = iamExactlyOne(tx.ExecContext(ctx, `INSERT INTO aws_iam_managed_policies VALUES(?,?,?,?,?,?,?,?,0)`, pin.key, pin.id, pin.path, pin.description, pin.created, pin.updated, pin.version, pin.version+1)); err != nil {
				return err
			}
			if err = iamExactlyOne(tx.ExecContext(ctx, `INSERT INTO aws_iam_managed_policy_versions VALUES(?,?,?,?,?)`, pin.key, pin.id, pin.version, pin.document, pin.updated)); err != nil {
				return err
			}
		}
		if _, err = iamManagedRead(ctx, tx, pin.arn); err != nil {
			return err
		}
	}
	return tx.Commit()
}
