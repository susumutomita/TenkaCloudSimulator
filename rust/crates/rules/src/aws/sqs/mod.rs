//! Deterministic limits of the simulator's regional Standard queues.
use alloc::{collections::BTreeSet, format, string::String};
pub const REQUEST_LIMIT: usize = 320 << 10;
pub const TARGET: &str = "AmazonSQS.";
type Failure = (&'static str, &'static str);
pub fn name(s: &str) -> bool {
    (1..=80).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
}
pub fn from_url(s: &str) -> &str {
    s.strip_suffix('/')
        .unwrap_or(s)
        .rsplit('/')
        .next()
        .unwrap_or_default()
}
pub fn arn(region: &str, queue: &str) -> String {
    format!("arn:aws:sqs:{region}:000000000000:{queue}")
}
pub fn body(text: &str) -> Result<(), Failure> {
    if !(1..=262144).contains(&text.len()) {
        return Err((
            "InvalidParameterValue",
            "Use a 1–262144 byte UTF-8 message body (local limit).",
        ));
    }
    if text
        .chars()
        .any(|c| matches!(c as u32,0..=8|11|12|14..=31|65534|65535))
    {
        return Err((
            "InvalidMessageContents",
            "The message contains a character SQS does not permit.",
        ));
    }
    Ok(())
}
pub fn batch<'a>(
    entries: impl ExactSizeIterator<Item = (&'a str, &'a str)>,
) -> Result<(), Failure> {
    if entries.len() == 0 {
        return Err((
            "EmptyBatchRequest",
            "The batch request must contain at least one entry.",
        ));
    }
    if entries.len() > 10 {
        return Err((
            "TooManyEntriesInBatchRequest",
            "The batch request can contain at most ten entries.",
        ));
    }
    let mut used = BTreeSet::new();
    for (id, receipt) in entries {
        if !name(id) {
            return Err((
                "InvalidBatchEntryId",
                "Entry Id must contain 1–80 ASCII letters, digits, hyphens or underscores.",
            ));
        }
        if !used.insert(id) {
            return Err((
                "BatchEntryIdsNotDistinct",
                "Entry Id values must be unique within a batch.",
            ));
        }
        if receipt.is_empty() {
            return Err((
                "InvalidParameterValue",
                "ReceiptHandle is required for every entry.",
            ));
        }
    }
    Ok(())
}
pub fn filters(names: &[String], key: &str) -> bool {
    names.is_empty() || names.iter().any(|n| n == "All" || n == ".*" || n == key)
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn byte_budget_and_name_boundaries() {
        assert!(body(&"水".repeat(87381)).is_ok());
        assert!(body(&"水".repeat(87382)).is_err());
        assert!(body("a\n\r\t🙂").is_ok());
        assert_eq!(body("\u{ffff}").unwrap_err().0, "InvalidMessageContents");
        assert!(name(&"x".repeat(80)));
        assert!(!name(&"x".repeat(81)));
        assert_eq!(from_url("http://example.local/000000000000/A/"), "A");
        assert_eq!(from_url("A//"), "");
    }
    #[test]
    fn batch_distinguishes_ids_from_receipts() {
        assert_eq!(
            batch([("a", "1"), ("a", "2")].into_iter()).unwrap_err().0,
            "BatchEntryIdsNotDistinct"
        );
        assert!(batch([("a", "1"), ("b", "1")].into_iter()).is_ok());
        assert_eq!(
            batch([("a", "1"); 11].into_iter()).unwrap_err().0,
            "TooManyEntriesInBatchRequest"
        );
    }
}
