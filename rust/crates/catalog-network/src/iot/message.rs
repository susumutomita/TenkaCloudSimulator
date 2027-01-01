//! Messages of AWS IoT Core: the rules for their topics.
use super::refuse;
use std::{borrow::Cow, sync::LazyLock};
use tenka_sim_aws_catalog::attach::Checked;

// Documented limits of the message broker:
// https://docs.aws.amazon.com/general/latest/gr/iot-core.html
pub(super) const MAX_PAYLOAD: usize = 128 << 10;
const MAX_TOPIC: usize = 256;
const MAX_SLASHES: usize = 7;

const BASIC_INGEST: &str = "$aws/rules/";

/// A message on its way through the simulator.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Message {
    pub(crate) topic: String,
    pub(crate) payload: Vec<u8>,
    pub(crate) qos: u8,
    pub(crate) retain: bool,
    /// The client identifier of the MQTT connection that sent it.
    pub(crate) client: String,
    /// The one rule that gets it, past the message broker.
    pub(crate) rule: String,
    /// The republish actions that it went through.
    pub(crate) hops: i64,
}

impl Message {
    /// Resolve the reserved topic `$aws/rules/<rule>/<topic>`, whose first
    /// three levels count for no limit and are seen by no rule.
    pub(super) fn ingested(mut self) -> Self {
        if let Some((rule, topic)) = ingest(&self.topic).filter(|_| !self.retain) {
            (self.rule, self.topic) = (rule.to_owned(), topic.to_owned());
        }
        self
    }
}

pub(super) fn ingest(topic: &str) -> Option<(&str, &str)> {
    static RULE: LazyLock<regex::Regex> =
        LazyLock::new(|| regex::Regex::new("^[a-zA-Z0-9_]{1,128}$").expect("constant pattern"));
    let rest = topic.strip_prefix(BASIC_INGEST)?;
    let (rule, topic) = rest.split_once('/').unwrap_or((rest, ""));
    RULE.is_match(rule).then_some((rule, topic))
}

/// What topic names and topic filters have in common.
fn text(text: &str) -> Checked {
    if text.is_empty() || text.len() > MAX_TOPIC || text.contains('\0') {
        return Err(refuse(format!(
            "A topic is 1 to {MAX_TOPIC} bytes of UTF-8 without null characters."
        )));
    }
    if text.matches('/').count() > MAX_SLASHES {
        return Err(refuse(format!(
            "A topic holds at most {MAX_SLASHES} forward slashes."
        )));
    }
    if text.starts_with('$') {
        return Err(refuse(
            "Topics that begin with $ are reserved; the simulator serves only messages to $aws/rules/<rule name> that are not retained, and no shadow, job, event or shared subscription topic.",
        ));
    }
    Ok(())
}

pub(super) fn name(topic: &str) -> Checked {
    if topic.contains(['+', '#']) {
        return Err(refuse(
            "A topic name cannot hold the wildcard characters + and #.",
        ));
    }
    text(topic)
}

pub(super) fn filter(filter: &str) -> Checked {
    let mut levels = filter.split('/').peekable();
    while let Some(level) = levels.next() {
        let last = levels.peek().is_none();
        if level.contains(['+', '#']) && level != "+" && !(level == "#" && last) {
            return Err(refuse(
                "In a topic filter + stands for a whole level and # for the last one.",
            ));
        }
    }
    text(filter)
}

/// The table of AWS, in which `sensor/#` matches `sensor/` and `sensor/a` but,
/// unlike in the MQTT specification, not `sensor`:
/// https://docs.aws.amazon.com/iot/latest/developerguide/topics.html
pub(super) fn matches(filter: &str, topic: &str) -> bool {
    let mut names = topic.split('/');
    for level in filter.split('/') {
        match (level, names.next()) {
            (_, None) => return false,
            ("#", _) => return true,
            (level, Some(name)) if level != "+" && level != name => return false,
            _ => {}
        }
    }
    names.next().is_none()
}

/// Text with one replacement for each run of bytes that are no UTF-8.
pub(super) fn lossy<'a>(bytes: &'a [u8], replacement: &str) -> Cow<'a, str> {
    if let Ok(text) = std::str::from_utf8(bytes) {
        return Cow::Borrowed(text);
    }
    let mut out = String::with_capacity(bytes.len());
    let mut broken = false;
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        broken &= chunk.valid().is_empty();
        if !chunk.invalid().is_empty() && !broken {
            out.push_str(replacement);
            broken = true;
        }
    }
    Cow::Owned(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn filters_follow_the_table_of_the_reference() {
        for (pattern, topic, expected) in [
            ("sensor/#", "sensor/", true),
            ("sensor/#", "sensor/a/b", true),
            ("sensor/#", "sensor", false),
            ("sensor/+/b", "sensor/a/b", true),
            ("sensor/+", "sensor/a/b", false),
            ("sensor/a", "sensor/a", true),
            ("sensor/a/b", "sensor/a", false),
            ("#", "a/b", true),
            ("+", "", true),
        ] {
            assert_eq!(matches(pattern, topic), expected, "{pattern} {topic}");
        }
        assert!(filter("a/#").is_ok() && filter("a/#/b").is_err() && filter("a+/b").is_err());
        assert!(name("a/+").is_err() && name(&"/".repeat(8)).is_err());
    }

    #[test]
    fn basic_ingest_needs_a_rule_name_and_no_retention() {
        let message = |topic: &str, retain| Message {
            topic: topic.into(),
            retain,
            ..Message::default()
        };
        let sent = message("$aws/rules/r_1/a/b", false).ingested();
        assert_eq!((sent.rule.as_str(), sent.topic.as_str()), ("r_1", "a/b"));
        for kept in [
            message("$aws/rules/r_1/a", true),
            message("$aws/rules/r-1", false),
        ] {
            assert_eq!(kept.clone().ingested(), kept);
        }
    }

    #[test]
    fn a_run_of_broken_bytes_is_one_replacement() {
        assert_eq!(lossy(b"a\xff\xfeb\xff", "?"), "a?b?");
        assert_eq!(lossy(b"\xe3\x81\xff", ""), "");
    }
}
