//! Requests of a container build to the simulator's own endpoint, signed with
//! the session of its service role (AWS Signature Version 4).
use crate::routes::Session;
use hmac::{Hmac, KeyInit, Mac};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, utf8_percent_encode};
use sha2::{Digest, Sha256};
use std::{collections::BTreeMap, fmt::Write};
use time::{OffsetDateTime, macros::format_description};

const ESCAPED: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~');
const PATH: &AsciiSet = &ESCAPED.remove(b'/');

pub struct Request<'a> {
    pub region: &'a str,
    pub service: &'a str,
    pub method: &'a str,
    /// The path as the service reads it. Signing escapes it.
    pub path: &'a str,
    pub query: &'a [(&'a str, &'a str)],
    /// The names are in lower case.
    pub headers: BTreeMap<String, String>,
    pub body: &'a [u8],
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

fn mac(key: &[u8], text: &str) -> Vec<u8> {
    let mut mac = Hmac::<Sha256>::new_from_slice(key).expect("HMAC takes a key of any length");
    mac.update(text.as_bytes());
    mac.finalize().into_bytes().to_vec()
}

/// A server that resolves "." and ".." applies a signed request to another
/// resource, such as an object in another bucket. Names in a path can come from
/// a buildspec or an archive.
pub fn dot_segment(path: &str) -> bool {
    path.split('/').any(|part| matches!(part, "." | ".."))
}

/// The target of the request and its headers, except the host.
pub fn sign(
    session: &Session,
    host: &str,
    now: OffsetDateTime,
    request: Request<'_>,
) -> (String, BTreeMap<String, String>) {
    let now = now.to_offset(time::UtcOffset::UTC);
    let stamp = now
        .format(format_description!(
            "[year][month][day]T[hour][minute][second]Z"
        ))
        .expect("a UTC time has all parts of the format");
    let date = &stamp[..8];
    let scope = format!("{date}/{}/{}/aws4_request", request.region, request.service);
    let path = utf8_percent_encode(request.path, PATH).to_string();
    let mut query: Vec<String> = request
        .query
        .iter()
        .map(|(name, value)| {
            format!(
                "{}={}",
                utf8_percent_encode(name, ESCAPED),
                utf8_percent_encode(value, ESCAPED)
            )
        })
        .collect();
    query.sort();
    let query = query.join("&");
    let digest = hex(&Sha256::digest(request.body));
    let mut headers = request.headers;
    headers.insert("x-amz-date".into(), stamp.clone());
    headers.insert("x-amz-content-sha256".into(), digest.clone());
    headers.insert("x-amz-security-token".into(), session.token.clone());
    headers.insert("host".into(), host.to_owned());
    let names = headers
        .keys()
        .map(String::as_str)
        .collect::<Vec<_>>()
        .join(";");
    let block: String = headers
        .iter()
        .map(|(name, value)| {
            let value = value.split_whitespace().collect::<Vec<_>>().join(" ");
            format!("{name}:{value}\n")
        })
        .collect();
    let canonical = format!(
        "{}\n{path}\n{query}\n{block}\n{names}\n{digest}",
        request.method
    );
    let text = format!(
        "AWS4-HMAC-SHA256\n{stamp}\n{scope}\n{}",
        hex(&Sha256::digest(canonical))
    );
    let mut key = mac(format!("AWS4{}", session.secret).as_bytes(), date);
    for part in [request.region, request.service, "aws4_request"] {
        key = mac(&key, part);
    }
    headers.insert(
        "authorization".into(),
        format!(
            "AWS4-HMAC-SHA256 Credential={}/{scope}, SignedHeaders={names}, Signature={}",
            session.key,
            hex(&mac(&key, &text))
        ),
    );
    headers.remove("host");
    let target = if query.is_empty() {
        path
    } else {
        format!("{path}?{query}")
    };
    (target, headers)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The signatures come from botocore 1.41.6 for the same requests.
    #[test]
    fn signatures_are_those_of_an_aws_sdk() {
        let session = Session {
            key: "ASIATIDE".into(),
            secret: "synthetic-key".into(),
            token: "session-1".into(),
            expires: OffsetDateTime::UNIX_EPOCH,
        };
        let now = time::macros::datetime!(2026-03-04 05:06:07 UTC);
        let headers = |list: &[(&str, &str)]| {
            let list = list.iter();
            list.map(|(name, value)| (name.to_string(), value.to_string()))
                .collect()
        };
        let object = Request {
            region: "us-east-1",
            service: "s3",
            method: "PUT",
            path: "/tides/a b/\u{fc}~+.txt",
            query: &[("uploadId", "x/y"), ("partNumber", "2")],
            headers: headers(&[("x-amz-meta-codebuild-buildarn", "arn:a  b")]),
            body: b"high water",
        };
        let (target, signed) = sign(&session, "127.0.0.1:20443", now, object);
        assert_eq!(
            target,
            "/tides/a%20b/%C3%BC~%2B.txt?partNumber=2&uploadId=x%2Fy"
        );
        assert!(signed["authorization"].ends_with(
            "Signature=404f5636fb749daa6fee502802fcdf75ff4702ec223248a8d21f144fad781a26"
        ));
        let call = Request {
            region: "us-east-1",
            service: "logs",
            method: "POST",
            path: "/",
            query: &[],
            headers: headers(&[
                ("content-type", "application/x-amz-json-1.1"),
                ("x-amz-target", "Logs_20140328.PutLogEvents"),
            ]),
            body: b"{}",
        };
        let (_, signed) = sign(&session, "127.0.0.1:20443", now, call);
        assert!(signed["authorization"].ends_with(
            "Signature=a3af81b5394a99233b92e2705c14a908ac1361994262a09aed0dd42a98e5c761"
        ));
        assert!(dot_segment("/tides/../other") && !dot_segment("/tides/..a"));
    }
}
