//! IAM managed policy Query admission and pagination. The caller performs
//! role lookup before authorization, but reports lookup errors only after it.
use super::{
    ADMINISTRATOR, Error, PINS, POLICY_PREFIX, PREFIX, PolicyContext, boundary_key, inline_name,
    role_name,
};
use alloc::{collections::BTreeMap, format, string::String, vec, vec::Vec};
use serde::{Deserialize, Serialize};

pub fn fields(action: &str) -> Option<&'static [&'static str]> {
    Some(match action {
        "CreatePolicy" => &["PolicyName", "PolicyDocument", "Path", "Description"],
        "GetPolicy" | "DeletePolicy" => &["PolicyArn"],
        "ListPolicies" => &[
            "Scope",
            "OnlyAttached",
            "PathPrefix",
            "PolicyUsageFilter",
            "Marker",
            "MaxItems",
        ],
        "CreatePolicyVersion" => &["PolicyArn", "PolicyDocument", "SetAsDefault"],
        "GetPolicyVersion" | "SetDefaultPolicyVersion" | "DeletePolicyVersion" => {
            &["PolicyArn", "VersionId"]
        }
        "ListPolicyVersions" => &["PolicyArn", "Marker", "MaxItems"],
        "AttachRolePolicy" | "DetachRolePolicy" => &["RoleName", "PolicyArn"],
        "ListAttachedRolePolicies" => &["RoleName", "PathPrefix", "Marker", "MaxItems"],
        _ => return None,
    })
}

fn invalid(message: &str) -> Error {
    Error::new("InvalidInput", message)
}
fn unsupported(message: &str) -> Error {
    Error::new("NotImplemented", message)
}

pub struct Query {
    action: String,
    pub arn: String,
    pub role_name: Option<String>,
    pub set_default: bool,
}

pub fn validate(action: &str, params: &BTreeMap<String, String>) -> Result<Query, Error> {
    let get = |key: &str| params.get(key).map_or("", String::as_str);
    let arn = match action {
        "CreatePolicy" => {
            let name = get("PolicyName");
            if !inline_name(name) || get("PolicyDocument").is_empty() {
                return Err(invalid("PolicyName and PolicyDocument are required."));
            }
            if !matches!(get("Path"), "" | "/") {
                return Err(unsupported(
                    "Only root-path customer managed policies are supported.",
                ));
            }
            format!("{POLICY_PREFIX}{name}")
        }
        "ListPolicies" | "ListAttachedRolePolicies" => String::new(),
        _ => {
            let arn = get("PolicyArn");
            if boundary_key(arn).is_none() {
                return Err(invalid("Use an exact root-path local customer policy ARN."));
            }
            arn.into()
        }
    };
    if action == "CreatePolicyVersion" && get("PolicyDocument").is_empty() {
        return Err(invalid("PolicyDocument is required."));
    }
    if matches!(
        action,
        "GetPolicyVersion" | "SetDefaultPolicyVersion" | "DeletePolicyVersion"
    ) && !version_syntax(get("VersionId"))
    {
        return Err(invalid("Use a policy VersionId."));
    }
    if action == "ListPolicies" {
        if get("Scope") != "Local" {
            return Err(unsupported(
                "ListPolicies requires Scope=Local; AWS and combined catalogs are unavailable.",
            ));
        }
        if params.contains_key("OnlyAttached") {
            return Err(unsupported("OnlyAttached filtering is unavailable."));
        }
        if params.contains_key("PolicyUsageFilter") {
            return Err(unsupported("PolicyUsageFilter is unavailable."));
        }
    }
    if matches!(action, "ListPolicies" | "ListAttachedRolePolicies")
        && !matches!(get("PathPrefix"), "" | "/")
    {
        return Err(unsupported("Only the root PathPrefix is supported."));
    }
    let set_default = match (action, params.get("SetAsDefault").map(String::as_str)) {
        ("CreatePolicyVersion", Some("true")) => true,
        ("CreatePolicyVersion", Some("false") | None) => false,
        ("CreatePolicyVersion", _) => return Err(invalid("SetAsDefault must be true or false.")),
        _ => false,
    };
    let role_name = if matches!(
        action,
        "AttachRolePolicy" | "DetachRolePolicy" | "ListAttachedRolePolicies"
    ) {
        let name = get("RoleName");
        if !role_name(name) || name.eq_ignore_ascii_case(ADMINISTRATOR) {
            return Err(invalid("Use a non-reserved native role name."));
        }
        Some(name.into())
    } else {
        None
    };
    Ok(Query {
        action: action.into(),
        arn,
        role_name,
        set_default,
    })
}

