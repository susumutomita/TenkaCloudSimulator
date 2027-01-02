//! The supported part of AWS::ApiGateway::Method.
use super::{
    document::decode,
    error::{Error, Result, refuse},
    json::{self, Html},
    seal::SEAL_PROPERTY,
    template::Template,
    types::*,
    value::{Fields, is, is_null, string},
};
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::{Object, Value};

/// Bounds the writes and the rollback for each list of responses.
pub const METHOD_RESPONSE_LIMIT: usize = 16;
const METHOD_SIZE: usize = 64 << 10;
const MAP_LIMIT: usize = 64;
/// The callback includes the topic ARN, the seal, resolved IDs and possibly quoted
/// booleans, so its limit is not the one of the template.
const CALLBACK_SIZE: usize = 2 * METHOD_SIZE;

/// The fields have the names and the types of the calls that apply the method and its
/// responses.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Method {
    pub rest_api_id: String,
    pub resource_id: String,
    pub http_method: String,
    pub authorization_type: String,
    pub api_key_required: bool,
    pub method_responses: Vec<MethodResponse>,
    pub integration: MethodIntegration,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct MethodResponse {
    pub status_code: String,
    pub response_models: BTreeMap<String, String>,
    pub response_parameters: BTreeMap<String, bool>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct MethodIntegration {
    /// The type of the integration.
    pub kind: String,
    pub passthrough_behavior: String,
    pub request_templates: BTreeMap<String, String>,
    pub integration_responses: Vec<IntegrationResponse>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct IntegrationResponse {
    pub status_code: String,
    pub selection_pattern: String,
    pub content_handling: String,
    pub response_parameters: BTreeMap<String, String>,
    pub response_templates: BTreeMap<String, String>,
}

pub(super) const OWN_RESPONSES: &str = "MethodResponses";
pub(super) const INTEGRATION_RESPONSES: &str = "IntegrationResponses";

const VERBS: [&str; 8] = [
    "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "ANY",
];

/// An ID that a service gave to a resource.
pub(super) fn is_id(text: &str) -> bool {
    let allowed = |byte: u8| byte.is_ascii_alphanumeric() || byte == b'_' || byte == b'-';
    (1..=128).contains(&text.len()) && text.bytes().all(allowed)
}

pub(super) fn is_verb(text: &str) -> bool {
    VERBS.contains(&text)
}

/// Recognizes a literal HTTP status in the template or the REST response.
pub fn is_method_status(code: &str) -> bool {
    matches!(code.as_bytes(), [b'1'..=b'5', b'0'..=b'9', b'0'..=b'9'])
}

impl Template {
    /// Reads a method of the template. Both references stay for CloudFormation: a
    /// replacement of the path must change the physical ID in the next callback.
    pub(super) fn method(&self, properties: &Object) -> Result<Method> {
        let referred = |value: &Value| {
            let call = value.object().filter(|call| call.len() == 1);
            call.map_or_else(String::new, |call| call.at("Ref").text().to_owned())
        };
        let api = referred(properties.at("RestApiId"));
        let path = referred(properties.at("ResourceId"));
        let parent = self.resource(&path).at("Properties").at("RestApiId");
        if api.is_empty()
            || path.is_empty()
            || self.kind(&api) != REST_API
            || self.kind(&path) != PATH_TYPE
            || referred(parent) != api
        {
            return refuse(
                "RestApiId and ResourceId must refer to an API and one of its resources in this stack",
            );
        }
        let mut text = String::new();
        json::write_object(properties, Html::Escape, &mut text);
        if text.len() > METHOD_SIZE {
            return refuse("the method exceeds 64 KiB");
        }
        read_method(properties, api, path, false)
    }
}

/// Checks the resolved properties of an already authenticated callback. Only the
/// template step may introduce ServiceToken and the seal.
pub fn parse_method(data: &[u8]) -> Result<Method> {
    if data.len() > CALLBACK_SIZE || json::parse(data).is_none() {
        return refuse("invalid or oversized API method properties");
    }
    let mut properties = decode(data)?;
    for name in ["ServiceToken", SEAL_PROPERTY] {
        match properties.remove(name) {
            None | Some(Value::String(_)) => {}
            Some(_) => return refuse("invalid custom resource marker"),
        }
    }
    let id = |name: &str| Some(properties.at(name).text()).filter(|id| is_id(id));
    let (Some(api), Some(path)) = (id("RestApiId"), id("ResourceId")) else {
        return refuse("invalid resolved RestApiId or ResourceId");
    };
    read_method(&properties, api.to_owned(), path.to_owned(), true)
}

/// A custom resource would otherwise silently ignore misspellings and properties that
/// require a different integration or authorization scheme.
fn check_names(properties: &Object, known: &[&str]) -> Result {
    let wrong =
        |(name, value): &(&String, &Value)| is_null(value) || !known.contains(&name.as_str());
    match properties.iter().find(wrong) {
        Some((name, _)) => refuse(format!("invalid or unsupported API method property {name}")),
        None => Ok(()),
    }
}

/// The emulator can pass a boolean through a custom resource as text.
fn flag(value: &Value, resolved: bool) -> Option<bool> {
    match value {
        Value::Bool(value) => Some(*value),
        Value::String(text) if resolved => text.parse().ok(),
        _ => None,
    }
}

fn text(value: &Value) -> Option<String> {
    string(value).map(Into::into)
}

fn mappings<T>(value: &Value, parse: impl Fn(&Value) -> Option<T>) -> Result<BTreeMap<String, T>> {
    if is_null(value) {
        return Ok(BTreeMap::new());
    }
    let Some(members) = value.object().filter(|members| members.len() <= MAP_LIMIT) else {
        return refuse("an API method map needs at most 64 entries");
    };
    let mut found = BTreeMap::new();
    for (name, value) in members {
        if name.is_empty() || name == "Ref" || name.starts_with("Fn::") {
            return refuse("API method mappings need literal keys");
        }
        match parse(value) {
            Some(value) => found.insert(name.clone(), value),
            None => return refuse("invalid value in API method mappings"),
        };
    }
    Ok(found)
}

/// Reads a list of responses. Each one has a code of its own.
fn responses<T>(
    value: &Value,
    mut read: impl FnMut(&str, &Object) -> Result<T>,
) -> Result<Vec<(String, T)>> {
    let items = match value {
        Value::Null => return Ok(Vec::new()),
        Value::Array(items) if items.len() <= METHOD_RESPONSE_LIMIT => items,
        _ => return refuse("an API response list needs at most 16 entries"),
    };
    let mut found = Vec::<(String, T)>::new();
    for item in items {
        let code = item.at("StatusCode").text();
        if !is_method_status(code) || found.iter().any(|(seen, _)| seen == code) {
            return refuse("each response needs a unique StatusCode string from 100 to 599");
        }
        found.push((code.into(), read(code, item.fields())?));
    }
    Ok(found)
}

fn read_method(
    properties: &Object,
    rest_api_id: String,
    resource_id: String,
    resolved: bool,
) -> Result<Method> {
    let known = [
        "RestApiId",
        "ResourceId",
        "HttpMethod",
        "AuthorizationType",
        "ApiKeyRequired",
        OWN_RESPONSES,
        "Integration",
    ];
    check_names(properties, &known)?;
    let verb = properties.at("HttpMethod").text();
    if !is_verb(verb) || !is(properties.at("AuthorizationType"), "NONE") {
        return refuse("the method needs a literal HttpMethod and AuthorizationType NONE");
    }
    let api_key_required = match properties.at("ApiKeyRequired") {
        Value::Null => false,
        value => flag(value, resolved)
            .ok_or_else(|| Error::Text("ApiKeyRequired must be a boolean".into()))?,
    };
    let integration = properties.at("Integration").fields();
    let known = [
        "Type",
        "PassthroughBehavior",
        "RequestTemplates",
        INTEGRATION_RESPONSES,
    ];
    check_names(integration, &known)?;
    if !is(integration.at("Type"), "MOCK") {
        return refuse("the method needs an integration of type MOCK");
    }
    let mapping = request_mapping(integration)?;
    let (method_responses, integration_responses) = read_responses(
        properties.at(OWN_RESPONSES),
        integration.at(INTEGRATION_RESPONSES),
        resolved,
        false,
    )?;
    Ok(Method {
        rest_api_id,
        resource_id,
        http_method: verb.into(),
        authorization_type: "NONE".into(),
        api_key_required,
        method_responses,
        integration: MethodIntegration {
            integration_responses,
            ..mapping
        },
    })
}

pub(super) fn request_mapping(integration: &Object) -> Result<MethodIntegration> {
    let behavior = match integration.at("PassthroughBehavior") {
        Value::Null => "WHEN_NO_MATCH",
        value => value.text(),
    };
    if !["WHEN_NO_MATCH", "WHEN_NO_TEMPLATES", "NEVER"].contains(&behavior) {
        return refuse("invalid integration PassthroughBehavior");
    }
    Ok(MethodIntegration {
        kind: integration.at("Type").text().into(),
        passthrough_behavior: behavior.into(),
        request_templates: mappings(integration.at("RequestTemplates"), text)?,
        integration_responses: Vec::new(),
    })
}

/// Reads both lists of the responses of a method. Only some callers support the
/// ContentHandling of a response of the integration.
pub(super) fn read_responses(
    of_method: &Value,
    of_integration: &Value,
    resolved: bool,
    handles_content: bool,
) -> Result<(Vec<MethodResponse>, Vec<IntegrationResponse>)> {
    let declared = responses(of_method, |code, item| {
        check_names(
            item,
            &["StatusCode", "ResponseModels", "ResponseParameters"],
        )?;
        Ok(MethodResponse {
            status_code: code.into(),
            response_models: mappings(item.at("ResponseModels"), text)?,
            response_parameters: mappings(item.at("ResponseParameters"), |value| {
                flag(value, resolved)
            })?,
        })
    })?;
    let mut known = vec![
        "StatusCode",
        "SelectionPattern",
        "ResponseParameters",
        "ResponseTemplates",
    ];
    if handles_content {
        known.push("ContentHandling");
    }
    let integrations = responses(of_integration, |code, item| {
        check_names(item, &known)?;
        if !declared.iter().any(|(declared, _)| declared == code) {
            return refuse("each integration response needs a matching method response");
        }
        let optional = |name: &str| match item.at(name) {
            Value::Null => Ok(String::new()),
            Value::String(text) => Ok(text.clone()),
            _ => refuse(format!("{name} must be a string")),
        };
        Ok(IntegrationResponse {
            status_code: code.into(),
            selection_pattern: optional("SelectionPattern")?,
            content_handling: optional("ContentHandling")?,
            response_parameters: mappings(item.at("ResponseParameters"), text)?,
            response_templates: mappings(item.at("ResponseTemplates"), text)?,
        })
    })?;
    let second = |(_, response)| response;
    Ok((
        declared.into_iter().map(second).collect(),
        integrations
            .into_iter()
            .map(|(_, response)| response)
            .collect(),
    ))
}
