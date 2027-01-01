//! The deliveries: which one is next, how it ends and when it is tried again.
use serde_json::Value;
use std::fmt::Write;

/// A CloudEvent about an object, with the attributes of Eventarc.
#[derive(Debug, Clone, PartialEq)]
pub struct Event {
    /// The object. rest::go_json writes the bytes that are sent.
    pub data: Value,
    pub content_type: String,
    pub id: String,
    pub source: String,
    pub spec_version: String,
    pub subject: String,
    pub time: String,
    pub kind: String,
    pub bucket: String,
}

impl Event {
    /// The attributes in the binary mode of the HTTP binding.
    pub fn headers(&self) -> Vec<(String, String)> {
        // The binding encodes what a header cannot hold, and the percent sign.
        let mut subject = String::new();
        for byte in self.subject.bytes() {
            if byte.is_ascii_alphanumeric() || b"-_.~$&+=:@/".contains(&byte) {
                subject.push(char::from(byte));
            } else {
                let _ = write!(subject, "%{byte:02X}");
            }
        }
        [
            ("Content-Type", &self.content_type),
            ("Ce-Id", &self.id),
            ("Ce-Source", &self.source),
            ("Ce-Specversion", &self.spec_version),
            ("Ce-Subject", &subject),
            ("Ce-Time", &self.time),
            ("Ce-Type", &self.kind),
            ("Ce-Bucket", &self.bucket),
        ]
        .map(|(name, value)| (name.to_owned(), value.clone()))
        .into()
    }
}

/// How a destination took an event.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Outcome {
    Taken,
    /// It was not asked, because the simulator had no time for it.
    Busy,
    Failed {
        code: String,
        problem: String,
    },
}
