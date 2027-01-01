//! The members that are read of each message, by its path. Every other one is
//! refused when it is configured, because the simulator does not evaluate it.
use crate::message::{Fields, Kind::*};

pub const WHY: &str =
    "the simulator refuses a member that it does not evaluate. See docs/gcp-media-cdn.md.";

pub const INVALIDATION: Fields = &[("host", Text), ("path", Text), ("cacheTags", List(&Text))];

pub const ORIGIN: Fields = &[
    ("name", Text),
    ("createTime", Text),
    ("updateTime", Text),
    ("description", Text),
    ("labels", Pairs),
    ("originAddress", Text),
    ("maxAttempts", Int64),
    ("failoverOrigin", Text),
    ("retryConditions", List(&Text)),
];

pub const KEYSET: Fields = &[
    ("name", Text),
    ("createTime", Text),
    ("updateTime", Text),
    ("description", Text),
    ("labels", Pairs),
    (
        "publicKeys",
        List(&Object(&[("id", Text), ("value", Text)])),
    ),
];

pub const SERVICE: Fields = &[
    ("name", Text),
    ("createTime", Text),
    ("updateTime", Text),
    ("description", Text),
    ("labels", Pairs),
    (
        "routing",
        Object(&[
            ("hostRules", List(&Object(HOST_RULE))),
            ("pathMatchers", List(&Object(PATH_MATCHER))),
        ]),
    ),
];

const HOST_RULE: Fields = &[
    ("description", Text),
    ("hosts", List(&Text)),
    ("pathMatcher", Text),
];

const PATH_MATCHER: Fields = &[
    ("name", Text),
    ("description", Text),
    ("routeRules", List(&Object(ROUTE_RULE))),
];

const ROUTE_RULE: Fields = &[
    ("priority", Int64),
    ("description", Text),
    ("matchRules", List(&Object(MATCH_RULE))),
    ("routeMethods", Object(&[("allowedMethods", List(&Text))])),
    ("headerAction", Object(HEADER_ACTION)),
    (
        "routeAction",
        Object(&[
            ("cdnPolicy", Object(CDN_POLICY)),
            (
                "urlRewrite",
                Object(&[("pathPrefixRewrite", Text), ("pathTemplateRewrite", Text)]),
            ),
        ]),
    ),
    ("origin", Text),
    (
        "urlRedirect",
        Object(&[
            ("hostRedirect", Text),
            ("pathRedirect", Text),
            ("prefixRedirect", Text),
            ("redirectResponseCode", Text),
            ("stripQuery", Flag),
        ]),
    ),
];

const MATCH_RULE: Fields = &[
    ("ignoreCase", Flag),
    (
        "headerMatches",
        List(&Object(&[
            ("headerName", Text),
            ("invertMatch", Flag),
            ("presentMatch", Flag),
            ("exactMatch", Text),
            ("prefixMatch", Text),
            ("suffixMatch", Text),
        ])),
    ),
    (
        "queryParameterMatches",
        List(&Object(&[
            ("name", Text),
            ("presentMatch", Flag),
            ("exactMatch", Text),
        ])),
    ),
    ("prefixMatch", Text),
    ("fullPathMatch", Text),
    ("pathTemplateMatch", Text),
];

const HEADER_ACTION: Fields = &[
    ("requestHeadersToAdd", List(&Object(ADD_HEADER))),
    ("responseHeadersToAdd", List(&Object(ADD_HEADER))),
    (
        "requestHeadersToRemove",
        List(&Object(&[("headerName", Text)])),
    ),
    (
        "responseHeadersToRemove",
        List(&Object(&[("headerName", Text)])),
    ),
];

const ADD_HEADER: Fields = &[
    ("headerName", Text),
    ("headerValue", Text),
    ("replace", Flag),
];

const CDN_POLICY: Fields = &[
    ("cacheMode", Text),
    ("clientTtl", Text),
    ("defaultTtl", Text),
    ("maxTtl", Text),
    (
        "cacheKeyPolicy",
        Object(&[
            ("includeProtocol", Flag),
            ("excludeQueryString", Flag),
            ("excludeHost", Flag),
            ("includedQueryParameters", List(&Text)),
            ("excludedQueryParameters", List(&Text)),
            ("includedHeaderNames", List(&Text)),
            ("includedCookieNames", List(&Text)),
        ]),
    ),
    ("negativeCaching", Flag),
    ("negativeCachingPolicy", Pairs),
    ("signedRequestMode", Text),
    ("signedRequestKeyset", Text),
    ("signedRequestMaximumExpirationTtl", Text),
];
