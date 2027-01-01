//! Decisions of the reviewed Google Cloud APIs, on plain values. The
//! definitions, the documents and the database stay with the provider.
use alloc::{borrow::ToOwned, format, string::String, vec::Vec};
pub mod lustre;
pub mod network;
pub mod psc;

pub const REQUEST_LIMIT: usize = 256 << 10;
pub const DOCUMENT_LIMIT: usize = 64 << 10;
pub const STORAGE_LIMIT: i64 = 32 << 20;
/// Resources of one collection below one parent, where the definition names
/// no other limit.
pub const RESOURCES: i64 = 100;
pub const OPERATIONS: i64 = 10_000;
pub const RECEIPT_SECONDS: i64 = 24 * 3600;
pub const PAGE: i64 = 50;
pub const LARGEST_PAGE: i64 = 1000;
pub const NAME_PAGE: i64 = 500;
/// Nesting and values of one request body.
pub const DEPTH: usize = 24;
pub const NODES: usize = 4096;

pub const LOCATIONS: [&str; 6] = [
    "global",
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];

/// The published Compute Engine zones of a region, by their last letter.
fn suffixes(region: &str) -> &'static [&'static str] {
    match region {
        "us-central1" => &["a", "b", "c", "f"],
        "us-east1" | "europe-west1" => &["b", "c", "d"],
        "us-west1" | "asia-northeast1" => &["a", "b", "c"],
        _ => &[],
    }
}

pub fn zones() -> impl Iterator<Item = String> {
    LOCATIONS.iter().flat_map(|region| {
        suffixes(region)
            .iter()
            .map(move |s| format!("{region}-{s}"))
    })
}

pub fn region_of(zone: &str) -> Option<&str> {
    let (region, suffix) = zone.rsplit_once('-')?;
    suffixes(region).contains(&suffix).then_some(region)
}

/// What a path of an API may name as its place.
#[derive(Clone, Copy, Debug, Default)]
pub struct Place {
    pub regional: bool,
    pub zonal: bool,
    /// Flat APIs name `global` apart from `regions/{region}`.
    pub flat: bool,
}

/// Whether the simulator serves a location. `closed` are the zones where the
/// API is not offered.
pub fn located(location: &str, place: Place, closed: &[String]) -> bool {
    let region = LOCATIONS.contains(&location) && !(place.flat && location == "global");
    let zone = region_of(location).is_some() && !closed.iter().any(|zone| zone == location);
    place.regional && region || place.zonal && zone
}

/// A resource ID as AIP-122 wants it: a letter, then letters, digits and
/// hyphens, not ending in a hyphen, 63 characters at most.
pub const ID_PATTERN: &str = "^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$";
pub fn resource_id(id: &str) -> bool {
    let bytes = id.as_bytes();
    (1..=63).contains(&bytes.len())
        && bytes[0].is_ascii_lowercase()
        && bytes.last() != Some(&b'-')
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'-')
}

/// The HTTP status of a canonical Google error code.
pub fn http_status(code: &str) -> u16 {
    match code {
        "INVALID_ARGUMENT" | "FAILED_PRECONDITION" | "OUT_OF_RANGE" => 400,
        "UNAUTHENTICATED" => 401,
        "PERMISSION_DENIED" => 403,
        "NOT_FOUND" => 404,
        "ABORTED" | "ALREADY_EXISTS" => 409,
        "RESOURCE_EXHAUSTED" => 429,
        "UNIMPLEMENTED" => 501,
        "UNAVAILABLE" => 503,
        _ => 500,
    }
}

/// A duration in Google's JSON form, such as `3.5s`.
pub fn duration(text: &str) -> bool {
    let digits = |v: &str| !v.is_empty() && v.bytes().all(|b| b.is_ascii_digit());
    text.strip_suffix('s')
        .map(|v| v.strip_prefix('-').unwrap_or(v))
        .is_some_and(|v| match v.split_once('.') {
            Some((whole, part)) => digits(whole) && digits(part) && part.len() <= 9,
            None => digits(v),
        })
}

/// The name of a resource of this project: its number becomes its ID.
pub fn normalize(name: &str, project: &str, number: &str) -> String {
    match name
        .strip_prefix("projects/")
        .and_then(|rest| rest.strip_prefix(number))
    {
        Some(rest) if rest.starts_with('/') => format!("projects/{project}{rest}"),
        _ => name.to_owned(),
    }
}

/// The part of a resource name that ends with an ID of this collection.
/// Collections stand at even places. Without one, the whole name.
pub fn ancestor(name: &str, collection: &str) -> String {
    let segments: Vec<&str> = name.split('/').collect();
    let mut i = segments.len() as isize - 2;
    while i >= 0 {
        if segments[i as usize] == collection {
            return segments[..i as usize + 2].join("/");
        }
        i -= 2;
    }
    name.to_owned()
}

/// Where a path matches several official templates, the one with the most
/// literal segments wins, then the one whose literals come first.
pub fn specificity<'a>(template: impl ExactSizeIterator<Item = &'a str>) -> (u32, u64) {
    let mut literals = 0u64;
    for segment in template {
        literals = literals << 1 | u64::from(!segment.starts_with('{'));
    }
    (literals.count_ones(), literals)
}

#[test]
fn places_follow_the_kind_of_path() {
    let regional = Place {
        regional: true,
        ..Place::default()
    };
    let zonal = Place {
        zonal: true,
        ..Place::default()
    };
    assert!(located("global", regional, &[]));
    assert!(!located("us-central1-a", regional, &[]));
    assert!(located("us-central1-f", zonal, &[]));
    assert!(!located("us-central1-f", zonal, &["us-central1-f".into()]));
    assert!(!located("us-central1-d", zonal, &[]));
    let flat = Place {
        flat: true,
        ..regional
    };
    assert!(!located("global", flat, &[]));
    assert_eq!(zones().count(), 16);
}

#[test]
fn names_and_templates() {
    assert_eq!(
        normalize(
            "projects/100000000001/locations/global",
            "shop",
            "100000000001"
        ),
        "projects/shop/locations/global"
    );
    assert_eq!(
        normalize("projects/1000000000012/x", "shop", "100000000001"),
        "projects/1000000000012/x"
    );
    assert_eq!(
        ancestor("projects/p/instances/i/databases/d", "instances"),
        "projects/p/instances/i"
    );
    assert!(
        specificity(["global", "backendServices", "listUsable"].into_iter())
            > specificity(["global", "backendServices", "{name}"].into_iter())
    );
    assert!(resource_id("a") && !resource_id("a-") && !resource_id("1a"));
    assert!(duration("3.5s") && duration("-1s") && !duration("3.s") && !duration("3"));
}
