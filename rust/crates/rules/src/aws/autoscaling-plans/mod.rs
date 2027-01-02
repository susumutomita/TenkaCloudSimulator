//! Request admission and target decisions for local DynamoDB scaling plans.
pub use crate::cfn::{Object, Value};
use alloc::{collections::BTreeSet, format, string::String, vec::Vec};
use serde::{Deserialize, Serialize};
mod instruction;
use instruction::instructions;
pub const TARGET: &str = "AnyScaleScalingPlannerFrontendService.";
pub const SERVICE: &str = "autoscaling-plans";
pub const WRITE: &str = "dynamodb:table:WriteCapacityUnits";
pub const PROBLEMS: &str = "One or more scaling instructions are not fully applied. Describe the scaling plan resources for details.";
pub const CREATE: &str = "CreateScalingPlan";
pub const UPDATE: &str = "UpdateScalingPlan";
pub const DELETE: &str = "DeleteScalingPlan";
pub const PLANS: &str = "DescribeScalingPlans";
pub const RESOURCES: &str = "DescribeScalingPlanResources";

#[derive(Debug)]
pub struct Failure(pub &'static str, pub String);
pub type Result<T> = core::result::Result<T, Failure>;
pub fn invalid(s: impl Into<String>) -> Failure {
    Failure("ValidationException", s.into())
}
pub fn bad_token() -> Failure {
    Failure(
        "InvalidNextTokenException",
        "The NextToken is invalid for this request.".into(),
    )
}
pub fn fields(op: &str) -> Result<&'static [&'static str]> {
    Ok(match op{
 CREATE=>&["ScalingPlanName","ApplicationSource","ScalingInstructions"],
 UPDATE=>&["ScalingPlanName","ScalingPlanVersion","ApplicationSource","ScalingInstructions"],
 DELETE=>&["ScalingPlanName","ScalingPlanVersion"],
 PLANS=>&["ScalingPlanNames","ScalingPlanVersion","ApplicationSources","MaxResults","NextToken"],
 RESOURCES=>&["ScalingPlanName","ScalingPlanVersion","MaxResults","NextToken"],
 _=>return Err(Failure("UnknownOperationException",if op=="GetScalingPlanResourceForecastData"{"GetScalingPlanResourceForecastData requires EC2 Auto Scaling groups and CloudWatch load history, which this simulator does not provide."}else{"This Auto Scaling Plans operation is not implemented."}.into()))
 })
}

#[derive(Clone, Default, Debug, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Source {
    #[serde(
        rename = "CloudFormationStackARN",
        skip_serializing_if = "String::is_empty"
    )]
    pub stack: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub tag_filters: Vec<Tag>,
}
#[derive(Clone, Default, Debug, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Tag {
    pub key: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub values: Vec<String>,
}
#[derive(Clone, Default, Debug, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Instruction {
    pub service_namespace: String,
    pub resource_id: String,
    pub scalable_dimension: String,
    pub min_capacity: i64,
    pub max_capacity: i64,
    pub target_tracking_configurations: Vec<Tracking>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub scaling_policy_update_behavior: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub disable_dynamic_scaling: Option<bool>,
}
#[derive(Clone, Default, Debug, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Metric {
    pub predefined_scaling_metric_type: String,
}
#[derive(Clone, Default, Debug, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Tracking {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub predefined_scaling_metric_specification: Option<Metric>,
    pub target_value: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub disable_scale_in: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub scale_out_cooldown: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub scale_in_cooldown: Option<i64>,
}
impl Instruction {
    pub fn table(&self) -> &str {
        self.resource_id
            .strip_prefix("table/")
            .unwrap_or(&self.resource_id)
    }
    pub fn status(&self, table: Option<&str>, expected: &str) -> (&'static str, &'static str) {
        match table {
            None => (
                "Inactive",
                "The target DynamoDB table no longer exists in this region; this scaling instruction no longer applies.",
            ),
            Some(id) if id != expected => (
                "Inactive",
                "The target DynamoDB table was deleted and recreated; update the scaling plan to apply this instruction to the new table.",
            ),
            _ if self.disable_dynamic_scaling == Some(true) => (
                "Active",
                "Capacity limits were applied to the local DynamoDB table. Dynamic scaling is disabled for this resource.",
            ),
            _ => (
                "PartiallyActive",
                "Capacity limits were applied to the local DynamoDB table. Target tracking policies are stored but not evaluated because the simulator has no CloudWatch metrics.",
            ),
        }
    }
}
#[derive(Default, Debug)]
pub struct Request {
    pub name: String,
    pub names: Vec<String>,
    pub sources: Vec<Source>,
    pub source: Option<Source>,
    pub instructions: Option<Vec<Instruction>>,
    pub token: String,
    pub limit: usize,
}

