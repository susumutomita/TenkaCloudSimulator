//! What a request asks for: who signed it for which Region, its route, its
//! query and its JSON body. Nothing here reads the state.
use super::*;
use crate::bedrock_runtime::{members, too_deep};
use crate::shared::wire::normalize;
use http::{HeaderMap, Request};
use percent_encoding::percent_decode_str;
use serde_json::value::RawValue;
use tenka_sim_rules::aws::REGIONS;
use tenka_sim_rules::policy::quoted_key;
use workspaces::Change;

pub(super) type Input = Request<Vec<u8>>;

const BODY: usize = 64 << 10;
const MESSAGE: usize = 1 << 20;
pub(super) const IDS: usize = 100;

/// The documented API versions, the newest first.
const VERSIONS: [&str; 2] = ["2026-10-21", "2023-06-01"];

#[derive(Clone, Copy)]
pub(super) enum Operation {
    CreateWorkspace,
    ListWorkspaces,
    GetWorkspace,
    UpdateWorkspace,
    ArchiveWorkspace,
    CreateFile,
    ListFiles,
    GetFile,
    DeleteFile,
    GetFileContent,
    CreateMessage,
    ListModels,
    GetModel,
}

/// A method, a path below /v1/ in which {id} stands for one segment, and the
/// query parameters that the operation knows.
type Route = (
    &'static str,
    &'static str,
    Operation,
    &'static [&'static str],
);

#[rustfmt::skip]
const ROUTES: [Route; 13] = [
    ("POST", "organizations/workspaces", Operation::CreateWorkspace, &[]),
    ("GET", "organizations/workspaces", Operation::ListWorkspaces, &["limit", "after_id", "before_id", "ids[]", "include_archived", "include_default"]),
    ("GET", "organizations/workspaces/{id}", Operation::GetWorkspace, &[]),
    ("POST", "organizations/workspaces/{id}", Operation::UpdateWorkspace, &[]),
    ("POST", "organizations/workspaces/{id}/archive", Operation::ArchiveWorkspace, &[]),
    ("POST", "files", Operation::CreateFile, &[]),
    ("GET", "files", Operation::ListFiles, &["limit", "page", "ids[]"]),
    ("GET", "files/{id}", Operation::GetFile, &[]),
    ("DELETE", "files/{id}", Operation::DeleteFile, &[]),
    ("GET", "files/{id}/content", Operation::GetFileContent, &[]),
    ("POST", "messages", Operation::CreateMessage, &[]),
    ("GET", "models", Operation::ListModels, &["limit", "after_id", "before_id", "lifecycle[]"]),
    ("GET", "models/{id}", Operation::GetModel, &[]),
];

/// Routes that the service has and the simulator does not.
#[rustfmt::skip]
const UNAVAILABLE: [&str; 18] = [
    "messages/count_tokens", "messages/batches", "skills", "agents", "deployments", "deployment_runs", "sessions", "environments", "vaults",
    "memory_stores", "webhooks", "user_profiles", "compliance", "organizations/external_keys", "organizations/telemetry_destinations",
    "organizations/analytics", "organizations/usage_report", "organizations/cost_report",
];

pub(super) fn operations() -> Vec<String> {
    ROUTES
        .iter()
        .map(|(method, path, ..)| format!("{method} /v1/{path}"))
        .collect()
}

/// Text for an answer: each byte that is no UTF-8 becomes one U+FFFD.
pub(super) fn text(bytes: &[u8]) -> String {
    let mut out = String::new();
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| '\u{fffd}'));
    }
    out
}

/// A Go string literal.
pub(super) fn quote(bytes: &[u8]) -> String {
    let mut out = String::from("\"");
    for chunk in bytes.utf8_chunks() {
        let valid = quoted_key(chunk.valid());
        out.push_str(&valid[1..valid.len() - 1]);
        out.extend(chunk.invalid().iter().map(|b| format!("\\x{b:02x}")));
    }
    out.push('"');
    out
}

/// Percent decoding that refuses a broken escape.
pub(super) fn decode(bytes: &[u8], form: bool) -> Option<Vec<u8>> {
    let mut out = Vec::with_capacity(bytes.len());
    let mut rest = bytes;
    while let [first, tail @ ..] = rest {
        rest = tail;
        out.push(match first {
            b'%' => {
                let digit = |at: usize| char::from(*tail.get(at)?).to_digit(16);
                rest = tail.get(2..)?;
                (digit(0)? << 4 | digit(1)?) as u8
            }
            b'+' if form => b' ',
            other => *other,
        });
    }
    Some(out)
}

