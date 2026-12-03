package catalog

// Scalar examples use one table and dimension across calls. The user replaces
// the table and named objects with resources in their local team.
func applicationScalingExample(operation string) map[string]any {
	const table = "example-orders"
	const policy = "read-utilization"
	const schedule = "scheduled-reads"
	input := map[string]any{"ServiceNamespace": "dynamodb", "ScalableDimension": "dynamodb:table:ReadCapacityUnits", "ResourceId": "table/" + table}
	switch operation {
	case "RegisterScalableTarget":
		input["MinCapacity"], input["MaxCapacity"] = 2, 8
	case "DescribeScalableTargets":
		return map[string]any{"ServiceNamespace": "dynamodb"}
	case "PutScalingPolicy":
		input["PolicyName"], input["PolicyType"] = policy, "TargetTrackingScaling"
		input["TargetTrackingScalingPolicyConfiguration"] = map[string]any{
			"TargetValue": 60,
			"CustomizedMetricSpecification": map[string]any{
				"Namespace": "Training/Capacity", "MetricName": "ReadUtilization", "Statistic": "Average", "Unit": "Percent",
				"Dimensions": []map[string]string{{"Name": "TableName", "Value": table}},
			},
		}
	case "DeleteScalingPolicy":
		input["PolicyName"] = policy
	case "PutScheduledAction":
		input["ScheduledActionName"] = schedule
		input["Schedule"] = "at(2099-01-01T00:00:00)"
		input["ScalableTargetAction"] = map[string]any{"MinCapacity": 4, "MaxCapacity": 8}
	case "DeleteScheduledAction":
		input["ScheduledActionName"] = schedule
	}
	return input
}
