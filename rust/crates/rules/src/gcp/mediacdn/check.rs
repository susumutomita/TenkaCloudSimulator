//! What a resource may hold. The limits are those of
//! https://docs.cloud.google.com/media-cdn/quotas and of the REST reference.
use super::cache::{self, Mode};
use super::model::*;
use super::template::{Template, variables};
use super::{KEYSETS, Kind, ORIGINS, Tools, route};
use crate::policy::{lower, quoted_key};
use alloc::{
    borrow::ToOwned,
    collections::{BTreeMap, BTreeSet},
    format,
    string::String,
    vec::Vec,
};
use core::net::IpAddr;

/// The reason is for the caller.
type Result<T = ()> = core::result::Result<T, String>;

/// Another resource that a resource names.
#[derive(Debug)]
pub struct Reference {
    pub kind: &'static Kind,
    pub id: String,
}

pub struct Check<'a> {
    pub project: &'a str,
    pub tools: &'a Tools,
}

fn at_most(path: &str, count: usize, least: usize, most: usize) -> Result {
    if (least..=most).contains(&count) {
        return Ok(());
    }
    Err(format!("{path} must have {least} to {most} entries."))
}

fn length(path: &str, text: &str, most: usize) -> Result {
    if (1..=most).contains(&text.len()) {
        return Ok(());
    }
    Err(format!("{path} must have 1 to {most} characters."))
}

fn distinct<'a>(path: &str, values: impl IntoIterator<Item = &'a String>) -> Result {
    let mut seen = BTreeSet::new();
    for value in values {
        if !seen.insert(value) {
            return Err(format!("{path} names {} twice.", short(value)));
        }
    }
    Ok(())
}

/// The first 64 characters of a text of the caller in quotes.
fn short(text: &str) -> String {
    quoted_key(&text.chars().take(64).collect::<String>())
}

/// Characters that a path of a URL has only in an encoded form.
pub(super) fn encoded(byte: u8) -> bool {
    !byte.is_ascii_graphic() || b"?#\"<>\\^`{|}".contains(&byte)
}

/// A path that is matched with, or put in place of, the path of a URL.
pub fn url_path(path: &str, text: &str, most: usize) -> Result {
    length(path, text, most)?;
    if !text.starts_with('/') || text.bytes().any(encoded) {
        return Err(format!(
            "{path} must begin with / and be a path as it is written in a URL, without a query."
        ));
    }
    Ok(())
}

pub fn is_id(text: &str) -> bool {
    text.len() <= 64
        && text.starts_with(|c: char| c.is_ascii_alphabetic())
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

pub fn is_host(text: &str) -> bool {
    text.len() <= 253
        && text.split('.').all(|label| {
            !label.is_empty()
                && !label.starts_with('-')
                && !label.ends_with('-')
                && label
                    .bytes()
                    .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        })
}

pub fn is_host_rule(text: &str) -> bool {
    let bare = ["*.", "*-"]
        .iter()
        .zip([".*", "-*"])
        .find_map(|(front, back)| text.strip_prefix(front).or_else(|| text.strip_suffix(back)));
    text == "*" || is_host(bare.unwrap_or(text))
}

fn is_token(text: &str) -> bool {
    (1..=128).contains(&text.len())
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"!#$%&'*+.^_`|~-".contains(&b))
}

fn is_bucket(text: &str) -> bool {
    let plain = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    (3..=222).contains(&text.len())
        && text
            .bytes()
            .all(|b| plain(b) || matches!(b, b'.' | b'_' | b'-'))
        && text.bytes().next().is_some_and(plain)
        && text.bytes().last().is_some_and(plain)
}

fn labels(labels: &BTreeMap<String, String>) -> Result {
    let plain = |text: &str| {
        text.len() <= 63
            && text
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-'))
    };
    for (key, value) in labels {
        if !plain(key) || !key.starts_with(|c: char| c.is_ascii_lowercase()) || !plain(value) {
            return Err("A label has a key and a value of at most 63 lowercase letters, digits, underscores and hyphens. The key begins with a letter.".into());
        }
    }
    at_most("labels", labels.len(), 0, 64)
}

