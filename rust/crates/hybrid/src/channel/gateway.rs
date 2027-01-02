//! The methods of a REST API in the emulator: what they have, and the calls that lead
//! from one state to another.
mod change;
mod deployments;
mod method;
mod responses;

use crate::{
    channel::read::{flag, members, text},
    provision::{
        IntegrationResponse, METHOD_RESPONSE_LIMIT, Method as Gateway, MethodIntegration,
        MethodResponse, is_method_status,
    },
};
use http::Method;
use serde_json::{Value, json};
use std::collections::BTreeMap;

/// CloudFormation identifies a method by the API, the resource and the HTTP verb. With
/// this address in the physical ID, CloudFormation can end the old method of a
/// replacement without deleting the one at the new path.
pub fn path(method: &Gateway) -> String {
    format!(
        "/restapis/{}/resources/{}/methods/{}",
        method.rest_api_id, method.resource_id, method.http_method
    )
}

pub fn arn(region: &str, method: &Gateway) -> String {
    format!("arn:aws:apigateway:{region}::{}", path(method))
}

/// What GetMethod tells: maps by status, where the template has lists. Only the
/// settings that Tenka sets are used to plan a change.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct State {
    pub http_method: String,
    pub authorization_type: String,
    pub api_key_required: bool,
    pub responses: BTreeMap<String, MethodResponse>,
    /// Without its responses.
    pub mapping: MethodIntegration,
    pub integration: BTreeMap<String, IntegrationResponse>,
}

impl State {
    pub fn desired(method: &Gateway) -> Self {
        let mapping = MethodIntegration {
            integration_responses: Vec::new(),
            ..method.integration.clone()
        };
        let state = Self {
            http_method: method.http_method.clone(),
            authorization_type: method.authorization_type.clone(),
            api_key_required: method.api_key_required,
            mapping,
            ..Self::default()
        };
        state.with_responses(
            &method.method_responses,
            &method.integration.integration_responses,
        )
    }

    /// The state of a method after a change of its responses.
    #[must_use]
    pub fn with_responses(
        mut self,
        method: &[MethodResponse],
        integration: &[IntegrationResponse],
    ) -> Self {
        let key = |code: &String| code.clone();
        self.responses = method
            .iter()
            .map(|one| (key(&one.status_code), one.clone()))
            .collect();
        self.integration = integration
            .iter()
            .map(|one| (key(&one.status_code), one.clone()))
            .collect();
        self
    }

    /// Reads an answer to GetMethod. There is none if it does not match what Tenka
    /// supports.
    pub fn read(answer: &[u8], verb: &str) -> Option<Self> {
        let answer: Value = serde_json::from_slice(answer).ok()?;
        let integration = &answer["methodIntegration"];
        let state = Self {
            http_method: text(&answer["httpMethod"])?,
            authorization_type: text(&answer["authorizationType"])?,
            api_key_required: flag(&answer["apiKeyRequired"])?,
            responses: by_status(&answer["methodResponses"], |one| {
                Some(MethodResponse {
                    status_code: text(&one["statusCode"])?,
                    response_models: members(&one["responseModels"], text)?,
                    response_parameters: members(&one["responseParameters"], flag)?,
                })
            })?,
            mapping: MethodIntegration {
                kind: text(&integration["type"])?,
                passthrough_behavior: text(&integration["passthroughBehavior"])?,
                request_templates: members(&integration["requestTemplates"], text)?,
                integration_responses: Vec::new(),
            },
            integration: by_status(&integration["integrationResponses"], |one| {
                Some(IntegrationResponse {
                    status_code: text(&one["statusCode"])?,
                    selection_pattern: text(&one["selectionPattern"])?,
                    content_handling: text(&one["contentHandling"])?,
                    response_parameters: members(&one["responseParameters"], text)?,
                    response_templates: members(&one["responseTemplates"], text)?,
                })
            })?,
        };
        let own = |(key, one): (&String, &MethodResponse)| *key == one.status_code;
        let inner = |(key, one): (&String, &IntegrationResponse)| *key == one.status_code;
        let sound = state.http_method == verb
            && state.responses.iter().all(own)
            && state.integration.iter().all(inner);
        sound.then_some(state)
    }
}

fn by_status<T>(value: &Value, read: impl Fn(&Value) -> Option<T>) -> Option<BTreeMap<String, T>> {
    let found = members(value, read)?;
    let known =
        found.len() <= METHOD_RESPONSE_LIMIT && found.keys().all(|key| is_method_status(key));
    known.then_some(found)
}

/// One write of a change.
#[derive(Clone, Debug, PartialEq)]
pub struct Write {
    pub operation: &'static str,
    pub verb: Method,
    pub suffix: String,
    pub input: Option<Value>,
}

impl Write {
    fn new(operation: &'static str, verb: Method, suffix: impl Into<String>) -> Self {
        Self {
            operation,
            verb,
            suffix: suffix.into(),
            input: None,
        }
    }

    fn of(mut self, input: Value) -> Self {
        self.input = Some(input);
        self
    }

    /// The name in a policy.
    pub fn action(&self) -> &'static str {
        match self.verb {
            Method::DELETE => "apigateway:DELETE",
            Method::PATCH => "apigateway:PATCH",
            Method::POST => "apigateway:POST",
            Method::PUT => "apigateway:PUT",
            _ => "apigateway:GET",
        }
    }
}

/// The writes that lead from one state to another.
pub type Plan = fn(Option<&State>, Option<&State>) -> Vec<Write>;

