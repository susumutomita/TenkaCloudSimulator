//! Parameter Store decisions over a single policy and resource snapshot.
use crate::{
    aws::{ACCOUNT, REGIONS},
    handoff::{Scope, Target},
    policy::{self, Decision, Policy, PolicyContext},
};
use alloc::{format, string::String, vec::Vec};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Operation {
    Put,
    Get,
    Many,
    Delete,
    Batch,
    Describe,
    Path,
}
use Operation::*;

#[derive(Debug)]
pub struct Failure {
    pub code: &'static str,
    pub message: String,
}
pub type Result<T> = core::result::Result<T, Failure>;
impl Failure {
    pub fn new(code: &'static str, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }
    pub fn invalid(message: impl Into<String>) -> Self {
        Self::new("ValidationException", message)
    }
    pub fn denied(message: impl Into<String>) -> Self {
        Self::new("AccessDeniedException", message)
    }
    pub fn missing() -> Self {
        Self::new(
            "ParameterNotFound",
            "The specified parameter does not exist.",
        )
    }
    pub fn internal() -> Self {
        Self::new(
            "InternalServerError",
            "Simulator parameter state operation failed.",
        )
    }
}
const NAME: &str = "Use a parameter name of up to 1011 characters and at most 15 path levels; labels/versions/ARN selectors are not supported.";
const NAMES: &str = "Names requires 1–10 names.";
pub const TOKEN: &str = "Invalid pagination token for this request.";
pub const ALIAS: &str = "alias/aws/ssm";

pub fn region<'a>(header: &'a str, authorization: &'a str, token: bool) -> Result<&'a str> {
    let credential = authorization
        .split_once("Credential=")
        .map_or("", |(_, v)| v);
    if !authorization.is_empty() && !credential.starts_with("TCSIM") {
        return Err(Failure::denied(
            "Use unsigned requests or dummy TCSIM credentials.",
        ));
    }
    if token {
        return Err(Failure::invalid("Session tokens are not supported."));
    }
    let mut region = if header.is_empty() {
        "us-east-1"
    } else {
        header
    };
    let mut parts = credential.split('/');
    if let (Some(scope), Some(_)) = (parts.nth(2), parts.next()) {
        if !header.is_empty() && region != scope {
            return Err(Failure::invalid(
                "Region header and credential scope disagree.",
            ));
        }
        region = scope;
    }
    if !REGIONS.contains(&region) {
        return Err(Failure::invalid("Unsupported simulator region."));
    }
    Ok(region)
}

fn trim(name: &str) -> &str {
    name.strip_prefix('/').unwrap_or(name)
}
pub fn valid(name: &str) -> bool {
    let key = trim(name);
    name.len() <= 1011
        && name.matches('/').count() <= 15
        && !key
            .get(..3)
            .is_some_and(|p| p.eq_ignore_ascii_case("aws") || p.eq_ignore_ascii_case("ssm"))
        && key.split('/').all(|p| {
            !p.is_empty()
                && p.bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.'))
        })
}
pub fn arn(region: &str, name: &str) -> String {
    format!("arn:aws:ssm:{region}:{ACCOUNT}:parameter/{}", trim(name))
}
fn kms(region: &str, id: &str) -> String {
    format!("arn:aws:kms:{region}:{ACCOUNT}:{id}")
}

impl Operation {
    pub fn parse(name: &str) -> Result<Self> {
        Ok(match name {
            "PutParameter" => Put,
            "GetParameter" => Get,
            "GetParameters" => Many,
            "DeleteParameter" => Delete,
            "DeleteParameters" => Batch,
            "DescribeParameters" => Describe,
            "GetParametersByPath" => Path,
            _ => {
                return Err(Failure::new(
                    "UnknownOperationException",
                    "This SSM operation is not implemented.",
                ));
            }
        })
    }
    pub fn fields(self) -> &'static [&'static str] {
        match self {
            Put => &[
                "Name",
                "Value",
                "Type",
                "Description",
                "Overwrite",
                "Tier",
                "DataType",
                "KeyId",
            ],
            Get => &["Name", "WithDecryption"],
            Many => &["Names", "WithDecryption"],
            Delete => &["Name"],
            Batch => &["Names"],
            Describe => &["MaxResults", "NextToken"],
            Path => &[
                "Path",
                "Recursive",
                "MaxResults",
                "NextToken",
                "WithDecryption",
            ],
        }
    }
    pub fn check(self, region: &str, name: &str, scope: Option<&Scope>) -> Result<()> {
        if matches!(self, Put | Get | Delete) && !valid(name) {
            return Err(Failure::invalid(NAME));
        }
        if let Some(scope) = scope
            && !(matches!(self, Get | Put)
                && region == scope.region
                && matches!(&scope.target,Target::ParameterName(key) if name==key))
        {
            return Err(Failure::denied("Request outside console session scope."));
        }
        Ok(())
    }
    pub fn resource(self, region: &str, name: &str, path: &str) -> String {
        match self {
            Describe => "*".into(),
            Path => format!("{}/*", arn(region, path.strip_suffix('/').unwrap_or(path))),
            _ => arn(region, name),
        }
    }
}