const MOST_ROUTES: usize = 200;
pub const METHODS: [&str; 3] = ["GET", "HEAD", "OPTIONS"];

impl Check<'_> {
    /// Validates a resource with this ID and returns what it names.
    pub fn resource(&self, resource: &Resource, id: &str) -> Result<Vec<Reference>> {
        match resource {
            Resource::Service(service) => {
                labels(&service.labels)?;
                self.routing(&service.routing)
            }
            Resource::Origin(origin) => {
                labels(&origin.labels)?;
                self.origin(origin, id)
            }
            Resource::Keyset(keyset) => {
                labels(&keyset.labels)?;
                self.keyset(keyset)?;
                Ok(Vec::new())
            }
        }
    }

    /// The resource that a text names, by its ID or by its full name.
    fn refer(&self, kind: &'static Kind, path: &str, text: &str) -> Result<Reference> {
        let (project, collection) = (self.project, kind.collection);
        let root = format!("projects/{project}/locations/global/{collection}/");
        let id = text.strip_prefix(&root).unwrap_or(text);
        if !is_id(id) {
            return Err(format!(
                "{path} must be the name of one of the {collection} of the project, or {root}NAME."
            ));
        }
        Ok(Reference {
            kind,
            id: id.into(),
        })
    }

    fn routing(&self, routing: &Routing) -> Result<Vec<Reference>> {
        at_most("routing.hostRules", routing.host_rules.len(), 1, 50)?;
        at_most("routing.pathMatchers", routing.path_matchers.len(), 1, 50)?;
        let (mut matchers, mut named, mut routes) = (BTreeSet::new(), Vec::new(), 0);
        for (i, matcher) in routing.path_matchers.iter().enumerate() {
            let path = format!("routing.pathMatchers[{i}]");
            if !is_id(&matcher.name) || !matchers.insert(&matcher.name) {
                return Err(format!(
                    "{path}.name must be a name of 1 to 64 letters, digits, underscores and hyphens that begins with a letter, and no other path matcher has it."
                ));
            }
            let rules = &matcher.route_rules;
            at_most(&format!("{path}.routeRules"), rules.len(), 1, MOST_ROUTES)?;
            let mut priorities = BTreeSet::new();
            for (j, rule) in rules.iter().enumerate() {
                let path = format!("{path}.routeRules[{j}]");
                if !(1..=999).contains(&rule.priority) || !priorities.insert(rule.priority) {
                    return Err(format!(
                        "{path}.priority must be a number from 1 to 999 that no other route rule of the path matcher has."
                    ));
                }
                named.extend(self.rule(rule, &path)?);
            }
            routes += rules.len();
        }
        if routes > MOST_ROUTES {
            return Err("A service has at most 200 route rules.".into());
        }
        for (i, rule) in routing.host_rules.iter().enumerate() {
            let path = format!("routing.hostRules[{i}]");
            at_most(&format!("{path}.hosts"), rule.hosts.len(), 1, 10)?;
            if let Some(host) = rule.hosts.iter().find(|host| !is_host_rule(host)) {
                return Err(format!(
                    "{path}.hosts: {} is not a lowercase host name, *.HOST, *-HOST, HOST.*, HOST-* or *.",
                    short(host)
                ));
            }
            if !matchers.contains(&rule.path_matcher) {
                return Err(format!(
                    "{path}.pathMatcher does not name one of routing.pathMatchers."
                ));
            }
        }
        distinct(
            "routing.hostRules",
            routing.host_rules.iter().flat_map(|rule| &rule.hosts),
        )?;
        Ok(named)
    }

    fn rule(&self, rule: &RouteRule, path: &str) -> Result<Vec<Reference>> {
        let matches = &rule.match_rules;
        at_most(&format!("{path}.matchRules"), matches.len(), 1, 5)?;
        for (i, rule) in matches.iter().enumerate() {
            match_rule(rule, &format!("{path}.matchRules[{i}]"))?;
        }
        if let Some(methods) = &rule.route_methods {
            let path = format!("{path}.routeMethods.allowedMethods");
            let allowed = &methods.allowed_methods;
            if !allowed.iter().all(|m| METHODS.contains(&m.as_str())) {
                return Err(format!(
                    "{path} can name GET, HEAD and OPTIONS here. The simulator only reads objects through Media CDN."
                ));
            }
            at_most(&path, allowed.len(), 1, METHODS.len())?;
            distinct(&path, allowed)?;
        }
        if let Some(action) = &rule.header_action {
            header_action(action, &format!("{path}.headerAction"))?;
        }
        if rule.origin.is_empty() == rule.url_redirect.is_none() {
            return Err(format!(
                "{path} must have exactly one of origin and urlRedirect."
            ));
        }
        if let Some(redirect) = &rule.url_redirect {
            if rule.route_action.is_some() {
                return Err(format!(
                    "{path}.routeAction has no effect on a redirect. The simulator refuses it together with urlRedirect."
                ));
            }
            let prefixes = matches.iter().all(|m| !m.prefix_match.is_empty());
            url_redirect(redirect, &format!("{path}.urlRedirect"), prefixes)?;
            return Ok(Vec::new());
        }
        let mut named =
            Vec::from([self.refer(&ORIGINS, &format!("{path}.origin"), &rule.origin)?]);
        let Some(action) = &rule.route_action else {
            return Ok(named);
        };
        if let Some(rewrite) = &action.url_rewrite {
            url_rewrite(rewrite, &format!("{path}.routeAction.urlRewrite"), matches)?;
        }
        if let Some(policy) = &action.cdn_policy {
            let path = format!("{path}.routeAction.cdnPolicy");
            cdn_policy(policy, &path)?;
            if !policy.signed_request_keyset.is_empty() {
                let path = format!("{path}.signedRequestKeyset");
                named.push(self.refer(&KEYSETS, &path, &policy.signed_request_keyset)?);
            }
        }
        Ok(named)
    }

    fn origin(&self, origin: &Origin, id: &str) -> Result<Vec<Reference>> {
        origin_address(origin)?;
        if !(0..=4).contains(&origin.max_attempts) {
            return Err("maxAttempts must be from 1 to 4.".into());
        }
        let conditions = &origin.retry_conditions;
        if !conditions
            .iter()
            .all(|c| RETRY_CONDITIONS.contains(&c.as_str()))
        {
            return Err(format!(
                "retryConditions can have {}.",
                RETRY_CONDITIONS.join(", ")
            ));
        }
        distinct("retryConditions", conditions)?;
        if origin.failover_origin.is_empty() {
            return Ok(Vec::new());
        }
        let next = self.refer(&ORIGINS, "failoverOrigin", &origin.failover_origin)?;
        if next.id == id {
            return Err("failoverOrigin cannot be the origin itself.".into());
        }
        Ok(Vec::from([next]))
    }

    fn keyset(&self, keyset: &Keyset) -> Result {
        at_most("publicKeys", keyset.public_keys.len(), 1, 3)?;
        for (i, key) in keyset.public_keys.iter().enumerate() {
            if !is_id(&key.id) {
                return Err(format!(
                    "publicKeys[{i}].id must have 1 to 64 letters, digits, underscores and hyphens and begin with a letter."
                ));
            }
            if !matches!(key.value.len(), 43 | 44) || key.bytes(self.tools).is_none() {
                return Err(format!(
                    "publicKeys[{i}].value must be the 32 bytes of an Ed25519 public key in URL-safe base64, with 43 characters or, padded, 44."
                ));
            }
        }
        distinct("publicKeys", keyset.public_keys.iter().map(|key| &key.id))
    }
}