fn field<'a>(obj: &'a Object, name: &str) -> &'a Value {
    obj.get(name).unwrap_or(&Value::Null)
}
fn object<'a>(v: &'a Value, what: &str, allowed: &[&str]) -> Result<&'a Object> {
    let obj = v
        .object()
        .ok_or_else(|| invalid(format!("{what} must be a JSON object.")))?;
    for k in obj.keys() {
        if !allowed.contains(&k.as_str()) {
            return Err(invalid(format!("Unsupported field {what}.{k}.")));
        }
    }
    Ok(obj)
}
fn list<'a>(v: &'a Value, what: &str, low: usize, high: usize) -> Result<&'a [Value]> {
    v.array()
        .filter(|a| (low..=high).contains(&a.len()))
        .ok_or_else(|| invalid(format!("{what} must be a list of {low} to {high} entries.")))
}
fn integer(v: &Value, what: &str, low: i64, high: i64) -> Result<i64> {
    let Value::Number(s) = v else {
        return Err(invalid(format!("{what} must be an integer.")));
    };
    s.parse::<i64>()
        .ok()
        .filter(|n| (low..=high).contains(n))
        .ok_or_else(|| invalid(format!("{what} must be an integer from {low} to {high}.")))
}
fn name(v: &Value, what: &str) -> Result<String> {
    let s = v.text();
    if !(1..=128).contains(&s.len()) {
        return Err(invalid(format!(
            "{what} must be 1 to 128 printable ASCII characters."
        )));
    }
    if !s
        .bytes()
        .all(|b| (32..=126).contains(&b) && !b"|:/".contains(&b))
    {
        return Err(invalid(format!(
            "{what} must be printable ASCII without vertical bars, colons or forward slashes."
        )));
    }
    Ok(s.into())
}
fn text(v: &Value, what: &str, high: usize) -> Result<String> {
    let s = v.text();
    if !(1..=high).contains(&s.chars().count())
        || !s.chars().all(|c| {
            matches!(c, '\t' | '\n' | '\r') || c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}')
        })
    {
        return Err(invalid(format!(
            "{what} must be a string of 1 to {high} valid characters."
        )));
    }
    Ok(s.into())
}
fn source(v: &Value, region: &str, what: &str) -> Result<Source> {
    let obj = object(v, what, &["CloudFormationStackARN", "TagFilters"])?;
    if obj.contains_key("CloudFormationStackARN") == obj.contains_key("TagFilters") {
        return Err(invalid(format!(
            "{what} requires exactly one of CloudFormationStackARN or TagFilters."
        )));
    }
    if let Some(stack) = obj.get("CloudFormationStackARN") {
        let s = stack.text();
        let valid = |x: &str| {
            (1..=128).contains(&x.len())
                && x.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        };
        if !s
            .strip_prefix(&format!(
                "arn:aws:cloudformation:{region}:000000000000:stack/"
            ))
            .and_then(|x| x.split_once('/'))
            .is_some_and(|(n, id)| valid(n) && n.as_bytes()[0].is_ascii_alphabetic() && valid(id))
        {
            return Err(invalid(format!(
                "{what}.CloudFormationStackARN must be a stack ARN in this region and the simulator account 000000000000."
            )));
        }
        return Ok(Source {
            stack: s.into(),
            ..Default::default()
        });
    }
    let mut out = Source::default();
    let mut keys = BTreeSet::new();
    for entry in list(
        field(obj, "TagFilters"),
        &format!("{what}.TagFilters"),
        1,
        50,
    )? {
        let filter = object(entry, &format!("{what}.TagFilters[]"), &["Key", "Values"])?;
        let key = text(field(filter, "Key"), "TagFilter Key", 128)?;
        if !keys.insert(key.clone()) {
            return Err(invalid(format!("TagFilters cannot repeat the key {key}.")));
        }
        let mut values = Vec::new();
        if let Some(raw) = filter.get("Values") {
            for item in list(raw, "TagFilter Values", 0, 20)? {
                let value = text(item, "TagFilter value", 256)?;
                if values.contains(&value) {
                    return Err(invalid("A TagFilter cannot repeat a value."));
                }
                values.push(value);
            }
        }
        out.tag_filters.push(Tag { key, values });
    }
    Ok(out)
}
fn version(v: &Value) -> Result<()> {
    if !matches!(v,Value::Number(n) if n=="1") {
        return Err(invalid("The only valid ScalingPlanVersion is 1."));
    }
    Ok(())
}
pub fn parse(op: &str, region: &str, v: &Value) -> Result<Request> {
    let obj = object(v, "request", fields(op)?)?;
    let mut q = Request::default();
    if op == PLANS {
        if let Some(names) = obj.get("ScalingPlanNames") {
            for item in list(names, "ScalingPlanNames", 1, 10)? {
                q.names.push(name(item, "ScalingPlanNames[]")?)
            }
        }
        if let Some(sources) = obj.get("ApplicationSources") {
            if !q.names.is_empty() {
                return Err(invalid(
                    "ScalingPlanNames and ApplicationSources cannot be combined.",
                ));
            }
            for item in list(sources, "ApplicationSources", 1, 10)? {
                q.sources
                    .push(source(item, region, "ApplicationSources[]")?)
            }
        }
        if let Some(raw) = obj.get("ScalingPlanVersion") {
            if q.names.is_empty() {
                return Err(invalid("ScalingPlanVersion requires ScalingPlanNames."));
            }
            version(raw)?;
        }
    } else {
        q.name = name(field(obj, "ScalingPlanName"), "ScalingPlanName")?;
        if op != CREATE {
            version(field(obj, "ScalingPlanVersion"))?
        }
        if op == CREATE || obj.contains_key("ApplicationSource") {
            q.source = Some(source(
                field(obj, "ApplicationSource"),
                region,
                "ApplicationSource",
            )?)
        }
        if op == CREATE || obj.contains_key("ScalingInstructions") {
            q.instructions = Some(instructions(field(obj, "ScalingInstructions"))?)
        }
    }
    if matches!(op, PLANS | RESOURCES) {
        q.limit = obj
            .get("MaxResults")
            .map(|n| integer(n, "MaxResults", 1, 50))
            .transpose()?
            .unwrap_or(50) as usize;
        if let Some(token) = obj.get("NextToken") {
            if token.text().is_empty() {
                return Err(bad_token());
            }
            q.token = token.text().into()
        }
    }
    Ok(q)
}
