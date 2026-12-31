//! S3 lifecycle admission, rule identity and expiration at UTC midnight.
use super::{Failure, attributes::Algorithm, valid_name};
use alloc::{collections::BTreeSet, format, string::String};
use serde::{Deserialize, Serialize};

pub const BODY_LIMIT: usize = 64 << 10;
pub const BATCH: usize = 500;
pub const SELECTOR: &str = "lifecycle";

pub fn permission(method: &str) -> &'static str {
    if method == "GET" {
        "s3:GetLifecycleConfiguration"
    } else {
        "s3:PutLifecycleConfiguration"
    }
}

pub enum Operation {
    Get,
    Put,
    Delete,
}
pub fn operation(
    bucket: &str,
    method: &str,
    params: &[(String, String)],
) -> Result<Operation, Failure> {
    if !valid_name(bucket) {
        return Err(Failure::new(
            "InvalidBucketName",
            "Use a DNS-compatible bucket name of 3–63 characters.",
        ));
    }
    if params.iter().any(|(k, _)| k == "delete") {
        return Err(Failure::new(
            "InvalidArgument",
            "Use POST with an empty delete query and no other selector.",
        ));
    }
    for (key, _) in params {
        if key != SELECTOR && key != "x-id" {
            return Err(Failure::new(
                "InvalidArgument",
                format!("Incompatible bucket query: {key}"),
            ));
        }
    }
    if !params.iter().any(|(k, v)| k == SELECTOR && v.is_empty()) {
        return Err(Failure::new(
            "InvalidArgument",
            "Bucket subresource must not have a value.",
        ));
    }
    match method {
        "GET" => Ok(Operation::Get),
        "PUT" => Ok(Operation::Put),
        "DELETE" => Ok(Operation::Delete),
        _ => Err(Failure::new(
            "MethodNotAllowed",
            "Use GET, PUT or DELETE for the lifecycle configuration.",
        )),
    }
}

// The gateway checks the digest values before requiring a declared digest.
pub fn checksum<'a>(header: impl Fn(&str) -> &'a [u8]) -> Result<(), Failure> {
    if header("content-md5").is_empty()
        && Algorithm::ALL
            .iter()
            .filter(|a| !header(a.header()).is_empty())
            .count()
            != 1
    {
        return Err(Failure::new(
            "InvalidRequest",
            "Provide a supported checksum for the lifecycle configuration.",
        ));
    }
    Ok(())
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Rule {
    #[serde(rename = "ID")]
    pub id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub filter: Option<Filter>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub prefix: Option<String>,
    pub status: String,
    pub expiration: Option<Expiration>,
    #[serde(skip)]
    pub other: Option<String>,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Filter {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub prefix: Option<String>,
    #[serde(skip)]
    pub other: Option<String>,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Expiration {
    pub days: i64,
    #[serde(skip)]
    pub other: Option<String>,
}

pub fn malformed() -> Failure {
    Failure::new(
        "MalformedXML",
        "Expected a LifecycleConfiguration with 1 to 1000 rules.",
    )
}

impl Rule {
    pub fn prefix(&self) -> &str {
        self.prefix
            .as_deref()
            .or_else(|| self.filter.as_ref()?.prefix.as_deref())
            .unwrap_or_default()
    }

    fn check(&self) -> Result<(), Failure> {
        if !matches!(self.status.as_str(), "Enabled" | "Disabled")
            || self.filter.is_some() == self.prefix.is_some()
        {
            return Err(Failure::new(
                "MalformedXML",
                "A lifecycle rule needs the Status Enabled or Disabled and either Filter or Prefix.",
            ));
        }
        if let Some(name) = self
            .other
            .as_ref()
            .or_else(|| self.filter.as_ref()?.other.as_ref())
            .or_else(|| self.expiration.as_ref()?.other.as_ref())
        {
            return Err(Failure::unsupported(format!(
                "A lifecycle rule supports a prefix and an Expiration in Days, not {name}."
            )));
        }
        let expiry = self.expiration.as_ref().ok_or_else(|| {
            Failure::new(
                "InvalidRequest",
                "At least one action needs to be specified in a rule.",
            )
        })?;
        if !(1..=i64::from(i32::MAX)).contains(&expiry.days) {
            return Err(Failure::new(
                "InvalidArgument",
                "'Days' for Expiration action must be a positive integer.",
            ));
        }
        if self.prefix().len() > 1024 {
            return Err(Failure::new(
                "InvalidRequest",
                "The maximum size of a prefix is 1024.",
            ));
        }
        if self.id.len() > 255 {
            return Err(Failure::new(
                "InvalidArgument",
                "ID length should not exceed allowed limit of 255.",
            ));
        }
        Ok(())
    }

    /// A strict comparison with this cutoff leaves objects written at exactly
    /// midnight until the next midnight after their configured days elapse.
    pub fn cutoff(&self, now_ms: i64) -> Result<Option<i64>, Failure> {
        if self.status != "Enabled" {
            return Ok(None);
        }
        self.check()?;
        Ok(self
            .expiration
            .as_ref()
            .map(|e| now_ms.div_euclid(86_400_000) - e.days))
    }
}

pub fn validate(
    rules: &mut [Rule],
    mut next_id: impl FnMut() -> Result<String, Failure>,
) -> Result<(), Failure> {
    if !(1..=1000).contains(&rules.len()) {
        return Err(malformed());
    }
    let mut ids = BTreeSet::new();
    for rule in rules {
        rule.check()?;
        if rule.id.is_empty() {
            rule.id = next_id()?;
        }
        if !ids.insert(&rule.id) {
            return Err(Failure::new(
                "InvalidArgument",
                "Rule ID must be unique. Found same ID for more than one rule.",
            ));
        }
    }
    Ok(())
}
