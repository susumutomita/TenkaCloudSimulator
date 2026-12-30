use super::{Input, LIMIT, Target};
use crate::parameters::wire::encode;
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::json;
use std::{
    collections::BTreeMap,
    net::SocketAddr,
    sync::atomic::{AtomicU64, Ordering},
};
use time::{OffsetDateTime, macros::format_description};
type Fields = BTreeMap<String, String>;
type Result<T> = std::result::Result<T, &'static str>;

fn append(fields: &mut Fields, key: &str, value: &str) {
    fields
        .entry(key.into())
        .and_modify(|old| old.push(','))
        .or_default()
        .push_str(value);
}

fn headers(r: &Input, domain: &str, source: &str) -> Result<Fields> {
    let mut fields = Fields::new();
    for (k, v) in r.headers() {
        let value = std::str::from_utf8(v.as_bytes()).map_err(|_| "invalid UTF-8 header value")?;
        let key = k.as_str();
        // Match the common REST application header projection. Ordinary application
        // Bearer values are data, never simulator authority.
        if matches!(
            key,
            "cookie"
                | "connection"
                | "proxy-authorization"
                | "x-amz-security-token"
                | "host"
                | "transfer-encoding"
                | "trailer"
        ) || key.starts_with("x-simulator-")
            || key == "authorization"
                && value
                    .split(' ')
                    .next()
                    .is_some_and(|scheme| scheme.eq_ignore_ascii_case("AWS4-HMAC-SHA256"))
        {
            continue;
        }
        append(&mut fields, key, value);
    }
    let previous = fields.entry("x-forwarded-for".into()).or_default();
    if !previous.is_empty() {
        previous.push_str(", ");
    }
    previous.push_str(source);
    fields.insert("host".into(), domain.into());
    fields.insert("x-forwarded-proto".into(), "https".into());
    fields.insert("x-forwarded-port".into(), "443".into());
    Ok(fields)
}

fn query(raw: &str) -> Result<Fields> {
    if raw.contains(';')
        || raw
            .match_indices('&')
            .nth(tenka_sim_rules::aws::MAX_QUERY_FIELDS - 1)
            .is_some()
        || raw.match_indices('%').any(|(i, _)| {
            !raw.as_bytes()
                .get(i + 1..i + 3)
                .is_some_and(|v| v.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err("the query needs & between its fields and valid percent-encoding");
    }
    let decode = |s: &str| {
        percent_encoding::percent_decode_str(&s.replace('+', " "))
            .decode_utf8()
            .map(|v| v.into_owned())
            .map_err(|_| "the query is not UTF-8")
    };
    let mut fields = Fields::new();
    for item in raw.split('&').filter(|s| !s.is_empty()) {
        let (name, value) = item.split_once('=').unwrap_or((item, ""));
        append(&mut fields, &decode(name)?, &decode(value)?);
    }
    Ok(fields)
}

fn plain(kind: &str) -> bool {
    let mime = kind
        .split(';')
        .next()
        .unwrap_or_default()
        .trim()
        .to_ascii_lowercase();
    mime.starts_with("text/")
        || matches!(
            mime.as_str(),
            "application/json" | "application/xml" | "application/javascript"
        )
}

pub(super) fn build(
    r: &Input,
    t: &Target<'_>,
    millis: i64,
    sequence: &AtomicU64,
) -> Result<Vec<u8>> {
    let domain = format!("{}.lambda-url.{}.on.aws", t.id, t.region);
    let path = format!("/{}", t.path);
    let source = r
        .extensions()
        .get::<SocketAddr>()
        .map(|addr| addr.ip().to_string())
        .unwrap_or_default();
    let headers = headers(r, &domain, &source)?;
    let first = |name: &str| {
        r.headers()
            .get(name)
            .and_then(|v| std::str::from_utf8(v.as_bytes()).ok())
            .unwrap_or_default()
    };
    let raw = r.uri().query().unwrap_or_default();
    let params = query(raw)?;
    let time = OffsetDateTime::from_unix_timestamp(millis.div_euclid(1000))
        .map_err(|_| "invalid timestamp")?
        .format(format_description!(
            "[day]/[month repr:short]/[year]:[hour]:[minute]:[second] +0000"
        ))
        .map_err(|_| "invalid timestamp")?;
    let seq = sequence.fetch_add(1, Ordering::Relaxed).wrapping_add(1);
    let mut event = json!({
        "version": "2.0",
        "routeKey": "$default",
        "rawPath": path,
        "rawQueryString": raw,
        "headers": headers,
        "isBase64Encoded": false,
        "requestContext": {
            "accountId": "anonymous",
            "apiId": t.id,
            "domainName": domain,
            "domainPrefix": t.id,
            "requestId": format!("TCSIMURL{seq:016x}"),
            "routeKey": "$default",
            "stage": "$default",
            "time": time,
            "timeEpoch": millis,
            "http": {
                "method": r.method().as_str(),
                "path": path,
                "protocol": format!("{:?}",r.version()),
                "sourceIp": source,
                "userAgent": first("user-agent")
            }
        }
    });
    if !params.is_empty() {
        event["queryStringParameters"] = json!(params);
    }
    if !r.body().is_empty() {
        if plain(first("content-type"))
            && let Ok(text) = std::str::from_utf8(r.body())
        {
            event["body"] = json!(text);
        } else {
            event["body"] = json!(STANDARD.encode(r.body()));
            event["isBase64Encoded"] = json!(true);
        }
    }
    let data = encode(&event).into_bytes();
    if data.len() > LIMIT {
        return Err("it exceeds 256 KiB");
    }
    Ok(data)
}
