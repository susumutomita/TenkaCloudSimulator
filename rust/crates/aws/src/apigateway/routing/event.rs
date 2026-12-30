// SPDX-License-Identifier: MIT
// Historical notice for the replaced Kumo adaptations: Copyright (c) 2025 sivchari.
// See third_party/KUMO-LICENSE.txt and third_party/kumo-apigateway.json.
//! AWS REST v1 proxy payload. Only application headers cross the boundary.
//! https://docs.aws.amazon.com/apigateway/latest/developerguide/set-up-lambda-proxy-integrations.html
use super::{Error, Input, Result, Route, Target, query_pair, rules, too_many};
use crate::parameters::wire::encode;
use percent_encoding::percent_decode_str;
use serde_json::json;
use std::{
    collections::BTreeMap,
    sync::atomic::{AtomicU64, Ordering},
};

type Values = BTreeMap<String, Vec<String>>;
fn last(values: &Values) -> BTreeMap<&str, &str> {
    values
        .iter()
        .filter_map(|(k, v)| Some((k.as_str(), v.last()?.as_str())))
        .collect()
}
fn decode(raw: &str) -> Option<String> {
    percent_decode_str(&raw.replace('+', " "))
        .decode_utf8()
        .ok()
        .map(|s| s.into_owned())
}
fn query(raw: &str) -> Option<Values> {
    if too_many(raw) {
        return None;
    }
    let mut values = Values::new();
    for pair in raw.split('&').filter(|s| !s.is_empty()) {
        let (k, v) = query_pair(pair)?;
        values.entry(decode(k)?).or_default().push(decode(v)?);
    }
    Some(values)
}
fn headers(r: &Input) -> Option<Values> {
    let mut values = Values::new();
    for (name, raw) in r.headers() {
        let value = std::str::from_utf8(raw.as_bytes()).ok()?;
        let key = name.as_str();
        // Go net/http moves these transport attributes out of Header.
        if !matches!(key, "host" | "transfer-encoding" | "trailer")
            && rules::application_header(key, value)
        {
            values.entry(key.into()).or_default().push(value.into());
        }
    }
    Some(values)
}

fn build(r: &Input, t: &Target, route: &Route, sequence: u64) -> Option<Vec<u8>> {
    if r.body().len() > rules::EVENT_LIMIT
        || route.api.id.is_empty()
        || route.stage.stage_name.is_empty()
        || !route.resource.path.starts_with('/')
        || !t.path.starts_with('/')
        || percent_decode_str(r.uri().path()).decode_utf8().is_err()
    {
        return None;
    }
    let body = std::str::from_utf8(r.body()).ok()?;
    let headers = headers(r)?;
    let query = query(r.uri().query().unwrap_or_default())?;
    let path = &route.path_parameters;
    let variables = &route.stage.variables;
    let stage = &route.stage.stage_name;
    let method = r.method().as_str();
    let wire = json!({
        "resource":route.resource.path,"path":t.path,"httpMethod":method,
        "headers":last(&headers),"multiValueHeaders":headers,
        "queryStringParameters":(!query.is_empty()).then(||last(&query)),
        "multiValueQueryStringParameters":(!query.is_empty()).then_some(&query),
        "pathParameters":(!path.is_empty()).then_some(path),
        "stageVariables":(!variables.is_empty()).then_some(variables),
        "body":body,"isBase64Encoded":false,
        "requestContext":{
            "accountId":"000000000000","apiId":route.api.id,"stage":stage,
            "requestId":format!("TCSIMREST{sequence:016x}"),"resourcePath":route.resource.path,
            "httpMethod":method,"path":format!("/{stage}{}",t.path),
        }
    });
    let bytes = encode(&wire).into_bytes();
    (bytes.len() <= rules::EVENT_LIMIT).then_some(bytes)
}

pub(crate) fn event(r: &Input, t: &Target, route: &Route, sequence: &AtomicU64) -> Result<Vec<u8>> {
    let n = sequence.fetch_add(1, Ordering::Relaxed).wrapping_add(1);
    build(r, t, route, n).ok_or_else(|| {
        Error(
            "BadRequestException",
            "Invalid or oversized local REST request event.".into(),
        )
    })
}
