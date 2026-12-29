//! Standalone management mux boundaries. Provider-owned paths never reach
//! the path cleaner, even when they contain repeated slashes or dot segments.
use alloc::{borrow::Cow, string::String, vec::Vec};

const SUBTREES: &[&str] = &[
    "/_simulator",
    "/_simulator/providers",
    "/_simulator/cloudfront/distributions",
    "/_simulator/cognito/pools",
    "/_simulator/docs",
    "/_simulator/licenses",
    "/_simulator/console",
    "/_simulator/v1/iam",
    "/_simulator/v1/lambda",
    "/_simulator/v1/events",
    "/_simulator/v1/location",
    "/_simulator/v1/ses/sink",
    "/_simulator/v1/chatbot/sink",
    "/_simulator/v1/push/sink",
    "/_simulator/v1/social/sink",
    "/_simulator/v1/sms/sink",
    "/_simulator/v1/incident-manager/sink",
    "/_simulator/v1/discovery/exports",
];

/// Each segment must match independently. An encoded slash cannot stand in
/// for a segment boundary in the mux pattern.
pub fn iam_prefix(segments: [&str; 3]) -> bool {
    segments == ["_simulator", "v1", "iam"]
}

pub fn reaches_mux(decoded: &str) -> bool {
    if !decoded.starts_with("/_simulator/") || decoded.starts_with(crate::registry::PREFIX) {
        return false;
    }
    // The v1 allowlist runs before mux redirects. Other exact endpoints
    // have no path to clean. A bare subtree name does not pass the allowlist.
    !decoded.starts_with("/_simulator/v1/")
        || decoded.starts_with("/_simulator/v1/cloudshell")
        || SUBTREES.iter().any(|prefix| {
            prefix.starts_with("/_simulator/v1/")
                && decoded
                    .strip_prefix(prefix)
                    .is_some_and(|tail| tail.starts_with('/'))
        })
}

pub fn clean(path: &str, connect: bool) -> Cow<'_, str> {
    if connect || !(path.contains("//") || path.contains("/.")) {
        return Cow::Borrowed(path);
    }
    let mut segments = Vec::new();
    for segment in path.split('/') {
        match segment {
            "" | "." => {}
            ".." => {
                segments.pop();
            }
            _ => segments.push(segment),
        }
    }
    let mut out = String::from("/");
    out.push_str(&segments.join("/"));
    if path.ends_with('/') && out.len() > 1 {
        out.push('/');
    }
    Cow::Owned(out)
}

pub fn subtree(escaped: &str, decoded: &str) -> bool {
    !escaped.contains("%2f") && !escaped.contains("%2F") && SUBTREES.contains(&decoded)
}