fn header(headers: &HeaderMap, name: &str) -> String {
    headers
        .get(name)
        .map(|value| text(value.as_bytes()))
        .unwrap_or_default()
}

fn signed(authorization: &str) -> &str {
    let scope = authorization.split_once("Credential=");
    scope
        .and_then(|(_, s)| s.split('/').nth(3))
        .unwrap_or_default()
}

/// Recognizes a request by its service name. A request with an API key has no
/// signing scope, so the version header that every Claude client sends
/// identifies it, and it gets a refusal in the terms of that API.
fn selected(headers: &HeaderMap, path: &[u8]) -> bool {
    let hint = header(headers, "x-simulator-service");
    let authorization = header(headers, "authorization");
    let signed = signed(&authorization);
    hint == SERVICE
        || signed == SERVICE
        || hint.is_empty()
            && signed.is_empty()
            && !header(headers, "anthropic-version").is_empty()
            && path.starts_with(b"/v1/")
}

pub fn matches(request: &Input) -> bool {
    let path: Vec<u8> = percent_decode_str(request.uri().path()).collect();
    selected(request.headers(), &path)
}

/// The most bytes of a body that the service looks at, for a request to this
/// service. The path is the decoded one of the provider.
pub fn body_limit(headers: &HeaderMap, path: &str) -> Option<usize> {
    let limit = match path {
        "/v1/files" => form::FORM_BYTES,
        "/v1/messages" => MESSAGE,
        _ => BODY,
    };
    selected(headers, path.as_bytes()).then_some(limit)
}

fn unauthenticated(message: &str) -> Error {
    refused(401, "authentication_error", message)
}

/// Checks the dummy signing scope. The access layer has already authenticated
/// the caller; these credentials give no authority.
fn region(headers: &HeaderMap) -> Result<&'static str> {
    let mut region = header(headers, "x-simulator-region");
    let authorization = header(headers, "authorization");
    if authorization.starts_with("Bearer ") || !header(headers, "x-api-key").is_empty() {
        return Err(unauthenticated(
            "The simulator issues no Claude Platform on AWS API keys. Sign requests with dummy TCSIM SigV4 credentials.",
        ));
    }
    if !header(headers, "x-amz-security-token").is_empty() {
        return Err(unauthenticated(
            "Session credentials are not supported for this service.",
        ));
    }
    if !authorization.is_empty() {
        let scope = authorization
            .split_once("Credential=")
            .unwrap_or_default()
            .1;
        let scope = scope.split(',').next().unwrap_or_default().trim();
        let parts: Vec<&str> = scope.split('/').collect();
        let [key, _, scoped, SERVICE, "aws4_request"] = parts[..] else {
            return Err(unsigned());
        };
        if !authorization.starts_with("AWS4-HMAC-SHA256 ") || !key.starts_with("TCSIM") {
            return Err(unsigned());
        }
        if !region.is_empty() && region != scoped {
            return Err(invalid(
                "The Region header and the credential scope disagree.",
            ));
        }
        region = scoped.to_owned();
    }
    let wanted = if region.is_empty() {
        "us-east-1"
    } else {
        &region
    };
    REGIONS
        .iter()
        .find(|name| **name == wanted)
        .copied()
        .ok_or_else(|| invalid("The simulator does not serve this Region."))
}

fn unsigned() -> Error {
    unauthenticated(
        "Sign requests with dummy TCSIM SigV4 credentials and the service name aws-external-anthropic.",
    )
}

/// The path as Go's URL.EscapedPath returns it: as it was sent, unless it has a
/// byte that must be escaped.
fn escaped(path: &str) -> String {
    let plain = |b: u8| b.is_ascii_alphanumeric() || b"-_.~$&+,/:;=@".contains(&b);
    if path.bytes().all(|b| plain(b) || b"!'()*[]%".contains(&b)) {
        return path.to_owned();
    }
    let mut out = String::new();
    for byte in percent_decode_str(path) {
        if plain(byte) {
            out.push(char::from(byte));
        } else {
            out.push_str(&format!("%{byte:02X}"));
        }
    }
    out
}

fn segments_match(pattern: &str, route: &str) -> bool {
    let (mut wanted, mut given) = (pattern.split('/'), route.split('/'));
    loop {
        match (wanted.next(), given.next()) {
            (None, None) => return true,
            (Some(w), Some(g)) if w == "{id}" || w == g => {}
            _ => return false,
        }
    }
}

