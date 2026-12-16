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

// BuildReads are separate operator grants. Neither permits the guest to
// choose a destination or use the operator's identity.
type BuildReads struct{ DynamoDB, SSM bool }

func (routes *ServiceRoutes) SupportsBuildReads(grants BuildReads) bool {
	return routes.CodeBuildSource() != nil && (grants.DynamoDB || grants.SSM) &&
		(!grants.DynamoDB || routes.external["dynamodb"] && routes.emulator != nil) &&
		(!grants.SSM || routes.enabled("ssm") && !routes.external["ssm"])
}

func (routes *ServiceRoutes) PrepareBuildRead(grants BuildReads, g *Gateway) catalog.PrepareBuildRead {
	if !routes.SupportsBuildReads(grants) {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx, region, role string) catalog.BuildRead {
		sig, ok := ctx.Value(routedSignatureKey{}).(sdkSignature)
		if !ok || sig.key != "TCSIMOPERATOR" || sig.region != region || sig.service != "codebuild" {
			return nil
		}
		policy, err := routes.codeBuildRolePolicy(ctx, tx, region, role)
		if err != nil || policy == nil {
			return nil
		}
		return func(request []byte) (int, []byte) {
			denied := []byte(`{"__type":"AccessDeniedException","message":"Local build read denied."}`)
			requested, rest, _ := bytes.Cut(request, []byte{'\n'})
			target, data, ok := bytes.Cut(rest, []byte{'\n'})
			if !ok || string(requested) != region {
				return 403, denied
			}
			switch string(target) {
			case "DynamoDB_20120810.GetItem":
				if grants.DynamoDB {
					return routes.getBuildItem(ctx, region, *policy, data)
				}
			case "AmazonSSM.GetParameter":
				if grants.SSM && g != nil && g.Parameters != nil {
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

func buildItemTable(data []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !utf8.Valid(data) || dynamoUniqueJSON(decoder, 0) != nil {
		return ""
	}
	var input dynamoRequest
	if json.Unmarshal(data, &input) != nil || !dynamoTableName.MatchString(input.TableName) || len(input.Key) == 0 {
		return ""
	}
	if dynamoExactFields(data, []string{"TableName", "Key"}) != nil &&
		dynamoExactFields(data, []string{"TableName", "Key", "ConsistentRead"}) != nil {
		return ""
	}
	return input.TableName
}

func (routes *ServiceRoutes) getBuildItem(ctx context.Context, region string, policy core.Policy, data []byte) (int, []byte) {
	denied := []byte(`{"__type":"AccessDeniedException","message":"Build role cannot read this item."}`)
	table := buildItemTable(data)
	if table == "" {
		return 400, []byte(`{"__type":"ValidationException","message":"Expected a GetItem request with table name and key."}`)
	}
	if core.Evaluate(policy, "dynamodb:GetItem", "arn:aws:dynamodb:"+region+":000000000000:table/"+table) != "allowed" {
		return 403, denied
	}

	now := time.Now().UTC()
	date := now.Format("20060102")
	scope := sdkSignature{service: "dynamodb", region: region, date: date, scope: date + "/" + region + "/dynamodb/aws4_request", headers: "content-type;x-amz-date;x-amz-target"}
	h := make(http.Header)
	h.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	h.Set("Content-Type", "application/x-amz-json-1.0")
	h.Set("X-Amz-Target", "DynamoDB_20120810.GetItem")
	failed := []byte(`{"__type":"InternalServerError","message":"Local DynamoDB read unavailable."}`)
	resp, err := routes.emulator.send(ctx, scope, "POST", "/", "", h, data)
	if err != nil {
		return 502, failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 400 && resp.StatusCode != 403 {
		return 502, failed
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWorkerReadResponse+1))
	if err != nil || len(body) > maxWorkerReadResponse || !json.Valid(body) {
		return 502, failed
	}
	return resp.StatusCode, body
}
