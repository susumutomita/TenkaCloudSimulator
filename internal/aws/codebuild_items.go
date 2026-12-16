package aws

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// BuildAccess holds separate operator grants. None permits the guest to
// choose a destination or use the operator's identity.
type BuildAccess struct{ GetItem, PutItem, GetParameter, Child, GetObject, PutObject bool }

func (routes *ServiceRoutes) SupportsBuildAccess(grants BuildAccess) bool {
	return routes.CodeBuildSource() != nil && (grants != BuildAccess{}) &&
		(!(grants.GetObject || grants.PutObject) || routes.external["s3"] && routes.emulator != nil) &&
		(!(grants.GetItem || grants.PutItem) || routes.external["dynamodb"] && routes.emulator != nil) &&
		(!grants.GetParameter || routes.enabled("ssm") && !routes.external["ssm"])
}

func (routes *ServiceRoutes) PrepareBuildCall(grants BuildAccess, g *Gateway) catalog.PrepareBuildCall {
	if !routes.SupportsBuildAccess(grants) {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx, region, role, project string) catalog.BuildCall {
		sig, ok := ctx.Value(routedSignatureKey{}).(sdkSignature)
		if !ok || sig.key != "TCSIMOPERATOR" || sig.region != region || sig.service != "codebuild" {
			return nil
		}
		policy, err := routes.codeBuildRolePolicy(ctx, tx, region, role)
		if err != nil || policy == nil {
			return nil
		}
		return func(request []byte) (int, []byte) {
			denied := []byte(`{"__type":"AccessDeniedException","message":"Local build operation denied."}`)
			requested, rest, _ := bytes.Cut(request, []byte{'\n'})
			target, data, ok := bytes.Cut(rest, []byte{'\n'})
			if !ok || string(requested) != region {
				return 403, denied
			}
			switch string(target) {
			case "CodeBuild_20161006.StartBuild", "CodeBuild_20161006.BatchGetBuilds":
				if grants.Child && ctx.Value(childBuildKey{}) == nil && g != nil && g.Catalog != nil {
					return callBuildProject(ctx, g.Catalog, *policy, project, region, role, string(target), data)
				}
			case "S3.GetObject", "S3.HeadObject":
				if grants.GetObject {
					return routes.buildObject(ctx, region, *policy, string(target), data)
				}
			case "S3.PutObject":
				if grants.PutObject {
					return routes.buildObject(ctx, region, *policy, string(target), data)
				}
			case "DynamoDB_20120810.GetItem":
				if grants.GetItem {
					return routes.buildItem(ctx, region, *policy, "GetItem", data)
				}
			case "DynamoDB_20120810.PutItem":
				if grants.PutItem {
					return routes.buildItem(ctx, region, *policy, "PutItem", data)
				}
			case "AmazonSSM.GetParameter":
				if grants.GetParameter && g != nil && g.Parameters != nil {
					// The usual SSM handler enforces exact parameter and
					// KMS permissions with this fresh role policy snapshot.
					call := context.WithValue(executionRoleContext{ctx}, sdkPolicyContextKey{}, *policy)
					r, err := http.NewRequestWithContext(call, "POST", "http://simulator.invalid/", bytes.NewReader(data))
					if err != nil {
						return 403, denied
					}
					r.Header.Set("Content-Type", "application/x-amz-json-1.1")
					r.Header.Set("X-Amz-Target", "AmazonSSM.GetParameter")
					r.Header.Set("X-Simulator-Region", region)
					r.Header.Set("X-Simulator-Principal", strings.TrimPrefix(role, "arn:aws:iam::000000000000:role/"))
					w := &capabilityResponse{header: make(http.Header)}
					g.serveSSM(w, r)
					if !w.exceeded {
						return w.code, w.body.Bytes()
					}
				}
			}
			return 403, denied
		}
	}
}

func buildItemTable(data []byte, action string) string {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !utf8.Valid(data) || dynamoUniqueJSON(decoder, 0) != nil {
		return ""
	}
	var input dynamoRequest
	if json.Unmarshal(data, &input) != nil || !dynamoTableName.MatchString(input.TableName) {
		return ""
	}
	switch action {
	case "GetItem":
		if len(input.Key) == 0 || (dynamoExactFields(data, []string{"TableName", "Key"}) != nil &&
			dynamoExactFields(data, []string{"TableName", "Key", "ConsistentRead"}) != nil) {
			return ""
		}
	case "PutItem":
		// The owner evaluates the condition atomically. Do not admit return
		// options that could expose the previous item to a write-only role.
		var fields map[string]json.RawMessage
		if len(input.Item) == 0 || json.Unmarshal(data, &fields) != nil || fields["TableName"] == nil || fields["Item"] == nil {
			return ""
		}
		for key := range fields {
			switch key {
			case "TableName", "Item", "ConditionExpression", "ExpressionAttributeNames", "ExpressionAttributeValues":
			default:
				return ""
			}
		}
	default:
		return ""
	}
	return input.TableName
}

func (routes *ServiceRoutes) buildItem(ctx context.Context, region string, policy core.Policy, action string, data []byte) (int, []byte) {
	denied := []byte(`{"__type":"AccessDeniedException","message":"Build role cannot access this item."}`)
	table := buildItemTable(data, action)
	if table == "" {
		return 400, []byte(`{"__type":"ValidationException","message":"Unsupported build item request."}`)
	}
	if core.Evaluate(policy, "dynamodb:"+action, "arn:aws:dynamodb:"+region+":000000000000:table/"+table) != "allowed" {
		return 403, denied
	}

	now := time.Now().UTC()
	date := now.Format("20060102")
	scope := sdkSignature{service: "dynamodb", region: region, date: date, scope: date + "/" + region + "/dynamodb/aws4_request", headers: "content-type;x-amz-date;x-amz-target"}
	h := make(http.Header)
	h.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	h.Set("Content-Type", "application/x-amz-json-1.0")
	h.Set("X-Amz-Target", routeTargets["dynamodb"]+action)
	failed := []byte(`{"__type":"InternalServerError","message":"Local DynamoDB operation unavailable."}`)
	resp, err := routes.emulator.send(ctx, scope, "POST", "/", "", h, data)
	if err != nil {
		return 502, failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 400 && resp.StatusCode != 403 {
		return 502, failed
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWorkerResponse+1))
	if err != nil || len(body) > maxWorkerResponse || !json.Valid(body) {
		return 502, failed
	}
	return resp.StatusCode, body
}