const RETRY_CONDITIONS: [&str; 6] = [
    "CONNECT_FAILURE",
    "HTTP_5XX",
    "GATEWAY_ERROR",
    "RETRIABLE_4XX",
    "NOT_FOUND",
    "FORBIDDEN",
];

impl PublicKey {
    /// The 32 bytes of the key.
    pub fn bytes(&self, tools: &Tools) -> Option<Vec<u8>> {
        let text = self.value.strip_suffix('=').unwrap_or(&self.value);
        (tools.base64)(text).filter(|raw| raw.len() == 32)
    }
}

fn origin_address(origin: &Origin) -> Result {
    if let Some(bucket) = origin.bucket() {
        if is_bucket(bucket) {
            return Ok(());
        }
        return Err("originAddress does not name a valid Cloud Storage bucket.".into());
    }
    let text = origin.origin_address.as_str();
    // An IPv6 address with a zone is an address, and never a public one.
    let (bare, zone) = text.split_once('%').unwrap_or((text, ""));
    let address = bare.parse::<IpAddr>().ok();
    if let Some(address) = address.filter(|a| bare == text || a.is_ipv6() && !zone.is_empty()) {
        if zone.is_empty() && is_public(address) {
            return Ok(());
        }
        return Err("originAddress must be publicly routable if it is an IP address.".into());
    }
    let host = lower(text);
    if !is_host(&host) || !host.contains('.') {
        return Err("originAddress must be gs://BUCKET, BUCKET.storage.googleapis.com, a fully qualified domain name or a public IP address, without a protocol, a port or a slash.".into());
    }
    Ok(())
}

