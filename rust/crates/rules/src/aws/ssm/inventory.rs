//! Custom inventory constraints for one current managed instance.
use crate::parameters::{Failure, Result};
use alloc::{collections::BTreeMap, string::String, vec::Vec};
use serde::{Deserialize, Serialize};

pub const LIMIT: usize = 64 << 10;
pub type Attributes = BTreeMap<String, String>;
#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Item {
    #[serde(default)]
    pub type_name: String,
    #[serde(default)]
    pub schema_version: String,
    #[serde(default)]
    pub capture_time: String,
    pub content: Vec<Attributes>,
}

#[derive(Debug)]
pub enum Operation {
    Put(Item),
    List {
        name: String,
        max: usize,
        token: String,
    },
}
impl Operation {
    pub fn name(&self) -> &str {
        match self {
            Self::Put(item) => &item.type_name,
            Self::List { name, .. } => name,
        }
    }
}
pub fn invalid_node() -> Failure {
    Failure::new(
        "InvalidInstanceId",
        "The current managed-node generation is unavailable.",
    )
}
pub fn invalid_token() -> Failure {
    Failure::new(
        "InvalidNextToken",
        "This inventory page is no longer available for the current request.",
    )
}
pub fn instance(id: &str) -> Result<()> {
    if id
        .strip_prefix("i-")
        .is_some_and(|s| s.len() == 17 && s.bytes().all(lower_hex))
    {
        Ok(())
    } else {
        Err(Failure::new(
            "InvalidInstanceId",
            "A local managed EC2 instance identifier is required.",
        ))
    }
}
fn lower_hex(b: u8) -> bool {
    matches!(b, b'0'..=b'9' | b'a'..=b'f')
}
pub fn valid_fence(raw: &str) -> bool {
    raw.len() == 64 && raw.bytes().all(lower_hex)
}

fn identifier(name: &str, limit: usize) -> bool {
    name.len() <= limit
        && name.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
}
pub fn type_name(raw: &str) -> Result<()> {
    if raw
        .strip_prefix("Custom:")
        .is_some_and(|s| identifier(s, 93))
    {
        Ok(())
    } else {
        Err(Failure::new(
            "InvalidTypeNameException",
            "Use a supported Custom: type name.",
        ))
    }
}
pub fn content_error() -> Failure {
    Failure::new(
        "InvalidItemContentException",
        "Supply Content with at most 128 string-map entries.",
    )
}
impl Item {
    pub fn validate(&self, valid_second: bool) -> Result<Attributes> {
        if self.content.len() > 128 {
            return Err(content_error());
        }
        if self.schema_version != "1.0" {
            return Err(Failure::new(
                "UnsupportedInventorySchemaVersionException",
                "Only custom schema version 1.0 is available.",
            ));
        }
        if !valid_second {
            return Err(Failure::new(
                "InvalidItemContentException",
                "CaptureTime must identify a UTC second.",
            ));
        }
        let mut names = Attributes::new();
        for row in &self.content {
            if !(1..=50).contains(&row.len()) {
                return Err(Failure::new(
                    "InvalidItemContentException",
                    "Every entry must include 1 through 50 attributes.",
                ));
            }
            for (key, value) in row {
                let lower = key.to_ascii_lowercase();
                if !identifier(key, 64)
                    || value.chars().count() > 4096
                    || names.get(&lower).is_some_and(|v| v != key)
                {
                    return Err(Failure::new(
                        "InvalidItemContentException",
                        "Invalid attribute name, spelling or string value.",
                    ));
                }
                names.insert(lower, key.clone());
            }
        }
        if names.len() > 50 {
            return Err(Failure::new(
                "ItemSizeLimitExceededException",
                "The custom inventory type exceeds 50 attributes.",
            ));
        }
        type_name(&self.type_name)?;
        Ok(names)
    }
}

pub struct Capacity {
    pub snapshots: usize,
    pub regional_types: usize,
    pub known: bool,
    pub used: usize,
}
impl Capacity {
    pub fn check(&self, old: Option<usize>, size: usize) -> Result<()> {
        if !self.known && self.regional_types >= 20 {
            return Err(Failure::new(
                "CustomSchemaCountLimitExceededException",
                "The regional custom inventory type limit is 20.",
            ));
        }
        let total = self
            .used
            .checked_sub(old.unwrap_or_default())
            .and_then(|n| n.checked_add(size))
            .ok_or_else(Failure::internal)?;
        if old.is_none() && self.snapshots >= 256 || total > 8 << 20 {
            return Err(Failure::new(
                "TotalSizeLimitExceededException",
                "The team inventory storage limit is reached.",
            ));
        }
        Ok(())
    }
}

/// A page of the console has the inventory of one instance and no other.
pub fn within(only: Option<&str>, instance: &str) -> Result<()> {
    if only.is_some_and(|id| id != instance) {
        return Err(Failure::denied(
            "A current local role session authorized for this inventory request is required.",
        ));
    }
    Ok(())
}

/// Unlike an interactive session, native inventory requires an SSM-signed
/// generation of a local role. Only then may a missing runtime be reported.
pub fn admission(user_id: Option<&str>, available: bool) -> Result<&str> {
    let user_id =
        user_id.ok_or_else(|| Failure::denied("A verified temporary role session is required."))?;
    let role = crate::ssm::command_principal(user_id)
        .ok_or_else(|| Failure::denied("A local role incarnation is required."))?;
    if !available {
        return Err(Failure::new(
            "UnknownOperationException",
            "A managed-node runtime is required.",
        ));
    }
    Ok(role)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn a_page_stays_with_its_instance() {
        assert!(within(None, "i-a").is_ok() && within(Some("i-a"), "i-a").is_ok());
        assert_eq!(
            within(Some("i-a"), "i-b").unwrap_err().code,
            "AccessDeniedException"
        );
    }
    #[test]
    fn identity_errors_precede_backend_availability() {
        let role = "AROA0000000000000001:participant";
        assert_eq!(
            admission(None, false).unwrap_err().code,
            "AccessDeniedException"
        );
        assert_eq!(
            admission(Some("not-a-role"), false).unwrap_err().code,
            "AccessDeniedException"
        );
        assert_eq!(
            admission(Some(role), false).unwrap_err().code,
            "UnknownOperationException"
        );
        assert_eq!(admission(Some(role), true).unwrap(), "AROA0000000000000001");
    }

    #[test]
    fn replacement_and_new_schema_quota_boundaries() {
        let mut at_limit = Capacity {
            snapshots: 256,
            regional_types: 20,
            known: true,
            used: 8 << 20,
        };
        assert!(at_limit.check(Some(10), 10).is_ok());
        assert_eq!(
            at_limit.check(Some(10), 11).unwrap_err().code,
            "TotalSizeLimitExceededException"
        );
        at_limit.used = 0;
        assert_eq!(
            at_limit.check(None, 1).unwrap_err().code,
            "TotalSizeLimitExceededException"
        );
        at_limit.known = false;
        assert_eq!(
            at_limit.check(None, 1).unwrap_err().code,
            "CustomSchemaCountLimitExceededException"
        );
    }
}
