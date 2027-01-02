//! ALB Lambda targets use a single value for each header and query name.
//! Keep the Go struct order and account for JSON escaping in the event limit.
use crate::shared::wire::{encode, normalize};
use base64::{
    Engine, alphabet,
    engine::{
        GeneralPurpose,
        general_purpose::{PAD, STANDARD},
    },
};
use http::Request;
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, net::SocketAddr};
use tenka_sim_rules::apigateway::{EVENT_LIMIT, application_header};

type Headers = BTreeMap<String, String>;

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Event<'a> {
    request_context: Context<'a>,
    http_method: &'a str,
    path: &'a str,
    query_string_parameters: BTreeMap<&'a str, &'a str>,
    headers: Headers,
    body: String,
    is_base64_encoded: bool,
}
#[derive(Serialize)]
struct Context<'a> {
    elb: Target<'a>,
}
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Target<'a> {
    target_group_arn: &'a str,
}

pub(super) fn host<B>(r: &Request<B>) -> &str {
    let sent = || r.headers().get("host").and_then(|v| v.to_str().ok());
    let authority = r.uri().authority().map(|a| a.as_str());
    authority.or_else(sent).unwrap_or_default()
}
/// Adds the client to those that earlier proxies have named.
pub(super) fn forward<B>(named: &mut String, r: &Request<B>) {
    if !named.is_empty() {
        named.push_str(", ");
    }
    if let Some(client) = r.extensions().get::<SocketAddr>() {
        named.push_str(&client.ip().to_string());
    }
}

pub(super) fn event(
    r: &Request<Vec<u8>>,
    group: &str,
    path: &str,
    port: u16,
) -> Result<Vec<u8>, String> {
    let mut headers = Headers::new();
    for (name, value) in r.headers() {
        let name = name.as_str();
        let value =
            std::str::from_utf8(value.as_bytes()).map_err(|_| "invalid UTF-8 header value")?;
        // Go net/http separates these transport attributes from Header.
        if !matches!(name, "host" | "transfer-encoding" | "trailer")
            && application_header(name, value)
        {
            headers.insert(name.into(), value.into());
        }
    }
    headers.insert("host".into(), host(r).to_owned());
    let forwarded = headers.entry("x-forwarded-for".into()).or_default();
    forward(forwarded, r);
    headers.insert("x-forwarded-port".into(), port.to_string());
    headers.insert("x-forwarded-proto".into(), "http".into());

    // URI query text is already UTF-8. Neither '+' nor percent escapes
    // are decoded, and a bare key is equivalent to a key with empty value.
    let query_string_parameters = r
        .uri()
        .query()
        .unwrap_or_default()
        .split('&')
        .filter(|pair| !pair.is_empty())
        .map(|pair| pair.split_once('=').unwrap_or((pair, "")))
        .collect();
    let too_large = "encoded load balancer event exceeds the local Lambda event limit";
    if r.body().len() > EVENT_LIMIT {
        return Err(too_large.into());
    }
    let (body, is_base64_encoded) = match std::str::from_utf8(r.body()) {
        Ok(s) => (s.to_owned(), false),
        Err(_) => (STANDARD.encode(r.body()), true),
    };
    let data = encode(&Event {
        request_context: Context {
            elb: Target {
                target_group_arn: group,
            },
        },
        http_method: r.method().as_str(),
        path,
        query_string_parameters,
        headers,
        body,
        is_base64_encoded,
    })
    .into_bytes();
    if data.len() > EVENT_LIMIT {
        return Err(too_large.into());
    }
    Ok(data)
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
struct Response {
    status_code: u16,
    #[serde(rename = "statusDescription")]
    _description: Option<String>,
    headers: Option<BTreeMap<String, Option<String>>>,
    body: Option<String>,
    is_base64_encoded: Option<bool>,
}

fn valid_header(name: &str, value: &str) -> bool {
    !name.is_empty()
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"!#$%&'*+-.^_\x60|~".contains(&b))
        && value.bytes().all(|b| b == b'\t' || (b >= 32 && b != 127))
}