fn is_public(address: IpAddr) -> bool {
    match address.to_canonical() {
        IpAddr::V4(a) => {
            !(a.is_unspecified()
                || a.is_broadcast()
                || a.is_loopback()
                || a.is_multicast()
                || a.is_link_local()
                || a.is_private())
        }
        IpAddr::V6(a) => {
            !(a.is_unspecified()
                || a.is_loopback()
                || a.is_multicast()
                || a.is_unicast_link_local()
                || a.is_unique_local())
        }
    }
}

fn match_rule(rule: &MatchRule, path: &str) -> Result {
    let given = [
        &rule.prefix_match,
        &rule.full_path_match,
        &rule.path_template_match,
    ];
    if given.iter().filter(|text| !text.is_empty()).count() != 1 {
        return Err(format!(
            "{path} must have exactly one of prefixMatch, fullPathMatch and pathTemplateMatch."
        ));
    }
    if !rule.prefix_match.is_empty() {
        url_path(&format!("{path}.prefixMatch"), &rule.prefix_match, 1024)?;
    } else if !rule.full_path_match.is_empty() {
        url_path(
            &format!("{path}.fullPathMatch"),
            &rule.full_path_match,
            1024,
        )?;
    } else if rule.ignore_case {
        return Err(format!(
            "{path}.ignoreCase applies to prefixMatch and fullPathMatch only."
        ));
    } else {
        Template::new(&rule.path_template_match)
            .map_err(|why| format!("{path}.pathTemplateMatch {why}"))?;
    }
    at_most(
        &format!("{path}.headerMatches"),
        rule.header_matches.len(),
        0,
        3,
    )?;
    for (i, header) in rule.header_matches.iter().enumerate() {
        let path = format!("{path}.headerMatches[{i}]");
        if header.header_name != ":method" && !is_token(&header.header_name) {
            return Err(format!(
                "{path}.headerName must be the name of a header, or :method."
            ));
        }
        let given = [
            header.present_match,
            !header.exact_match.is_empty(),
            !header.prefix_match.is_empty(),
            !header.suffix_match.is_empty(),
        ];
        if given.iter().filter(|set| **set).count() != 1 {
            return Err(format!(
                "{path} must have exactly one of exactMatch, prefixMatch, suffixMatch and presentMatch, which can only be true."
            ));
        }
    }
    let queries = &rule.query_parameter_matches;
    at_most(
        &format!("{path}.queryParameterMatches"),
        queries.len(),
        0,
        5,
    )?;
    for (i, query) in queries.iter().enumerate() {
        let path = format!("{path}.queryParameterMatches[{i}]");
        length(&format!("{path}.name"), &query.name, 32)?;
        if query.present_match != query.exact_match.is_empty() {
            return Err(format!(
                "{path} must have exactly one of exactMatch and presentMatch, which can only be true."
            ));
        }
        if !query.present_match {
            length(&format!("{path}.exactMatch"), &query.exact_match, 64)?;
        }
    }
    Ok(())
}

