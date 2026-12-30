//! Guest data is always a download. Only harmless application metadata can
//! cross into the console origin, even for non-success status codes.
use super::{LIMIT, Output};
use crate::parameters::wire::{encode, normalize};
use base64::{
    Engine, alphabet,
    engine::{GeneralPurpose, general_purpose::PAD},
};
use http::{HeaderMap, HeaderName, HeaderValue, Response};
use serde_json::value::RawValue;
use std::collections::BTreeMap;

fn attachment(status: u16, body: Vec<u8>, headers: HeaderMap) -> Option<Output> {
    let mut reply=Response::builder()
 .status(status)
 .header("content-type","application/octet-stream")
 .header("content-disposition",r#"attachment; filename="response.bin""#)
 .header("content-security-policy","sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
 .header("x-content-type-options","nosniff")
 .header("cache-control","no-store")
 .body(body).ok()?;
    reply.headers_mut().extend(headers);
    Some(reply)
}

fn application_headers(raw: &str, headers: &mut HeaderMap) -> Option<()> {
    let entries: BTreeMap<String, Option<String>> = serde_json::from_str(raw).ok()?;
    for (name, value) in entries {
        let name = HeaderName::from_bytes(name.as_bytes()).ok()?;
        let value = HeaderValue::from_bytes(value.unwrap_or_default().as_bytes()).ok()?;
        if matches!(name.as_str(), "content-language" | "etag")
            || name.as_str().starts_with("x-app-")
        {
            headers.insert(name, value);
        }
    }
    Some(())
}

pub(super) fn parse(payload: &[u8]) -> Option<Output> {
    let bytes = normalize(payload);
    let mut fields =
        serde_json::from_slice::<BTreeMap<String, &RawValue>>(&bytes).unwrap_or_default();
    if !fields.contains_key("statusCode") {
        return attachment(200, payload.to_vec(), HeaderMap::new());
    }
    if let Some(cookies) = fields.remove("cookies") {
        serde_json::from_str::<Option<Vec<Option<String>>>>(cookies.get()).ok()?;
    }
    let binary = fields
        .get("isBase64Encoded")
        .is_some_and(|v| v.get() == "true");
    if binary {
        fields.remove("isBase64Encoded");
    }
    if encode(&fields).len() > LIMIT {
        return None;
    }
    let mut status = 0;
    let mut headers = HeaderMap::new();
    let mut body = String::new();
    for (name, raw) in fields {
        let value = raw.get();
        let null = value == "null";
        match name.to_ascii_lowercase().as_str() {
            "statuscode" => {
                if !null {
                    status = serde_json::from_str(value).ok()?;
                }
            }
            "headers" => {
                if null {
                    headers.clear();
                } else {
                    application_headers(value, &mut headers)?;
                }
            }
            "body" => {
                if !null {
                    body = serde_json::from_str(value).ok()?;
                }
            }
            "isbase64encoded" if null || value == "false" => {}
            "multivalueheaders" if null => {}
            _ => return None,
        }
    }
    if !(200..=599).contains(&status) {
        return None;
    }
    let body = if binary {
        GeneralPurpose::new(
            &alphabet::STANDARD,
            PAD.with_decode_allow_trailing_bits(true),
        )
        .decode(body.replace(['\r', '\n'], ""))
        .ok()?
    } else {
        body.into_bytes()
    };
    attachment(status, body, headers)
}
