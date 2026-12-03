package catalog

import (
	"errors"
	"mime"
	"net/http"
	"strings"
)

// Application Auto Scaling operates on a registered physical DynamoDB generation.
// The native store resolves and authorizes the target ARN inside the mutation.
var applicationScaling = &Service{
	Model: "application-autoscaling", Title: "AWS Application Auto Scaling", IAMPrefix: "application-autoscaling", Issues: []int{295},
	Ops: []Op{
		{Name: "RegisterScalableTarget", Kind: Put, Lookup: "ResourceId", Handle: appScalingOperation},
		{Name: "DeregisterScalableTarget", Kind: Delete, Lookup: "ResourceId", Handle: appScalingOperation},
		{Name: "DescribeScalableTargets", Kind: List, Handle: appScalingOperation},
		{Name: "PutScalingPolicy", Kind: Put, Lookup: "PolicyName", Handle: appScalingOperation},
		{Name: "DeleteScalingPolicy", Kind: Delete, Lookup: "PolicyName", Handle: appScalingOperation},
		{Name: "DescribeScalingPolicies", Kind: List, Handle: appScalingOperation},
		{Name: "PutScheduledAction", Kind: Put, Lookup: "ScheduledActionName", Handle: appScalingOperation},
		{Name: "DeleteScheduledAction", Kind: Delete, Lookup: "ScheduledActionName", Handle: appScalingOperation},
		{Name: "DescribeScheduledActions", Kind: List, Handle: appScalingOperation},
		{Name: "DescribeScalingActivities", Kind: List, Handle: appScalingOperation},
	},
	Bounds: []string{
		"Targets are existing PROVISIONED DynamoDB tables. Read and write capacity are owned separately. Registration clamps actual native throughput in the same transaction; a recreated table has a new generation.",
		"One target tracking policy per dimension uses a custom CloudWatch Percent/Average metric with a TableName dimension. Two high or fifteen low consecutive completed one-minute periods drive real local scaling. Native AWS utilization, managed alarms, arbitrary roles and predictive scaling are unavailable.",
		"One-time UTC at(...) schedules persist across restart. Local limits are 100 targets per team, 50 scheduled actions per target, 1–40000 capacity units, and the newest 1024 scaling activities. A conflicting due action records Failed and the next scheduled action can run. Deregistration retains the table and data. The service-linked RoleARN identifies the built-in local adapter, without provisioning an IAM role.",
	},
}

// The console and Scalar send unsigned regional JSON requests. A signed SDK
// request must identify the same service as its operation and optional local hint.
func appScalingWireRequest(r *http.Request) error {
	for _, name := range []string{"Authorization", "Content-Type", "X-Amz-Target", "X-Simulator-Service", "X-Simulator-Region", "X-Simulator-Principal", "X-Amz-Security-Token"} {
		if len(r.Header.Values(name)) > 1 {
			return invalid("Ambiguous Application Auto Scaling request header.")
		}
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-amz-json-1.1" || len(params) > 1 || len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8") || len(r.Header.Values("Content-Encoding")) != 0 || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" && r.URL.RawPath != "/" {
		return invalid("Expected AWS JSON 1.1 on the unqualified regional root.")
	}
	if hint := r.Header.Get("X-Simulator-Service"); hint != "" && hint != "application-autoscaling" {
		return invalid("The selected service does not match Application Auto Scaling.")
	}
	if sig := r.Header.Get("Authorization"); sig != "" && (!strings.HasPrefix(sig, "AWS4-HMAC-SHA256 ") || credentialService(r) != "application-autoscaling") {
		return invalid("Use the application-autoscaling signing scope.")
	}
	return nil
}

func appScalingOperation(q *request) (map[string]any, error) {
	if q.e.cfg.ApplicationScaling == nil {
		return nil, errors.New("Application Auto Scaling is unavailable")
	}
	result, code, err := q.e.cfg.ApplicationScaling(q.ctx, q.principal, q.region, q.op.Name, q.input)
	if err == nil {
		return result, nil
	}
	if code == "AccessDeniedException" {
		return nil, &fault{kind: "denied", message: "Application Auto Scaling access denied."}
	}
	if code != "" {
		return nil, Failure(code, err.Error())
	}
	return nil, err
}
