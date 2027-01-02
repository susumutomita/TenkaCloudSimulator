//! For how long an answer stays in the cache, and what an invalidation means.
use super::model::*;
use super::route::{Headers, host_matches};
use alloc::{format, string::String};

/// The local size of the cache. An entry that was not used for the longest time
/// makes room, as Media CDN may evict content before its time is over.
pub const MOST_BYTES: i64 = 32 << 20;
pub const MOST_ENTRIES: i64 = 2000;
/// The invalidations of a service in a minute.
pub const MOST_INVALIDATIONS: i64 = 10;
pub const DEFAULT_TTL: i64 = 3600;

pub const NEGATIVE_CODES: [&str; 17] = [
    "300", "301", "302", "307", "308", "400", "403", "404", "405", "410", "421", "451", "500",
    "501", "502", "503", "504",
];

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Mode {
    AllStatic,
    ForceAll,
    OriginHeaders,
    Bypass,
}

impl Mode {
    pub fn named(name: &str) -> Option<Self> {
        Some(match name {
            "" | "CACHE_ALL_STATIC" => Self::AllStatic,
            "FORCE_CACHE_ALL" => Self::ForceAll,
            "USE_ORIGIN_HEADERS" => Self::OriginHeaders,
            "BYPASS_CACHE" => Self::Bypass,
            _ => return None,
        })
    }
    /// The mode of a route, which may have no policy.
    pub fn of(policy: Option<&CdnPolicy>) -> Self {
        policy
            .and_then(|policy| Self::named(&policy.cache_mode))
            .unwrap_or(Self::AllStatic)
    }
}

/// A duration in whole seconds of at most 40 bits.
pub fn seconds(text: &str) -> Option<i64> {
    let digits = text.strip_suffix('s')?;
    if !digits.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    digits.parse().ok().filter(|n| *n < 1 << 40)
}

/// What the cache did, as {cdn_cache_status} says it for one cache without a
/// location.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Outcome {
    Hit,
    Miss,
    Uncached,
    Bypassed,
}

impl Outcome {
    pub fn text(self) -> &'static str {
        match self {
            Self::Hit => "hit",
            Self::Miss => "fetch, miss",
            Self::Uncached => "fetch, uncacheable",
            Self::Bypassed => "fetch, bypassed",
        }
    }
}

/// The seconds for which an answer stays in the cache, or why it does not.
fn ttl(policy: Option<&CdnPolicy>, status: u16) -> Result<i64, &'static str> {
    let Some(policy) = policy.filter(|_| Mode::of(policy) == Mode::ForceAll) else {
        return Err(
            "The buckets of the simulator are private, and an answer of a private bucket has cache-control: private. Only FORCE_CACHE_ALL caches it.",
        );
    };
    if status == 200 {
        return Ok(seconds(&policy.default_ttl).unwrap_or(DEFAULT_TTL));
    }
    if !policy.negative_caching {
        return Err(
            "The route does not have negativeCaching, so only successful answers are cached.",
        );
    }
    let named = &policy.negative_caching_policy;
    if let Some(text) = named.get(format!("{status}").as_str()) {
        return Ok(seconds(text).unwrap_or(0));
    }
    let usual = match status {
        300 | 301 | 308 => 600,
        404 | 410 | 451 => 120,
        405 | 501 => 60,
        _ => 0,
    };
    if usual > 0 && named.is_empty() {
        return Ok(usual);
    }
    Err("negativeCachingPolicy does not name this status code.")
}

/// The seconds for which the answer to a request is stored, or why it is not.
pub fn keeps(
    policy: Option<&CdnPolicy>,
    status: u16,
    request: &Headers,
) -> Result<i64, &'static str> {
    let seconds = ttl(policy, status)?;
    let control = request.joined("cache-control").unwrap_or_default();
    if control
        .split(|b| *b == b',')
        .any(|directive| directive.trim_ascii().eq_ignore_ascii_case(b"no-store"))
    {
        return Err("The request has cache-control: no-store.");
    }
    if request.all("authorization").next().is_some() {
        return Err("The request has an Authorization header and the answer is not public.");
    }
    Ok(seconds)
}

/// The Cache-Control that Media CDN sends. A hit may come from another route,
/// or from before a change of the route, whose policy may be absent now. So the
/// time is stored, the one with which the answer was stored.
pub fn client_control(policy: Option<&CdnPolicy>, outcome: Outcome, stored: i64) -> String {
    if !matches!(outcome, Outcome::Hit | Outcome::Miss) {
        return "private".into();
    }
    let client = policy.and_then(|policy| seconds(&policy.client_ttl));
    format!("public,max-age={}", client.unwrap_or(stored))
}

/// What an invalidation compares of a cached answer.
pub struct Entry<'a> {
    pub host: &'a str,
    pub path: &'a str,
    pub status: u16,
    pub origin: &'a str,
    /// The media type in lower case without parameters.
    pub media: &'a str,
}

pub struct Invalidation<'a> {
    pub host: &'a str,
    pub path: &'a str,
    pub tags: &'a [String],
}

/// The name and the value of a tag that the simulator can compare. Its buckets
/// send no Cache-Tag header, so no answer has another one.
pub fn tag(text: &str) -> Option<(&str, &str)> {
    text.split_once('=').filter(|(name, value)| {
        !value.is_empty() && matches!(*name, "status" | "origin" | "content-type")
    })
}

impl Invalidation<'_> {
    pub fn removes(&self, entry: &Entry<'_>) -> bool {
        let wild = self.path.strip_suffix('*');
        (self.host.is_empty() || host_matches(self.host, entry.host))
            && (self.path.is_empty()
                || self.path == entry.path
                || wild.is_some_and(|prefix| entry.path.starts_with(prefix)))
            && (self.tags.is_empty()
                || self.tags.iter().filter_map(|text| tag(text)).any(|tag| {
                    let (name, value) = tag;
                    match name {
                        "status" => value == format!("{}", entry.status),
                        "origin" => value == entry.origin,
                        _ => crate::policy::lower(value) == entry.media,
                    }
                }))
    }
}
