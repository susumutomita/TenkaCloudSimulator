//! S3 ListObjects and ListObjectsV2 admission, cursor binding and paging.
use super::Failure;
use alloc::{string::String, vec::Vec};

fn invalid(message: &'static str) -> Failure {
    Failure::new("InvalidArgument", message)
}

#[derive(PartialEq, Eq, Clone, Copy)]
pub enum Api {
    V1,
    V2,
}

fn get<'a>(params: &'a [(String, String)], name: &str) -> Option<&'a str> {
    params
        .iter()
        .find(|(k, _)| k == name)
        .map(|(_, v)| v.as_str())
}

impl Api {
    /// The operation and its selector family are checked before bucket lookup.
    pub fn select(params: &[(String, String)]) -> Result<Self, Failure> {
        let api = match get(params, "list-type") {
            None => Self::V1,
            Some("2") => Self::V2,
            _ => {
                return Err(Failure::unsupported(
                    "Use ListObjectsV2 (list-type=2) or ListObjects (no list-type).",
                ));
            }
        };
        if match api {
            Self::V1 => {
                get(params, "continuation-token").is_some() || get(params, "start-after").is_some()
            }
            Self::V2 => get(params, "marker").is_some(),
        } {
            return Err(invalid(
                "marker belongs to ListObjects; continuation-token and start-after belong to ListObjectsV2.",
            ));
        }
        Ok(api)
    }
}

pub fn check_class(class: &str) -> Result<(), Failure> {
    if !matches!(class, "STANDARD" | "INTELLIGENT_TIERING") {
        return Err(Failure::new(
            "InternalError",
            "Simulator S3 state operation failed.",
        ));
    }
    Ok(())
}

pub struct Object {
    pub key: String,
    pub etag: String,
    pub size: i64,
    pub modified: String,
    pub class: String,
}

#[derive(Default, serde::Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Cursor {
    pub bucket: String,
    pub prefix: String,
    pub delimiter: String,
    pub last: String,
}

pub struct Selection<'a> {
    pub api: Api,
    pub name: &'a str,
    pub prefix: &'a str,
    pub delimiter: &'a str,
    pub token: &'a str,
    pub limit: usize,
    pub url: bool,
    pub marker: &'a str,
    pub start_after: &'a [u8],
}

pub struct Page<'a> {
    pub objects: Vec<&'a Object>,
    pub prefixes: Vec<&'a str>,
    pub next_token: Option<Cursor>,
    pub next_marker: Option<&'a str>,
    pub truncated: bool,
}

fn valid(s: &str) -> bool {
    !s.chars()
        .any(|c| matches!(c, '\0'..='\u{1f}' | '\u{fffe}' | '\u{ffff}'))
}

impl<'a> Selection<'a> {
    /// Go accepts arbitrary octets for start-after, but checks prefix,
    /// delimiter and the V1 marker for XML-safe UTF-8.
    pub fn parse(
        api: Api,
        name: &'a str,
        params: &'a [(String, String)],
        valid_prefix_delimiter: bool,
        valid_marker: bool,
        start_after: &'a [u8],
    ) -> Result<Self, Failure> {
        let prefix = get(params, "prefix").unwrap_or_default();
        let delimiter = get(params, "delimiter").unwrap_or_default();
        if !valid_prefix_delimiter || !valid(prefix) || !valid(delimiter) {
            return Err(invalid("Invalid prefix or delimiter."));
        }
        let limit = get(params, "max-keys")
            .unwrap_or("1000")
            .parse::<i64>()
            .ok()
            .filter(|n| (0..=1000).contains(n))
            .ok_or_else(|| invalid("max-keys must be between 0 and 1000."))?
            as usize;
        let url = match get(params, "encoding-type") {
            None | Some("") => false,
            Some("url") => true,
            _ => return Err(invalid("Only URL encoding is supported.")),
        };
        let marker = get(params, "marker").unwrap_or_default();
        if api == Api::V1 && (!valid_marker || !valid(marker)) {
            return Err(invalid("Invalid marker."));
        }
        Ok(Self {
            api,
            name,
            prefix,
            delimiter,
            token: get(params, "continuation-token").unwrap_or_default(),
            limit,
            url,
            marker,
            start_after,
        })
    }

    /// The SQL query yields keys in byte order. Every delimiter group is a
    /// contiguous run and takes exactly one slot in that same ordering.
    pub fn page<'r>(
        &self,
        rows: &'r [Object],
        cursor: Option<Cursor>,
    ) -> Result<Page<'r>, Failure> {
        let after = if !self.token.is_empty() {
            let bound = cursor
                .as_ref()
                .filter(|c| {
                    c.bucket == self.name
                        && c.prefix == self.prefix
                        && c.delimiter == self.delimiter
                })
                .ok_or_else(|| invalid("Invalid continuation token for this listing."))?;
            bound.last.as_bytes()
        } else if self.api == Api::V1 {
            self.marker.as_bytes()
        } else {
            self.start_after
        };
        let mut page = Page {
            objects: Vec::new(),
            prefixes: Vec::new(),
            next_token: None,
            next_marker: None,
            truncated: false,
        };
        if self.limit == 0 {
            return Ok(page);
        }
        let mut last = "";
        for row in rows {
            let Some(suffix) = row.key.strip_prefix(self.prefix) else {
                continue;
            };
            let group = if self.delimiter.is_empty() {
                None
            } else {
                suffix
                    .find(self.delimiter)
                    .map(|index| &row.key[..self.prefix.len() + index + self.delimiter.len()])
            };
            let key = group.unwrap_or(&row.key);
            if key.as_bytes() <= after || key == last {
                continue;
            }
            if page.objects.len() + page.prefixes.len() == self.limit {
                page.truncated = true;
                match self.api {
                    Api::V1 if !self.delimiter.is_empty() => page.next_marker = Some(last),
                    Api::V1 => {}
                    Api::V2 => {
                        page.next_token = Some(Cursor {
                            bucket: self.name.into(),
                            prefix: self.prefix.into(),
                            delimiter: self.delimiter.into(),
                            last: last.into(),
                        })
                    }
                }
                break;
            }
            if group.is_some() {
                page.prefixes.push(key)
            } else {
                page.objects.push(row)
            }
            last = key;
        }
        Ok(page)
    }
}
