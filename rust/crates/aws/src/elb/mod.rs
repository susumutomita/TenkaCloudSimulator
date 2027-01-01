//! Local ELBv2 Query API. Admission, authorization, network dependencies and
//! target health transitions share a single SQLite transaction.
use crate::{roles::xml::escape, shared::wire::encode};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::{
    collections::{BTreeMap, BTreeSet},
    fmt::Write,
};
use tenka_sim_core::Host;
pub(crate) mod form;
pub(crate) mod instance;
mod query;
pub(crate) mod store;
mod tags;
#[cfg(test)]
mod tests;
mod xml;
pub use query::{handle, matches};
type Tags = BTreeMap<String, String>;
pub(crate) type Authorize<'a> = dyn FnMut(&str, &str) -> Result<()> + 'a;
pub(crate) type Result<T> = std::result::Result<T, Error>;
#[derive(Debug)]
pub(crate) struct Error {
    pub code: &'static str,
    pub message: String,
    pub status: u16,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
pub(crate) fn err(code: &'static str, msg: impl Into<String>) -> Error {
    Error {
        code,
        message: msg.into(),
        status: 400,
    }
}
pub(crate) fn internal() -> Error {
    Error {
        status: 500,
        ..err(
            "InternalFailure",
            "Simulator load balancing state operation failed.",
        )
    }
}
fn invalid(msg: impl Into<String>) -> Error {
    err("ValidationError", msg)
}
fn config(msg: impl Into<String>) -> Error {
    err("InvalidConfigurationRequest", msg)
}
fn denied(msg: impl Into<String>) -> Error {
    Error {
        status: 403,
        ..err("AccessDenied", msg)
    }
}
fn require(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(internal()) }
}
fn valid_text(s: &str) -> bool {
    !s.chars()
        .any(|c| c < ' ' || matches!(c, '\u{fffe}' | '\u{ffff}'))
}
fn quote(s: &str) -> &str {
    if s.len() > 256 || !valid_text(s) {
        "<invalid>"
    } else {
        s
    }
}
// Older Go placement documents can contain null slices.
fn nullable<'de, T: Deserialize<'de> + Default, D: serde::Deserializer<'de>>(
    d: D,
) -> std::result::Result<T, D::Error> {
    Ok(Option::<T>::deserialize(d)?.unwrap_or_default())
}
fn zero(n: &i64) -> bool {
    *n == 0
}
#[derive(Debug, Default, Clone, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct LoadBalancer {
    #[serde(rename = "Type", skip_serializing_if = "String::is_empty")]
    pub kind: String,
    #[serde(rename = "ARN")]
    pub arn: String,
    pub name: String,
    #[serde(rename = "ID")]
    pub id: String,
    pub region: String,
    pub scheme: String,
    #[serde(rename = "DNSName")]
    pub dns_name: String,
    pub created: String,
    #[serde(deserialize_with = "nullable")]
    pub subnets: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub security_groups: Vec<String>,
    #[serde(rename = "VPCID", skip_serializing_if = "String::is_empty")]
    pub vpc_id: String,
    #[serde(
        skip_serializing_if = "BTreeMap::is_empty",
        deserialize_with = "nullable"
    )]
    pub subnet_zones: Tags,
    #[serde(rename = "StackID", skip_serializing_if = "String::is_empty")]
    pub stack_id: String,
    #[serde(
        skip_serializing_if = "BTreeMap::is_empty",
        deserialize_with = "nullable"
    )]
    pub tags: Tags,
}
#[derive(Debug, Default, Clone, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Health {
    pub enabled: bool,
    pub path: String,
    pub matcher: String,
    pub interval: i64,
    pub timeout: i64,
    pub healthy: i64,
    pub unhealthy: i64,
}
#[derive(Debug, Default, Clone, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct TargetGroup {
    #[serde(rename = "ARN")]
    pub arn: String,
    pub name: String,
    #[serde(rename = "ID")]
    pub id: String,
    pub region: String,
    pub created: String,
    pub health: Health,
    #[serde(rename = "Type", skip_serializing_if = "String::is_empty")]
    pub kind: String,
    #[serde(rename = "VPCID", skip_serializing_if = "String::is_empty")]
    pub vpc_id: String,
    #[serde(skip_serializing_if = "zero")]
    pub port: i64,
    #[serde(
        skip_serializing_if = "BTreeMap::is_empty",
        deserialize_with = "nullable"
    )]
    pub tags: Tags,
    #[serde(skip)]
    pub load_balancer_arns: Vec<String>,
}
#[derive(Debug, Default, Clone, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Action {
    #[serde(rename = "Type")]
    pub kind: String,
    #[serde(rename = "TargetGroupARN")]
    pub target_group_arn: String,
    pub order: i64,
    pub weight: i64,
    pub fixed_status: String,
    pub fixed_content_type: String,
    pub fixed_body: String,
}
#[derive(Debug, Default, Clone, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Listener {
    #[serde(rename = "ARN")]
    pub arn: String,
    #[serde(rename = "LoadBalancerARN")]
    pub load_balancer_arn: String,
    pub region: String,
    pub protocol: String,
    pub port: i64,
    pub action: Action,
    #[serde(
        skip_serializing_if = "BTreeMap::is_empty",
        deserialize_with = "nullable"
    )]
    pub tags: Tags,
}
pub(crate) fn load_balancer_arn(region: &str, name: &str, id: &str, kind: &str) -> String {
    let category = if kind == "network" { "net" } else { "app" };
    format!(
        "arn:aws:elasticloadbalancing:{region}:000000000000:loadbalancer/{category}/{name}/{id}"
    )
}
pub(crate) fn target_group_arn(region: &str, name: &str, id: &str) -> String {
    format!("arn:aws:elasticloadbalancing:{region}:000000000000:targetgroup/{name}/{id}")
}
pub(crate) fn listener_arn(lb: &str, id: &str) -> String {
    format!("{}/{id}", lb.replacen(":loadbalancer/", ":listener/", 1))
}
pub(crate) fn dns_name(lb: &LoadBalancer) -> String {
    let n = lb
        .id
        .get(..8)
        .and_then(|s| u32::from_str_radix(s, 16).ok())
        .unwrap_or_default();
    let prefix = if lb.scheme == "internal" {
        "internal-"
    } else {
        ""
    };
    format!(
        "{prefix}{}-{n:010}.{}.elb.simulator.invalid",
        lb.name.to_ascii_lowercase(),
        lb.region
    )
}
fn hex(id: &str) -> bool {
    id.bytes()
        .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_uppercase())
}
fn name_chars(name: &str) -> bool {
    (1..=32).contains(&name.len()) && name.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'-')
}
fn valid_name(name: &str, lb: bool) -> Result<()> {
    if !name_chars(name)
        || name.starts_with('-')
        || name.ends_with('-')
        || lb && name.to_ascii_lowercase().starts_with("internal-")
    {
        return Err(invalid(
            "Names must be 1 to 32 alphanumeric characters or hyphens, must not begin or end with a hyphen, and load balancer names must not begin with internal-.",
        ));
    }
    Ok(())
}
fn arn_region<'a>(value: &'a str, kind: &str) -> Option<&'a str> {
    let (region, path) = value
        .strip_prefix("arn:aws:elasticloadbalancing:")?
        .split_once(":000000000000:")?;
    if !name_chars(region) || region.bytes().any(|b| b.is_ascii_uppercase()) {
        return None;
    }
    let parts = path.split('/').collect::<Vec<_>>();
    let id = |s: &str| s.len() == 16 && hex(s);
    let valid = match (kind, parts.as_slice()) {
        ("target group", ["targetgroup", n, i]) => name_chars(n) && id(i),
        ("listener", ["listener", "app" | "net", n, i, j]) => name_chars(n) && id(i) && id(j),
        ("Application Load Balancer", ["loadbalancer", "app", n, i]) => name_chars(n) && id(i),
        (
            "load balancer" | "load balancer, target group or listener",
            ["loadbalancer", "app" | "net", n, i],
        ) => name_chars(n) && id(i),
        _ => false,
    };
    valid.then_some(region)
}
pub(crate) fn arn(region: &str, value: &str, kind: &str) -> Result<()> {
    if arn_region(value, kind) == Some(region) {
        Ok(())
    } else {
        Err(invalid(format!(
            "'{}' is not a valid {kind} ARN in this region.",
            quote(value)
        )))
    }
}
pub(crate) fn function_name<'a>(region: &str, value: &'a str) -> Result<&'a str> {
    value
        .strip_prefix(&format!("arn:aws:lambda:{region}:000000000000:function:"))
        .filter(|s| {
            (1..=64).contains(&s.len())
                && s.bytes()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'-' | b'_'))
        })
        .ok_or_else(|| {
            err(
                "InvalidTarget",
                "Lambda targets must be unqualified local function ARNs in this region.",
            )
        })
}
pub(crate) fn instance_target(target: &str) -> Option<(&str, i64)> {
    let (id, port) = if let Some((id, raw)) = target.split_once(':') {
        let n = raw.parse::<u16>().ok()?;
        if n == 0 || n.to_string() != raw {
            return None;
        }
        (id, i64::from(n))
    } else {
        (target, 0)
    };
    let suffix = id.strip_prefix("i-")?;
    (suffix.len() == 17 && hex(suffix)).then_some((id, port))
}
pub(crate) fn target_key(target: &str, port: i64) -> String {
    if let Some((id, 0)) = instance_target(target) {
        format!("{id}:{port}")
    } else {
        target.into()
    }
}
#[cfg(all(feature = "python", not(target_family = "wasm")))]
mod codec;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
mod health;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
mod traffic;
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub use traffic::{Targets, traffic};
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub fn check_targets(targets: Targets<'_>, stopping: impl Fn() -> bool) {
    if traffic::sweep(targets, stopping).is_err() {
        targets
            .functions
            .host
            .log("Load balancer health checks could not be applied");
    }
}

pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("ELB capabilities")
}
