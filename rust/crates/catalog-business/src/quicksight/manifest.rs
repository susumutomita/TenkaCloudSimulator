//! An S3 manifest and its CSV or TSV files as values: which files are read,
//! how, and how many rows fit. Nothing here opens an object.
use super::{delimited::Records, text};
use serde::de::{Deserialize, Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;
use tenka_sim_aws_catalog::{dispatch::Fields, handover::quote, raw, raw::Raw};

pub(super) const MAX_MANIFEST: i64 = 64 << 10;
pub(super) const MAX_FILE: i64 = 1 << 20;
const MAX_FILES: usize = 16;
const MAX_TOTAL: i64 = 4 << 20;
const MAX_FIELD: usize = 2047;

/// Why an ingestion failed, as it is stored and described.
#[derive(Debug, PartialEq)]
pub(super) struct Failed {
    pub kind: &'static str,
    pub message: String,
}
pub(super) fn failed(kind: &'static str, message: impl Into<String>) -> Failed {
    Failed {
        kind,
        message: message.into(),
    }
}
fn refused(message: impl Into<String>) -> Failed {
    failed("S3_MANIFEST_ERROR", message)
}

#[derive(Debug, PartialEq)]
pub(super) struct Object {
    pub bucket: String,
    pub key: String,
}
#[derive(Debug, PartialEq)]
pub(super) struct Upload {
    delimiter: char,
    header: bool,
    start: i64,
}

pub(super) fn bucket_name(name: &str) -> bool {
    let alnum = |b: &u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    let bytes = name.as_bytes();
    (3..=63).contains(&bytes.len())
        && bytes.first().is_some_and(alnum)
        && bytes.last().is_some_and(alnum)
        && bytes.iter().all(|b| alnum(b) || matches!(b, b'.' | b'-'))
}

/// One printable character other than a double quote, or a tab.
pub(super) fn delimiter(text: &str) -> Option<char> {
    let mut chars = text.chars();
    chars
        .next()
        .filter(|c| !matches!(*c, '"' | char::REPLACEMENT_CHARACTER))
        .filter(|c| *c == '\t' || !c.is_control())
        .filter(|_| chars.next().is_none())
}

/// The members of an object in the order of the text, repeated ones included.
struct Members<'a>(Vec<(String, &'a RawValue)>);
impl<'de> Deserialize<'de> for Members<'de> {
    fn deserialize<D: Deserializer<'de>>(source: D) -> Result<Self, D::Error> {
        struct Pairs;
        impl<'de> Visitor<'de> for Pairs {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("an object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut pairs = Vec::new();
                while let Some(pair) = map.next_entry()? {
                    pairs.push(pair);
                }
                Ok(Members(pairs))
            }
        }
        source.deserialize_map(Pairs)
    }
}

#[derive(Default)]
struct Location {
    uris: Vec<String>,
    prefixes: Vec<String>,
}
#[derive(Default)]
struct Manifest {
    locations: Vec<Location>,
    settings: Fields,
}

fn null(value: &RawValue) -> bool {
    value.get() == "null"
}
/// Member names match in any letter case, with the two letters outside ASCII
/// that fold into it.
fn named(key: &str, name: &str) -> bool {
    let fold = |c| match c {
        '\u{17f}' => 's',
        '\u{212a}' => 'k',
        c => c.to_ascii_lowercase(),
    };
    key.chars()
        .map(fold)
        .eq(name.chars().map(|c| c.to_ascii_lowercase()))
}
/// A repeated list is read over the earlier one, element by element, and a
/// null element changes nothing. None is a value of another type.
fn elements<T: Default>(
    into: &mut Vec<T>,
    value: &RawValue,
    each: impl Fn(&mut T, &RawValue) -> Option<()>,
) -> Option<()> {
    if null(value) {
        into.clear();
        return Some(());
    }
    let items: Vec<&RawValue> = serde_json::from_str(value.get()).ok()?;
    into.resize_with(into.len().max(items.len()), T::default);
    for (slot, item) in into.iter_mut().zip(&items) {
        if !null(item) {
            each(slot, item)?;
        }
    }
    into.truncate(items.len());
    Some(())
}
fn strings(into: &mut Vec<String>, value: &RawValue) -> Option<()> {
    elements(into, value, |slot, item| {
        *slot = serde_json::from_str(item.get()).ok()?;
        Some(())
    })
}
/// Every number of the settings must fit a double, wherever it stands.
fn finite(json: &str) -> bool {
    let mut quoted = false;
    let mut escaped = false;
    json.split(|c: char| {
        let inside = quoted;
        if c == '"' && !escaped {
            quoted = !quoted;
        }
        escaped = quoted && c == '\\' && !escaped;
        inside || !matches!(c, '0'..='9' | '+' | '-' | '.' | 'e' | 'E')
    })
    .all(|token| !token.parse::<f64>().is_ok_and(f64::is_infinite))
}

