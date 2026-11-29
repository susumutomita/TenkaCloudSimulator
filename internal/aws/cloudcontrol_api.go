package aws

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// InvokeCloudControl returns a modeled API code only for provider-owned business errors.
// The catalog transport keeps database and internal error details private.
func (c *CloudControl) InvokeCloudControl(ctx context.Context, principal, region, op string, input map[string]any) (map[string]any, string, error) {
	out, err := c.invoke(ctx, principal, region, op, input)
	var refusal cloudControlError
	if errors.As(err, &refusal) {
		return nil, refusal.code, refusal
	}
	return out, "", err
}

func (c *CloudControl) invoke(ctx context.Context, principal, region, op string, input map[string]any) (map[string]any, error) {
	decide, err := c.snapshot(ctx, principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("empty Cloud Control policy evaluator")
	}
	if decide("cloudformation:"+op, "*") != "allowed" {
		return nil, cloudControlError{"AccessDeniedException", "Cloud Control access denied."}
	}
	get := func(k string) string { v, _ := input[k].(string); return v }
	for _, key := range []string{"RoleArn", "TypeVersionId", "ResourceModel"} {
		if _, ok := input[key]; ok {
			return nil, cloudControlError{"InvalidRequestException", "Only the registered default type and caller's local credentials are supported."}
		}
	}
	if name, ok := input["TypeName"]; ok && name != cloudControlParameterType {
		return nil, cloudControlError{"TypeNotFoundException", "The resource type is not registered."}
	}
	switch op {
	case "GetResourceRequestStatus", "CancelResourceRequest":
		e, err := c.event(ctx, principal, region, get("RequestToken"), op == "CancelResourceRequest")
		if err != nil {
			return nil, err
		}
		return map[string]any{"ProgressEvent": e.wire()}, nil
	case "ListResourceRequests", "ListResources":
		if err := checkControlResource(decide, region, "", op); err != nil {
			return nil, err
		}
		return c.list(ctx, principal, region, op, input)
	}
	var id, document, verb string
	switch op {
	case "CreateResource":
		verb, document = "CREATE", get("DesiredState")
		model, err := cloudControlDesiredParameter(document)
		if err != nil {
			return nil, err
		}
		id = model.Name
	case "UpdateResource", "DeleteResource", "GetResource":
		id, err = cloudControlIdentifier(get("Identifier"))
		if err != nil {
			return nil, err
		}
		if op == "GetResource" {
			if err := checkControlResource(decide, region, id, op); err != nil {
				return nil, err
			}
			p, err := readControlParameter(ctx, c.db, region, id)
			if err != nil {
				return nil, err
			}
			return map[string]any{"TypeName": cloudControlParameterType, "ResourceDescription": map[string]any{"Identifier": id, "Properties": p.cloudControlProperties()}}, nil
		}
		verb = "DELETE"
		if op == "UpdateResource" {
			verb, document = "UPDATE", get("PatchDocument")
			if _, err := cloudControlPatch(document); err != nil {
				return nil, err
			}
		}
	default:
		return nil, cloudControlError{"UnsupportedActionException", "Unsupported Cloud Control operation."}
	}
	if err := checkControlResource(decide, region, id, verb); err != nil {
		return nil, err
	}
	e, err := c.submit(ctx, principal, region, verb, id, document, get("ClientToken"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProgressEvent": e.wire()}, nil
}

type controlCursor struct {
	Region, Principal, Operation, Filters, After string
	Until                                        int64
}

func (c *CloudControl) signCursor(v controlCursor) string {
	b, _ := json.Marshal(v)
	sign := hmac.New(sha256.New, c.pageKey)
	sign.Write(b)
	token := append(sign.Sum(nil), b...)
	return base64.StdEncoding.EncodeToString(token)
}

func (c *CloudControl) cursorAfter(token string, want controlCursor) (string, error) {
	if token == "" {
		return "", nil
	}
	if len(token) <= 4096 {
		raw, err := base64.StdEncoding.Strict().DecodeString(token)
		if err == nil && len(raw) > sha256.Size {
			mac := hmac.New(sha256.New, c.pageKey)
			mac.Write(raw[sha256.Size:])
			var got controlCursor
			if hmac.Equal(raw[:sha256.Size], mac.Sum(nil)) && json.Unmarshal(raw[sha256.Size:], &got) == nil &&
				got.Region == want.Region && got.Principal == want.Principal && got.Operation == want.Operation && got.Filters == want.Filters && got.Until > c.now().UnixMilli() {
				return got.After, nil
			}
		}
	}
	return "", cloudControlError{"InvalidRequestException", "Invalid or expired continuation token."}
}

type controlFilters struct{ Operations, OperationStatuses []string }

func parseControlFilters(input any) (controlFilters, error) {
	var result controlFilters
	if input == nil {
		return result, nil
	}
	b, err := json.Marshal(input)
	if err == nil {
		err = cloudControlJSON(string(b), &result)
	}
	if err != nil {
		return result, err
	}
	for _, a := range result.Operations {
		if !slices.Contains([]string{"CREATE", "UPDATE", "DELETE"}, a) {
			return result, cloudControlError{"InvalidRequestException", "Unknown operation in filter."}
		}
	}
	for _, s := range result.OperationStatuses {
		if !slices.Contains([]string{"PENDING", "IN_PROGRESS", "SUCCESS", "FAILED", "CANCEL_IN_PROGRESS", "CANCEL_COMPLETE"}, s) {
			return result, cloudControlError{"InvalidRequestException", "Unknown status in filter."}
		}
	}
	slices.Sort(result.Operations)
	slices.Sort(result.OperationStatuses)
	result.Operations = slices.Compact(result.Operations)
	result.OperationStatuses = slices.Compact(result.OperationStatuses)
	return result, nil
}

func (c *CloudControl) list(ctx context.Context, principal, region, operation string, input map[string]any) (map[string]any, error) {
	max := 50
	if raw, ok := input["MaxResults"]; ok {
		n, err := strconv.Atoi(fmt.Sprint(raw))
		if err != nil || n < 1 || n > 100 {
			return nil, cloudControlError{"InvalidRequestException", "MaxResults must be 1–100."}
		}
		max = n
	}
	filter, err := parseControlFilters(input["ResourceRequestStatusFilter"])
	if err != nil {
		return nil, err
	}
	scope := controlCursor{Principal: principal, Region: region, Operation: operation, Filters: strings.Join(filter.Operations, ",") + "/" + strings.Join(filter.OperationStatuses, ","), Until: c.now().Add(10 * time.Minute).UnixMilli()}
	token, _ := input["NextToken"].(string)
	after, err := c.cursorAfter(token, scope)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	chunk := []map[string]any{}
	var rows *sql.Rows
	if operation == "ListResources" {
		rows, err = c.db.QueryContext(ctx, "SELECT name FROM aws_ssm_parameters WHERE region=? AND type='String' AND name>? ORDER BY name LIMIT ?", region, after, max+1)
	} else {
		rows, err = c.db.QueryContext(ctx, "SELECT "+controlEventColumns+" FROM aws_cloudcontrol_requests WHERE region=? AND principal=? AND token>? AND (status='PENDING' OR modified>?) ORDER BY token", region, principal, after, c.now().Add(-controlEventRetention).UnixMilli())
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item map[string]any
		var id string
		if operation == "ListResources" {
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			item = map[string]any{"Identifier": id}
		} else {
			e, err := scanControlEvent(rows)
			if err != nil {
				return nil, err
			}
			if len(filter.Operations) > 0 && !slices.Contains(filter.Operations, e.operation) || len(filter.OperationStatuses) > 0 && !slices.Contains(filter.OperationStatuses, e.status) {
				continue
			}
			item, id = e.wire(), e.token
		}
		if len(chunk) == max {
			out["NextToken"] = c.signCursor(scope)
			break
		}
		chunk = append(chunk, item)
		scope.After = id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if operation == "ListResources" {
		out["TypeName"] = cloudControlParameterType
		out["ResourceDescriptions"] = chunk
	} else {
		out["ResourceRequestStatusSummaries"] = chunk
	}
	return out, nil
}