// The caller still applies the download-header allowlist before writing HTTP.
pub(super) fn parse_response(payload: &[u8]) -> Option<(u16, Headers, Vec<u8>)> {
    // Struct deserializers also accept ordered arrays. ALB requires an
    // object, exact top-level member names, and no repeated top-level key.
    if payload.len() > EVENT_LIMIT
        || !std::str::from_utf8(payload)
            .ok()?
            .trim_start()
            .starts_with('{')
    {
        return None;
    }
    let response: Response = serde_json::from_slice(&normalize(payload)).ok()?;
    if !(200..=599).contains(&response.status_code) {
        return None;
    }
    let mut headers = Headers::new();
    for (name, value) in response.headers.unwrap_or_default() {
        let value = value.unwrap_or_default();
        if !valid_header(&name, &value) {
            return None;
        }
        headers.insert(name, value);
    }
    let body = response.body.unwrap_or_default();
    let bytes = if response.is_base64_encoded.unwrap_or_default() {
        GeneralPurpose::new(
            &alphabet::STANDARD,
            PAD.with_decode_allow_trailing_bits(true),
        )
        .decode(body.replace(['\r', '\n'], ""))
        .ok()?
    } else {
        body.into_bytes()
    };
    Some((response.status_code, headers, bytes))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn exact_event_order_raw_query_and_application_headers() {
        let mut request = Request::builder()
            .method("POST")
            .uri("/original?z=a+b&k=1&&k=%26%FF&bare")
            .header("host", "example.test:9000")
            .header("x-forwarded-for", "192.0.2.1")
            .header("x-tag", "first")
            .header("x-tag", "last")
            .header("cookie", "omitted")
            .header("x-simulator-service", "omitted")
            .header("authorization", "AWS4-HMAC-SHA256 omitted")
            .header("x-amz-security-token", "omitted")
            .body(vec![255, 0])
            .unwrap();
        request
            .extensions_mut()
            .insert("[2001:db8::1]:443".parse::<SocketAddr>().unwrap());
        let data = event(&request, "tg", "/path", 80).unwrap();
        assert_eq!(data.as_slice(),br#"{"requestContext":{"elb":{"targetGroupArn":"tg"}},"httpMethod":"POST","path":"/path","queryStringParameters":{"bare":"","k":"%26%FF","z":"a+b"},"headers":{"host":"example.test:9000","x-forwarded-for":"192.0.2.1, 2001:db8::1","x-forwarded-port":"80","x-forwarded-proto":"http","x-tag":"last"},"body":"/wA=","isBase64Encoded":true}"#);
    }
    #[test]
    fn encoded_limit_includes_escaped_text() {
        let mut r = Request::new(Vec::new());
        let initial = event(&r, "tg", "/", 80).unwrap().len();
        *r.body_mut() = vec![b'a'; EVENT_LIMIT - initial];
        assert_eq!(event(&r, "tg", "/", 80).unwrap().len(), EVENT_LIMIT);
        r.body_mut()[0] = b'&';
        assert!(event(&r, "tg", "/", 80).is_err());
        r.body_mut().clear();
        r.headers_mut()
            .insert("cookie", http::HeaderValue::from_bytes(&[255]).unwrap());
        assert!(event(&r, "tg", "/", 80).is_err());
    }
    #[test]
    fn strict_single_value_response() {
        for raw in [
            r#"{"statusCode":199}"#,
            r#"{"statusCode":600}"#,
            r#"{"StatusCode":200}"#,
            r#"{"statusCode":200,"status\u0043ode":201}"#,
            r#"{"statusCode":200,"body":null,"body":"second"}"#,
            r#"{"statusCode":200,"headers":{"Bad Name":"x"}}"#,
            r#"{"statusCode":200,"headers":{"X":"a\nb"}}"#,
            r#"{"statusCode":200,"multiValueHeaders":null}"#,
            r#"{"statusCode":200,"isBase64Encoded":true,"body":"%%"}"#,
            r#"{"statusCode":200} {}"#,
            "[200,null,null,null,null]",
        ] {
            assert!(parse_response(raw.as_bytes()).is_none(), "{raw}")
        }
        let (status,h,b)=parse_response(br#"{"statusCode":204,"statusDescription":"204 No Content","headers":{"ETag":"a","ETag":"b","X":null},"body":null}"#).unwrap();
        assert_eq!(
            (status, h["ETag"].as_str(), h["X"].as_str(), b.len()),
            (204, "b", "", 0)
        );
        assert_eq!(
            parse_response(br#"{"statusCode":200,"isBase64Encoded":true,"body":"/x==\r\n"}"#)
                .unwrap()
                .2,
            [255]
        );
        assert_eq!(
            parse_response(br#"{"statusCode":200,"body":"\ud800"}"#)
                .unwrap()
                .2,
            "�".as_bytes()
        );
        let mut payload = br#"{"statusCode":200}"#.to_vec();
        payload.resize(EVENT_LIMIT, b' ');
        assert!(parse_response(&payload).is_some());
        payload.push(b' ');
        assert!(parse_response(&payload).is_none());
    }
}