impl Query {
    pub fn resource(&self, role_arn: Option<&str>) -> String {
        if let Some(name) = &self.role_name {
            return role_arn.map_or_else(|| format!("{PREFIX}{name}"), String::from);
        }
        if self.action == "ListPolicies" {
            "*".into()
        } else {
            self.arn.clone()
        }
    }
    pub fn conditions(&self, boundary: &str) -> (PolicyContext, Vec<&'static str>) {
        let mut values = PolicyContext::new();
        let mut absent = vec!["iam:PassedToService"];
        let attachment = matches!(
            self.action.as_str(),
            "AttachRolePolicy" | "DetachRolePolicy"
        );
        if attachment && !boundary.is_empty() {
            values.insert("iam:PermissionsBoundary".into(), boundary.into());
        } else {
            absent.push("iam:PermissionsBoundary");
        }
        if attachment {
            values.insert("iam:PolicyARN".into(), self.arn.clone());
        } else {
            absent.push("iam:PolicyARN");
        }
        (values, absent)
    }
    pub fn marker(&self, role_arn: &str) -> Marker {
        Marker {
            action: self.action.clone(),
            scope: if self.action == "ListPolicies" {
                "Local"
            } else {
                ""
            }
            .into(),
            prefix: "/".into(),
            parent_arn: match self.action.as_str() {
                "ListPolicyVersions" => self.arn.clone(),
                "ListAttachedRolePolicies" => role_arn.into(),
                _ => String::new(),
            },
            parent_id: String::new(),
            after: String::new(),
        }
    }
}

/// Only an omitted MaxItems uses the default. This check follows IAM evaluation.
pub fn max_items(raw: Option<&str>) -> Result<usize, Error> {
    match raw {
        None => Ok(100),
        Some(value) => value
            .parse()
            .ok()
            .filter(|n| (1..=1000).contains(n))
            .ok_or_else(|| invalid("MaxItems must be1–1000.")),
    }
}

fn cursor_version(value: &str) -> bool {
    value.strip_prefix('v').is_some_and(|digits| {
        matches!(digits.as_bytes().first(), Some(b'1'..=b'9'))
            && digits.bytes().all(|b| b.is_ascii_digit())
    })
}

pub(super) fn version_syntax(value: &str) -> bool {
    match value.split_once('.') {
        None => cursor_version(value),
        Some((version, suffix)) => {
            cursor_version(version)
                && suffix
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'-')
        }
    }
}

pub fn version_less(a: &str, b: &str) -> bool {
    let a = a.strip_prefix('v').unwrap_or(a);
    let b = b.strip_prefix('v').unwrap_or(b);
    (a.len(), a) < (b.len(), b)
}

pub fn attached_after(name: &str, arn: &str) -> String {
    PINS.iter()
        .find(|(_, pinned)| arn == *pinned)
        .map_or(name, |(key, _)| *key)
        .to_ascii_lowercase()
}

pub const MAX_MARKER: usize = 2048;
pub const MAX_DECODED: usize = 1536;

pub fn invalid_marker() -> Error {
    invalid("Invalid or mismatched managed-policy pagination marker.")
}

// Field order and spelling are significant for the canonical JSON bytes.
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Marker {
    pub action: String,
    pub scope: String,
    pub prefix: String,
    pub parent_arn: String,
    pub parent_id: String,
    pub after: String,
}
impl Marker {
    pub fn check(&self, expected: &Self) -> Result<(), Error> {
        if self.action != expected.action
            || self.scope != expected.scope
            || self.prefix != expected.prefix
            || self.parent_arn != expected.parent_arn
            || self.parent_id.is_empty() != expected.parent_arn.is_empty()
        {
            return Err(invalid_marker());
        }
        let valid = if self.action == "ListPolicyVersions" {
            cursor_version(&self.after)
        } else {
            let builtin = self.action == "ListAttachedRolePolicies"
                && PINS
                    .iter()
                    .any(|(key, _)| key.eq_ignore_ascii_case(&self.after));
            (inline_name(&self.after) || builtin)
                && !self.after.bytes().any(|b| b.is_ascii_uppercase())
        };
        if !valid {
            return Err(invalid_marker());
        }
        Ok(())
    }
    /// The generation is known only after loading the parent and page.
    pub fn bind(&mut self, id: &str) -> Result<(), Error> {
        if !self.parent_id.is_empty() && self.parent_id != id {
            return Err(invalid(if self.action == "ListPolicyVersions" {
                "Pagination marker refers to a different policy generation."
            } else {
                "Pagination marker refers to a different role generation."
            }));
        }
        self.parent_id = id.into();
        Ok(())
    }
}
