//! S3 versioning state and ordered, opaque object-version cursors.
use super::Failure;
use alloc::{string::String, vec::Vec};

pub const BODY_LIMIT: usize = 4096;

pub fn status(value: &str, mfa_delete: bool) -> Result<&'static str, Failure> {
    if mfa_delete {
        return Err(Failure::unsupported("MFA Delete is unsupported."));
    }
    match value {
        "Enabled" => Ok("Enabled"),
        "Suspended" => Ok("Suspended"),
        _ => Err(Failure::new(
            "MalformedXML",
            "Status must be Enabled or Suspended.",
        )),
    }
}

fn invalid(message: &'static str) -> Failure {
    Failure::new("InvalidArgument", message)
}

pub struct Selection<'a> {
    pub prefix: &'a str,
    pub delimiter: &'a str,
    pub marker: &'a str,
    pub version: &'a str,
    pub url: bool,
    pub limit: usize,
}

pub struct Version {
    pub key: String,
    pub sequence: i64,
    pub id: String,
    pub deleted: bool,
    pub etag: String,
    pub modified: String,
    pub size: i64,
    pub class: String,
}

pub struct Page<'a> {
    pub items: Vec<(&'a Version, bool)>,
    pub prefixes: Vec<&'a str>,
    pub next: Option<(&'a str, &'a str)>,
}

impl<'a> Selection<'a> {
    pub fn parse(params: &'a [(String, String)], valid_utf8: bool) -> Result<Self, Failure> {
        let get = |field: &str| {
            params
                .iter()
                .find(|(k, _)| k == field)
                .map(|(_, v)| v.as_str())
        };
        let prefix = get("prefix").unwrap_or_default();
        let delimiter = get("delimiter").unwrap_or_default();
        let marker = get("key-marker").unwrap_or_default();
        let version = get("version-id-marker").unwrap_or_default();
        if !valid_utf8
            || version.len() > 128
            || [prefix, delimiter, marker, version].iter().any(|s| {
                s.chars()
                    .any(|c| matches!(c, '\0'..='\u{1f}' | '\u{fffe}' | '\u{ffff}'))
            })
        {
            return Err(invalid("Invalid version-list selection."));
        }
        if get("version-id-marker").is_some() && marker.is_empty() {
            return Err(invalid("version-id-marker requires key-marker."));
        }
        let url = match get("encoding-type") {
            None | Some("") => false,
            Some("url") => true,
            _ => return Err(invalid("Only URL encoding is supported.")),
        };
        let limit = get("max-keys")
            .unwrap_or("1000")
            .parse::<i64>()
            .ok()
            .filter(|n| (0..=1000).contains(n))
            .ok_or_else(|| invalid("max-keys must be between 0 and 1000."))?
            as usize;
        Ok(Self {
            prefix,
            delimiter,
            marker,
            version,
            url,
            limit,
        })
    }

    /// Rows arrive in key order and newest sequence first within each key.
    /// A delimiter group occupies one slot even though it is serialized last.
    pub fn page<'r>(&self, rows: &'r [Version]) -> Result<Page<'r>, Failure> {
        let cursor = if self.version.is_empty() {
            None
        } else {
            Some(
                rows.iter()
                    .find(|v| v.key == self.marker && v.id == self.version)
                    .map(|v| v.sequence)
                    .filter(|seq| *seq != 0)
                    .ok_or_else(|| {
                        invalid("The version cursor does not identify an existing version.")
                    })?,
            )
        };
        let mut page = Page {
            items: Vec::new(),
            prefixes: Vec::new(),
            next: None,
        };
        if self.limit == 0 {
            return Ok(page);
        }
        let mut last = None;
        for (index, row) in rows.iter().enumerate() {
            let key = row.key.as_str();
            let Some(suffix) = key.strip_prefix(self.prefix) else {
                continue;
            };
            if key < self.marker || (key == self.marker && cursor.is_none_or(|n| row.sequence >= n))
            {
                continue;
            }
            let group = if self.delimiter.is_empty() {
                None
            } else {
                suffix
                    .find(self.delimiter)
                    .map(|n| &key[..self.prefix.len() + n + self.delimiter.len()])
            };
            if let Some(prefix) = group
                && (prefix <= self.marker || page.prefixes.last() == Some(&prefix))
            {
                continue;
            }
            if page.items.len() + page.prefixes.len() == self.limit {
                page.next = last;
                break;
            }
            if let Some(prefix) = group {
                page.prefixes.push(prefix);
                last = Some((prefix, ""));
            } else {
                page.items
                    .push((row, index == 0 || rows[index - 1].key != key));
                last = Some((key, row.id.as_str()));
            }
        }
        Ok(page)
    }
}

pub enum Operation {
    Get,
    Put,
    List,
}

pub fn operation(list: bool, method: &str) -> Result<Operation, Failure> {
    match (list, method) {
        (true, "GET") => Ok(Operation::List),
        (false, "GET") => Ok(Operation::Get),
        (false, "PUT") => Ok(Operation::Put),
        (true, _) => Err(Failure::new(
            "MethodNotAllowed",
            "Use GET to list versions.",
        )),
        (false, _) => Err(Failure::new(
            "MethodNotAllowed",
            "Unsupported bucket configuration method.",
        )),
    }
}
