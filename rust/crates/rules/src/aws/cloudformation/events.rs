//! CloudFormation storage limits and generation-scoped query validation.
pub const PAGE_SIZE: i64 = 100;
pub const HISTORY_LIMIT: i64 = 100;
pub const STACK_LIMIT: i64 = 100;

pub fn valid_token(value: &str) -> bool {
    value.len() <= 128
        && value
            .as_bytes()
            .first()
            .is_some_and(u8::is_ascii_alphanumeric)
        && value
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-')
}

pub fn template(name: &str, stage: &str) -> Result<(), &'static str> {
    require_name(name)?;
    if !matches!(stage, "" | "Original" | "Processed") {
        return Err("TemplateStage must be Original or Processed.");
    }
    Ok(())
}
fn require_name(name: &str) -> Result<(), &'static str> {
    if name.is_empty() {
        return Err("Specify a stack name or ID.");
    }
    Ok(())
}

pub fn page(name: &str, token: &str) -> Result<(), &'static str> {
    require_name(name)?;
    if token.len() > 32 {
        return Err("Invalid NextToken.");
    }
    Ok(())
}

pub fn status(value: &str) -> &str {
    if value.is_empty() {
        "CREATE_COMPLETE"
    } else {
        value
    }
}
pub fn completion(deleted: bool) -> &'static str {
    if deleted {
        "DELETE_COMPLETE"
    } else {
        "CREATE_COMPLETE"
    }
}
pub fn retained(deleted: i64, total: i64) -> bool {
    deleted == 1 && total <= HISTORY_LIMIT
}
pub fn size(bytes: usize) -> Result<(), &'static str> {
    if bytes > super::DOCUMENT_BYTES / 2 {
        return Err(
            "The template, parameters and tags of the stack exceed 8 MiB as they are saved.",
        );
    }
    Ok(())
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn delete_token_and_document_boundaries() {
        for token in ["", "-start", "under_score", "雪", &"a".repeat(129)] {
            assert!(!valid_token(token));
        }
        assert!(valid_token("A-0-"));
        assert!(valid_token(&"9".repeat(128)));
        assert!(size(8 << 20).is_ok());
        assert!(size((8 << 20) + 1).is_err());
    }
}