fn route(method: &str, path: &str) -> Result<(&'static Route, String)> {
    let sent = escaped(path);
    if let Some(route) = sent.strip_prefix("/v1/") {
        if let Some(found) = ROUTES
            .iter()
            .find(|(m, pattern, ..)| *m == method && segments_match(pattern, route))
        {
            let object = found.1.find("{id}").map(|at| &route[at..]);
            let object = object.and_then(|rest| rest.split('/').next());
            return Ok((found, object.unwrap_or_default().to_owned()));
        }
        for prefix in UNAVAILABLE {
            let rest = route.strip_prefix(prefix);
            if rest.is_some_and(|r| r.is_empty() || r.starts_with('/')) {
                return Err(unimplemented(format!(
                    "The simulator does not implement /v1/{prefix}."
                )));
            }
        }
    }
    let path: Vec<u8> = percent_decode_str(path).collect();
    Err(missing(format!(
        "Claude Platform on AWS has no {method} {}.",
        text(&path)
    )))
}

fn unimplemented(message: String) -> Error {
    Error::Refused(Fault {
        status: 501,
        kind: "api_error",
        message,
        code: None,
        last: true,
    })
}

/// The decoded parameters in their order. All are known to the route.
pub(super) struct Query(Vec<(String, String)>);

impl Query {
    fn parse(raw: &str, allowed: &[&str]) -> Result<Self> {
        let malformed = || invalid("The query string is malformed.");
        // net/url reads no more parameters than this.
        if raw.split('&').count() > 10_000 || raw.contains(';') {
            return Err(malformed());
        }
        let mut pairs = Vec::new();
        for pair in raw.split('&').filter(|pair| !pair.is_empty()) {
            let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
            let name = decode(name.as_bytes(), true).ok_or_else(malformed)?;
            let value = decode(value.as_bytes(), true).ok_or_else(malformed)?;
            pairs.push((name, text(&value)));
        }
        let mut known = Vec::<(String, String)>::new();
        for (name, value) in pairs {
            let Some(name) = allowed.iter().find(|a| a.as_bytes() == name) else {
                return Err(invalid(format!(
                    "The query parameter {} is not supported here.",
                    quote(&name)
                )));
            };
            if !name.ends_with("[]") && known.iter().any(|(k, _)| k == name) {
                return Err(invalid(format!("The query parameter {name} is repeated.")));
            }
            known.push(((*name).to_owned(), value));
        }
        Ok(Self(known))
    }

    fn find(&self, name: &str) -> Option<&str> {
        self.all(name).next()
    }

    pub(super) fn all(&self, name: &str) -> impl Iterator<Item = &str> {
        self.0
            .iter()
            .filter(move |(key, _)| key == name)
            .map(|(_, value)| value.as_str())
    }

    pub(super) fn has(&self, name: &str) -> bool {
        self.find(name).is_some()
    }

    pub(super) fn get(&self, name: &str) -> &str {
        self.find(name).unwrap_or_default()
    }

    pub(super) fn limit(&self) -> Result<usize> {
        let Some(given) = self.find("limit") else {
            return Ok(20);
        };
        given
            .parse()
            .ok()
            .filter(|limit| (1..=1000).contains(limit))
            .ok_or_else(|| invalid("limit must be an integer from 1 to 1000."))
    }

    pub(super) fn flag(&self, name: &str) -> Result<bool> {
        match self.get(name) {
            "true" => Ok(true),
            "false" | "" => Ok(false),
            _ => Err(invalid(format!("{name} must be true or false."))),
        }
    }

    pub(super) fn ids(&self) -> Result<Vec<String>> {
        let mut ids: Vec<String> = self.all("ids[]").map(str::to_owned).collect();
        ids.sort();
        ids.dedup();
        if ids.len() > IDS {
            return Err(invalid(format!("ids[] accepts at most {IDS} IDs.")));
        }
        Ok(ids)
    }
}

/// An accepted request before the IAM decision.
pub(super) struct Call {
    pub(super) region: &'static str,
    pub(super) version: &'static str,
    pub(super) operation: Operation,
    /// The ID in the path.
    pub(super) object: String,
    pub(super) query: Query,
    /// Whether the call is about a workspace itself, not about its content.
    pub(super) organization: bool,
}

