//! The documented S3 configuration template of a data source. Every setting
//! that a sync job would not honor is refused here, before it is stored.
use super::attributes::{invalid, reserved};
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{dispatch::Fields, handover::quote, raw::Raw, value::Failure};

type Result<T> = std::result::Result<T, Failure>;

const METADATA: &str = ".metadata.json";
/// The only field that the S3 connector maps to an index field.
const OBJECT_ID: &str = "s3_document_id";

/// What the template holds at one place.
enum Shape {
    Text,
    Texts,
    /// Any JSON value.
    Open,
    Object(&'static [(&'static str, Shape)]),
    Objects(&'static [(&'static str, Shape)]),
}

const TEMPLATE: &[(&str, Shape)] = &[
    ("type", Shape::Text),
    ("syncMode", Shape::Text),
    ("version", Shape::Text),
    (
        "connectionConfiguration",
        Shape::Object(&[(
            "repositoryEndpointMetadata",
            Shape::Object(&[("BucketName", Shape::Text)]),
        )]),
    ),
    (
        "repositoryConfigurations",
        Shape::Object(&[(
            "document",
            Shape::Object(&[(
                "fieldMappings",
                Shape::Objects(&[
                    ("indexFieldName", Shape::Text),
                    ("indexFieldType", Shape::Text),
                    ("dataSourceFieldName", Shape::Text),
                ]),
            )]),
        )]),
    ),
    (
        "additionalProperties",
        Shape::Object(&[
            ("inclusionPatterns", Shape::Texts),
            ("exclusionPatterns", Shape::Texts),
            ("inclusionPrefixes", Shape::Texts),
            ("exclusionPrefixes", Shape::Texts),
            ("aclConfigurationFilePath", Shape::Text),
            ("metadataFilesPrefix", Shape::Text),
            ("maxFileSizeInMegaBytes", Shape::Text),
            ("enableDeletionProtection", Shape::Open),
            ("deletionProtectionThreshold", Shape::Text),
        ]),
    ),
];

/// A name as the JSON reader of the reference compares it.
pub fn folded(name: &str) -> String {
    name.replace('ſ', "s")
        .replace('\u{212a}', "k")
        .to_ascii_lowercase()
}

/// A number that no double holds.
fn overflow(value: &Raw) -> Option<&str> {
    match value {
        Raw::Number(number) => number
            .parse::<f64>()
            .is_ok_and(f64::is_infinite)
            .then_some(number),
        Raw::Array(items) => items.iter().find_map(overflow),
        Raw::Object(fields) => fields.values().find_map(overflow),
        _ => None,
    }
}

/// The first value of another JSON type than the template has: its place, and
/// what it is. A name in another case still counts as the member.
fn mistyped(value: &Raw, shape: &Shape, at: &str) -> Option<(String, String)> {
    let kind = match value {
        Raw::Null => return None,
        Raw::Bool(_) => "bool",
        Raw::Number(_) => "number",
        Raw::String(_) => "string",
        Raw::Array(_) => "array",
        Raw::Object(_) | Raw::Deferred(_) | Raw::InvalidUtf8 => "object",
    };
    let members = |fields: &Fields, members: &[(&str, Shape)]| {
        fields.iter().find_map(|(name, value)| {
            let (member, shape) = members
                .iter()
                .find(|(member, _)| folded(member) == folded(name))?;
            let at = if at.is_empty() {
                (*member).to_owned()
            } else {
                format!("{at}.{member}")
            };
            mistyped(value, shape, &at)
        })
    };
    match (shape, value) {
        (Shape::Open, _) => overflow(value).map(|number| (at.into(), format!("number {number}"))),
        (Shape::Text, Raw::String(_)) => None,
        (Shape::Texts, Raw::Array(items)) => items
            .iter()
            .find_map(|item| mistyped(item, &Shape::Text, at)),
        (Shape::Object(shape), Raw::Object(fields)) => members(fields, shape),
        (Shape::Objects(shape), Raw::Array(items)) => items.iter().find_map(|item| match item {
            Raw::Object(fields) => members(fields, shape),
            item => mistyped(item, &Shape::Object(&[]), at),
        }),
        _ => Some((at.into(), kind.into())),
    }
}

