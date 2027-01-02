//! The headers that store a file with its metadata.
use super::{
    BucketDeployment,
    path::{base, extension},
    refuse,
};
use crate::provision::{
    error::Result,
    value::{Pattern, pattern},
};
use std::{collections::BTreeMap, sync::LazyLock};

const UNSUPPORTED: &str =
    "a value has a character other than printable ASCII, or a space at one of its ends";

fn system_header(key: &str) -> Option<&'static str> {
    Some(match key {
        "cache-control" => "Cache-Control",
        "content-disposition" => "Content-Disposition",
        "content-encoding" => "Content-Encoding",
        "content-language" => "Content-Language",
        "content-type" => "Content-Type",
        "expires" => "Expires",
        "acl" => "X-Amz-Acl",
        "storage-class" => "X-Amz-Storage-Class",
        "website-redirect" => "X-Amz-Website-Redirect-Location",
        "sse" => "X-Amz-Server-Side-Encryption",
        "sse-kms-key-id" => "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id",
        _ => return None,
    })
}

/// A header has a token of HTTP as its name. The AWS CLI sends only ASCII in a value, and
/// HTTP drops a space at its ends.
static HEADER_NAME: Pattern = LazyLock::new(|| pattern("^[0-9A-Za-z!#$%&'*+.^_`|~-]+$"));
static HEADER_VALUE: Pattern = LazyLock::new(|| pattern("^([!-~]([ -~]*[!-~])?)?$"));

impl BucketDeployment {
    /// The headers by their canonical name.
    pub fn headers(&self, name: &str) -> Result<BTreeMap<String, String>> {
        let mut headers = BTreeMap::new();
        for (key, value) in &self.system_metadata {
            let Some(header) = system_header(&lower(key)) else {
                return refuse("SystemMetadata", "unsupported key");
            };
            if !HEADER_VALUE.is_match(value) {
                return refuse("SystemMetadata", UNSUPPORTED);
            }
            // The AWS CLI rewrites a time in any other form.
            if header == "Expires" && !is_http_date(value) {
                return refuse(
                    "SystemMetadata",
                    "expires is not a date of HTTP, such as Thu, 01 Jan 2099 00:00:00 GMT",
                );
            }
            // Two spellings of one key would leave its value to the order of the map.
            if headers.insert(header.to_owned(), value.clone()).is_some() {
                return refuse("SystemMetadata", "repeated key");
            }
        }
        for (key, value) in &self.user_metadata {
            if !HEADER_NAME.is_match(key) {
                return refuse("UserMetadata", "a key is not a name that HTTP allows");
            }
            if !HEADER_VALUE.is_match(value) {
                return refuse("UserMetadata", UNSUPPORTED);
            }
            let header = canonical(&format!("x-amz-meta-{key}"));
            if headers.insert(header, value.clone()).is_some() {
                return refuse("UserMetadata", "repeated key");
            }
        }
        if let Some(media) = content_type(name) {
            headers.entry("Content-Type".into()).or_insert(media.into());
        }
        Ok(headers)
    }
}

/// Each character by itself, as Go does.
fn lower(text: &str) -> String {
    let lower = |char: char| char.to_lowercase().next().unwrap_or(char);
    text.chars().map(lower).collect()
}

/// Writes a name as HTTP libraries do, such as `X-Amz-Meta-Name`.
fn canonical(name: &str) -> String {
    let mut starts = true;
    let spell = |char: char| {
        let spelled = if starts {
            char.to_ascii_uppercase()
        } else {
            char.to_ascii_lowercase()
        };
        starts = char == '-';
        spelled
    };
    name.chars().map(spell).collect()
}

static HTTP_DATE: Pattern = LazyLock::new(|| {
    pattern(
        "^(Mon|Tue|Wed|Thu|Fri|Sat|Sun), ([0-9]{2}) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) ([0-9]{4}) ([0-9]{2}):([0-9]{2}):([0-9]{2}) GMT$",
    )
});

/// Whether a date exists, has this form and states its own day of the week.
fn is_http_date(text: &str) -> bool {
    const MONTHS: &str = "JanFebMarAprMayJunJulAugSepOctNovDec";
    const DAYS: &str = "SunMonTueWedThuFriSat";
    let Some(found) = HTTP_DATE.captures(text) else {
        return false;
    };
    let number = |group: usize| found[group].parse().unwrap_or(0_usize);
    let (day, year) = (number(2), number(4));
    let month = MONTHS.find(&found[3]).unwrap_or_default() / 3;
    let leaps = year % 4 == 0 && year % 100 != 0 || year % 400 == 0;
    let lengths = [
        31,
        28 + usize::from(leaps),
        31,
        30,
        31,
        30,
        31,
        31,
        30,
        31,
        30,
        31,
    ];
    // The year 0 has the same calendar as the year 400.
    let last = year + 399;
    let days = last * 365 + last / 4 - last / 100 + last / 400;
    let weekday = (days + lengths[..month].iter().sum::<usize>() + day) % 7;
    (1..=lengths[month]).contains(&day)
        && number(5) < 24
        && number(6) < 60
        && number(7) < 60
        && DAYS.find(&found[1]) == Some(weekday * 3)
}

/// A table of Python's mimetypes module, which the AWS CLI asks for the type of a file. It
/// is equal to `mimetypes._types_map_default` of CPython 3.13.9, and it differs from the
/// ones of 3.12.12 and 3.14.11. It holds no entry of a mime.types file, which Python reads
/// too if the computer has one. Which Python runs the AWS CLI of the function is not
/// recorded here. Each line has the ending of a name, a space and the type.
const CONTENT_TYPES: &str =
    include_str!("../../../../../../internal/aws/provision/content_types.txt");

fn content_type(name: &str) -> Option<&'static str> {
    // Leading dots start a name, not an extension.
    let base = base(name).trim_start_matches('.');
    let mut found = extension(base);
    match lower(found).as_str() {
        ".svgz" => found = ".svg",
        ".tgz" | ".taz" | ".tz" | ".tbz2" | ".txz" => found = ".tar",
        _ => {}
    }
    // An encoding counts only in this spelling.
    if matches!(found, ".gz" | ".Z" | ".bz2" | ".xz" | ".br") {
        found = extension(base.strip_suffix(found).unwrap_or(base));
    }
    if found.is_empty() {
        return None;
    }
    let media = |wanted: &str| {
        let ending = format!("\n{wanted} ");
        let after = match CONTENT_TYPES.strip_prefix(&ending[1..]) {
            Some(after) => after,
            None => CONTENT_TYPES.split_once(&ending)?.1,
        };
        after.split('\n').next()
    };
    media(found).or_else(|| media(&lower(found)))
}
