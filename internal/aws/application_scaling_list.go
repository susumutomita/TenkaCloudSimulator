package aws

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type appScalingFilter struct {
	Region, Principal, Operation, Dimension, Resource string
	Resources, Names                                  []string
}
type appScalingItem struct {
	key   string
	value map[string]any
}
type appScalingPage struct {
	Filter, Last string
	Expires      int64
}

func appScalingStrings(input map[string]any, key string, validate func(string) bool) ([]string, error) {
	v, ok := input[key]
	if !ok {
		return nil, nil
	}
	items, ok := v.([]any)
	if !ok || len(items) == 0 || len(items) > 50 {
		return nil, aspInvalid("Expected 1–50 exact " + key + " filters.")
	}
	result := make([]string, 0, len(items))
	for _, value := range items {
		s, ok := value.(string)
		if !ok || !validate(s) {
			return nil, aspInvalid("Invalid " + key + " filter.")
		}
		result = append(result, s)
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}
func (s *ApplicationScaling) encodePage(cursor appScalingPage) string {
	b, _ := json.Marshal(cursor)
	mac := hmac.New(sha256.New, s.pageKey[:])
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(append(b, mac.Sum(nil)...))
}
func (s *ApplicationScaling) decodePage(token, filter string, now time.Time) (string, error) {
	invalid := aspFailure{"InvalidNextTokenException", "The page token is invalid, expired, or belongs to different filters."}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(b) <= sha256.Size || len(b) > 4096 {
		return "", invalid
	}
	data, signature := b[:len(b)-sha256.Size], b[len(b)-sha256.Size:]
	mac := hmac.New(sha256.New, s.pageKey[:])
	mac.Write(data)
	var c appScalingPage
	if !hmac.Equal(signature, mac.Sum(nil)) || json.Unmarshal(data, &c) != nil || c.Filter != filter || c.Last == "" || c.Expires <= now.Unix() {
		return "", invalid
	}
	return c.Last, nil
}
func (s *ApplicationScaling) list(ctx context.Context, principal, region, op string, input map[string]any) (map[string]any, error) {
	f := appScalingFilter{Region: region, Principal: principal, Operation: op, Dimension: appScalingText(input, "ScalableDimension"), Resource: appScalingText(input, "ResourceId")}
	if input["ServiceNamespace"] != "dynamodb" || f.Dimension != "" && !appScalingDimension(f.Dimension) || f.Resource != "" && !appScalingResource(f.Resource) {
		return nil, aspInvalid("Unsupported service namespace, target, or dimension.")
	}
	if included, ok := input["IncludeNotScaledActivities"]; ok && included != false {
		return nil, aspInvalid("Only completed scaling activities are retained.")
	}
	var err error
	f.Resources, err = appScalingStrings(input, "ResourceIds", appScalingResource)
	if err != nil {
		return nil, err
	}
	names := "PolicyNames"
	if op == "DescribeScheduledActions" {
		names = "ScheduledActionNames"
	}
	f.Names, err = appScalingStrings(input, names, appScalingName)
	if err != nil {
		return nil, err
	}
	limit := int64(50)
	if n, ok := input["MaxResults"].(int64); ok {
		limit = n
	}
	if limit < 1 || limit > 50 {
		return nil, aspInvalid("MaxResults must be between 1 and 50.")
	}
	b, _ := json.Marshal(f)
	hash := sha256.Sum256(b)
	filter := hex.EncodeToString(hash[:])
	now := s.now().UTC()
	after := ""
	if token, ok := input["NextToken"].(string); ok {
		after, err = s.decodePage(token, filter, now)
		if err != nil {
			return nil, err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	items, member, err := appScalingCollect(ctx, tx, f)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b appScalingItem) int { return strings.Compare(a.key, b.key) })
	result := []map[string]any{}
	out := map[string]any{}
	last := ""
	for _, i := range items {
		if i.key <= after {
			continue
		}
		if int64(len(result)) == limit {
			out["NextToken"] = s.encodePage(appScalingPage{filter, last, now.Add(15 * time.Minute).Unix()})
			break
		}
		last = i.key
		result = append(result, i.value)
	}
	out[member] = result
	return out, nil
}

const appScalingLocalRole = "arn:aws:iam::000000000000:role/aws-service-role/dynamodb.application-autoscaling.amazonaws.com/AWSServiceRoleForApplicationAutoScaling_DynamoDBTable"

func appScalingCollect(ctx context.Context, tx *sql.Tx, f appScalingFilter) ([]appScalingItem, string, error) {
	fields := `SELECT t.resource,t.dimension,t.uid,`
	from := ` FROM aws_app_scaling_targets t`
	var query, member string
	switch f.Operation {
	case "DescribeScalableTargets":
		member = "ScalableTargets"
		query = fields + `t.min_cap,t.max_cap,t.created_ms` + from
	case "DescribeScalingPolicies":
		member = "ScalingPolicies"
		query = fields + `p.name,p.uid,p.config,p.created_ms` + from + ` JOIN aws_app_scaling_policies p ON p.target_uid=t.uid`
	case "DescribeScheduledActions":
		member = "ScheduledActions"
		query = fields + `s.name,s.uid,s.at_ms,s.min_cap,s.max_cap,s.created_ms` + from + ` JOIN aws_app_scaling_schedules s ON s.target_uid=t.uid`
	case "DescribeScalingActivities":
		member = "ScalingActivities"
		query = `SELECT t.resource,t.dimension,t.uid,t.seq,t.cause,t.description,t.at_ms,t.status FROM aws_app_scaling_activities t`
	default:
		return nil, "", aspInvalid("Unsupported describe operation.")
	}
	rows, err := tx.QueryContext(ctx, query+` WHERE t.region=?`, f.Region)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var items []appScalingItem
	for rows.Next() {
		t := appScalingTarget{Region: f.Region}
		columns := []any{&t.Resource, &t.Dimension, &t.UID}
		var name, uid, config, cause, description, status string
		var at, seq int64
		var lower, upper sql.NullInt64
		switch member {
		case "ScalableTargets":
			columns = append(columns, &t.Min, &t.Max, &t.Created)
		case "ScalingPolicies":
			columns = append(columns, &name, &uid, &config, &t.Created)
		case "ScheduledActions":
			columns = append(columns, &name, &uid, &at, &lower, &upper, &t.Created)
		case "ScalingActivities":
			columns = append(columns, &seq, &cause, &description, &at, &status)
		}
		if err = rows.Scan(columns...); err != nil {
			return nil, "", err
		}
		if f.Resource != "" && f.Resource != t.Resource || f.Dimension != "" && f.Dimension != t.Dimension || len(f.Resources) > 0 && !slices.Contains(f.Resources, t.Resource) || len(f.Names) > 0 && !slices.Contains(f.Names, name) {
			continue
		}
		key := t.Resource + "\x00" + t.Dimension + "\x00" + name
		v := map[string]any{"ResourceId": t.Resource, "ScalableDimension": t.Dimension, "ServiceNamespace": "dynamodb"}
		switch member {
		case "ScalableTargets":
			v["MinCapacity"], v["MaxCapacity"], v["CreationTime"], v["ScalableTargetARN"], v["RoleARN"] = t.Min, t.Max, aspSeconds(t.Created), t.arn(), appScalingLocalRole
		case "ScalingPolicies":
			var document map[string]any
			if err = json.Unmarshal([]byte(config), &document); err != nil || document == nil {
				return nil, "", errors.New("invalid stored scaling policy")
			}
			v["PolicyName"], v["PolicyARN"], v["PolicyType"], v["CreationTime"], v["TargetTrackingScalingPolicyConfiguration"], v["Alarms"] = name, t.dependentARN("scalingPolicy", uid, name), "TargetTrackingScaling", aspSeconds(t.Created), document, []any{}
		case "ScheduledActions":
			bounds := map[string]int64{}
			if lower.Valid {
				bounds["MinCapacity"] = lower.Int64
			}
			if upper.Valid {
				bounds["MaxCapacity"] = upper.Int64
			}
			v["ScheduledActionName"], v["ScheduledActionARN"], v["CreationTime"], v["Schedule"], v["Timezone"], v["ScalableTargetAction"] = name, t.dependentARN("scheduledAction", uid, name), aspSeconds(t.Created), "at("+time.UnixMilli(at).UTC().Format(appScalingClock)+")", "UTC", bounds
		case "ScalingActivities":
			key = fmt.Sprintf("%019d", int64(1<<63-1)-seq)
			v["ActivityId"], v["Cause"], v["Description"], v["StartTime"], v["EndTime"], v["StatusCode"] = t.UID, cause, description, aspSeconds(at), aspSeconds(at), status
			if status == "Failed" {
				v["StatusMessage"] = description
			}
		}
		items = append(items, appScalingItem{key, v})
	}
	return items, member, rows.Err()
}
