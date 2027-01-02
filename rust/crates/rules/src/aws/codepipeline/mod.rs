//! Decisions of AWS CodePipeline over plain values. The caller reads and
//! writes the rows, the objects and the repositories.
pub mod flow;
pub mod notice;
pub mod refs;

/// The text rule of the local S3 store: no character below U+0020 and neither
/// noncharacter U+FFFE nor U+FFFF.
pub fn printable(text: &str) -> bool {
    text.chars()
        .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}

/// A value of an action configuration can also be text of several lines, such
/// as the parameter overrides of AWS CloudFormation.
pub fn config_value(text: &str) -> bool {
    text.split(['\t', '\n', '\r']).all(printable)
}

/// The rule of the local S3 store for an object key.
pub fn object_key(key: &str) -> bool {
    (1..=1024).contains(&key.len()) && printable(key)
}

/// A name shortened for an artifact key as AWS does. The policies of roles
/// name keys such as `MyPipeline/SourceArti/*`.
pub fn prefix(name: &str, limit: usize) -> &str {
    &name[..name.floor_char_boundary(limit)]
}

/// The state that an event gives for a stored status.
pub fn event_state(status: &str) -> alloc::string::String {
    match status {
        "InProgress" => "STARTED".into(),
        "Cancelled" => "CANCELED".into(),
        other => other.to_ascii_uppercase(),
    }
}

/// The IAM actions that let a role use a connection, any of which is enough.
/// The older name goes with the older ARN.
pub fn use_actions(connection: &str) -> &'static [&'static str] {
    if connection.starts_with("arn:aws:codestar-connections:") {
        &["codestar-connections:UseConnection"]
    } else {
        &[
            "codeconnections:UseConnection",
            "codestar-connections:UseConnection",
        ]
    }
}

#[test]
fn text_rules() {
    assert!(printable("a b") && !printable("a\n") && !printable("\u{ffff}"));
    assert!(config_value("a\r\n\tb") && !config_value("a\0") && !config_value("\u{fffe}"));
    assert!(object_key("é") && !object_key("") && !object_key(&"é".repeat(513)));
    assert_eq!((prefix("MyPipeline", 2), prefix("a", 20)), ("My", "a"));
}