fn header_action(action: &HeaderAction, path: &str) -> Result {
    add_headers(
        &format!("{path}.requestHeadersToAdd"),
        &action.request_headers_to_add,
        route::open_request_header,
        &["{host}"],
    )?;
    add_headers(
        &format!("{path}.responseHeadersToAdd"),
        &action.response_headers_to_add,
        route::open_response_header,
        &["{host}", "{origin_name}", "{cdn_cache_status}"],
    )?;
    remove_headers(
        &format!("{path}.requestHeadersToRemove"),
        &action.request_headers_to_remove,
        route::open_request_header,
    )?;
    remove_headers(
        &format!("{path}.responseHeadersToRemove"),
        &action.response_headers_to_remove,
        route::open_response_header,
    )
}

fn header_name(path: &str, index: usize, name: &str, open: fn(&str) -> bool) -> Result {
    if is_token(name) && open(name) {
        return Ok(());
    }
    Err(format!(
        "{path}[{index}].headerName is not the name of a header that a route can change in the simulator. See docs/gcp-media-cdn.md."
    ))
}

/// known are the variables that have a value in the simulator.
fn add_headers(
    path: &str,
    headers: &[AddHeader],
    open: fn(&str) -> bool,
    known: &[&str],
) -> Result {
    at_most(path, headers.len(), 0, 25)?;
    for (i, header) in headers.iter().enumerate() {
        header_name(path, i, &header.header_name, open)?;
        let value = header.header_value.as_str();
        if value.is_empty() || !value.bytes().all(|b| matches!(b, b' '..=b'~')) {
            return Err(format!(
                "{path}[{i}].headerValue must have printable ASCII characters."
            ));
        }
        for name in variables(value) {
            let name = &value[name];
            if !known.contains(&name) {
                return Err(format!(
                    "{path}[{i}].headerValue: the simulator has no value for {name:.64}. It knows {} here.",
                    known.join(", ")
                ));
            }
        }
    }
    Ok(())
}

fn remove_headers(path: &str, headers: &[RemoveHeader], open: fn(&str) -> bool) -> Result {
    for (i, header) in headers.iter().enumerate() {
        header_name(path, i, &header.header_name, open)?;
    }
    at_most(path, headers.len(), 0, 25)
}

fn url_redirect(redirect: &UrlRedirect, path: &str, prefixes: bool) -> Result {
    if route::redirect_code(&redirect.redirect_response_code).is_none() {
        return Err(format!(
            "{path}.redirectResponseCode is not one of MOVED_PERMANENTLY_DEFAULT, FOUND, SEE_OTHER, TEMPORARY_REDIRECT and PERMANENT_REDIRECT."
        ));
    }
    if !redirect.host_redirect.is_empty() && !is_host(&redirect.host_redirect) {
        return Err(format!(
            "{path}.hostRedirect must be a lowercase host name."
        ));
    }
    match (
        redirect.path_redirect.as_str(),
        redirect.prefix_redirect.as_str(),
    ) {
        ("", "") => Ok(()),
        (whole, "") => url_path(&format!("{path}.pathRedirect"), whole, 1024),
        ("", prefix) if prefixes => url_path(&format!("{path}.prefixRedirect"), prefix, 1024),
        ("", _) => Err(format!(
            "{path}.prefixRedirect replaces a prefixMatch, so every match rule of the route must have one."
        )),
        _ => Err(format!(
            "{path} can have only one of pathRedirect and prefixRedirect."
        )),
    }
}

