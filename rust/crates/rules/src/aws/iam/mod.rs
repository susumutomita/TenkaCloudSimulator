//! A builtin IAM policy may only be created or verified, never repaired.
//! The version document is pinned byte-for-byte, including whitespace.
pub mod identity;
pub mod identity_api;
pub mod roles;
use alloc::string::String;
pub const INVALID: &str = "invalid persisted local IAM managed policy state";
pub const MISSING: &str = "The customer managed policy does not exist.";

pub struct Pin {
    pub key: &'static str,
    pub id: &'static str,
    pub path: &'static str,
    pub description: &'static str,
    pub created: &'static str,
    pub updated: &'static str,
    pub document: &'static str,
    pub version: i64,
}

pub struct Policy {
    pub name: String,
    pub id: String,
    pub path: String,
    pub description: String,
    pub created: String,
    pub updated: String,
    pub version: i64,
    pub next: i64,
    pub deleted: i64,
}

pub struct Attachment {
    pub name: String,
    pub attached: String,
    pub current: String,
    pub deleted: i64,
    pub policy: String,
}

pub fn acknowledged(written: usize) -> Result<(), &'static str> {
    if written != 1 {
        return Err("local IAM required write was not acknowledged");
    }
    Ok(())
}

impl Pin {
    pub fn initialize(&self, count: i64) -> Option<i64> {
        // Pin versions are checked for overflow when the pins are generated.
        (count == 0).then_some(self.version + 1)
    }

    pub fn verify(&self, saved: Option<Policy>) -> Result<(), &'static str> {
        let p = saved.ok_or(MISSING)?;
        if p.deleted == 1 {
            return Err(MISSING);
        }
        // The database uses NOCASE but a builtin name must match exactly.
        if p.name != self.key {
            return Err("The exact customer policy ARN does not exist.");
        }
        if p.deleted != 0
            || p.id != self.id
            || p.path != self.path
            || p.description != self.description
            || p.created != self.created
            || p.updated != self.updated
            || p.version != self.version
            || p.next != self.version + 1
        {
            return Err(INVALID);
        }
        Ok(())
    }

    pub fn verify_version(
        &self,
        number: i64,
        document: &str,
        created: &str,
        extra: bool,
    ) -> Result<(), &'static str> {
        if number != self.version || document != self.document || created != self.updated || extra {
            return Err(INVALID);
        }
        Ok(())
    }

    pub fn verify_attachment(&self, count: usize, role: Attachment) -> Result<(), &'static str> {
        if count > 1000
            || !(1..=64).contains(&role.name.len())
            || !role
                .name
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
            || !role.current.strip_prefix("AROA").is_some_and(|id| {
                id.len() == 16 && id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'A'..=b'F'))
            })
            || role.attached != role.current
            || role.deleted != 0
            || role.policy != self.id
        {
            return Err(INVALID);
        }
        Ok(())
    }
}
