use super::{
    encode, internal, plans,
    store::{Result, key},
};
use crate::sdk::digest_text;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig, URL_SAFE_NO_PAD},
};
use plans::{Instruction, Request, Source, Tracking, bad_token, invalid};
use rusqlite::{OptionalExtension, Transaction};
use serde::Serialize;
use std::{collections::BTreeMap, io};

// JSON 1.1 follows encoding/json's exponent thresholds and drops integral .0.
struct Numbers;
impl serde_json::ser::Formatter for Numbers {
    fn write_f64<W: io::Write + ?Sized>(&mut self, out: &mut W, v: f64) -> io::Result<()> {
        if v != 0.0 && !(1e-6..1e21).contains(&v.abs()) {
            let text = format!("{v:e}");
            if let Some((mantissa, exp)) = text.split_once('e')
                && !exp.starts_with('-')
            {
                return write!(out, "{mantissa}e+{exp}");
            }
            out.write_all(text.as_bytes())
        } else {
            write!(out, "{v}")
        }
    }
}
pub(super) fn document(v: &impl Serialize) -> Result<String> {
    let mut data = Vec::new();
    v.serialize(&mut serde_json::Serializer::with_formatter(
        &mut data, Numbers,
    ))?;
    Ok(String::from_utf8(data)
        .map_err(|_| internal())?
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029"))
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Policy {
    policy_name: String,
    policy_type: &'static str,
    target_tracking_configuration: Tracking,
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Resource {
    scaling_plan_name: String,
    scaling_plan_version: u8,
    service_namespace: String,
    resource_id: String,
    scalable_dimension: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    scaling_policies: Vec<Policy>,
    scaling_status_code: &'static str,
    scaling_status_message: &'static str,
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Plan {
    scaling_plan_name: String,
    scaling_plan_version: u8,
    application_source: Source,
    scaling_instructions: Vec<Instruction>,
    status_code: &'static str,
    #[serde(skip_serializing_if = "str::is_empty")]
    status_message: &'static str,
    status_start_time: f64,
    creation_time: f64,
}
fn read(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
) -> Result<(Vec<Instruction>, Vec<Resource>)> {
    let mut q=tx.prepare("SELECT namespace,resource_id,dimension,instruction,table_id FROM aws_autoscaling_plan_resources WHERE region=? AND plan=? ORDER BY ordinal")?;
    let mut rows = q.query([region, name])?;
    let mut items = Vec::new();
    let mut resources = Vec::new();
    while let Some(row) = rows.next()? {
        let i: Instruction = serde_json::from_str(&row.get::<_, String>(3)?)?;
        if i.service_namespace != row.get::<_, String>(0)?
            || i.resource_id != row.get::<_, String>(1)?
            || i.scalable_dimension != row.get::<_, String>(2)?
        {
            return Err(internal().into());
        }
        let current: Option<String> = tx
            .query_row(
                "SELECT table_id FROM aws_dynamodb_tables WHERE region=? AND name=?",
                [region, i.table()],
                |r| r.get(0),
            )
            .optional()?;
        let (status, message) = i.status(current.as_deref(), &row.get::<_, String>(4)?);
        let mut policies = Vec::new();
        if status == "PartiallyActive" {
            for config in &i.target_tracking_configurations {
                let metric = &config
                    .predefined_scaling_metric_specification
                    .as_ref()
                    .ok_or_else(internal)?
                    .predefined_scaling_metric_type;
                policies.push(Policy {
                    policy_name: format!("ScalingPlan-{name}-{metric}"),
                    policy_type: "TargetTrackingScaling",
                    target_tracking_configuration: config.clone(),
                });
            }
        }
        resources.push(Resource {
            scaling_plan_name: name.into(),
            scaling_plan_version: 1,
            service_namespace: i.service_namespace.clone(),
            resource_id: i.resource_id.clone(),
            scalable_dimension: i.scalable_dimension.clone(),
            scaling_policies: policies,
            scaling_status_code: status,
            scaling_status_message: message,
        });
        items.push(i);
    }
    Ok((items, resources))
}

fn binding(filter: &str) -> String {
    digest_text(filter.as_bytes())[..32].into()
}
fn token(after: &str, binding: &str) -> String {
    let data = encode(&BTreeMap::from([("a", after), ("b", binding)]));
    format!("v1.{}", URL_SAFE_NO_PAD.encode(data))
}
fn cursor(s: &str, binding: &str) -> Result<String> {
    if s.len() > 1024 {
        return Err(bad_token().into());
    }
    let raw = s.strip_prefix("v1.").ok_or_else(bad_token)?;
    let codec = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        GeneralPurposeConfig::new()
            .with_decode_padding_mode(base64::engine::DecodePaddingMode::RequireNone)
            .with_decode_allow_trailing_bits(true),
    );
    let bytes = codec
        .decode(raw.replace(['\r', '\n'], ""))
        .map_err(|_| bad_token())?;
    let mut fields: BTreeMap<String, Option<String>> =
        serde_json::from_slice(&bytes).map_err(|_| bad_token())?;
    if fields.len() != 2 || fields.remove("b").flatten().as_deref() != Some(binding) {
        return Err(bad_token().into());
    }
    Ok(fields
        .remove("a")
        .ok_or_else(bad_token)?
        .unwrap_or_default())
}
fn page(key: &str, data: &impl Serialize, next: Option<String>) -> Result<String> {
    let prefix = next
        .map(|s| format!(r#""NextToken":{},"#, encode(&s)))
        .unwrap_or_default();
    Ok(format!(r#"{{{prefix}"{key}":{}}}"#, document(data)?))
}

pub(super) fn plans(tx: &Transaction<'_>, region: &str, q: &Request) -> Result<String> {
    let keys: Vec<_> = q.sources.iter().map(key).collect();
    let mut filter = region.to_owned();
    for name in &q.names {
        filter.push_str("\0name\0");
        filter.push_str(name)
    }
    for k in &keys {
        filter.push_str("\0source\0");
        filter.push_str(k)
    }
    let binding = binding(&filter);
    let after = if q.token.is_empty() {
        String::new()
    } else {
        cursor(&q.token, &binding)?
    };
    let mut statement=tx.prepare("SELECT name,source_key,source,created,status_start FROM aws_autoscaling_plans WHERE region=? AND name>? ORDER BY name")?;
    let mut rows = statement.query([region, &after])?;
    let mut result: Vec<Plan> = Vec::new();
    let mut next = None;
    while let Some(r) = rows.next()? {
        let name: String = r.get(0)?;
        let key: String = r.get(1)?;
        if !q.names.is_empty() && !q.names.contains(&name)
            || !keys.is_empty() && !keys.contains(&key)
        {
            continue;
        }
        if result.len() == q.limit {
            next = Some(token(
                &result.last().ok_or_else(internal)?.scaling_plan_name,
                &binding,
            ));
            break;
        }
        let source = serde_json::from_str(&r.get::<_, String>(2)?)?;
        let (items, resources) = read(tx, region, &name)?;
        let problems = resources.iter().any(|r| r.scaling_status_code != "Active");
        result.push(Plan {
            scaling_plan_name: name,
            scaling_plan_version: 1,
            application_source: source,
            scaling_instructions: items,
            status_code: if problems {
                "ActiveWithProblems"
            } else {
                "Active"
            },
            status_message: if problems { plans::PROBLEMS } else { "" },
            status_start_time: r.get::<_, i64>(4)? as f64 / 1000.,
            creation_time: r.get::<_, i64>(3)? as f64 / 1000.,
        });
    }
    page("ScalingPlans", &result, next)
}
pub(super) fn resources(tx: &Transaction<'_>, region: &str, q: &Request) -> Result<String> {
    let name = q.name.as_str();
    let generation: String = tx
        .query_row(
            "SELECT generation FROM aws_autoscaling_plans WHERE region=? AND name=?",
            [region, name],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| invalid(format!("Scaling plan {name} does not exist.")))?;
    let binding = binding(&format!("{region}\0{name}\0{generation}"));
    let mut start = 0;
    if !q.token.is_empty() {
        let raw = cursor(&q.token, &binding)?;
        start = raw
            .parse::<usize>()
            .ok()
            .filter(|n| *n > 0 && *n <= i64::MAX as usize && n.to_string() == raw)
            .ok_or_else(bad_token)?;
    }
    let (_, resources) = read(tx, region, name)?;
    start = start.min(resources.len());
    let end = (start + q.limit).min(resources.len());
    let next = (end < resources.len()).then(|| token(&end.to_string(), &binding));
    page("ScalingPlanResources", &&resources[start..end], next)
}
