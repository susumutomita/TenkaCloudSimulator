//! AWS catalog success and exception envelopes. Projected members at the
//! outermost level use model names. Nested objects already use wire names.
use crate::{
    model::{Model, Operation},
    raw::{Raw, encode},
    xml,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderMap, HeaderName, HeaderValue, Response, StatusCode, header};
use std::collections::BTreeMap;

mod render;
pub(crate) use render::header as sprint;
#[cfg(test)]
mod tests;

type Fields = BTreeMap<String, Raw>;

pub fn content_type(model: Option<&Model>) -> &'static str {
    match model.map(|m| &m.metadata) {
        Some(m) if m.protocol == "json" => match m.json_version.as_deref() {
            Some("1.0") => "application/x-amz-json-1.0",
            _ => "application/x-amz-json-1.1",
        },
        _ => "application/json",
    }
}

fn query(model: &Model) -> bool {
    matches!(model.metadata.protocol.as_str(), "query" | "ec2")
}

fn status(code: u16) -> StatusCode {
    StatusCode::from_u16(code).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR)
}

fn media_type(endpoint: &str, value: &Raw) -> Option<&'static str> {
    let Raw::String(s) = value else {
        return None;
    };
    match s.as_str() {
        "application/octet-stream" => Some("application/octet-stream"),
        "application/json" => Some("application/json"),
        "application/zip" if endpoint == "tnb" => Some("application/zip"),
        "text/plain" if endpoint == "tnb" => Some("text/plain"),
        _ => None,
    }
}

/// Marks a header of the simulator among the members of a reply. No official
/// member starts with this sign.
pub(crate) const HEADER: &str = "$header ";

fn set_header(headers: &mut HeaderMap, key: &str, text: &str) {
    // net/http replaces embedded line endings and removes HTTP whitespace.
    let clean = text.replace(['\r', '\n'], " ");
    if let (Ok(k), Ok(v)) = (
        HeaderName::from_bytes(key.as_bytes()),
        HeaderValue::from_str(clean.trim_matches([' ', '\t'])),
    ) {
        headers.insert(k, v);
    }
}

/// Projected blobs are standard base64 strings. Decode them only for a raw
/// REST payload, leaving blobs inside JSON objects in their projected form.
pub fn output(
    model: &Model,
    name: &str,
    op: &Operation,
    output: &Fields,
    id: &str,
) -> Response<Vec<u8>> {
    if query(model) {
        return xml::output(model, name, op, &render::projected(output), id);
    }
    let rest = model.metadata.protocol == "rest-json";
    let endpoint = model.metadata.endpoint_prefix.as_str();
    let mut code = op.http.response_code.filter(|&n| n != 0).unwrap_or(200);
    let mut headers = HeaderMap::new();
    let mut media = None;
    let mut body = Fields::new();
    let mut payload = None;
    let mut blob = false;
    if let Some(shape) = op.output.as_ref().and_then(|key| model.shapes.get(key)) {
        for (key, value) in output {
            if let (Some(name), Raw::String(text)) = (key.strip_prefix(HEADER), value) {
                set_header(&mut headers, name, text);
                continue;
            }
            let member = shape.members.get(key);
            let location = member
                .and_then(|m| m.location.as_deref())
                .unwrap_or_default();
            let wire = member
                .and_then(|m| m.location_name.as_deref())
                .filter(|v| !v.is_empty())
                .unwrap_or(key);
            match location {
                "header" if rest => {
                    if wire.eq_ignore_ascii_case("content-type") {
                        media = media_type(endpoint, value).or(media);
                    } else {
                        set_header(&mut headers, wire, &render::header(value));
                    }
                }
                "statusCode" if rest => {
                    if let Raw::Number(n) = value
                        && let Ok(n @ 100..=599) = n.parse::<u16>()
                    {
                        code = n;
                    }
                }
                _ if rest && shape.payload.as_ref() == Some(key) => {
                    let kind = member
                        .and_then(|m| model.shapes.get(&m.shape))
                        .map(|s| s.kind.as_str());
                    payload = match (kind, value) {
                        (Some("blob"), Raw::String(s)) => {
                            let Ok(bytes) = STANDARD.decode(s) else {
                                return error(
                                    Some(model),
                                    "InternalFailure",
                                    500,
                                    "Invalid projected blob.",
                                    id,
                                );
                            };
                            blob = true;
                            Some(bytes)
                        }
                        (kind, Raw::String(s)) if kind != Some("structure") => {
                            Some(s.as_bytes().to_vec())
                        }
                        _ => encode(value).ok(),
                    };
                }
                _ => {
                    let field = if location.is_empty() {
                        wire
                    } else {
                        key.as_str()
                    };
                    body.insert(field.into(), value.clone());
                }
            }
        }
    }
    let media = media.unwrap_or_else(|| {
        if blob && endpoint == "codeartifact" {
            "application/octet-stream"
        } else {
            content_type(Some(model))
        }
    });
    let bytes = payload.unwrap_or_else(|| {
        if body.is_empty() && matches!(endpoint, "savingsplans" | "trustedadvisor") {
            Vec::new()
        } else {
            encode(&Raw::Object(body)).unwrap_or_default()
        }
    });
    headers.insert(header::CONTENT_TYPE, HeaderValue::from_static(media));
    headers.insert(header::CONTENT_LENGTH, HeaderValue::from(bytes.len()));
    let mut response = Response::new(bytes);
    *response.status_mut() = status(code);
    *response.headers_mut() = headers;
    response
}

pub fn error(
    model: Option<&Model>,
    code: &str,
    status: u16,
    message: &str,
    id: &str,
) -> Response<Vec<u8>> {
    error_fields(model, code, status, message, &Fields::new(), id)
}

pub fn error_fields(
    model: Option<&Model>,
    code: &str,
    http_status: u16,
    message: &str,
    fields: &Fields,
    id: &str,
) -> Response<Vec<u8>> {
    if let Some(m) = model.filter(|m| query(m)) {
        return xml::error(m, code, http_status, message, id);
    }
    let mut key = "message";
    let mut body = Fields::new();
    if let Some(m) = model
        && let Some(shape) = m.shapes.get(code)
    {
        if let Some(member) = shape.members.get("Message") {
            key = "Message";
            if m.metadata.endpoint_prefix == "kafka"
                && let Some(wire) = member.location_name.as_deref().filter(|v| !v.is_empty())
            {
                key = wire;
            }
        }
        if ["code", "type"].iter().all(|k| {
            shape
                .members
                .get(*k)
                .is_some_and(|member| !member.shape.is_empty())
        }) {
            body.insert("code".into(), Raw::String(code.into()));
            let party = if http_status >= 500 {
                "Server"
            } else {
                "Client"
            };
            body.insert("type".into(), Raw::String(party.into()));
        }
    }
    body.insert(key.into(), Raw::String(message.into()));
    body.extend(fields.clone());
    if model.is_some_and(|m| m.metadata.protocol == "json") {
        body.insert("__type".into(), Raw::String(code.into()));
    }
    let mut response = Response::new(encode(&Raw::Object(body)).unwrap_or_default());
    *response.status_mut() = status(http_status);
    set_header(response.headers_mut(), "X-Amzn-ErrorType", code);
    response.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static(content_type(model)),
    );
    response
}
