//! The Region that the ID or ARN of an item names.
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// The names that AWS documents for a kind of resource in an ARN. With any other name,
/// the ARN could be the one of a version or a part.
#[derive(Clone, Copy)]
pub enum Kind {
    Stack,
    Project,
    StateMachine,
    LogGroup,
}

impl Kind {
    fn parts(self) -> (&'static str, &'static str) {
        match self {
            Self::Stack => ("cloudformation", "stack/"),
            Self::Project => ("codebuild", "project/"),
            Self::StateMachine => ("states", "stateMachine:"),
            Self::LogGroup => ("logs", "log-group:"),
        }
    }

    fn admits(self, name: &str) -> bool {
        let only = |also: &str| {
            name.chars()
                .all(|c| c.is_ascii_alphanumeric() || also.contains(c))
        };
        match self {
            Self::Stack => {
                (1..=128).contains(&name.len())
                    && name.starts_with(|first: char| first.is_ascii_alphabetic())
                    && only("-")
            }
            Self::Project => {
                name.starts_with(|first: char| first.is_ascii_alphanumeric()) && only("_-")
            }
            Self::StateMachine => {
                !name.is_empty()
                    && !name.contains(|c: char| {
                        c.is_ascii_whitespace()
                            || matches!(c, '\0'..='\u{1f}' | '\u{7f}'..='\u{9f}')
                            || matches!(c, '\u{fffe}' | '\u{ffff}' | '\u{10ffff}')
                            || "<>{}[]?*\"#%\\^|~`$&,;:/".contains(c)
                    })
            }
            Self::LogGroup => !name.is_empty() && only("._/#-"),
        }
    }
}

fn partition(region: &str) -> &'static str {
    [
        ("cn-", "aws-cn"),
        ("us-gov-", "aws-us-gov"),
        ("eusc-", "aws-eusc"),
        ("us-iso-", "aws-iso"),
        ("us-isob-", "aws-iso-b"),
        ("eu-isoe-", "aws-iso-e"),
        ("us-isof-", "aws-iso-f"),
    ]
    .iter()
    .find(|(start, _)| region.starts_with(start))
    .map_or("aws", |(_, partition)| partition)
}

/// At least two words of small letters and a number.
fn is_region(text: &str) -> bool {
    let parts: Vec<_> = text.split('-').collect();
    let [words @ .., number] = &parts[..] else {
        return false;
    };
    let all = |text: &str, one: fn(&u8) -> bool| !text.is_empty() && text.bytes().all(|b| one(&b));
    words.len() >= 2
        && words.iter().all(|word| all(word, u8::is_ascii_lowercase))
        && all(number, u8::is_ascii_digit)
}

/// The Region that the ID of a user pool begins with, or nothing.
pub fn pool_region(id: &str) -> String {
    match id.split_once('_') {
        Some((region, rest))
            if is_region(region)
                && !rest.is_empty()
                && rest.bytes().all(|b| b.is_ascii_alphanumeric()) =>
        {
            region.into()
        }
        _ => String::new(),
    }
}

/// The Region of the ARN of the named resource, or nothing.
pub fn arn_region(arn: &str, kind: Kind, name: &str) -> String {
    let (service, before) = kind.parts();
    let parts: Vec<_> = arn.splitn(6, ':').collect();
    match parts[..] {
        ["arn", place, owner, region, account, resource]
            if place == partition(region)
                && owner == service
                && is_region(region)
                && account.len() == 12
                && account.bytes().all(|b| b.is_ascii_digit())
                && resource.strip_prefix(before) == Some(name)
                && kind.admits(name) =>
        {
            region.into()
        }
        _ => String::new(),
    }
}

/// The Region of the ID of the named stack. The ID ends with a part that only
/// CloudFormation knows.
pub fn stack_region(id: &str, name: &str) -> String {
    match id.rsplit_once('/') {
        Some((arn, unique))
            if !unique.is_empty()
                && unique
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || b == b'-') =>
        {
            arn_region(arn, Kind::Stack, name)
        }
        _ => String::new(),
    }
}

/// The time as the console reads it, or nothing for an absent one.
pub fn epoch_time(seconds: f64) -> String {
    if seconds <= 0.0 {
        return String::new();
    }
    let millis = (seconds * 1000.0).round() as i128;
    OffsetDateTime::from_unix_timestamp_nanos(millis * 1_000_000)
        .ok()
        .and_then(|time| time.format(&Rfc3339).ok())
        .unwrap_or_default()
}

#[test]
fn an_identity_names_its_region_or_nothing() {
    let arn = "arn:aws:states:eu-west-1:123456789012:stateMachine:a";
    assert_eq!(arn_region(arn, Kind::StateMachine, "a"), "eu-west-1");
    for (arn, name) in [
        (arn, "b"),
        (
            "arn:aws-cn:states:eu-west-1:123456789012:stateMachine:a",
            "a",
        ),
        ("arn:aws:states:eu-west:123456789012:stateMachine:a", "a"),
        ("arn:aws:states:eu-west-1:12345678901:stateMachine:a", "a"),
        (
            "arn:aws:states:eu-west-1:123456789012:stateMachine:a:1",
            "a:1",
        ),
    ] {
        assert_eq!(arn_region(arn, Kind::StateMachine, name), "", "{arn}");
    }
    let id = "arn:aws:cloudformation:us-east-1:000000000000:stack/app/1-a";
    assert_eq!(stack_region(id, "app"), "us-east-1");
    assert_eq!(stack_region(&id[..id.len() - 3], "app"), "");
    assert_eq!(pool_region("us-east-1_Abc1"), "us-east-1");
    assert_eq!(pool_region("us-east-1_"), "");
    assert_eq!(epoch_time(1_767_225_600.25), "2026-01-01T00:00:00.25Z");
    assert_eq!(epoch_time(1_767_225_600.0), "2026-01-01T00:00:00Z");
    assert_eq!(epoch_time(0.0), "");
}
