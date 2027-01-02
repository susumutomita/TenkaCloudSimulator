//! What a request asks. The checks come before the storage is read, in a fixed
//! order, so that a request with one fault always gets the same answer.
use super::store::Fields;
use crate::storage::{Error, Input, Result, because, date, options, plain};
use std::collections::BTreeMap;
use tenka_sim_rules::azure::{account_name, blob as rules};

pub(super) const VERSION: &str = "2023-11-03";
/// The version whose downloads carry a structured message.
pub(super) const STRUCTURED: &str = "2025-01-05";
pub(super) const STRUCTURED_BODY: &str = "x-ms-structured-body";
pub(super) const MARKER: &str = "XSM/1.0; properties=crc64";

pub(super) const fn header(text: &'static str) -> Error {
    because(400, "InvalidHeaderValue", text)
}
const fn unsupported(text: &'static str) -> Error {
    because(400, "UnsupportedHeader", text)
}
const fn option(text: &'static str) -> Error {
    because(400, "InvalidQueryParameterValue", text)
}
const fn unknown_option(text: &'static str) -> Error {
    because(400, "UnsupportedQueryParameter", text)
}

/// The first value of a header, or "" without one. Bytes that are not UTF-8
/// become a character that no header value allows.
pub(super) fn text<'a>(r: &'a Input, name: &str) -> &'a str {
    given(r, name).unwrap_or_default()
}
fn given<'a>(r: &'a Input, name: &str) -> Option<&'a str> {
    let value = r.headers().get(name)?.as_bytes();
    Some(std::str::from_utf8(value).unwrap_or("\u{fffd}"))
}
fn visible(text: &str) -> bool {
    text.bytes().all(|b| (0x20..=0x7e).contains(&b))
}

#[derive(Clone, Copy, PartialEq)]
pub(super) enum Operation {
    ListContainers,
    CreateContainer,
    GetContainerProperties,
    DeleteContainer,
    ListBlobs,
    PutBlob,
    GetBlob,
    GetBlobProperties,
    DeleteBlob,
}
use Operation::*;

/// The account, container and blob in the path.
pub(super) struct Target {
    pub account: String,
    pub container: String,
    pub blob: Option<String>,
}

impl Target {
    fn read(path: &str) -> Option<Self> {
        let mut parts = path.strip_prefix('/')?.splitn(3, '/');
        let mut next = || parts.next().map(|part| plain(part, false));
        let account = next()??;
        let container = next().unwrap_or(Some(String::new()))?;
        let blob = match next() {
            Some(blob) => Some(blob?),
            None => None,
        };
        let named = rules::container_name(&container);
        (account_name(&account)
            && (named || container.is_empty() && blob.is_none())
            && blob.as_deref().is_none_or(rules::blob_name))
        .then_some(Self {
            account,
            container,
            blob,
        })
    }
}

/// A request whose version, options and headers are known.
pub(super) struct Admitted<'a> {
    r: &'a Input,
    options: BTreeMap<String, String>,
    structured: bool,
    pub target: Target,
    /// The ID of the client, which the answer repeats.
    pub id: Option<&'a str>,
}

/// A wrong request still repeats an ID that was read before the fault.
pub(super) struct Refused<'a>(pub Error, pub Option<&'a str>);

