use super::*;
use tenka_sim_rules::logs::matches_media_type;
fn header<'a>(r: &'a Input, k: &str) -> &'a str {
    r.headers()
        .get(k)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
fn service(value: &str) -> &str {
    value
        .split_once("Credential=")
        .and_then(|(_, s)| s.split('/').nth(3))
        .unwrap_or_default()
}
pub fn matches(r: &Input) -> bool {
    selected(
        r.headers(),
        &percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy(),
    )
}
/// The caller supplies the decoded provider-relative path.
pub fn selected(headers: &http::HeaderMap, path: &str) -> bool {
    let header = |name: &str| {
        headers
            .get(name)
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default()
    };
    if headers
        .get_all("x-simulator-service")
        .iter()
        .any(|s| s == "route53")
        || headers
            .get_all("authorization")
            .iter()
            .any(|v| service(v.to_str().unwrap_or_default()) == "route53")
    {
        return true;
    }
    if header("x-simulator-service") == "s3" || service(header("authorization")) == "s3" {
        return false;
    }
    path.starts_with(PREFIX)
}
pub(super) fn headers(r: &Input) -> Result<()> {
    if [
        "authorization",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
        "x-amz-target",
        "x-amz-security-token",
    ]
    .iter()
    .any(|k| r.headers().get_all(*k).iter().count() > 1)
    {
        return Err(invalid(
            "Duplicate routing or authority headers are unsupported.",
        ));
    }
    if !header(r, "x-amz-target").is_empty() {
        return Err(invalid("Route53 REST/XML does not accept a JSON target."));
    }
    if !matches!(header(r, "x-simulator-region"), "" | "us-east-1") {
        return Err(invalid(
            "Route53 uses global state and us-east-1 signing scope.",
        ));
    }
    Ok(())
}
pub(super) fn path_id(id: &str, prefix: char) -> bool {
    (2..=32).contains(&id.len())
        && id.starts_with(prefix)
        && id
            .bytes()
            .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit())
}
pub(super) fn operation(r: &Input) -> Result<(&'static str, &str)> {
    if !matches!(header(r, "x-simulator-service"), "" | "route53") {
        return Err(invalid("Service selection disagrees with Route53."));
    }
    if !header(r, "x-amz-security-token").is_empty() {
        return Err(invalid("Session tokens are unsupported."));
    }
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let scope: Vec<_> = auth
            .split_once("Credential=")
            .and_then(|(_, s)| s.split(',').next())
            .unwrap_or_default()
            .split('/')
            .take(6)
            .collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || !matches!(scope.as_slice(),[key,_,"us-east-1","route53","aws4_request"] if key.starts_with("TCSIM"))
        {
            return Err(denied(
                "Use dummy TCSIM credentials with us-east-1/route53 signing scope.",
            ));
        }
    }
    let path = r
        .uri()
        .path()
        .strip_prefix(PREFIX)
        .filter(|p| !p.contains('%'))
        .ok_or_else(|| invalid("Invalid Route53 path."))?;
    let parts: Vec<_> = path
        .strip_suffix('/')
        .unwrap_or(path)
        .split('/')
        .take(4)
        .collect();
    let choice = match (r.method().as_str(), parts.as_slice()) {
        ("POST", ["hostedzone"]) => ("CreateHostedZone", ""),
        ("GET", ["hostedzone"]) => ("ListHostedZones", ""),
        ("GET", ["hostedzone", id]) if path_id(id, 'Z') => ("GetHostedZone", *id),
        ("DELETE", ["hostedzone", id]) if path_id(id, 'Z') => ("DeleteHostedZone", *id),
        ("GET", ["hostedzone", id, "rrset"]) if path_id(id, 'Z') => ("ListResourceRecordSets", *id),
        ("POST", ["hostedzone", id, "rrset"]) if path_id(id, 'Z') => {
            ("ChangeResourceRecordSets", *id)
        }
        ("GET", ["change", id]) if path_id(id, 'C') => ("GetChange", *id),
        ("GET", ["testdnsanswer"]) => ("TestDNSAnswer", ""),
        _ => {
            return Err(Error(
                "NotImplemented",
                "Route53 operation is not supported.".into(),
            ));
        }
    };
    Ok(choice)
}
#[derive(Default)]
pub(super) struct Query(BTreeMap<String, String>);
impl Query {
    pub fn get(&self, k: &str) -> &str {
        self.0.get(k).map_or("", String::as_str)
    }
    pub fn limit(&self) -> Result<usize> {
        self.0.get("maxitems").map_or(Ok(100), |v| {
            v.parse::<usize>()
                .ok()
                .filter(|n| (1..=100).contains(n))
                .ok_or_else(|| invalid("maxitems must be 1..100."))
        })
    }
}
pub(super) fn query(r: &Input, op: &str) -> Result<Query> {
    let keys: &[&str] = match op {
        "ListHostedZones" => &["marker", "maxitems"],
        "ListResourceRecordSets" => &["name", "type", "maxitems"],
        "TestDNSAnswer" => &["hostedzoneid", "recordname", "recordtype"],
        _ => &[],
    };
    let raw = r.uri().query().unwrap_or_default().as_bytes();
    if raw.iter().filter(|&&b| b == b'&').count() >= 10000
        || raw.iter().enumerate().any(|(i, &b)| {
            b == b';'
                || b == b'%'
                    && !raw
                        .get(i + 1..i + 3)
                        .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err(invalid("Malformed query."));
    }
    let mut q = Query::default();
    for (k, v) in form_urlencoded::parse(raw) {
        if !keys.contains(&k.as_ref())
            || v.is_empty()
            || q.0.insert(k.into_owned(), v.into_owned()).is_some()
        {
            return Err(invalid("Unknown, duplicate or empty query parameter."));
        }
    }
    let media = header(r, "content-type");
    if r.method() == "POST"
        && !media.is_empty()
        && !["application/xml", "text/xml"]
            .iter()
            .any(|s| matches_media_type(media, s))
    {
        return Err(invalid("Route53 requires XML content."));
    }
    if r.body().len() > 1 << 20 {
        return Err(invalid("Request body exceeds 1 MiB or could not be read."));
    }
    if r.method() != "POST" && !r.body().is_empty() {
        return Err(invalid("This operation does not accept a body."));
    }
    Ok(q)
}