/// A member that the template does not have, by its exact name.
fn unknown<'a>(value: &'a Raw, shape: &Shape) -> Option<&'a str> {
    let members = |fields: &'a Fields, members: &[(&str, Shape)]| {
        fields.iter().find_map(|(name, value)| {
            match members.iter().find(|(member, _)| member == name) {
                Some((_, shape)) => unknown(value, shape),
                None => Some(name.as_str()),
            }
        })
    };
    match (shape, value) {
        (Shape::Object(shape), Raw::Object(fields)) => members(fields, shape),
        (Shape::Objects(shape), Raw::Array(items)) => items.iter().find_map(|item| match item {
            Raw::Object(fields) => members(fields, shape),
            _ => None,
        }),
        _ => None,
    }
}

#[derive(Debug)]
pub struct Settings {
    pub bucket: String,
    /// Whether a job writes every document again.
    pub forced: bool,
    /// The custom index fields that take the object ID.
    pub fields: Vec<String>,
    /// The prefix of metadata keys, empty or ending in a slash.
    metadata: String,
    included: Vec<String>,
    excluded: Vec<String>,
    bytes: usize,
    /// The share of documents, in percent, that a job may delete.
    pub deletions: usize,
}

fn part<'a>(value: &'a Raw, path: &str) -> &'a Raw {
    path.split('.').fold(value, |value, name| match value {
        Raw::Object(fields) => fields.get(name).unwrap_or(&Raw::Null),
        _ => &Raw::Null,
    })
}

fn word<'a>(value: &'a Raw, path: &str) -> &'a str {
    match part(value, path) {
        Raw::String(text) => text,
        _ => "",
    }
}

/// The texts of a list. A null item stands for an empty text.
fn words(value: &Raw, path: &str) -> Vec<String> {
    let Raw::Array(items) = part(value, path) else {
        return Vec::new();
    };
    items
        .iter()
        .map(|item| match item {
            Raw::String(text) => text.clone(),
            _ => String::new(),
        })
        .collect()
}

fn number(text: &str, fallback: usize, name: &str, low: usize, high: usize) -> Result<usize> {
    if text.is_empty() {
        return Ok(fallback);
    }
    text.parse::<i64>()
        .ok()
        .and_then(|number| usize::try_from(number).ok())
        .filter(|number| (low..=high).contains(number))
        .ok_or_else(|| {
            invalid(format!(
                "{name} must be a whole number from {low} to {high}."
            ))
        })
}