impl<'a> Admitted<'a> {
    pub(super) fn read(r: &'a Input) -> std::result::Result<Self, Refused<'a>> {
        let (options, structured) = Self::frame(r).map_err(|e| Refused(e, None))?;
        let id = given(r, "x-ms-client-request-id").filter(|id| !id.is_empty());
        if id.is_some_and(|id| id.len() > 1024 || !visible(id)) {
            return Err(Refused(header("Invalid client request ID."), None));
        }
        if r.headers().contains_key("if-unmodified-since")
            || !text(r, "content-encoding").is_empty()
        {
            return Err(Refused(
                unsupported("If-Unmodified-Since and encoded bodies are unsupported."),
                id,
            ));
        }
        let target = Target::read(r.uri().path()).ok_or(Refused(
            because(400, "InvalidUri", "Invalid account/container/blob URI."),
            id,
        ))?;
        Ok(Self {
            r,
            options,
            structured,
            target,
            id,
        })
    }

    fn frame(r: &Input) -> Result<(BTreeMap<String, String>, bool)> {
        let once = |name: &str| r.headers().get_all(name).iter().count() == 1;
        let version = text(r, "x-ms-version");
        let structured = version == STRUCTURED;
        if version != VERSION && !structured {
            return Err(header(
                "Only the documented local x-ms-version is supported.",
            ));
        }
        if structured
            && !(once("x-ms-version")
                && once(STRUCTURED_BODY)
                && text(r, STRUCTURED_BODY) == MARKER)
        {
            return Err(header(
                "This local version requires an explicit XSM/1.0 CRC64 Get Blob request.",
            ));
        }
        let raw = r.uri().query().unwrap_or_default();
        if raw.len() > 16 << 10 {
            return Err(option("Query is too large."));
        }
        let mut found = BTreeMap::new();
        for (name, mut values) in options(raw).ok_or(option("Invalid query encoding."))? {
            let known = matches!(
                name.as_str(),
                "restype" | "comp" | "prefix" | "marker" | "maxresults" | "include" | "timeout"
            );
            let (true, 1, Some(value)) = (known, values.len(), values.pop()) else {
                return Err(unknown_option("Query option is unsupported."));
            };
            found.insert(name, value);
        }
        if !text(r, "authorization").is_empty() {
            return Err(because(
                403,
                "AuthenticationFailed",
                "Real Azure credentials/SharedKey/Bearer authorization are unsupported; trusted host actor binding is required.",
            ));
        }
        if found.get("timeout").is_some_and(|t| {
            !t.is_empty() && !t.parse::<i64>().is_ok_and(|n| (1..=30).contains(&n))
        }) {
            return Err(option("Timeout must be 1–30 seconds."));
        }
        for name in r.headers().keys().map(|name| name.as_str()) {
            let native = name.starts_with("x-ms-");
            if (native || name.starts_with("if-") || name == "range") && !once(name) {
                return Err(header("Repeated native headers are unsupported."));
            }
            let known = matches!(
                name,
                "x-ms-version"
                    | "x-ms-date"
                    | "x-ms-client-request-id"
                    | "x-ms-blob-type"
                    | "x-ms-blob-content-type"
                    | "x-ms-blob-content-md5"
                    | "x-ms-range"
                    | "x-ms-range-get-content-md5"
                    | "x-ms-range-get-content-crc64"
            ) || structured && name == STRUCTURED_BODY;
            if native && !known && !name.starts_with("x-ms-meta-") {
                return Err(unsupported("Native header is unsupported."));
            }
        }
        Ok((found, structured))
    }

    fn option(&self, name: &str) -> &str {
        self.options.get(name).map_or("", String::as_str)
    }

    fn operation(&self) -> Option<Operation> {
        let method = self.r.method().as_str();
        let Target {
            container, blob, ..
        } = &self.target;
        Some(
            match (
                self.option("restype"),
                self.option("comp"),
                blob.is_some(),
                method,
            ) {
                ("", "list", false, "GET") if container.is_empty() => ListContainers,
                ("container", _, false, _) if container.is_empty() => return None,
                ("container", "list", false, "GET") => ListBlobs,
                ("container", "", false, "PUT") => CreateContainer,
                ("container", "", false, "HEAD") => GetContainerProperties,
                ("container", "", false, "DELETE") => DeleteContainer,
                ("", "", true, "PUT") => PutBlob,
                ("", "", true, "GET") => GetBlob,
                ("", "", true, "HEAD") => GetBlobProperties,
                ("", "", true, "DELETE") => DeleteBlob,
                _ => return None,
            },
        )
    }

    /// The download as a structured message, as far as the request may ask it.
    pub(super) fn structured(&self) -> Result<bool> {
        if !self.structured {
            return Ok(false);
        }
        if self.operation() != Some(GetBlob) {
            return Err(unsupported(
                "Structured responses are only supported for Get Blob.",
            ));
        }
        let headers = self.r.headers();
        if headers.contains_key("x-ms-range-get-content-md5")
            || headers.contains_key("x-ms-range-get-content-crc64")
        {
            return Err(header(
                "Structured CRC64 cannot be combined with a range checksum header.",
            ));
        }
        Ok(true)
    }

    /// The operation with its metadata, when nothing else is in the request.
    pub(super) fn call(&self, conditions: &rules::Conditions<'_>) -> Result<(Operation, Fields)> {
        let headers = self.r.headers();
        let operation = self.operation();
        let has = |name: &str| headers.contains_key(name);
        if operation != Some(GetBlob)
            && (has("range")
                || has("x-ms-range")
                || has("x-ms-range-get-content-md5")
                || has("x-ms-range-get-content-crc64"))
        {
            return Err(unsupported(
                "Range headers are supported only for GET Blob.",
            ));
        }
        let operation = operation.ok_or(because(
            501,
            "NotImplemented",
            "Operation is outside the supported Azure Blob subset.",
        ))?;
        if !matches!(operation, ListBlobs | ListContainers)
            && self
                .options
                .keys()
                .any(|name| !matches!(name.as_str(), "comp" | "restype" | "timeout"))
        {
            return Err(unknown_option("Listing option on a non-list operation."));
        }
        if conditions.modified_since.is_some() && !matches!(operation, GetBlob | GetBlobProperties)
        {
            return Err(unsupported(
                "If-Modified-Since is supported only for blob reads.",
            ));
        }
        if self.target.blob.is_none()
            && (conditions.if_match.is_some() || conditions.if_none_match.is_some())
        {
            return Err(unsupported(
                "Conditional container/list operations are unsupported.",
            ));
        }
        if operation != PutBlob
            && [
                "x-ms-blob-type",
                "x-ms-blob-content-type",
                "x-ms-blob-content-md5",
                "content-md5",
            ]
            .iter()
            .any(|name| !text(self.r, name).is_empty())
        {
            return Err(unsupported("Blob upload header on another operation."));
        }
        let fields: Fields = headers
            .iter()
            .filter_map(|(name, value)| {
                let name = name.as_str().strip_prefix("x-ms-meta-")?;
                let value = String::from_utf8_lossy(value.as_bytes()).into_owned();
                Some((name.to_owned(), value))
            })
            .collect();
        if !fields.is_empty() && !matches!(operation, PutBlob | CreateContainer) {
            return Err(unsupported(
                "Metadata mutation is unsupported for this operation.",
            ));
        }
        rules::encoded_metadata(super::store::json(&rules::metadata(&fields)?)?.len())?;
        let limit = if operation == PutBlob {
            rules::MAX_BLOB_BYTES
        } else {
            0
        };
        if self.r.body().len() > limit {
            return Err(rules::BODY_SIZE.into());
        }
        Ok((operation, fields))
    }

    pub(super) fn listing(&self) -> Result<super::list::Listing<'_>> {
        let prefix = self.option("prefix");
        if !prefix.is_empty() && !rules::blob_name(prefix) {
            return Err(option("Invalid prefix."));
        }
        let limit = match self.option("maxresults") {
            "" => rules::MAX_PAGE,
            text => text
                .parse::<i64>()
                .ok()
                .filter(|n| *n > 0)
                .ok_or(option("maxresults must be positive."))?
                .min(rules::MAX_PAGE),
        };
        let metadata = match self.option("include") {
            "" => false,
            "metadata" => true,
            _ => return Err(unknown_option("Only include=metadata is supported.")),
        };
        let container = &self.target.container;
        Ok(super::list::Listing {
            container: (!container.is_empty()).then_some(container.as_str()),
            prefix,
            marker: self.option("marker"),
            limit,
            metadata,
        })
    }
}