fn url_rewrite(rewrite: &UrlRewrite, path: &str, rules: &[MatchRule]) -> Result {
    let templates = rules
        .iter()
        .filter(|rule| !rule.path_template_match.is_empty())
        .count();
    let text = match (
        rewrite.path_prefix_rewrite.as_str(),
        rewrite.path_template_rewrite.as_str(),
    ) {
        (prefix, "") if !prefix.is_empty() => {
            if templates > 0 {
                return Err(format!(
                    "{path}.pathPrefixRewrite needs prefixMatch or fullPathMatch in every match rule of the route."
                ));
            }
            return url_path(&format!("{path}.pathPrefixRewrite"), prefix, 1024);
        }
        ("", text) if !text.is_empty() => text,
        _ => {
            return Err(format!(
                "{path} must have exactly one of pathPrefixRewrite and pathTemplateRewrite."
            ));
        }
    };
    if templates != rules.len() {
        return Err(format!(
            "{path}.pathTemplateRewrite needs pathTemplateMatch in every match rule of the route."
        ));
    }
    let filled = super::template::fill(text, |_| "x".to_owned());
    if url_path("", &filled, 1024).is_err() || text.len() > 255 || text.contains('*') {
        return Err(format!(
            "{path}.pathTemplateRewrite must be a path of at most 255 characters that begins with /, with variables in the form {{name}}."
        ));
    }
    for rule in rules {
        let template =
            Template::new(&rule.path_template_match).map_err(|why| format!("{path} {why}"))?;
        for name in variables(text) {
            let name = &text[name];
            if !template
                .names()
                .any(|known| known == &name[1..name.len() - 1])
            {
                return Err(format!(
                    "{path}.pathTemplateRewrite uses {name:.64}, which a pathTemplateMatch of the route does not capture."
                ));
            }
        }
    }
    Ok(())
}

/// An optional duration of at most most seconds, unset if it is not given.
fn ttl(path: &str, text: &str, unset: i64, least: i64, most: i64) -> Result<i64> {
    if text.is_empty() {
        return Ok(unset);
    }
    cache::seconds(text)
        .filter(|n| (least..=most).contains(n))
        .ok_or_else(|| {
            format!(
                "{path} must be a duration in whole seconds from {least}s to {most}s, such as 60s."
            )
        })
}

const YEAR: i64 = 31_536_000;
const DAY: i64 = 86_400;

