//! The stored form of the resources. Their JSON leaves out what is not set.
use alloc::{
    collections::BTreeMap,
    string::{String, ToString},
    vec::Vec,
};
use serde::{Deserialize, Deserializer, Serialize, Serializer};

fn is_zero(number: &i64) -> bool {
    *number == 0
}

#[derive(Clone, Debug, Serialize)]
#[serde(untagged)]
pub enum Resource {
    Service(Service),
    Origin(Origin),
    Keyset(Keyset),
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Service {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    pub routing: Routing,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Routing {
    pub host_rules: Vec<HostRule>,
    pub path_matchers: Vec<PathMatcher>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct HostRule {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    pub hosts: Vec<String>,
    pub path_matcher: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct PathMatcher {
    pub name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    pub route_rules: Vec<RouteRule>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct RouteRule {
    #[serde(serialize_with = "text", deserialize_with = "number")]
    pub priority: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    pub match_rules: Vec<MatchRule>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub route_methods: Option<RouteMethods>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub header_action: Option<HeaderAction>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub route_action: Option<RouteAction>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub origin: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub url_redirect: Option<UrlRedirect>,
}

/// Protobuf JSON writes a 64-bit integer as a text.
fn text<S: Serializer>(number: &i64, out: S) -> Result<S::Ok, S::Error> {
    out.serialize_str(&number.to_string())
}

fn number<'de, D: Deserializer<'de>>(from: D) -> Result<i64, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Written {
        Number(i64),
        Text(String),
    }
    match Written::deserialize(from)? {
        Written::Number(number) => Ok(number),
        Written::Text(text) => text.parse().map_err(serde::de::Error::custom),
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct MatchRule {
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub ignore_case: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub header_matches: Vec<HeaderMatch>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub query_parameter_matches: Vec<QueryMatch>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub prefix_match: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub full_path_match: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path_template_match: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct HeaderMatch {
    pub header_name: String,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub invert_match: bool,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub present_match: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub exact_match: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub prefix_match: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub suffix_match: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct QueryMatch {
    pub name: String,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub present_match: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub exact_match: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct RouteMethods {
    pub allowed_methods: Vec<String>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct HeaderAction {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub request_headers_to_add: Vec<AddHeader>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub response_headers_to_add: Vec<AddHeader>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub request_headers_to_remove: Vec<RemoveHeader>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub response_headers_to_remove: Vec<RemoveHeader>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct AddHeader {
    pub header_name: String,
    pub header_value: String,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub replace: bool,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct RemoveHeader {
    pub header_name: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct RouteAction {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cdn_policy: Option<CdnPolicy>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub url_rewrite: Option<UrlRewrite>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct UrlRewrite {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path_prefix_rewrite: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path_template_rewrite: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct UrlRedirect {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub host_redirect: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path_redirect: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub prefix_redirect: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub redirect_response_code: String,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub strip_query: bool,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct CdnPolicy {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub cache_mode: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub client_ttl: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub default_ttl: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub max_ttl: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cache_key_policy: Option<CacheKeyPolicy>,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub negative_caching: bool,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub negative_caching_policy: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub signed_request_mode: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub signed_request_keyset: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub signed_request_maximum_expiration_ttl: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct CacheKeyPolicy {
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub include_protocol: bool,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub exclude_query_string: bool,
    #[serde(skip_serializing_if = "core::ops::Not::not")]
    pub exclude_host: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub included_query_parameters: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub excluded_query_parameters: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub included_header_names: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub included_cookie_names: Vec<String>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Origin {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    pub origin_address: String,
    #[serde(skip_serializing_if = "is_zero")]
    pub max_attempts: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub failover_origin: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub retry_conditions: Vec<String>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Keyset {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    pub public_keys: Vec<PublicKey>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default)]
pub struct PublicKey {
    pub id: String,
    pub value: String,
}

impl RouteRule {
    pub fn policy(&self) -> Option<&CdnPolicy> {
        self.route_action.as_ref()?.cdn_policy.as_ref()
    }
}

impl Origin {
    /// The bucket that the origin addresses, if it is one.
    pub fn bucket(&self) -> Option<&str> {
        self.origin_address
            .strip_prefix("gs://")
            .or_else(|| self.origin_address.strip_suffix(".storage.googleapis.com"))
    }

    /// Whether an answer with this status, or none, makes another attempt.
    pub fn retries(&self, status: Option<u16>) -> bool {
        if self.retry_conditions.is_empty() {
            return status.is_none();
        }
        self.retry_conditions
            .iter()
            .any(|condition| match (condition.as_str(), status) {
                ("CONNECT_FAILURE", status) => status.is_none(),
                ("HTTP_5XX", Some(status)) => status >= 500,
                ("GATEWAY_ERROR", Some(status)) => (502..=504).contains(&status),
                ("RETRIABLE_4XX", Some(status)) => matches!(status, 409 | 429),
                ("NOT_FOUND", Some(status)) => status == 404,
                ("FORBIDDEN", Some(status)) => status == 403,
                _ => false,
            })
    }
}
