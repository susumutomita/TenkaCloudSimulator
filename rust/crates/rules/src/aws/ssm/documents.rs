//! SSM definition management only. Document content has no execution semantics.
use crate::{
    aws::ACCOUNT,
    parameters::{Failure, Result},
    policy::{Decision, Policy, decision},
};
use alloc::{
    format,
    string::{String, ToString},
    vec::Vec,
};
use serde::{Deserialize, Serialize};

pub const LIMIT: usize = 100;
pub const VERSION_LIMIT: i64 = 100;
pub const REQUEST_LIMIT: usize = 512 << 10;

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Operation {
    Create,
    Update,
    Get,
    Describe,
    Delete,
    List,
    Versions,
}
use Operation::*;

#[derive(Default, Deserialize)]
#[serde(rename_all = "PascalCase", default, deny_unknown_fields)]
pub struct Input {
    pub name: String,
    pub content: String,
    pub document_version: String,
    document_type: String,
    document_format: String,
    max_results: Option<i64>,
    pub next_token: String,
}
impl Input {
    pub fn size(&self) -> i64 {
        self.max_results.unwrap_or(50)
    }
}
impl Operation {
    pub fn from_target(target: &str) -> Option<Self> {
        Some(match target.strip_prefix("AmazonSSM.")? {
            "CreateDocument" => Create,
            "UpdateDocument" => Update,
            "GetDocument" => Get,
            "DescribeDocument" => Describe,
            "DeleteDocument" => Delete,
            "ListDocuments" => List,
            "ListDocumentVersions" => Versions,
            _ => return None,
        })
    }
    fn action(self) -> &'static str {
        match self {
            Create => "ssm:CreateDocument",
            Update => "ssm:UpdateDocument",
            Get => "ssm:GetDocument",
            Describe => "ssm:DescribeDocument",
            Delete => "ssm:DeleteDocument",
            List => "ssm:ListDocuments",
            Versions => "ssm:ListDocumentVersions",
        }
    }
    pub fn validate(self, i: &Input, fields: &[String]) -> Result<()> {
        let allowed: &[&str] = match self {
            Create => &["Name", "Content", "DocumentType", "DocumentFormat"],
            Update => &["Name", "Content", "DocumentVersion", "DocumentFormat"],
            Get => &["Name", "DocumentVersion", "DocumentFormat"],
            Describe => &["Name", "DocumentVersion"],
            Delete => &["Name"],
            List => &["MaxResults", "NextToken"],
            Versions => &["Name", "MaxResults", "NextToken"],
        };
        if let Some(field) = fields.iter().find(|f| !allowed.contains(&f.as_str())) {
            return Err(Failure::invalid(format!("Unsupported field: {field}")));
        }
        if self != List && !valid_name(&i.name) {
            return Err(Failure::invalid("Invalid local document address."));
        }
        if !matches!(i.document_format.as_str(), "" | "JSON") {
            return Err(Failure::invalid("Only JSON documents are supported."));
        }
        if !matches!(i.document_type.as_str(), "" | "Command") {
            return Err(Failure::invalid("Only Command documents are supported."));
        }
        if self == Update && i.document_version.is_empty() {
            return Err(version_error("Supply the latest version or $LATEST."));
        }
        if !(1..=50).contains(&i.size()) {
            return Err(Failure::invalid("MaxResults must be 1 to 50."));
        }
        Ok(())
    }
    pub fn authorize(
        self,
        region: &str,
        name: &str,
        admin: bool,
        policy: Option<&Policy>,
    ) -> Decision {
        let resource = if self == List {
            "*".into()
        } else {
            format!("arn:aws:ssm:{region}:{ACCOUNT}:document/{name}")
        };
        let check = |op: Operation| decision(admin, policy, op.action(), &resource, None);
        let result = check(self);
        if self == Update && result == Decision::Allowed {
            check(Get)
        } else {
            result
        }
    }
}
fn valid_name(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    (3..=128).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.'))
        && !["aws", "amazon", "amzn"]
            .iter()
            .any(|prefix| lower.starts_with(prefix))
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default, deny_unknown_fields)]
pub struct Definition {
    schema_version: String,
    description: String,
    main_steps: Vec<Step>,
}
#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Step {
    action: String,
    name: String,
    inputs: Inputs,
}
#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default, deny_unknown_fields)]
struct Inputs {
    run_command: Vec<String>,
}
pub fn invalid_content(message: impl Into<String>) -> Failure {
    Failure::new("InvalidDocumentContent", message)
}
pub fn content_length(bytes: usize) -> Result<()> {
    if !(1..=65536).contains(&bytes) {
        return Err(Failure::new(
            "MaxDocumentSizeExceeded",
            "Content must contain 1 to 65536 UTF-8 bytes.",
        ));
    }
    Ok(())
}
impl Definition {
    pub fn validate(&self) -> Result<()> {
        if self.schema_version != "2.2"
            || !(1..=8).contains(&self.main_steps.len())
            || self.description.len() > 1024
        {
            return Err(invalid_content(
                "Only bounded Command schema 2.2 is supported.",
            ));
        }
        for (index, step) in self.main_steps.iter().enumerate() {
            if step.action != "aws:runShellScript"
                || !(1..=128).contains(&step.name.len())
                || !step
                    .name
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'_')
                || self.main_steps[..index].iter().any(|s| s.name == step.name)
                || !(1..=64).contains(&step.inputs.run_command.len())
            {
                return Err(invalid_content("Unsupported or duplicate document step."));
            }
            if step
                .inputs
                .run_command
                .iter()
                .any(|v| v.len() > 8192 || v.contains('\0') || v.contains("{{"))
            {
                return Err(invalid_content(
                    "Only bounded literal commands are accepted; interpolation is unsupported.",
                ));
            }
        }
        Ok(())
    }
}
pub fn missing() -> Failure {
    Failure::new("InvalidDocument", "Document does not exist.")
}
pub fn version_error(text: &str) -> Failure {
    Failure::new("InvalidDocumentVersion", text)
}
pub fn select(selector: &str, latest: i64) -> Result<i64> {
    match selector {
        "" | "$DEFAULT" => Ok(1),
        "$LATEST" => Ok(latest),
        other => other
            .parse::<i64>()
            .ok()
            .filter(|n| *n > 0 && n.to_string() == other)
            .ok_or_else(|| version_error("Invalid version.")),
    }
}
pub fn append(expected: &str, latest: Option<i64>) -> Result<i64> {
    let Some(v) = latest else {
        return if expected.is_empty() {
            Ok(1)
        } else {
            Err(missing())
        };
    };
    if expected.is_empty() {
        return Err(Failure::new(
            "DocumentAlreadyExists",
            "Document already exists.",
        ));
    }
    if expected != "$LATEST" && expected != v.to_string() {
        return Err(version_error("Only the latest version can be updated."));
    }
    if v >= VERSION_LIMIT {
        return Err(Failure::new(
            "DocumentVersionLimitExceeded",
            "Local document version limit reached.",
        ));
    }
    Ok(v + 1)
}
pub fn changed(prior: &str, content: &str) -> Result<()> {
    if prior == content {
        return Err(Failure::new(
            "DuplicateDocumentContent",
            "Document content has not changed.",
        ));
    }
    Ok(())
}
pub fn capacity(new: bool, count: i64, total: i64, bytes: usize) -> Result<()> {
    if new && count >= LIMIT as i64 {
        return Err(Failure::new(
            "DocumentLimitExceeded",
            "Local document count limit reached.",
        ));
    }
    if total.saturating_add(bytes as i64) > 8 << 20 {
        return Err(Failure::new(
            "DocumentLimitExceeded",
            "Local stored document byte limit reached.",
        ));
    }
    Ok(())
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Cursor {
    pub region: String,
    pub principal: String,
    pub fingerprint: String,
    pub size: i64,
    pub offset: usize,
}
pub fn bad_token() -> Failure {
    Failure::new(
        "InvalidNextToken",
        "Token does not match this request or the current document snapshot.",
    )
}
impl Cursor {
    pub fn window(&self, token: Option<Self>, count: usize) -> Result<core::ops::Range<usize>> {
        let size = self.size as usize;
        let start = if let Some(c) = token {
            if c.region != self.region
                || c.principal != self.principal
                || c.fingerprint != self.fingerprint
                || c.size != self.size
                || c.offset == 0
                || c.offset >= count
                || size == 0
                || !c.offset.is_multiple_of(size)
            {
                return Err(bad_token());
            }
            c.offset
        } else {
            0
        };
        Ok(start..start.saturating_add(size).min(count))
    }
}