fn decode(data: &[u8]) -> Option<Manifest> {
    let root = raw::document(data).ok()?;
    let mut manifest = Manifest::default();
    if null(&root) {
        return Some(manifest);
    }
    let Members(members) = serde_json::from_str(root.get()).ok()?;
    for (key, value) in members {
        if named(&key, "fileLocations") {
            elements(&mut manifest.locations, value, |location, item| {
                let Members(members) = serde_json::from_str(item.get()).ok()?;
                for (key, value) in members {
                    if named(&key, "URIs") {
                        strings(&mut location.uris, value)?;
                    } else if named(&key, "URIPrefixes") {
                        strings(&mut location.prefixes, value)?;
                    } else {
                        return None;
                    }
                }
                Some(())
            })?;
        } else if named(&key, "globalUploadSettings") {
            if null(value) {
                manifest.settings.clear();
                continue;
            }
            let Members(members) = serde_json::from_str(value.get()).ok()?;
            if !finite(value.get()) {
                return None;
            }
            for (key, value) in members {
                // Only texts and truth values have a meaning. Depth is refused
                // before a nested value is looked at.
                manifest.settings.insert(key, raw::read(value, 0).ok()?);
            }
        } else {
            return None;
        }
    }
    Some(manifest)
}

impl Upload {
    /// The settings of the manifest, then those of the dataset, over the
    /// documented defaults.
    fn combine(global: &Fields, local: &Fields) -> Result<Self, String> {
        let mut upload = Self {
            delimiter: ',',
            header: true,
            start: 1,
        };
        let mut format = "CSV";
        for name in global.keys() {
            let value = text(global, name).unwrap_or_default();
            match name.as_str() {
                "format" => format = value,
                "delimiter" => {
                    upload.delimiter = delimiter(value).ok_or(
                        "globalUploadSettings.delimiter must be one printable character other than a double quote.",
                    )?;
                }
                "textqualifier" if value != "\"" => {
                    return Err("The simulator reads only the double quote text qualifier.".into());
                }
                "textqualifier" => {}
                "containsHeader" => {
                    upload.header = match (value, &global[name]) {
                        ("true", _) | (_, Raw::Bool(true)) => true,
                        ("false", _) | (_, Raw::Bool(false)) => false,
                        _ => {
                            return Err(
                                "globalUploadSettings.containsHeader must be true or false.".into(),
                            );
                        }
                    };
                }
                _ => {
                    return Err(format!(
                        "globalUploadSettings.{name} is not a manifest setting."
                    ));
                }
            }
        }
        format = text(local, "Format").unwrap_or(format);
        if format != "CSV" && format != "TSV" {
            return Err(format!(
                "The simulator reads CSV and TSV files only; the format is {format}."
            ));
        }
        if format == "TSV" && !global.contains_key("delimiter") {
            upload.delimiter = '\t';
        }
        if let Some(c) = text(local, "Delimiter").and_then(|s| s.chars().next()) {
            upload.delimiter = c;
        }
        if let Some(Raw::Bool(header)) = local.get("ContainsHeader") {
            upload.header = *header;
        }
        upload.start = super::integer(local, "StartFromRow").unwrap_or(upload.start);
        Ok(upload)
    }