impl Settings {
    /// Read a stored or supplied configuration.
    pub fn read(configuration: &Raw) -> Result<Self> {
        static BUCKET: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"^[a-z0-9][.\-a-z0-9]{1,61}[a-z0-9]$").unwrap());
        static FIELD: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"^[a-zA-Z0-9_][a-zA-Z0-9_-]{0,199}$").unwrap());
        let other = |reason: String| {
            invalid(format!(
                "configuration does not follow the Amazon S3 template of Amazon Q Business: {reason}"
            ))
        };
        let template = Shape::Object(TEMPLATE);
        if let Some((at, kind)) = mistyped(configuration, &template, "") {
            let at = if at.is_empty() { "it" } else { &at };
            return Err(other(format!("{at} cannot be a JSON {kind}.")));
        }
        if let Some(name) = unknown(configuration, &template) {
            return Err(other(format!("unknown member {}.", quote(name))));
        }
        let more = part(configuration, "additionalProperties");
        let bucket = word(
            configuration,
            "connectionConfiguration.repositoryEndpointMetadata.BucketName",
        );
        let mappings = part(
            configuration,
            "repositoryConfigurations.document.fieldMappings",
        );
        let refused = |message: &str| Err(invalid(message));
        if word(configuration, "type") != "S3" {
            return refused("configuration.type must be S3: no other connector is served.");
        }
        // The official page states both versions.
        if !matches!(part(configuration, "version"), Raw::Null)
            && !matches!(word(configuration, "version"), "1.0.0" | "2.0.0")
        {
            return refused("configuration.version must be 1.0.0 or 2.0.0.");
        }
        let forced = match word(configuration, "syncMode") {
            "FULL_CRAWL" => false,
            "FORCED_FULL_CRAWL" => true,
            _ => {
                return refused("configuration.syncMode must be FULL_CRAWL or FORCED_FULL_CRAWL.");
            }
        };
        if !BUCKET.is_match(bucket) {
            return refused(
                "configuration.connectionConfiguration.repositoryEndpointMetadata.BucketName must name a bucket.",
            );
        }
        let Raw::Array(mappings) = mappings else {
            return refused(
                "configuration.repositoryConfigurations.document.fieldMappings is required.",
            );
        };
        if !words(more, "inclusionPatterns").is_empty()
            || !words(more, "exclusionPatterns").is_empty()
        {
            return refused(
                "inclusionPatterns and exclusionPatterns are not supported: AWS documents them both as regular expressions and as glob patterns. Use inclusionPrefixes and exclusionPrefixes.",
            );
        }
        if !word(more, "aclConfigurationFilePath").is_empty() {
            return refused(
                "aclConfigurationFilePath is not supported: anonymous applications ingest documents without access control lists.",
            );
        }
        let mut fields: Vec<String> = Vec::new();
        for mapping in mappings {
            let name = word(mapping, "indexFieldName");
            if fields.iter().any(|field| field == name)
                || word(mapping, "dataSourceFieldName") != OBJECT_ID
                || word(mapping, "indexFieldType") != "STRING"
                || !FIELD.is_match(name)
                || reserved(name).is_some()
            {
                return Err(invalid(format!(
                    "A field mapping must map {OBJECT_ID}, the only field of the S3 connector, to a custom STRING index field that no other mapping names."
                )));
            }
            fields.push(name.into());
        }
        let (included, excluded) = (
            words(more, "inclusionPrefixes"),
            words(more, "exclusionPrefixes"),
        );
        let metadata = word(more, "metadataFilesPrefix");
        if included
            .iter()
            .chain(&excluded)
            .any(|prefix| prefix.starts_with('/'))
            || metadata.starts_with('/')
        {
            return refused(
                "A prefix is compared with the start of the S3 key: write it without a leading slash.",
            );
        }
        let megabytes = number(
            word(more, "maxFileSizeInMegaBytes"),
            50,
            "maxFileSizeInMegaBytes",
            1,
            50,
        )?;
        let deletions = number(
            word(more, "deletionProtectionThreshold"),
            15,
            "deletionProtectionThreshold",
            0,
            100,
        )?;
        let protected = match part(more, "enableDeletionProtection") {
            Raw::Bool(protected) => *protected,
            Raw::Null => false,
            Raw::String(text) if text == "true" => true,
            Raw::String(text) if text == "false" => false,
            _ => return refused("enableDeletionProtection must be true or false."),
        };
        Ok(Self {
            bucket: bucket.into(),
            forced,
            fields,
            metadata: if metadata.is_empty() {
                String::new()
            } else {
                format!("{}/", metadata.strip_suffix('/').unwrap_or(metadata))
            },
            included,
            excluded,
            bytes: megabytes << 20,
            // Without protection a job may delete everything.
            deletions: if protected { deletions } else { 100 },
        })
    }

    /// The key of the document that a metadata file belongs to.
    pub fn describes<'a>(&self, key: &'a str) -> Option<&'a str> {
        key.strip_suffix(METADATA)?.strip_prefix(&self.metadata)
    }

    /// Whether a job reads an object: a document that the prefixes and the
    /// size limit let in, or the metadata file of such a key. The size does
    /// not skip a metadata file, which can restrict its document.
    pub fn selects(&self, key: &str, size: usize) -> bool {
        let (key, size) = match self.describes(key) {
            Some(key) => (key, 0),
            None if key.ends_with(METADATA)
                || !self.metadata.is_empty() && key.starts_with(&self.metadata) =>
            {
                return false;
            }
            None => (key, size),
        };
        let begins = |prefix: &String| key.starts_with(prefix);
        size <= self.bytes
            && (self.included.is_empty() || self.included.iter().any(begins))
            && !self.excluded.iter().any(begins)
    }
}
