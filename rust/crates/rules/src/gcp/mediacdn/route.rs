//! Which route a request takes, and what the route makes of it. Headers and
//! query parameters hold bytes, because a client may send any.
use super::model::*;
use super::template::{Template, fill};
use super::unescape;
use alloc::{format, string::String, vec::Vec};

/// Headers in the order of their arrival, with names in lower case.
#[derive(Clone, Debug, Default)]
pub struct Headers(pub Vec<(String, Vec<u8>)>);

impl Headers {
    pub fn all<'a>(&'a self, name: &'a str) -> impl Iterator<Item = &'a [u8]> {
        let named = self.0.iter().filter(move |(n, _)| n == name);
        named.map(|(_, value)| value.as_slice())
    }
    /// The first value, empty without one.
    pub fn first(&self, name: &str) -> &[u8] {
        let found = self.0.iter().find(|(n, _)| n == name);
        found.map_or(&[], |(_, value)| value)
    }
    /// The values with commas between them.
    pub fn joined(&self, name: &str) -> Option<Vec<u8>> {
        let values: Vec<&[u8]> = self.all(name).collect();
        (!values.is_empty()).then(|| values.join(&b","[..]))
    }
    pub fn remove(&mut self, name: &str) {
        self.0.retain(|(n, _)| n != name);
    }
    pub fn set(&mut self, name: &str, value: impl Into<Vec<u8>>) {
        self.remove(name);
        self.0.push((name.into(), value.into()));
    }

    /// Applies the header actions of a route.
    pub fn change(
        &mut self,
        remove: &[RemoveHeader],
        add: &[AddHeader],
        value: impl Fn(&str) -> String,
    ) {
        for header in remove {
            self.remove(&header.header_name.to_ascii_lowercase());
        }
        for header in add {
            let name = header.header_name.to_ascii_lowercase();
            let text = fill(&header.header_value, &value);
            let mut whole = Vec::new();
            if let Some(before) = self.joined(&name).filter(|_| !header.replace) {
                whole = before;
                whole.push(b',');
            }
            whole.extend_from_slice(text.as_bytes());
            self.set(&name, whole);
        }
    }

    /// The values of the cookies with this name.
    pub fn cookies(&self, name: &str) -> Vec<Vec<u8>> {
        let all = cookies(self.all("cookie"));
        let named = all.into_iter().filter(|(n, _)| n == name.as_bytes());
        named.map(|(_, value)| value).collect()
    }
}

/// The well-formed cookies of the Cookie headers, without quotes around values.
pub fn cookies<'a>(lines: impl Iterator<Item = &'a [u8]>) -> Vec<(Vec<u8>, Vec<u8>)> {
    const MOST: usize = 3000;
    let parts: Vec<&[u8]> = lines.flat_map(|line| line.split(|b| *b == b';')).collect();
    if parts.len() > MOST {
        return Vec::new();
    }
    let token = |b: &u8| b.is_ascii_alphanumeric() || b"!#$%&'*+-.^_`|~".contains(b);
    let plain = |b: &u8| matches!(b, b' '..=b'~') && !b"\";\\".contains(b);
    let mut out = Vec::new();
    for part in parts {
        let part = part.trim_ascii();
        let at = part.iter().position(|b| *b == b'=').unwrap_or(part.len());
        let (name, mut value) = (part[..at].trim_ascii(), part.get(at + 1..).unwrap_or(b""));
        if let [b'"', inside @ .., b'"'] = value {
            value = inside;
        }
        if !name.is_empty() && name.iter().all(token) && value.iter().all(plain) {
            out.push((name.to_vec(), value.to_vec()));
        }
    }
    out
}

/// The headers that a route can change. A conditional or partial request is
/// answered from the request itself, and the other ones belong to the connection.
pub fn open_request_header(name: &str) -> bool {
    const FIXED: [&str; 13] = [
        "host",
        "range",
        "if-match",
        "if-none-match",
        "if-modified-since",
        "if-unmodified-since",
        "if-range",
        "connection",
        "content-length",
        "transfer-encoding",
        "te",
        "trailer",
        "upgrade",
    ];
    let name = name.to_ascii_lowercase();
    !FIXED.contains(&name.as_str()) && !is_own(&name)
}