    /// Rows that fit the columns and rows dropped. Values match the columns by
    /// position, so a skipped header is not compared.
    fn count(&self, data: &[u8], columns: usize) -> Result<(i64, i64), String> {
        let data = data.strip_prefix(b"\xef\xbb\xbf").unwrap_or(data);
        let text = std::str::from_utf8(data)
            .ok()
            .filter(|text| !text.contains('\0'))
            .ok_or("the file is not UTF-8 text without NUL characters.")?;
        let skip = self.start - 1 + i64::from(self.header);
        let (mut fitting, mut dropped) = (0, 0);
        for (row, record) in (0..).zip(Records::new(text, self.delimiter)) {
            let record =
                record.map_err(|err| format!("the file is not valid delimited text: {err}."))?;
            if row < skip {
                continue;
            }
            if record.len() == columns && record.iter().all(|length| *length <= MAX_FIELD) {
                fitting += 1;
            } else {
                dropped += 1;
            }
        }
        Ok((fitting, dropped))
    }
}

/// The files that a manifest names and how to read them. `data` is None when
/// the manifest is not there or too large.
pub(super) fn files(
    data: Option<&[u8]>,
    settings: &Fields,
) -> Result<(Vec<Object>, Upload), Failed> {
    let data = data.ok_or_else(|| {
        refused(format!(
            "The manifest is missing, in another Region or larger than {MAX_MANIFEST} bytes."
        ))
    })?;
    let data = data.strip_prefix(b"\xef\xbb\xbf").unwrap_or(data);
    let manifest = decode(data).ok_or_else(|| {
        refused("The manifest is not a JSON object with fileLocations and globalUploadSettings.")
    })?;
    let upload = Upload::combine(&manifest.settings, settings).map_err(refused)?;
    let mut files = Vec::new();
    for location in manifest.locations {
        if !location.prefixes.is_empty() {
            return Err(refused(
                "URIPrefixes are not supported by the simulator; list each file in URIs.",
            ));
        }
        for uri in location.uris {
            let (bucket, key) = uri
                .strip_prefix("s3://")
                .and_then(|rest| rest.split_once('/'))
                .filter(|(bucket, key)| {
                    bucket_name(bucket) && !key.is_empty() && !key.chars().any(char::is_control)
                })
                .ok_or_else(|| {
                    refused(format!(
                        "The simulator reads s3://bucket/key URIs only; {} is not one.",
                        quote(&uri)
                    ))
                })?;
            files.push(Object {
                bucket: bucket.into(),
                key: key.into(),
            });
        }
    }
    if files.is_empty() {
        return Err(refused("The manifest names no file in fileLocations URIs."));
    }
    if files.len() > MAX_FILES {
        return Err(failed(
            "DATA_SET_SIZE_LIMIT_EXCEEDED",
            format!("The simulator reads at most {MAX_FILES} files per ingestion."),
        ));
    }
    Ok((files, upload))
}

/// What a completed ingestion read.
#[derive(Debug, Default, PartialEq)]
pub(super) struct Counts {
    pub ingested: i64,
    pub dropped: i64,
    pub size: i64,
}
impl Counts {
    /// Count one more file. `data` is None when it is not there or too large.
    pub(super) fn add(
        &mut self,
        file: &Object,
        data: Option<&[u8]>,
        upload: &Upload,
        columns: usize,
    ) -> Result<(), Failed> {
        let name = format!("s3://{}/{}", file.bucket, file.key);
        let data = data.ok_or_else(|| {
            failed(
                "S3_FILE_INACCESSIBLE",
                format!("{name} is missing, in another Region or larger than {MAX_FILE} bytes."),
            )
        })?;
        self.size += data.len() as i64;
        if self.size > MAX_TOTAL {
            return Err(failed(
                "DATA_SET_SIZE_LIMIT_EXCEEDED",
                format!("The simulator reads at most {MAX_TOTAL} bytes per ingestion."),
            ));
        }
        let (ingested, dropped) = upload
            .count(data, columns)
            .map_err(|problem| failed("CUSTOMER_ERROR", format!("{name}: {problem}")))?;
        self.ingested += ingested;
        self.dropped += dropped;
        Ok(())
    }
}