impl Call {
    pub(super) fn parse(request: &Input, ordinary: bool) -> Result<Self> {
        let headers = request.headers();
        for name in [
            "Authorization",
            "X-Simulator-Service",
            "X-Simulator-Region",
            "X-Simulator-Principal",
            "Anthropic-Version",
            "Anthropic-Workspace-Id",
            "Content-Type",
        ] {
            if headers.get_all(name).iter().nth(1).is_some() {
                return Err(invalid(format!(
                    "Duplicate {name} headers are not supported."
                )));
            }
        }
        let region = region(headers)?;
        if !ordinary {
            return Err(unauthenticated(
                "An ordinary authenticated local exercise identity is required.",
            ));
        }
        let version = header(headers, "anthropic-version");
        let Some(version) = VERSIONS.into_iter().find(|v| *v == version) else {
            return Err(invalid(format!(
                "anthropic-version must be one of {}.",
                VERSIONS.join(", ")
            )));
        };
        for name in ["anthropic-beta", "anthropic-user-profile-id"] {
            if !header(headers, name).is_empty() {
                return Err(invalid(format!(
                    "The simulator does not support the {name} header."
                )));
            }
        }
        let uri = request.uri();
        let (found, object) = route(request.method().as_str(), uri.path())?;
        let (_, path, operation, allowed) = *found;
        Ok(Self {
            region,
            version,
            operation,
            object,
            query: Query::parse(uri.query().unwrap_or_default(), allowed)?,
            organization: path.starts_with("organizations/"),
        })
    }
}

pub(super) fn workspace_header(headers: &HeaderMap) -> Result<String> {
    Some(header(headers, "anthropic-workspace-id"))
        .filter(|id| workspaces::valid_id(id))
        .ok_or_else(|| {
            invalid("The anthropic-workspace-id header must select a workspace, such as wrkspc_01AbCdEf23GhIj.")
        })
}

fn json(request: &Input, limit: usize) -> Result<&str> {
    let body = request.body();
    if body.len() > limit {
        return Err(too_large(limit));
    }
    let media = tenka_sim_wire::local::content_type(&header(request.headers(), "content-type"));
    if !body.is_empty() && media.is_none_or(|(kind, _)| kind != "application/json") {
        return Err(invalid("Content-Type must be application/json."));
    }
    std::str::from_utf8(body).map_err(|_| invalid("The request body must be UTF-8."))
}

pub(super) fn message(request: &Input) -> Result<&[u8]> {
    json(request, MESSAGE).map(str::as_bytes)
}

pub(super) fn no_members(request: &Input) -> Result<()> {
    match json(request, BODY)?.trim() {
        "" | "{}" => Ok(()),
        _ => Err(invalid("Archive takes no request body.")),
    }
}

fn object<'a>(raw: &'a str, at: &str) -> Result<BTreeMap<String, &'a RawValue>> {
    members(raw, at).map_err(|error| match error {
        bedrock_runtime::Error::Invalid(message) => invalid(message),
        other => Error::Inference(other),
    })
}

/// The members of a workspace to create or to change. Null removes a tag.
pub(super) fn change(request: &Input, creating: bool) -> Result<Change> {
    let body = normalize(json(request, BODY)?.as_bytes());
    let body = std::str::from_utf8(&body).map_err(|_| Error::State)?;
    if too_deep(body) {
        return Err(invalid("The request body must be one JSON object."));
    }
    let mut change = Change::default();
    for (name, raw) in object(body, "The request body")? {
        let raw = raw.get();
        let absent = raw == "null";
        let string = || serde_json::from_str::<Option<String>>(raw).ok().flatten();
        match name.as_str() {
            "display_color" if absent && creating => {}
            "name" | "display_color" => {
                let value = string().ok_or_else(|| invalid(format!("{name} must be a string.")))?;
                if name == "name" {
                    change.name = Some(value);
                } else {
                    change.color = Some(value);
                }
            }
            "tags" if absent => {}
            "tags" => {
                for (key, value) in object(raw, "tags")? {
                    let value = serde_json::from_str::<Option<String>>(value.get())
                        .ok()
                        .filter(|value| value.is_some() || !creating)
                        .ok_or_else(|| invalid("tags must map strings to strings."))?;
                    change.tags.insert(key, value);
                }
            }
            "data_residency" | "external_key_id" | "user_profile_id" => {
                if !absent {
                    return Err(invalid(format!("{name} cannot be set in the simulator.")));
                }
            }
            _ => {
                return Err(invalid(format!(
                    "The member {} is not supported.",
                    quoted_key(&name)
                )));
            }
        }
    }
    Ok(change)
}