fn is_own(name: &str) -> bool {
    name.starts_with("x-simulator-") || name.starts_with("x-tenkacloud-")
}

/// The response has the origin of the simulator: no configuration may set a
/// header by which a browser changes what it does there.
pub fn open_response_header(name: &str) -> bool {
    let name = name.to_ascii_lowercase();
    match name.as_str() {
        "cache-status"
        | "client-geo"
        | "content-disposition"
        | "content-language"
        | "server"
        | "vary"
        | "via" => true,
        "x-content-type-options"
        | "x-frame-options"
        | "x-xss-protection"
        | "x-dns-prefetch-control" => false,
        _ => name.starts_with("x-") && !is_own(&name),
    }
}

pub fn redirect_code(name: &str) -> Option<u16> {
    Some(match name {
        "" | "MOVED_PERMANENTLY_DEFAULT" => 301,
        "FOUND" => 302,
        "SEE_OTHER" => 303,
        "TEMPORARY_REDIRECT" => 307,
        "PERMANENT_REDIRECT" => 308,
        _ => return None,
    })
}

/// Whether a host rule stands for a host. A wildcard does not match nothing.
pub fn host_matches(rule: &str, host: &str) -> bool {
    if let Some(suffix) = rule.strip_prefix('*') {
        return host.len() > suffix.len() && host.ends_with(suffix);
    }
    if let Some(prefix) = rule.strip_suffix('*') {
        return host.len() > prefix.len() && host.starts_with(prefix);
    }
    rule == host
}

/// The exact name goes first, then the longest suffix, the longest prefix and *.
fn host_rank(rule: &str) -> usize {
    match rule {
        "*" => 0,
        _ if !rule.contains('*') => 3000,
        _ if rule.starts_with('*') => 2000 + rule.len(),
        _ => 1000 + rule.len(),
    }
}

/// A request as the routes see it.
#[derive(Clone, Debug)]
pub struct Asked<'a> {
    pub method: &'a str,
    pub scheme: &'a str,
    pub authority: String,
    pub host: String,
    /// As it is written in the URL, normalized.
    pub path: String,
    pub query: String,
    pub headers: Headers,
}

/// The route of a request.
pub struct Chosen<'a> {
    pub matcher: &'a str,
    pub rule: &'a RouteRule,
    matched: &'a MatchRule,
}