/// The writes for a whole method, also those that restore the responses of an
/// integration. The provider refuses a second PutMethodResponse, and PutIntegration
/// resets all responses of the integration.
pub fn whole(before: Option<&State>, after: Option<&State>) -> Vec<Write> {
    let Some(after) = after else {
        let ends = before.map(|_| Write::new("DeleteMethod", Method::DELETE, ""));
        return ends.into_iter().collect();
    };
    let none = State::default();
    let mut writes = Vec::new();
    match before {
        None => writes.push(Write::new("PutMethod", Method::PUT, "").of(json!({
            "authorizationType": after.authorization_type,
            "apiKeyRequired": after.api_key_required,
        }))),
        Some(before) if before.api_key_required != after.api_key_required => {
            let value = after.api_key_required.to_string();
            let change = json!({"op": "replace", "path": "/apiKeyRequired", "value": value});
            writes.push(
                Write::new("UpdateMethod", Method::PATCH, "")
                    .of(json!({"patchOperations": [change]})),
            );
        }
        Some(_) => {}
    }
    let before = before.unwrap_or(&none);
    let (dropped, put) = response_writes(&before.responses, &after.responses);
    writes.extend(dropped.into_iter().chain(put));
    if before.mapping == after.mapping && before.integration == after.integration {
        return writes;
    }
    let mut input = json!({
        "type": after.mapping.kind,
        "passthroughBehavior": after.mapping.passthrough_behavior,
    });
    if !after.mapping.request_templates.is_empty() {
        input["requestTemplates"] = json!(after.mapping.request_templates);
    }
    writes.push(Write::new("PutIntegration", Method::PUT, "/integration").of(input));
    writes.extend(integration_writes(&BTreeMap::new(), &after.integration).1);
    writes
}

/// The writes for the responses and the request mapping of a method. An integration
/// response needs its method response, so it goes first and comes last.
pub fn response_plan(before: Option<&State>, after: Option<&State>) -> Vec<Write> {
    let none = State::default();
    let (before, after) = (before.unwrap_or(&none), after.unwrap_or(&none));
    let (dropped, put) = response_writes(&before.responses, &after.responses);
    let (first, last) = integration_writes(&before.integration, &after.integration);
    mapping_patch(&before.mapping, &after.mapping)
        .into_iter()
        .chain(first)
        .chain(dropped)
        .chain(put)
        .chain(last)
        .collect()
}

/// UpdateIntegration keeps the responses. A key of its map is a JSON Pointer token.
fn mapping_patch(before: &MethodIntegration, after: &MethodIntegration) -> Option<Write> {
    let path = |key: &str| {
        let key = key.replace('~', "~0").replace('/', "~1");
        format!("/requestTemplates/{key}")
    };
    let (had, wanted) = (&before.request_templates, &after.request_templates);
    let mut operations = Vec::new();
    let behavior = &after.passthrough_behavior;
    if before.passthrough_behavior != *behavior {
        operations
            .push(json!({"op": "replace", "path": "/passthroughBehavior", "value": behavior}));
    }
    for key in had.keys().filter(|key| !wanted.contains_key(*key)) {
        operations.push(json!({"op": "remove", "path": path(key)}));
    }
    for (key, value) in wanted {
        let op = match had.get(key) {
            Some(prior) if prior == value => continue,
            Some(_) => "replace",
            None => "add",
        };
        operations.push(json!({"op": op, "path": path(key), "value": value}));
    }
    (!operations.is_empty()).then(|| {
        Write::new("UpdateIntegration", Method::PATCH, "/integration")
            .of(json!({"patchOperations": operations}))
    })
}

/// The deletions of the responses that differ, and the writes of the new ones. Nothing
/// overwrites a response of a method, so one that changes is deleted first.
fn differing<T: PartialEq>(
    before: &BTreeMap<String, T>,
    after: &BTreeMap<String, T>,
    [delete, put]: [&'static str; 2],
    suffix: &str,
    input: impl Fn(&T) -> Value,
) -> (Vec<Write>, Vec<Write>) {
    let changed = |code: &&String| before.get(*code) != after.get(*code);
    let dropped = before.keys().filter(changed);
    let dropped = dropped.map(|code| Write::new(delete, Method::DELETE, format!("{suffix}{code}")));
    let added = after.iter().filter(|(code, _)| changed(code));
    let added = added
        .map(|(code, one)| Write::new(put, Method::PUT, format!("{suffix}{code}")).of(input(one)));
    (dropped.collect(), added.collect())
}

fn response_writes(
    before: &BTreeMap<String, MethodResponse>,
    after: &BTreeMap<String, MethodResponse>,
) -> (Vec<Write>, Vec<Write>) {
    let names = ["DeleteMethodResponse", "PutMethodResponse"];
    differing(before, after, names, "/responses/", |one| {
        stated([
            ("responseModels", json!(one.response_models)),
            ("responseParameters", json!(one.response_parameters)),
        ])
    })
}

fn integration_writes(
    before: &BTreeMap<String, IntegrationResponse>,
    after: &BTreeMap<String, IntegrationResponse>,
) -> (Vec<Write>, Vec<Write>) {
    let names = ["DeleteIntegrationResponse", "PutIntegrationResponse"];
    differing(before, after, names, "/integration/responses/", |one| {
        stated([
            ("selectionPattern", json!(one.selection_pattern)),
            ("contentHandling", json!(one.content_handling)),
            ("responseParameters", json!(one.response_parameters)),
            ("responseTemplates", json!(one.response_templates)),
        ])
    })
}

/// The members that say something.
fn stated<const N: usize>(all: [(&str, Value); N]) -> Value {
    let silent = |value: &Value| match value {
        Value::String(text) => text.is_empty(),
        Value::Object(map) => map.is_empty(),
        _ => false,
    };
    let kept = all.into_iter().filter(|(_, value)| !silent(value));
    Value::Object(kept.map(|(name, value)| (name.to_owned(), value)).collect())
}