/// At most one condition, under one strong ETag, every revision, or a date.
pub(super) fn conditions(r: &Input) -> Result<rules::Conditions<'_>> {
    let tag = |name| given(r, name).filter(|tag| !tag.is_empty());
    let mut out = rules::Conditions {
        if_match: tag("if-match"),
        if_none_match: tag("if-none-match"),
        modified_since: None,
    };
    if let Some(text) = given(r, "if-modified-since") {
        if r.headers().contains_key("if-match") || r.headers().contains_key("if-none-match") {
            return Err(header("If-Modified-Since must be sent alone."));
        }
        // The first second of year 1 stands for no time at all.
        const NO_TIME: i64 = -62_135_596_800;
        out.modified_since = Some(
            date::parse(text)
                .filter(|seconds| *seconds != NO_TIME)
                .ok_or(header("Invalid If-Modified-Since date."))?,
        );
    }
    let strong = |tag: &str| {
        tag == "*"
            || tag.len() <= 128
                && visible(tag)
                && tag
                    .strip_prefix('"')
                    .and_then(|s| s.strip_suffix('"'))
                    .is_some_and(|s| !s.contains(['"', ',', '\\']))
    };
    if out.if_match.is_some() && out.if_none_match.is_some()
        || ![out.if_match, out.if_none_match]
            .into_iter()
            .flatten()
            .all(strong)
    {
        return Err(header(
            "Only one strong ETag or wildcard condition is supported.",
        ));
    }
    Ok(out)
}
