//! Lambda REST route selection and admission.
use alloc::{format, string::String, vec::Vec};
pub const PREFIX: &str = "/2015-03-31/functions";
pub const URL: &str = "/2021-10-31/functions";
pub const MAX_BODY: usize = 384 << 10;
pub const ROLE: &str = "arn:aws:iam::000000000000:role/";

pub fn selected(service: &str, authorization: &str) -> bool {
    service == "lambda"
        || authorization
            .split_once("Credential=")
            .is_some_and(|(_, s)| s.split('/').nth(3) == Some("lambda"))
}
fn identifier(s: &str, limit: usize) -> bool {
    (1..=limit).contains(&s.len())
        && s.bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'-' | b'_'))
}
pub fn name(s: &str) -> bool {
    identifier(s, 64)
}
pub fn role(s: &str) -> bool {
    s.strip_prefix(ROLE).is_some_and(name)
}
pub fn env(key: &str, value: &str) -> bool {
    key.len() >= 2
        && key.as_bytes()[0].is_ascii_alphabetic()
        && key.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'_')
        && !value.contains('\0')
}

pub fn signed_path(method: &str, path: &str) -> bool {
    if path == PREFIX || path.strip_prefix(PREFIX) == Some("/") {
        return matches!(method, "GET" | "POST");
    }
    let (rest, url) = if let Some(tail) = path.strip_prefix(URL) {
        (tail, true)
    } else if let Some(tail) = path.strip_prefix(PREFIX) {
        (tail, false)
    } else {
        return false;
    };
    let Some(tail) = rest.strip_prefix('/') else {
        return false;
    };
    let (function, op) = tail.split_once('/').unwrap_or((tail, ""));
    if !name(function) {
        return false;
    }
    if url {
        return op == "url" && matches!(method, "GET" | "POST" | "DELETE");
    }
    match op {
        "" => matches!(method, "GET" | "DELETE"),
        "policy" => matches!(method, "GET" | "POST"),
        "configuration" | "configuration/" => method == "GET",
        "invocations" | "invocations/" => method == "POST",
        "code" | "code/" => method == "PUT",
        _ => {
            method == "DELETE"
                && op
                    .strip_prefix("policy/")
                    .is_some_and(|sid| identifier(sid, 100))
        }
    }
}
#[derive(Debug, PartialEq, Eq)]
pub struct Error(pub &'static str, pub String);
impl Error {
    pub fn invalid(message: impl Into<String>) -> Self {
        Self("InvalidParameterValueException", message.into())
    }
    pub fn unsupported(message: impl Into<String>) -> Self {
        Self("NotImplementedException", message.into())
    }
}
pub fn region<'a>(
    service: &str,
    mut region: &'a str,
    auth: &'a str,
    token: &str,
    target: &str,
) -> Result<&'a str, Error> {
    if !matches!(service, "" | "lambda") {
        return Err(Error::invalid(
            "Service header and Lambda credential scope disagree.",
        ));
    }
    if !auth.is_empty() {
        let parts: Vec<_> = auth
            .split_once("Credential=")
            .map_or("", |(_, s)| s)
            .split('/')
            .take(5)
            .collect();
        if parts.len() < 5 || !parts[0].starts_with("TCSIM") || parts[3] != "lambda" {
            return Err(Error(
                "AccessDeniedException",
                "Use dummy TCSIM Lambda credentials.".into(),
            ));
        }
        if !region.is_empty() && region != parts[2] {
            return Err(Error::invalid(
                "Region header and credential scope disagree.",
            ));
        }
        region = parts[2];
    }
    if !token.is_empty() {
        return Err(Error::unsupported("Session tokens are unsupported."));
    }
    if region.is_empty() {
        region = "us-east-1";
    }
    if !crate::aws::REGIONS.contains(&region) {
        return Err(Error::invalid("Unsupported simulator region."));
    }
    if !target.is_empty() {
        return Err(Error::invalid(
            "Lambda REST requests must not contain X-Amz-Target.",
        ));
    }
    Ok(region)
}
pub fn path<'a>(path: &'a str, region: &str) -> Result<(&'a str, Vec<&'a str>), Error> {
    let path = path.strip_suffix('/').unwrap_or(path);
    let url = path.strip_prefix(URL).is_some_and(|p| p.starts_with('/'));
    let prefix = if url { URL } else { PREFIX };
    if path == prefix {
        return Ok(("", Vec::new()));
    }
    let tail = path
        .strip_prefix(prefix)
        .and_then(|r| r.strip_prefix('/'))
        .ok_or_else(|| Error::unsupported("Unsupported Lambda REST path."))?;
    let parts: Vec<_> = tail.split('/').take(4).collect();
    if parts.len() > 3
        || parts.len() == 3 && parts[1] != "policy"
        || url != (parts.len() == 2 && parts[1] == "url")
    {
        return Err(Error::invalid("Unsupported function resource path."));
    }
    let f = parts[0]
        .strip_prefix(&format!("arn:aws:lambda:{region}:000000000000:function:"))
        .unwrap_or(parts[0]);
    if !name(f) {
        return Err(Error::invalid(
            "Use an unqualified local function name or ARN.",
        ));
    }
    Ok((f, parts))
}
