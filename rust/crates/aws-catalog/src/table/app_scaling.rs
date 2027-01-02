//! Read a complete page of stored DynamoDB scaling definitions. No worker or clock
//! progression participates in these reads.
use crate::{
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    value::{Failure, stamp},
};
use serde_json::{Value, json};
use time::OffsetDateTime;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "application-autoscaling.DescribeScalableTargets.handle",
        Hook::Handle(describe),
    ),
    (
        "application-autoscaling.DescribeScalingPolicies.handle",
        Hook::Handle(describe),
    ),
    (
        "application-autoscaling.DescribeScheduledActions.handle",
        Hook::Handle(describe),
    ),
];

fn invalid(message: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", message)
}
fn unsupported() -> Failure {
    attach::fault(
        "unimplemented",
        "",
        "Only complete single-page definition reads are available.",
    )
}
fn resource_id(s: &str) -> bool {
    s.strip_prefix("table/").is_some_and(|name| {
        (3..=255).contains(&name.len())
            && name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
    })
}
fn entry_name(s: &str) -> bool {
    !s.trim().is_empty()
        && s.len() <= 128
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_.- ".contains(&b))
}
fn filters<'a>(input: &'a Fields, key: &str, valid: fn(&str) -> bool) -> Result<Vec<&'a str>> {
    let Some(raw) = input.get(key) else {
        return Ok(vec![]);
    };
    let Raw::Array(items) = raw else {
        return Err(invalid(format!("Invalid {key} filter.")).into());
    };
    if !(1..=50).contains(&items.len()) {
        return Err(invalid(format!("Expected 1–50 exact {key} filters.")).into());
    }
    items
        .iter()
        .map(|v| match v {
            Raw::String(s) if valid(s) => Ok(s.as_str()),
            _ => Err(invalid(format!("Invalid {key} filter.")).into()),
        })
        .collect()
}

fn describe(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    q.auth.authorize("*")?;
    let dim = attach::text(q.input, "ScalableDimension");
    let id = attach::text(q.input, "ResourceId");
    if attach::text(q.input, "ServiceNamespace") != "dynamodb"
        || !matches!(
            dim,
            "" | "dynamodb:table:ReadCapacityUnits" | "dynamodb:table:WriteCapacityUnits"
        )
        || (!id.is_empty() && !resource_id(id))
    {
        return Err(invalid("Unsupported service namespace, target, or dimension.").into());
    }
    // The first three columns are shared sort and filter keys, followed by the
    // stored identity, creation time, and each definition's specific fields.
    let (member, sql, key, validate): (_, _, _, fn(&str) -> bool) = match q.call.name {
        "DescribeScalableTargets" => (
            "ScalableTargets",
            "SELECT resource,dimension,'',uid,created_ms,min_cap,max_cap
           FROM aws_app_scaling_targets WHERE region=? ORDER BY resource,dimension",
            "ResourceIds",
            resource_id,
        ),
        "DescribeScalingPolicies" => (
            "ScalingPolicies",
            "SELECT t.resource,t.dimension,p.name,p.uid,p.created_ms,p.config
           FROM aws_app_scaling_targets t JOIN aws_app_scaling_policies p ON p.target_uid=t.uid
           WHERE t.region=? ORDER BY t.resource,t.dimension,p.name",
            "PolicyNames",
            entry_name,
        ),
        "DescribeScheduledActions" => (
            "ScheduledActions",
            "SELECT t.resource,t.dimension,s.name,s.uid,s.created_ms,s.at_ms,s.min_cap,s.max_cap
           FROM aws_app_scaling_targets t JOIN aws_app_scaling_schedules s ON s.target_uid=t.uid
           WHERE t.region=? ORDER BY t.resource,t.dimension,s.name",
            "ScheduledActionNames",
            entry_name,
        ),
        _ => return Err(attach::internal().into()),
    };
    let selected = filters(q.input, key, validate)?;
    let limit = match q.input.get("MaxResults") {
        None => 50,
        Some(Raw::Number(n)) => n.parse::<usize>().unwrap_or_default(),
        _ => 0,
    };
    if !(1..=50).contains(&limit) {
        return Err(invalid("MaxResults must be between 1 and 50.").into());
    }
    if q.input.contains_key("NextToken") {
        return Err(unsupported().into());
    }
    let region = &q.call.region;
    let mut stmt = q.db.prepare(sql)?;
    let mut rows = stmt.query([region])?;
    let mut items = Vec::new();
    while let Some(row) = rows.next()? {
        let resource: String = row.get(0)?;
        let dimension: String = row.get(1)?;
        let name: String = row.get(2)?;
        let filter = if key == "ResourceIds" {
            resource.as_str()
        } else {
            name.as_str()
        };
        if (!id.is_empty() && resource != id)
            || (!dim.is_empty() && dimension != dim)
            || (!selected.is_empty() && !selected.contains(&filter))
        {
            continue;
        }
        if items.len() == limit {
            return Err(unsupported().into());
        }
        let uid: String = row.get(3)?;
        let created: i64 = row.get(4)?;
        let mut item = json!({"ResourceId":resource,"ScalableDimension":dimension,
          "ServiceNamespace":"dynamodb","CreationTime":created as f64/1000.0});
        let dependent = |kind: &str, label: &str| {
            format!(
                "arn:aws:autoscaling:{region}:000000000000:{kind}:{uid}:resource/dynamodb/{resource}:{label}/{name}"
            )
        };
        match member {
            "ScalableTargets" => {
                item["MinCapacity"] = row.get::<_, i64>(5)?.into();
                item["MaxCapacity"] = row.get::<_, i64>(6)?.into();
                item["ScalableTargetARN"] = format!(
                    "arn:aws:application-autoscaling:{region}:000000000000:scalable-target/{}",
                    uid.replace('-', "")
                )
                .into();
                item["RoleARN"]="arn:aws:iam::000000000000:role/aws-service-role/dynamodb.application-autoscaling.amazonaws.com/AWSServiceRoleForApplicationAutoScaling_DynamoDBTable".into();
            }
            "ScalingPolicies" => {
                let config: Value = serde_json::from_str(&row.get::<_, String>(5)?)
                    .map_err(|_| attach::internal())?;
                if !config.is_object() {
                    return Err(attach::internal().into());
                }
                item["PolicyARN"] = dependent("scalingPolicy", "policyName").into();
                item["PolicyName"] = name.into();
                item["PolicyType"] = "TargetTrackingScaling".into();
                item["TargetTrackingScalingPolicyConfiguration"] = config;
                item["Alarms"] = json!([]);
            }
            "ScheduledActions" => {
                let at = row.get::<_, i64>(5)?.div_euclid(1000);
                let utc = stamp::format(
                    OffsetDateTime::from_unix_timestamp(at).map_err(|_| attach::internal())?,
                );
                let mut bounds = json!({});
                for (index, field) in [(6, "MinCapacity"), (7, "MaxCapacity")] {
                    if let Some(n) = row.get::<_, Option<i64>>(index)? {
                        bounds[field] = n.into()
                    }
                }
                item["ScheduledActionARN"] =
                    dependent("scheduledAction", "scheduledActionName").into();
                item["ScheduledActionName"] = name.into();
                item["Schedule"] = format!("at({})", utc.trim_end_matches('Z')).into();
                item["Timezone"] = "UTC".into();
                item["ScalableTargetAction"] = bounds;
            }
            _ => return Err(attach::internal().into()),
        }
        items.push(item);
    }
    attach::reply(q, &json!({(member):items}))
}
