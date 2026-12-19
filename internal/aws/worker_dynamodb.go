package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func (sdk workerSDK) item(ctx context.Context, op workerRequest) (int, []byte) {
	_, action, _ := strings.Cut(op.action, ":")
	return sdk.routes.buildItem(ctx, op.Region, op.policy, action, op.data)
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

	failed := []byte(`{"__type":"InternalServerError","message":"Local DynamoDB operation unavailable."}`)
	resp, err := routes.emulator.invoke(ctx, region, "dynamodb", "POST", "/", "application/x-amz-json-1.0", routeTargets["dynamodb"]+action, data)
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