impl Service {
    /// The first route by priority that matches, or why none does.
    pub fn route(&self, asked: &Asked<'_>) -> Result<Chosen<'_>, String> {
        let mut best: Option<(usize, &str)> = None;
        for rule in &self.routing.host_rules {
            for host in &rule.hosts {
                let rank = host_rank(host);
                if host_matches(host, &asked.host) && best.is_none_or(|(most, _)| rank > most) {
                    best = Some((rank, &rule.path_matcher));
                }
            }
        }
        let matcher = best.and_then(|(_, name)| {
            let mut matchers = self.routing.path_matchers.iter();
            matchers.find(|matcher| matcher.name == name)
        });
        let Some(matcher) = matcher else {
            return Err("No host rule of the service matches the host.".into());
        };
        let mut rules: Vec<&RouteRule> = matcher.route_rules.iter().collect();
        rules.sort_by_key(|rule| rule.priority);
        let found = rules.into_iter().find_map(|rule| {
            let matched = rule.match_rules.iter().find(|m| m.matches(asked))?;
            Some(Chosen {
                matcher: &matcher.name,
                rule,
                matched,
            })
        });
        found.ok_or_else(|| {
            format!(
                "No route rule of the path matcher {} matches the request.",
                matcher.name
            )
        })
    }
}

impl MatchRule {
    fn matches(&self, asked: &Asked<'_>) -> bool {
        let same = |text: &str| {
            let part = asked.path.as_bytes().get(..text.len());
            part.is_some_and(|part| {
                part == text.as_bytes()
                    || self.ignore_case && part.eq_ignore_ascii_case(text.as_bytes())
            })
        };
        let full = &self.full_path_match;
        let path = if !self.path_template_match.is_empty() {
            Template::new(&self.path_template_match)
                .is_ok_and(|template| template.captures(&asked.path).is_some())
        } else {
            (full.is_empty() || full.len() == asked.path.len() && same(full))
                && same(&self.prefix_match)
        };
        path && self
            .header_matches
            .iter()
            .all(|header| header.matches(asked) != header.invert_match)
            && self.query_parameter_matches.iter().all(|query| {
                parameters(&asked.query).iter().any(|given| {
                    given.name == query.name.as_bytes()
                        && (query.present_match || given.value == query.exact_match.as_bytes())
                })
            })
    }
}

impl HeaderMatch {
    fn matches(&self, asked: &Asked<'_>) -> bool {
        asked.header(&self.header_name).is_some_and(|value| {
            if !self.exact_match.is_empty() {
                value == self.exact_match.as_bytes()
            } else if !self.prefix_match.is_empty() {
                value.starts_with(self.prefix_match.as_bytes())
            } else {
                value.ends_with(self.suffix_match.as_bytes())
            }
        })
    }
}

impl Asked<'_> {
    pub fn header(&self, name: &str) -> Option<Vec<u8>> {
        match name.to_ascii_lowercase().as_str() {
            ":method" => Some(self.method.into()),
            "host" => Some(self.authority.as_bytes().to_vec()),
            name => self.headers.joined(name),
        }
    }
}

/// A query parameter, with raw as it is written in the URL.
pub struct Parameter<'a> {
    pub raw: &'a str,
    pub name: Vec<u8>,
    pub value: Vec<u8>,
}

pub fn parameters(query: &str) -> Vec<Parameter<'_>> {
    let read = |text: &str| unescape(text, true).unwrap_or_else(|| text.into());
    query
        .split('&')
        .filter(|raw| !raw.is_empty())
        .map(|raw| {
            let (name, value) = raw.split_once('=').unwrap_or((raw, ""));
            Parameter {
                raw,
                name: read(name),
                value: read(value),
            }
        })
        .collect()
}

impl Chosen<'_> {
    /// The path that the origin gets.
    pub fn rewrite(&self, path: &str) -> String {
        let action = self.rule.route_action.as_ref();
        let Some(rewrite) = action.and_then(|action| action.url_rewrite.as_ref()) else {
            return path.into();
        };
        if !rewrite.path_prefix_rewrite.is_empty() {
            let matched = self.matched.prefix_match.len() + self.matched.full_path_match.len();
            let rest = path.get(matched..).unwrap_or_default();
            return format!("{}{rest}", rewrite.path_prefix_rewrite);
        }
        let Ok(template) = Template::new(&self.matched.path_template_match) else {
            return path.into();
        };
        let values = template.captures(path).unwrap_or_default();
        fill(&rewrite.path_template_rewrite, |variable| {
            let name = &variable[1..variable.len() - 1];
            let value = values.iter().find(|(known, _)| *known == name);
            value.map_or("", |(_, value)| *value).into()
        })
    }

    /// The host, and the path with the query, that a redirect names.
    pub fn target(&self, redirect: &UrlRedirect, asked: &Asked<'_>) -> (String, String) {
        let mut host = redirect.host_redirect.as_str();
        if host.is_empty() {
            host = &asked.authority;
        }
        let mut path = asked.path.clone();
        if !redirect.path_redirect.is_empty() {
            path = redirect.path_redirect.clone();
        } else if !redirect.prefix_redirect.is_empty() {
            let rest = path.get(self.matched.prefix_match.len()..);
            path = format!("{}{}", redirect.prefix_redirect, rest.unwrap_or_default());
        }
        if !asked.query.is_empty() && !redirect.strip_query {
            path = format!("{path}?{}", asked.query);
        }
        (host.into(), path)
    }
}

