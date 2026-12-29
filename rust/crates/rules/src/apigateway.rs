// SPDX-License-Identifier: MIT
// Historical notice for the replaced Kumo adaptations: Copyright (c) 2025 sivchari.
// See third_party/KUMO-LICENSE.txt and third_party/kumo-apigateway.json.
//! REST API admission and routing decisions over decoded request data.
use crate::aws::REGIONS;

pub mod path;

pub const EVENT_LIMIT: usize = 256 << 10;
pub const PREFIX: &str = "/_execute-api/";

pub fn id(value: &str) -> bool {
    value.len() == 10
        && value
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}
pub fn stage_name(value: &str) -> bool {
    (1..=128).contains(&value.len())
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
}
pub fn http_method(value: &str) -> bool {
    matches!(
        value,
        "GET" | "POST" | "PUT" | "PATCH" | "DELETE" | "HEAD" | "OPTIONS" | "ANY"
    )
}
pub fn path_part(value: &str) -> bool {
    if let Some(name) = value.strip_prefix('{').and_then(|s| s.strip_suffix('}')) {
        let name = name.strip_suffix('+').unwrap_or(name);
        !name.is_empty() && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
    } else {
        !value.is_empty()
            && value
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b))
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct Failure(pub &'static str, pub &'static str);
pub type Result<T> = core::result::Result<T, Failure>;
pub fn bad(message: &'static str) -> Failure {
    Failure("BadRequestException", message)
}

fn credential(auth: &str) -> Option<(&str, &str, &str)> {
    let (_, scope) = auth.split_once("Credential=")?;
    let mut parts = scope.split('/');
    let key = parts.next()?;
    let region = parts.nth(1)?;
    let service = parts.next()?;
    parts.next()?;
    Some((key, region, service))
}

pub fn matches(service: &str, path: &str, auth: &str) -> bool {
    if !service.is_empty() {
        return matches!(service, "apigateway" | "execute-api");
    }
    path.starts_with(PREFIX)
        || matches!(credential(auth), Some((_, _, "apigateway" | "execute-api")))
}

#[derive(Default)]
pub struct Scope<'a> {
    pub service: &'a str,
    pub region: &'a str,
    pub authorization: &'a str,
    pub presigned: bool,
    pub session_or_target: bool,
}

impl<'a> Scope<'a> {
    pub fn region(&self, service: &str, mut region: &'a str) -> Result<&'a str> {
        if !self.region.is_empty() {
            if !region.is_empty() && region != self.region {
                return Err(bad("Region header and endpoint disagree."));
            }
            region = self.region;
        }
        if self.presigned {
            return Err(bad("Presigned requests are unsupported."));
        }
        if !self.service.is_empty() && self.service != service {
            return Err(bad("Service selection and endpoint disagree."));
        }
        let auth = self.authorization;
        if !(auth.is_empty() || service == "execute-api" && auth.starts_with("Bearer ")) {
            let Some((_, selected, _)) =
                credential(auth).filter(|(key, _, s)| key.starts_with("TCSIM") && *s == service)
            else {
                return Err(Failure(
                    "AccessDeniedException",
                    "Use dummy TCSIM credentials for this service.",
                ));
            };
            if !region.is_empty() && region != selected {
                return Err(bad("Region and credential scope disagree."));
            }
            region = selected;
        }
        if self.session_or_target {
            return Err(bad("Sessions and JSON target dispatch are unsupported."));
        }
        match region {
            "" => Ok("us-east-1"),
            _ if REGIONS.contains(&region) => Ok(region),
            _ => Err(bad("Unsupported local region.")),
        }
    }
}

pub struct Invocation<'a> {
    pub region: &'a str,
    pub api: &'a str,
    pub stage: &'a str,
    pub suffix: &'a str,
}
pub fn invocation<'a>(
    scope: &Scope<'a>,
    endpoint: &'a str,
    method: &str,
    bytes: usize,
) -> Result<Invocation<'a>> {
    if !http_method(method) || method == "ANY" {
        return Err(bad("Unsupported local REST invocation method."));
    }
    let mut parts = endpoint.splitn(4, '/');
    let region = parts.next().unwrap_or_default();
    let api = parts.next().unwrap_or_default();
    let stage = parts.next().unwrap_or_default();
    if !id(api) || !stage_name(stage) {
        return Err(bad("Use a local regional API stage path."));
    }
    let region = scope.region("execute-api", region)?;
    if bytes > EVENT_LIMIT {
        return Err(bad("REST body exceeds256KiB."));
    }
    Ok(Invocation {
        region,
        api,
        stage,
        suffix: parts.next().unwrap_or_default(),
    })
}

pub fn application_header(key: &str, value: &str) -> bool {
    !(matches!(
        key,
        "cookie" | "connection" | "proxy-authorization" | "x-amz-security-token"
    ) || key.starts_with("x-simulator-")
        || key == "authorization"
            && value
                .split(' ')
                .next()
                .is_some_and(|scheme| scheme.eq_ignore_ascii_case("AWS4-HMAC-SHA256")))
}
pub fn download_header(key: &str) -> bool {
    matches!(key, "content-language" | "etag") || key.starts_with("x-app-")
}

#[cfg(test)]
mod tests;

pub fn proxy_output(status: i64, binary: bool, expanded_size: usize) -> bool {
    (200..=599).contains(&status) && !binary && expanded_size <= EVENT_LIMIT
}
