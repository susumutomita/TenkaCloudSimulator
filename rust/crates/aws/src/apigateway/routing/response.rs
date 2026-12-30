//! REST v1 proxy responses have a budget for both their original JSON
//! and all expanded header lines. Validate even the fields we omit from
//! browser downloads. An in-process guest receives application headers.
use super::{Error, Result, rules};
use crate::parameters::wire::{Fields, normalize};
use http::{HeaderName, HeaderValue, Response};
use serde_json::value::RawValue;
use std::collections::BTreeMap;

type Headers = BTreeMap<String, Vec<String>>;
#[derive(Default)]
struct Proxy {
    status: i64,
    binary: bool,
    body: String,
    single: Headers,
    multi: Headers,
}

fn headers(map: &mut Headers, v: &RawValue, multi: bool) -> Option<()> {
    let Some(Fields(entries)) = serde_json::from_str::<Option<Fields>>(v.get()).ok()? else {
        map.clear();
        return Some(());
    };
    for (name, raw) in entries {
        let values = if multi {
            serde_json::from_str::<Option<Vec<Option<String>>>>(raw.get())
                .ok()?
                .unwrap_or_default()
                .into_iter()
                .map(Option::unwrap_or_default)
                .collect()
        } else {
            vec![
                serde_json::from_str::<Option<String>>(raw.get())
                    .ok()?
                    .unwrap_or_default(),
            ]
        };
        map.insert(name, values);
    }
    Some(())
}

fn parse(payload: &[u8]) -> Option<Proxy> {
    if payload.len() > rules::EVENT_LIMIT || std::str::from_utf8(payload).is_err() {
        return None;
    }
    let bytes = normalize(payload);
    let Fields(fields) = serde_json::from_slice(&bytes).ok()?;
    let mut out = Proxy::default();
    for (key, v) in fields {
        let raw = v.get();
        match key
            .replace('ſ', "s")
            .replace('K', "k")
            .to_ascii_lowercase()
            .as_str()
        {
            "headers" => headers(&mut out.single, v, false)?,
            "multivalueheaders" => headers(&mut out.multi, v, true)?,
            "statuscode" if raw != "null" => out.status = serde_json::from_str(raw).ok()?,
            "isbase64encoded" if raw != "null" => out.binary = serde_json::from_str(raw).ok()?,
            "body" if raw != "null" => out.body = serde_json::from_str(raw).ok()?,
            "body" | "statuscode" | "isbase64encoded" => {}
            _ => return None,
        }
    }
    Some(out)
}

fn project(payload: &[u8], guest: bool) -> Option<Response<Vec<u8>>> {
    let proxy = parse(payload)?;
    let mut size = proxy.body.len();
    if !rules::proxy_output(proxy.status, proxy.binary, size) {
        return None;
    }
    let mut builder = Response::builder().status(proxy.status as u16);
    if !guest {
        let policy = "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";
        builder = builder
            .header("content-type", "application/octet-stream")
            .header(
                "content-disposition",
                r#"attachment; filename="response.bin""#,
            )
            .header("content-security-policy", policy)
            .header("x-content-type-options", "nosniff")
            .header("cache-control", "no-store");
    }
    let output = builder.headers_mut()?;
    // A multi-value entry replaces the single-value entry for the same
    // case-insensitive name, even when the multi-value list is empty.
    for (key, values) in proxy.single.into_iter().chain(proxy.multi) {
        let name = HeaderName::from_bytes(key.as_bytes()).ok()?;
        let retain = guest || rules::download_header(name.as_str());
        if retain {
            output.remove(&name);
        }
        for text in values {
            size = size.checked_add(key.len() + text.len())?;
            let value = HeaderValue::from_bytes(text.as_bytes()).ok()?;
            if retain {
                output.try_append(name.clone(), value).ok()?;
            }
        }
    }
    if !rules::proxy_output(proxy.status, proxy.binary, size) {
        return None;
    }
    builder.body(proxy.body.into_bytes()).ok()
}

pub(crate) fn response(payload: &[u8], guest: bool) -> Result<Response<Vec<u8>>> {
    project(payload, guest).ok_or_else(|| {
        Error(
            "BadGatewayException",
            "The local Lambda proxy integration failed.".into(),
        )
    })
}
