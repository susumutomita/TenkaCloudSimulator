use super::*;

fn flag(obj: &Object, key: &str) -> Result<Option<bool>> {
    obj.get(key)
        .map(|v| match v {
            Value::Bool(b) => Ok(*b),
            _ => Err(invalid(format!("{key} must be a boolean."))),
        })
        .transpose()
}
fn tracking(v: &Value, dimension: &str) -> Result<Tracking> {
    let obj = object(
        v,
        "TargetTrackingConfiguration",
        &[
            "PredefinedScalingMetricSpecification",
            "CustomizedScalingMetricSpecification",
            "TargetValue",
            "DisableScaleIn",
            "ScaleOutCooldown",
            "ScaleInCooldown",
            "EstimatedInstanceWarmup",
        ],
    )?;
    if obj.contains_key("CustomizedScalingMetricSpecification") {
        return Err(invalid(
            "CustomizedScalingMetricSpecification is unsupported; use the predefined DynamoDB utilization metric.",
        ));
    }
    if obj.contains_key("EstimatedInstanceWarmup") {
        return Err(invalid(
            "EstimatedInstanceWarmup applies only to Auto Scaling groups.",
        ));
    }
    let spec = obj
        .get("PredefinedScalingMetricSpecification")
        .ok_or_else(|| {
            invalid("TargetTrackingConfiguration requires PredefinedScalingMetricSpecification.")
        })?;
    let metric = object(
        spec,
        "PredefinedScalingMetricSpecification",
        &["PredefinedScalingMetricType", "ResourceLabel"],
    )?;
    if metric.contains_key("ResourceLabel") {
        return Err(invalid(
            "ResourceLabel applies only to ALBRequestCountPerTarget.",
        ));
    }
    let expected = if dimension == WRITE {
        "DynamoDBWriteCapacityUtilization"
    } else {
        "DynamoDBReadCapacityUtilization"
    };
    if field(metric, "PredefinedScalingMetricType").text() != expected {
        return Err(invalid(format!(
            "PredefinedScalingMetricType for {dimension} must be {expected}."
        )));
    }
    let Value::Number(raw) = field(obj, "TargetValue") else {
        return Err(invalid("TargetValue is required."));
    };
    let target_value = raw
        .parse::<f64>()
        .ok()
        .filter(|v| v.abs() <= 2.348542582773833e108)
        .ok_or_else(|| invalid("TargetValue must be a finite number from -2^360 to 2^360."))?;
    let cooldown = |k: &str| {
        obj.get(k)
            .map(|n| integer(n, k, 0, i32::MAX.into()))
            .transpose()
    };
    Ok(Tracking {
        predefined_scaling_metric_specification: Some(Metric {
            predefined_scaling_metric_type: expected.into(),
        }),
        target_value,
        disable_scale_in: flag(obj, "DisableScaleIn")?,
        scale_out_cooldown: cooldown("ScaleOutCooldown")?,
        scale_in_cooldown: cooldown("ScaleInCooldown")?,
    })
}
fn instruction(v: &Value) -> Result<Instruction> {
    let obj = v
        .object()
        .ok_or_else(|| invalid("Each ScalingInstruction must be a JSON object."))?;
    for key in [
        "PredefinedLoadMetricSpecification",
        "CustomizedLoadMetricSpecification",
        "ScheduledActionBufferTime",
        "PredictiveScalingMaxCapacityBehavior",
        "PredictiveScalingMaxCapacityBuffer",
        "PredictiveScalingMode",
    ] {
        if obj.contains_key(key) {
            return Err(invalid(format!(
                "{key}: Predictive scaling applies only to EC2 Auto Scaling groups, which this simulator does not provide."
            )));
        }
    }
    object(
        v,
        "ScalingInstruction",
        &[
            "ServiceNamespace",
            "ResourceId",
            "ScalableDimension",
            "MinCapacity",
            "MaxCapacity",
            "TargetTrackingConfigurations",
            "ScalingPolicyUpdateBehavior",
            "DisableDynamicScaling",
        ],
    )?;
    let ns = field(obj, "ServiceNamespace").text();
    if !matches!(ns, "autoscaling" | "ecs" | "ec2" | "rds" | "dynamodb") {
        return Err(invalid(
            "ServiceNamespace must be one of autoscaling, ecs, ec2, rds or dynamodb.",
        ));
    }
    if ns != "dynamodb" {
        return Err(invalid(format!(
            "Only DynamoDB table targets are supported by this simulator; {ns} resources are not provided."
        )));
    }
    let resource = field(obj, "ResourceId").text();
    let table = resource.strip_prefix("table/").unwrap_or_default();
    if table.contains("/index/") {
        return Err(invalid(
            "DynamoDB global secondary index targets are unsupported because the simulator has no indexes.",
        ));
    }
    if !(3..=255).contains(&table.len())
        || !table
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
    {
        return Err(invalid(
            "ResourceId must be table/<table-name> for a DynamoDB table.",
        ));
    }
    let dimension = field(obj, "ScalableDimension").text();
    if !matches!(dimension, "dynamodb:table:ReadCapacityUnits" | WRITE) {
        return Err(invalid(
            "ScalableDimension must be dynamodb:table:ReadCapacityUnits or dynamodb:table:WriteCapacityUnits.",
        ));
    }
    let min_capacity = integer(field(obj, "MinCapacity"), "MinCapacity", 1, 40000)?;
    let max_capacity = integer(field(obj, "MaxCapacity"), "MaxCapacity", 1, 40000)?;
    if max_capacity < min_capacity {
        return Err(invalid(
            "MaxCapacity must be greater than or equal to MinCapacity.",
        ));
    }
    let disabled = flag(obj, "DisableDynamicScaling")?;
    let behavior = field(obj, "ScalingPolicyUpdateBehavior").text();
    if obj.contains_key("ScalingPolicyUpdateBehavior")
        && !matches!(behavior, "KeepExternalPolicies" | "ReplaceExternalPolicies")
    {
        return Err(invalid(
            "ScalingPolicyUpdateBehavior must be KeepExternalPolicies or ReplaceExternalPolicies.",
        ));
    }
    let mut configurations = Vec::new();
    for item in list(
        field(obj, "TargetTrackingConfigurations"),
        "TargetTrackingConfigurations",
        usize::from(disabled != Some(true)),
        10,
    )? {
        let config = tracking(item, dimension)?;
        if !configurations.is_empty() {
            return Err(invalid(
                "Each target tracking configuration must use a unique scaling metric.",
            ));
        }
        configurations.push(config);
    }
    Ok(Instruction {
        service_namespace: ns.into(),
        resource_id: resource.into(),
        scalable_dimension: dimension.into(),
        min_capacity,
        max_capacity,
        target_tracking_configurations: configurations,
        scaling_policy_update_behavior: behavior.into(),
        disable_dynamic_scaling: disabled,
    })
}
pub(super) fn instructions(v: &Value) -> Result<Vec<Instruction>> {
    let mut seen = BTreeSet::new();
    let mut out = Vec::new();
    for raw in list(v, "ScalingInstructions", 1, 50)? {
        let item = instruction(raw)?;
        if !seen.insert((item.resource_id.clone(), item.scalable_dimension.clone())) {
            return Err(invalid(format!(
                "ScalingInstructions cannot repeat {} {}.",
                item.resource_id, item.scalable_dimension
            )));
        }
        out.push(item)
    }
    Ok(out)
}
