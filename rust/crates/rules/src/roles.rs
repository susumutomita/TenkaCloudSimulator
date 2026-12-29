//! IAM Query role rules. Documents stay on the provider side of the boundary.
use crate::policy::{ADMINISTRATOR, PolicyContext};
use alloc::{string::String, vec, vec::Vec};
pub mod http;
pub mod policies;
pub mod policy_store;
pub mod profiles;
mod trust;
pub mod users;
pub use trust::Trust;

#[derive(Debug, PartialEq, Eq)]
pub struct Error {
    pub code: &'static str,
    pub message: String,
}
impl Error {
    pub fn new(code: &'static str, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
    pub fn invalid(message: &str) -> Self {
        Self::new("ValidationError", message)
    }
    pub fn malformed(message: impl Into<String>) -> Self {
        Self::new("MalformedPolicyDocument", message)
    }
    pub fn limit(message: &str) -> Self {
        Self::new("LimitExceeded", message)
    }
    pub fn missing(message: impl Into<String>) -> Self {
        Self::new("NoSuchEntity", message)
    }
}

pub fn fields(action: &str) -> Option<&'static [&'static str]> {
    Some(match action {
        "CreateRole" => &[
            "RoleName",
            "AssumeRolePolicyDocument",
            "Description",
            "Path",
            "MaxSessionDuration",
            "PermissionsBoundary",
        ],
        "PutRolePermissionsBoundary" => &["RoleName", "PermissionsBoundary"],
        "DeleteRolePermissionsBoundary" | "GetRole" | "DeleteRole" => &["RoleName"],
        "ListRoles" => &["PathPrefix", "Marker", "MaxItems"],
        "PutRolePolicy" => &["RoleName", "PolicyName", "PolicyDocument"],
        "GetRolePolicy" | "DeleteRolePolicy" => &["RoleName", "PolicyName"],
        "ListRolePolicies" => &["RoleName", "Marker", "MaxItems"],
        "UpdateAssumeRolePolicy" => &["RoleName", "PolicyDocument"],
        _ => {
            return policies::fields(action)
                .or_else(|| profiles::fields(action))
                .or_else(|| users::fields(action));
        }
    })
}

pub const MAX_DOCUMENT: usize = 32 << 10;
pub const PREFIX: &str = "arn:aws:iam::000000000000:role/";
const POLICY_PREFIX: &str = "arn:aws:iam::000000000000:policy/";
const PINS: [(&str, &str); 3] = [
    (
        "/aws/AmazonSSMManagedInstanceCore",
        "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore",
    ),
    (
        "/aws/CloudWatchLambdaInsightsExecutionRolePolicy",
        "arn:aws:iam::aws:policy/CloudWatchLambdaInsightsExecutionRolePolicy",
    ),
    (
        "/aws/AWSLambdaBasicExecutionRole",
        "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole",
    ),
];

pub fn boundary_key(arn: &str) -> Option<&str> {
    PINS.iter()
        .find(|(_, a)| arn == *a)
        .map(|(k, _)| *k)
        .or_else(|| arn.strip_prefix(POLICY_PREFIX).filter(|s| inline_name(s)))
}
pub fn boundary_arn(key: &str) -> String {
    PINS.iter().find(|(k, _)| key == *k).map_or_else(
        || alloc::format!("{POLICY_PREFIX}{key}"),
        |(_, a)| String::from(*a),
    )
}