pub fn count(names: &[String]) -> Result<()> {
    if !(1..=10).contains(&names.len()) {
        return Err(Failure::invalid(NAMES));
    }
    Ok(())
}
pub fn delete_names(names: Vec<String>, fields: usize) -> Result<Vec<String>> {
    if fields > 1 {
        return Err(Failure::invalid("Use exactly one Names field."));
    }
    count(&names)?;
    let mut unique = Vec::new();
    for n in names {
        if !valid(&n) {
            return Err(Failure::invalid(NAME));
        }
        if !unique.contains(&n) {
            unique.push(n)
        }
    }
    Ok(unique)
}

pub struct Access<'a> {
    pub admin: bool,
    pub policy: Option<&'a Policy>,
    pub user_id: &'a str,
}
impl Access<'_> {
    pub fn authorize(&self, op: Operation, action: &str, resource: &str) -> Decision {
        let mut values = PolicyContext::new();
        if !self.user_id.is_empty() && op != Batch {
            values.insert("aws:userid".into(), self.user_id.into());
        }
        policy::decision(
            self.admin,
            self.policy,
            &format!("ssm:{action}"),
            resource,
            Some((&values, &[])),
        )
    }
    pub fn key_allowed(&self, region: &str, encrypt: bool) -> bool {
        self.admin
            || self.policy.is_some_and(|p| {
                [ALIAS, "key/aws-ssm"].iter().all(|id| {
                    p.evaluate(
                        if encrypt {
                            "kms:Encrypt"
                        } else {
                            "kms:Decrypt"
                        },
                        &kms(region, id),
                    ) != Decision::ExplicitDeny
                })
            })
    }
}
pub fn supported(kind: &str) -> bool {
    matches!(kind, "SecureString" | "String" | "StringList")
}
pub fn put_kind<'a>(
    region: &str,
    kind: &'a str,
    overwrite: bool,
    prior: Option<&'a str>,
    key: bool,
    id: Option<&str>,
) -> Result<&'a str> {
    let kind = if kind.is_empty() && overwrite {
        prior.ok_or_else(Failure::missing)?
    } else {
        kind
    };
    if !supported(kind) || kind == "SecureString" && !key {
        return Err(Failure::invalid(
            "Use String, StringList, or SecureString with a configured SSM key.",
        ));
    }
    if id.is_some_and(|id| kind != "SecureString" || (id != ALIAS && id != kms(region, ALIAS))) {
        return Err(Failure::invalid(
            "Only the default alias/aws/ssm key is supported.",
        ));
    }
    Ok(kind)
}
pub fn validate_value(
    kind: &str,
    tier: &str,
    data_type: &str,
    value: &str,
    description: &str,
) -> Result<()> {
    if !matches!(tier, "" | "Standard") || !matches!(data_type, "" | "text") {
        return Err(Failure::invalid(
            "Only Standard tier and text data type are supported.",
        ));
    }
    if !(1..=4096).contains(&value.len()) || description.len() > 1024 {
        return Err(Failure::invalid(
            "Use a 1–4096 byte UTF-8 value and description up to 1024 bytes.",
        ));
    }
    if kind == "StringList" && value.split(',').any(|v| v.trim().is_empty()) {
        return Err(Failure::invalid("StringList elements cannot be empty."));
    }
    Ok(())
}
pub fn version(prior: Option<(&str, i64)>, overwrite: bool, kind: &str, total: i64) -> Result<i64> {
    match prior {
        Some(_) if !overwrite => Err(Failure::new(
            "ParameterAlreadyExists",
            "Use Overwrite to replace an existing parameter.",
        )),
        None if total >= 1000 => Err(Failure::new(
            "ParameterLimitExceeded",
            "Simulator parameter limit reached.",
        )),
        Some(("SecureString", _)) if kind != "SecureString" => Err(Failure::invalid(
            "A SecureString cannot be changed to a plaintext type.",
        )),
        Some((_, i64::MAX)) if kind == "SecureString" => Err(Failure::invalid(
            "SecureString requires an enabled local key and a valid Standard parameter.",
        )),
        Some((_, v)) => v.checked_add(1).ok_or_else(Failure::internal),
        None => Ok(1),
    }
}
pub struct Listing {
    pub limit: usize,
    pub prefix: String,
    path: Option<String>,
    recursive: bool,
}
impl Listing {
    pub fn new(region: &str, op: Operation, path: &str, recursive: bool, max: i64) -> Result<Self> {
        let parent = path.strip_suffix('/').unwrap_or(path);
        if op == Path && (!path.starts_with('/') || path != "/" && !valid(parent)) {
            return Err(Failure::invalid("Use a slash-prefixed hierarchy path."));
        }
        let cap = if op == Path { 10 } else { 50 };
        if !(0..=cap).contains(&max) {
            return Err(Failure::invalid("MaxResults exceeds the supported limit."));
        }
        let action = if op == Path {
            "GetParametersByPath"
        } else {
            "DescribeParameters"
        };
        Ok(Self {
            limit: if max == 0 { cap } else { max } as usize,
            prefix: format!("{region}|{action}|{path}|{recursive}|"),
            path: (op == Path).then(|| format!("{parent}/")),
            recursive,
        })
    }
    pub fn matches(&self, name: &str, cursor: &[u8]) -> bool {
        name.as_bytes() > cursor
            && self.path.as_ref().is_none_or(|p| {
                name.strip_prefix(p)
                    .is_some_and(|rest| self.recursive || !rest.contains('/'))
            })
    }
}
