//! Regional AWS WAFv2 statement validation, capacity and request decisions.
//! The service supplies a detector and counts for the completed time slots.
//! https://docs.aws.amazon.com/waf/latest/APIReference/API_Statement.html
use alloc::{boxed::Box, string::String, vec::Vec};
use serde::{Deserialize, Deserializer, Serialize};

mod evaluate;
#[cfg(test)]
mod tests;
mod validate;

pub use evaluate::{Decision, Traffic};
pub use validate::{Failure, arn, name, uuid};

pub const RATE_SLOT: i64 = 10;
pub const RATE_ADDRESSES: i64 = 10_000;
pub const MAX_WINDOW: i64 = 600;
const DEFAULT_WINDOW: i64 = 300;

impl RateBased {
    /// The current slot accumulates requests but does not affect its own verdict.
    pub fn slots(&self, present: i64) -> (i64, i64) {
        (
            present - self.evaluation_window_sec.unwrap_or(DEFAULT_WINDOW) / RATE_SLOT,
            present - 1,
        )
    }
}

// Native optional fields may be absent but may not be explicitly null.
fn present<'de, D: Deserializer<'de>, T: Deserialize<'de>>(de: D) -> Result<Option<T>, D::Error> {
    T::deserialize(de).map(Some)
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Empty {}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Action {
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub allow: Option<Empty>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub block: Option<Empty>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub count: Option<Empty>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Visibility {
    pub sampled_requests_enabled: bool,
    pub cloud_watch_metrics_enabled: bool,
    pub metric_name: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Transformation {
    pub priority: i64,
    pub r#type: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Body {
    pub oversize_handling: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Field {
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub uri_path: Option<Empty>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub body: Option<Body>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct ByteMatch {
    pub search_string: String,
    pub field_to_match: Field,
    pub positional_constraint: String,
    pub text_transformations: Vec<Transformation>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct SqliMatch {
    pub field_to_match: Field,
    pub text_transformations: Vec<Transformation>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sensitivity_level: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct And {
    pub statements: Vec<Statement>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct RateBased {
    pub limit: i64,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub evaluation_window_sec: Option<i64>,
    pub aggregate_key_type: String,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub scope_down_statement: Option<Box<Statement>>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Statement {
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub and_statement: Option<And>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub byte_match_statement: Option<ByteMatch>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub rate_based_statement: Option<RateBased>,
    #[serde(
        default,
        deserialize_with = "present",
        skip_serializing_if = "Option::is_none"
    )]
    pub sqli_match_statement: Option<SqliMatch>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Rule {
    pub name: String,
    pub priority: i64,
    pub statement: Statement,
    pub action: Action,
    pub visibility_config: Visibility,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Tag {
    pub key: String,
    pub value: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct WebAcl {
    #[serde(skip)]
    pub tags: Vec<Tag>,
    pub name: String,
    pub id: String,
    #[serde(rename = "ARN")]
    pub arn: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    pub default_action: Action,
    pub rules: Vec<Rule>,
    pub visibility_config: Visibility,
    pub capacity: i64,
}

pub const TARGET: &str = "AWSWAF_20190729.";
pub fn matches(target: &[u8], service: &[u8], authorization: &str) -> bool {
    target.starts_with(TARGET.as_bytes())
        || service == b"wafv2"
        || authorization
            .split_once("Credential=")
            .is_some_and(|(_, scope)| {
                let mut parts = scope.split('/');
                parts.nth(3) == Some("wafv2") && parts.next().is_some()
            })
}
