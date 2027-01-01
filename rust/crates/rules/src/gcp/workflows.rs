//! Workflows deployment decisions after source validation and field-mask merging.

pub const MAX_REVISIONS: i64 = 20;
pub const MAX_BYTES: i64 = 4 << 20;

#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    AlreadyExists,
    WorkflowLimit,
    SourceLimit,
}

pub fn create(count: i64, exists: bool) -> Result<(), Refusal> {
    if exists {
        Err(Refusal::AlreadyExists)
    } else if count >= 100 {
        Err(Refusal::WorkflowLimit)
    } else {
        Ok(())
    }
}

pub fn retained(bytes: i64) -> Result<(), Refusal> {
    if bytes > MAX_BYTES {
        Err(Refusal::SourceLimit)
    } else {
        Ok(())
    }
}

// Compare canonical stored maps, preserving Go's distinction between null and {}.
pub fn needs_revision(old: (&str, &str), new: (&str, &str)) -> bool {
    old != new
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deployment_limits() {
        assert_eq!(create(99, false), Ok(()));
        assert_eq!(create(100, false), Err(Refusal::WorkflowLimit));
        assert_eq!(create(100, true), Err(Refusal::AlreadyExists));
        assert_eq!(retained(MAX_BYTES), Ok(()));
        assert_eq!(retained(MAX_BYTES + 1), Err(Refusal::SourceLimit));
        assert!(needs_revision(("a", "null"), ("a", "{}")));
        assert!(!needs_revision(("a", "{}"), ("a", "{}")));
    }
}
