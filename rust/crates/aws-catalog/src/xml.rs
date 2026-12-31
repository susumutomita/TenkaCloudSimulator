//! Query envelopes and projected output. Member order is logical model
//! order, even when the wire names sort differently.
use crate::model::{Member, Model, Operation, Shape};
use http::Response;
use serde_json::Value;
use std::fmt::Write;

mod scalar;
pub(crate) use scalar::float;
#[cfg(test)]
mod tests;

const HEADER: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";

fn namespace(body: &mut String, model: &Model) {
    let uri = model
        .metadata
        .xml_namespace
        .as_ref()
        .and_then(|ns| ns.as_str().or_else(|| ns.get("uri")?.as_str()))
        .unwrap_or_default();
    scalar::text(body, uri);
    // ec2Query normalizes the namespace on the Go request model.
    if model.metadata.protocol == "ec2" && !uri.is_empty() && !uri.ends_with('/') {
        body.push('/');
    }
}

fn response(status: u16, id: &str, body: String) -> Response<Vec<u8>> {
    Response::builder()
        .status(status)
        .header("Content-Type", "text/xml")
        .header("X-Amzn-RequestId", id)
        .header("Content-Length", body.len())
        .body(body.into_bytes())
        .expect("model status and generated Query request ID")
}

/// The caller supplies the modeled operation name and a generated request ID.
pub fn output(
    model: &Model,
    name: &str,
    op: &Operation,
    projected: &Value,
    id: &str,
) -> Response<Vec<u8>> {
    let mut body = format!("{HEADER}<{name}Response xmlns=\"");
    namespace(&mut body, model);
    body.push_str("\">");
    let ec2 = model.metadata.protocol == "ec2";
    if ec2 {
        write!(body, "<requestId>{id}</requestId>").unwrap();
    }
    if let Some(shape) = op.output.as_ref().and_then(|n| model.shapes.get(n)) {
        let wrapper = op.result_wrapper.as_deref().filter(|s| !s.is_empty());
        if let Some(tag) = wrapper {
            write!(body, "<{tag}>").unwrap();
        }
        members(&mut body, model, shape, projected, true);
        if let Some(tag) = wrapper {
            write!(body, "</{tag}>").unwrap();
        }
    }
    if !ec2 {
        write!(
            body,
            "<ResponseMetadata><RequestId>{id}</RequestId></ResponseMetadata>"
        )
        .unwrap();
    }
    write!(body, "</{name}Response>").unwrap();
    response(
        op.http.response_code.filter(|&s| s != 0).unwrap_or(200),
        id,
        body,
    )
}

pub fn error(model: &Model, code: &str, status: u16, message: &str, id: &str) -> Response<Vec<u8>> {
    let code = model
        .shapes
        .get(code)
        .and_then(|s| s.error.as_ref()?.get("code")?.as_str())
        .filter(|s| !s.is_empty())
        .unwrap_or(code);
    let mut body = HEADER.to_owned();
    let ec2 = model.metadata.protocol == "ec2";
    if ec2 {
        body.push_str("<Response><Errors><Error><Code>");
    } else {
        body.push_str("<ErrorResponse xmlns=\"");
        namespace(&mut body, model);
        let party = if status >= 500 { "Receiver" } else { "Sender" };
        write!(body, "\"><Error><Type>{party}</Type><Code>").unwrap();
    }
    scalar::text(&mut body, code);
    body.push_str("</Code><Message>");
    scalar::text(&mut body, message);
    body.push_str("</Message></Error>");
    if ec2 {
        write!(body, "</Errors><RequestID>{id}</RequestID></Response>").unwrap();
    } else {
        write!(body, "<RequestId>{id}</RequestId></ErrorResponse>").unwrap();
    }
    response(status, id, body)
}

fn serial<'a>(model: &'a Model, m: &'a Member, fallback: &'a str) -> &'a str {
    m.location_name
        .as_deref()
        .filter(|s| !s.is_empty())
        .or_else(|| {
            model.shapes[&m.shape]
                .location_name
                .as_deref()
                .filter(|s| !s.is_empty())
        })
        .unwrap_or(fallback)
}

fn members(body: &mut String, model: &Model, shape: &Shape, object: &Value, logical: bool) {
    for (name, m) in &shape.members {
        let field = if logical || m.location.as_deref().is_some_and(|s| !s.is_empty()) {
            name.as_str()
        } else {
            m.location_name
                .as_deref()
                .filter(|s| !s.is_empty())
                .unwrap_or(name)
        };
        let Some(value) = object.get(field) else {
            continue;
        };
        let target = &model.shapes[&m.shape];
        let tag = serial(model, m, name);
        match (target.kind.as_str(), m.flattened || target.flattened) {
            ("list", true) => items(body, model, target, value, tag),
            ("map", true) => entries(body, model, target, value, tag),
            _ => element(body, model, tag, target, value),
        }
    }
}

fn items(body: &mut String, model: &Model, shape: &Shape, value: &Value, fallback: &str) {
    let (Some(m), Some(items)) = (&shape.member, value.as_array()) else {
        return;
    };
    let tag = serial(model, m, fallback);
    for item in items {
        element(body, model, tag, &model.shapes[&m.shape], item);
    }
}

fn entries(body: &mut String, model: &Model, shape: &Shape, value: &Value, tag: &str) {
    let (Some(k), Some(v), Some(map)) = (&shape.key, &shape.value, value.as_object()) else {
        return;
    };
    let mut keys: Vec<_> = map.keys().collect();
    keys.sort_unstable();
    let key_name = serial(model, k, "key");
    let value_name = serial(model, v, "value");
    for key in keys {
        write!(body, "<{tag}>").unwrap();
        element(
            body,
            model,
            key_name,
            &model.shapes[&k.shape],
            &Value::String(key.clone()),
        );
        element(body, model, value_name, &model.shapes[&v.shape], &map[key]);
        write!(body, "</{tag}>").unwrap();
    }
}

fn element(body: &mut String, model: &Model, tag: &str, shape: &Shape, value: &Value) {
    write!(body, "<{tag}>").unwrap();
    match shape.kind.as_str() {
        "structure" => members(body, model, shape, value, false),
        "map" => entries(body, model, shape, value, "entry"),
        "list" => items(body, model, shape, value, "member"),
        _ => scalar::write(body, value),
    }
    write!(body, "</{tag}>").unwrap();
}
