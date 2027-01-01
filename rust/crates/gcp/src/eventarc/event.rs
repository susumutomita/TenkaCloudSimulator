//! An event about an object, and how a destination takes it.
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};
use std::{collections::BTreeMap, fmt::Write};

/// A CloudEvent about an object, with the attributes of Eventarc. Its JSON is
/// what a workflow gets.
#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct Event {
    /// The object. rest::go_json writes the bytes that are sent.
    pub data: Value,
    #[serde(rename = "datacontenttype")]
    pub content_type: String,
    pub id: String,
    pub source: String,
    #[serde(rename = "specversion")]
    pub spec_version: String,
    pub subject: String,
    pub time: String,
    #[serde(rename = "type")]
    pub kind: String,
    pub bucket: String,
}

/// The object as an SQL trigger stores it.
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Object {
    name: String,
    content_type: String,
    metadata: String,
    crc32c: String,
    md5: String,
    created: String,
    updated: String,
    generation: i64,
    metageneration: i64,
    size: i64,
}

impl Event {
    /// Makes the event of a stored delivery.
    pub fn read(
        seq: i64,
        kind: String,
        bucket: String,
        object: &str,
        at: String,
    ) -> serde_json::Result<Self> {
        let o: Object = serde_json::from_str(object)?;
        let metadata: BTreeMap<String, String> = serde_json::from_str(&o.metadata)?;
        let text = |text: &str| Value::from(text);
        let mut data = Map::from_iter(
            [
                ("kind", text("storage#object")),
                ("id", format!("{bucket}/{}/{}", o.name, o.generation).into()),
                ("bucket", text(&bucket)),
                ("name", text(&o.name)),
                ("generation", o.generation.to_string().into()),
                ("metageneration", o.metageneration.to_string().into()),
                ("contentType", text(&o.content_type)),
                ("storageClass", text("STANDARD")),
                ("size", o.size.to_string().into()),
                ("crc32c", text(&o.crc32c)),
                ("md5Hash", text(&o.md5)),
                ("timeCreated", text(&o.created)),
                ("updated", text(&o.updated)),
            ]
            .map(|(name, value)| (name.to_owned(), value)),
        );
        if !metadata.is_empty() {
            data.insert("metadata".into(), json!(metadata));
        }
        if kind.ends_with(".deleted") {
            data.insert("timeDeleted".into(), text(&at));
        }
        Ok(Self {
            data: Value::Object(data),
            content_type: "application/json".into(),
            id: seq.to_string(),
            source: format!("//storage.googleapis.com/projects/_/buckets/{bucket}"),
            spec_version: "1.0".into(),
            subject: format!("objects/{}", o.name),
            time: at,
            kind,
            bucket,
        })
    }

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