pub fn role_name(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_-".contains(&b))
}
pub fn inline_name(name: &str) -> bool {
    (1..=128).contains(&name.len()) && name.bytes().all(inline_byte)
}
fn inline_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b"_+=,.@-".contains(&b)
}
pub fn check(action: &str, name: &str, boundary: Option<&str>) -> Result<(), Error> {
    if action != "ListRoles" && (!role_name(name) || name.eq_ignore_ascii_case(ADMINISTRATOR)) {
        return Err(Error::invalid(
            "Use the documented non-reserved root-path role-name subset.",
        ));
    }
    if (boundary.is_some() || action == "PutRolePermissionsBoundary")
        && boundary_key(boundary.unwrap_or_default()).is_none()
    {
        return Err(Error::new(
            "InvalidInput",
            "PermissionsBoundary must be the ARN of a local customer policy or of a supported AWS-managed policy.",
        ));
    }
    Ok(())
}
pub fn conditions(
    action: &str,
    requested: &str,
    current: &str,
) -> (PolicyContext, Vec<&'static str>) {
    let mut absent = vec!["iam:PassedToService", "iam:PolicyARN"];
    let mut values = PolicyContext::new();
    let boundary = match action {
        "CreateRole" | "PutRolePermissionsBoundary" => requested,
        "DeleteRolePermissionsBoundary" | "PutRolePolicy" | "DeleteRolePolicy" => current,
        _ => "",
    };
    if boundary.is_empty() {
        absent.push("iam:PermissionsBoundary");
    } else {
        values.insert("iam:PermissionsBoundary".into(), boundary.into());
    }
    (values, absent)
}
pub fn duration(path: &str, raw: &str, description: Option<&str>) -> Result<i64, Error> {
    if !matches!(path, "" | "/") {
        return Err(Error::new(
            "NotImplemented",
            "Only the root role path is supported.",
        ));
    }
    let duration = if raw.is_empty() {
        3600
    } else {
        raw.parse()
            .map_err(|_| Error::invalid("MaxSessionDuration must be an integer."))?
    };
    let description = description
        .filter(|s| s.chars().count() <= 1000)
        .ok_or_else(|| {
            Error::invalid("Description must use at most1000 permitted IAM characters.")
        })?;
    if !description
        .chars()
        .all(|c| matches!(c,'\t'|'\r'|'\n'|' '..='~'|'\u{a1}'..='\u{ff}'))
    {
        return Err(Error::invalid(
            "Description contains characters outside the documented IAM range.",
        ));
    }
    if !(3600..=43200).contains(&duration) {
        return Err(Error::invalid(
            "Use the root-path local role-name subset and duration3600–43200.",
        ));
    }
    Ok(duration)
}
pub fn max_items(raw: &str) -> Result<usize, Error> {
    if raw.is_empty() {
        return Ok(100);
    }
    raw.parse()
        .ok()
        .filter(|n| (1..=1000).contains(n))
        .ok_or_else(|| Error::invalid("MaxItems must be1–1000."))
}
pub fn check_inline(name: &str, document: &str) -> Result<(), Error> {
    if !inline_name(name) || document.len() > MAX_DOCUMENT {
        return Err(Error::malformed(
            "Use a named inline policy of at most32KiB.",
        ));
    }
    Ok(())
}

pub fn generation(id: &str, prefix: &str) -> bool {
    id.strip_prefix(prefix)
        .is_some_and(|id| id.len() == 16 && id.bytes().all(|b| matches!(b,b'0'..=b'9'|b'A'..=b'F')))
}
pub fn managed_text(s: &str, max: usize) -> bool {
    s.chars().count() <= max
        && s.chars()
            .all(|c| matches!(c, '\t' | '\n' | '\r' | ' '..='\u{ff}'))
}
pub fn managed_document(s: &str) -> bool {
    if s.len() > MAX_DOCUMENT || !managed_text(s, MAX_DOCUMENT) {
        return false;
    }
    // Compact JSON removes whitespace only between tokens. The policy parser
    // independently verifies the JSON grammar.
    let (mut quoted, mut escaped, mut size) = (false, false, 0);
    for c in s.chars() {
        if !quoted && c.is_ascii_whitespace() {
            continue;
        }
        size += 1;
        if escaped {
            escaped = false
        } else if c == '"' {
            quoted = !quoted
        } else if quoted && c == '\\' {
            escaped = true
        }
    }
    size <= 6144
}