/// Merges slashes and removes dot segments, as RFC 3986 section 5.2.4 does. It
/// decodes nothing.
pub fn normalize(path: &str) -> String {
    let mut out: Vec<&str> = Vec::new();
    for segment in path.split('/') {
        match segment {
            "" | "." => {}
            ".." => {
                out.pop();
            }
            other => out.push(other),
        }
    }
    let directory = ["/", "/.", "/.."].iter().any(|end| path.ends_with(end));
    if directory && !out.is_empty() {
        out.push("");
    }
    format!("/{}", out.join("/"))
}

impl CacheKeyPolicy {
    /// The cache key of a request, whose URL has no signature any more. Each
    /// part has its length before it, so two requests cannot run together.
    pub fn key(&self, asked: &Asked<'_>) -> Vec<u8> {
        let mut key = Vec::new();
        let mut add = |kind: &str, value: &[u8]| {
            key.extend_from_slice(format!("{kind}:{}:", value.len()).as_bytes());
            key.extend_from_slice(value);
        };
        add("path", asked.path.as_bytes());
        if self.include_protocol {
            add("protocol", asked.scheme.as_bytes());
        }
        if !self.exclude_host {
            add("host", asked.host.as_bytes());
        }
        if !self.exclude_query_string {
            let (included, excluded) = (
                &self.included_query_parameters,
                &self.excluded_query_parameters,
            );
            let names = |list: &[String], name: &[u8]| list.iter().any(|n| n.as_bytes() == name);
            let given = parameters(&asked.query);
            let mut query: Vec<&str> = given
                .iter()
                .filter(|p| included.is_empty() || names(included, &p.name))
                .filter(|p| !names(excluded, &p.name))
                .map(|p| p.raw)
                .collect();
            query.sort_unstable();
            add("query", query.join("&").as_bytes());
        }
        for name in &self.included_header_names {
            let value = asked.header(name);
            let name = name.to_ascii_lowercase();
            add(
                &format!("header {name} {}", value.is_some()),
                &value.unwrap_or_default(),
            );
        }
        for name in &self.included_cookie_names {
            for value in asked.headers.cookies(name) {
                add(&format!("cookie {name}"), &value);
            }
        }
        key
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn paths_and_hosts_follow_the_documented_order() {
        for (given, wanted) in [
            ("/a//b/./../c", "/a/c"),
            ("/../..", "/"),
            ("/a/.", "/a/"),
            ("/a/b/..", "/a/"),
            ("//", "/"),
            ("/a%2F../b", "/a%2F../b"),
        ] {
            assert_eq!(normalize(given), wanted);
        }
        assert!(host_matches("*.a.test", "x.a.test") && !host_matches("*.a.test", ".a.test"));
        let mut rules = ["*", "a.*", "*.test", "*.a.test", "x.a.test"];
        rules.sort_by_key(|rule| host_rank(rule));
        assert_eq!(rules, ["*", "a.*", "*.test", "*.a.test", "x.a.test"]);
    }

    #[test]
    fn header_actions_join_or_replace() {
        let mut headers = Headers::default();
        headers.set("x-a", "1");
        let add = |value: &str, replace| AddHeader {
            header_name: "X-A".into(),
            header_value: value.into(),
            replace,
        };
        headers.change(&[], &[add("{host}", false)], |_| "h".into());
        assert_eq!(headers.first("x-a"), b"1,h");
        headers.change(&[], &[add("2", true)], |_| "h".into());
        assert_eq!(headers.first("x-a"), b"2");
        let lines = [&b"a=\"1\"; b = 2;;=x; bad\"=3; c"[..]];
        let names: Vec<_> = cookies(lines.into_iter()).into_iter().collect();
        assert_eq!(
            names,
            [
                (b"a".to_vec(), b"1".to_vec()),
                (b"b".to_vec(), b" 2".to_vec()),
                (b"c".to_vec(), b"".to_vec())
            ]
        );
    }
}