fn cdn_policy(policy: &CdnPolicy, path: &str) -> Result {
    let Some(mode) = Mode::named(&policy.cache_mode) else {
        return Err(format!(
            "{path}.cacheMode is not one of CACHE_ALL_STATIC, FORCE_CACHE_ALL, USE_ORIGIN_HEADERS and BYPASS_CACHE."
        ));
    };
    let set = |text: &String| !text.is_empty();
    let times = [&policy.default_ttl, &policy.client_ttl, &policy.max_ttl];
    if match mode {
        Mode::AllStatic => false,
        Mode::ForceAll => set(&policy.max_ttl),
        Mode::OriginHeaders | Mode::Bypass => times.into_iter().any(set),
    } {
        return Err(format!(
            "{path}: CACHE_ALL_STATIC takes defaultTtl, maxTtl and clientTtl, FORCE_CACHE_ALL takes defaultTtl and clientTtl, and the other cache modes take none of them."
        ));
    }
    let standard = ttl(
        &format!("{path}.defaultTtl"),
        &policy.default_ttl,
        cache::DEFAULT_TTL,
        0,
        YEAR,
    )?;
    let most = ttl(&format!("{path}.maxTtl"), &policy.max_ttl, DAY, 0, YEAR)?;
    let client = ttl(&format!("{path}.clientTtl"), &policy.client_ttl, 0, 0, DAY)?;
    if mode == Mode::AllStatic && standard > most {
        return Err(format!(
            "{path}.defaultTtl, which is 3600s if it is not set, cannot be greater than maxTtl, which is 86400s if it is not set."
        ));
    }
    if set(&policy.default_ttl) && client > standard || set(&policy.max_ttl) && client > most {
        return Err(format!(
            "{path}.clientTtl cannot be greater than defaultTtl or maxTtl."
        ));
    }
    if !policy.negative_caching_policy.is_empty() && !policy.negative_caching {
        return Err(format!(
            "{path}.negativeCachingPolicy needs negativeCaching."
        ));
    }
    for (code, text) in &policy.negative_caching_policy {
        if !cache::NEGATIVE_CODES.contains(&code.as_str()) {
            return Err(format!(
                "{path}.negativeCachingPolicy can name these status codes: {}.",
                cache::NEGATIVE_CODES.join(", ")
            ));
        }
        let text = if text.is_empty() { "none" } else { text };
        ttl(
            &format!("{path}.negativeCachingPolicy.{code}"),
            text,
            0,
            0,
            DAY,
        )?;
    }
    match policy.signed_request_mode.as_str() {
        "" | "DISABLED" => {
            if set(&policy.signed_request_keyset)
                || set(&policy.signed_request_maximum_expiration_ttl)
            {
                return Err(format!(
                    "{path}.signedRequestKeyset and signedRequestMaximumExpirationTtl need the signedRequestMode REQUIRE_SIGNATURES."
                ));
            }
        }
        super::sign::REQUIRED => {
            if !set(&policy.signed_request_keyset) {
                return Err(format!(
                    "{path}.signedRequestMode REQUIRE_SIGNATURES needs a signedRequestKeyset."
                ));
            }
            ttl(
                &format!("{path}.signedRequestMaximumExpirationTtl"),
                &policy.signed_request_maximum_expiration_ttl,
                0,
                1,
                10 * YEAR,
            )?;
        }
        _ => {
            return Err(format!(
                "{path}.signedRequestMode can be DISABLED or REQUIRE_SIGNATURES. The simulator does not validate tokens."
            ));
        }
    }
    match &policy.cache_key_policy {
        Some(key) => cache_key(key, &format!("{path}.cacheKeyPolicy")),
        None => Ok(()),
    }
}

/// https://docs.cloud.google.com/media-cdn/docs/caching#include-headers
const UNKEYED: [&str; 24] = [
    "accept-encoding",
    "accept",
    "authorization",
    "connection",
    "content-md5",
    "content-type",
    "cookie",
    "date",
    "forwarded",
    "from",
    "host",
    "if-match",
    "if-modified-since",
    "if-none-match",
    "origin",
    "proxy-authorization",
    "range",
    "referer",
    "referrer",
    "user-agent",
    "want-digest",
    "x-csrf-token",
    "x-csrftoken",
    "x-forwarded-for",
];

fn cache_key(key: &CacheKeyPolicy, path: &str) -> Result {
    let (included, excluded) = (
        &key.included_query_parameters,
        &key.excluded_query_parameters,
    );
    let count = included.len() + excluded.len();
    if !included.is_empty() && !excluded.is_empty() || key.exclude_query_string && count > 0 {
        return Err(format!(
            "{path} can have only one of excludeQueryString, includedQueryParameters and excludedQueryParameters."
        ));
    }
    for name in included.iter().chain(excluded) {
        length(&format!("{path}: the name of a query parameter"), name, 32)?;
    }
    at_most(&format!("{path}: a list of query parameters"), count, 0, 20)?;
    for name in &key.included_header_names {
        let low = lower(name);
        if name != ":method" && !is_token(name)
            || UNKEYED.contains(&low.as_str())
            || low.starts_with("access-control-")
            || low.starts_with("sec-fetch-")
        {
            return Err(format!(
                "{path}.includedHeaderNames: {} cannot be in a cache key.",
                short(name)
            ));
        }
    }
    at_most(
        &format!("{path}.includedHeaderNames"),
        key.included_header_names.len(),
        0,
        5,
    )?;
    for name in &key.included_cookie_names {
        if !is_token(name) || lower(name).starts_with("edge-cache-") {
            return Err(format!(
                "{path}.includedCookieNames: {} cannot be in a cache key.",
                short(name)
            ));
        }
    }
    at_most(
        &format!("{path}.includedCookieNames"),
        key.included_cookie_names.len(),
        0,
        3,
    )
}
