use super::*;
use flate2::bufread::GzDecoder;
use std::{borrow::Cow, io::Read};
use tenka_sim_rules::{aws::REGIONS, logs::matches_media_type};
const LIMIT: usize = 1 << 20;
fn header<'a>(r: &'a Input, k: &str) -> &'a str {
    r.headers()
        .get(k)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
pub(super) fn region(r: &Input) -> Result<&str> {
    let bad = || invalid("Invalid CloudWatch destination or region.");
    if [
        "authorization",
        "x-simulator-service",
        "x-simulator-region",
        "x-amz-target",
        "x-amz-security-token",
    ]
    .iter()
    .any(|k| r.headers().get_all(*k).iter().count() > 1)
        || !matches!(header(r, "x-simulator-service"), "" | "monitoring")
        || !header(r, "x-amz-target").is_empty()
        || !header(r, "x-amz-security-token").is_empty()
        || r.uri().query().is_some_and(|q| {
            form_urlencoded::parse(q.as_bytes()).any(|(k, _)| {
                matches!(
                    k.as_ref(),
                    "X-Amz-Credential" | "X-Amz-Algorithm" | "X-Amz-Security-Token"
                )
            })
        })
    {
        return Err(bad());
    }
    let mut region = header(r, "x-simulator-region");
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let parts: Vec<_> = auth
            .split_once("Credential=")
            .and_then(|(_, s)| s.split(',').next())
            .ok_or_else(bad)?
            .split('/')
            .take(6)
            .collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || parts.len() != 5
            || !parts[0].starts_with("TCSIM")
            || parts[1].len() != 8
            || parts[3] != "monitoring"
            || parts[4] != "aws4_request"
            || (!region.is_empty() && region != parts[2])
        {
            return Err(bad());
        }
        region = parts[2];
    }
    if region.is_empty() {
        region = "us-east-1"
    }
    REGIONS.contains(&region).then_some(region).ok_or_else(bad)
}
fn wire(r: &Input) -> Result<Cow<'_, [u8]>> {
    let media = header(r, "content-type");
    if !matches_media_type(media, "application/x-www-form-urlencoded")
        || !media.split(';').skip(1).all(|p| {
            let p = p.trim();
            p.is_empty()
                || p.split_once('=').is_some_and(|(k, v)| {
                    let value = v.trim().trim_matches('"');
                    if k.trim().eq_ignore_ascii_case("charset*") {
                        // RFC 2231 extended charset parameter, including optional language.
                        let mut parts = value.splitn(3, char::from(39));
                        let encoding = parts.next().unwrap_or_default();
                        let _lang = parts.next();
                        return (encoding.eq_ignore_ascii_case("utf-8")
                            || encoding.eq_ignore_ascii_case("us-ascii"))
                            && parts.next().is_some_and(|v| {
                                percent_encoding::percent_decode_str(v)
                                    .decode_utf8()
                                    .is_ok_and(|s| s.eq_ignore_ascii_case("utf-8"))
                            });
                    }
                    k.trim().eq_ignore_ascii_case("charset") && value.eq_ignore_ascii_case("utf-8")
                })
        })
    {
        return Err(invalid("Expected a URL-encoded Query request."));
    }
    if r.method() != "POST" || r.uri().path() != "/" || r.uri().query().is_some() {
        return Err(invalid(
            "Use Query POST / without a target or query string.",
        ));
    }
    if r.headers().get_all("content-type").iter().count() != 1
        || r.headers().get_all("content-encoding").iter().count() > 1
    {
        return Err(invalid("Ambiguous body headers."));
    }
    let wire = r.body().as_slice();
    if wire.len() > LIMIT {
        return Err(invalid(
            "Metric request exceeds the local wire limit or is unreadable.",
        ));
    }
    match header(r, "content-encoding").to_ascii_lowercase().as_str() {
        "" => Ok(Cow::Borrowed(wire)),
        "gzip" => {
            let mut gz = GzDecoder::new(wire);
            // Go gzip.Reader bounds each zero-terminated name and comment to
            // 512 bytes, counting the terminator.
            if gz.header().is_none_or(|h| {
                [h.filename(), h.comment()]
                    .into_iter()
                    .flatten()
                    .any(|v| v.len() >= 512)
            }) {
                return Err(invalid("Invalid compressed metric request."));
            }
            let mut data = Vec::new();
            if gz
                .by_ref()
                .take((LIMIT + 1) as u64)
                .read_to_end(&mut data)
                .is_err()
                || data.len() > LIMIT
                || !gz.into_inner().is_empty()
            {
                return Err(invalid(
                    "Expected one complete metric gzip member within the expanded limit.",
                ));
            }
            Ok(Cow::Owned(data))
        }
        _ => Err(invalid("Unsupported content encoding.")),
    }
}

pub(super) fn parse(r: &Input) -> Result<(String, Form)> {
    let raw = wire(r)?;
    if raw.iter().filter(|&&b| b == b'&').count() >= 10000 {
        return Err(invalid("Too many Query fields."));
    }
    if !crate::query::valid_form(&raw) {
        return Err(invalid("Malformed URL-encoded metric request."));
    }
    let mut fields = std::collections::BTreeMap::new();
    for pair in raw.split(|&b| b == b'&').filter(|s| !s.is_empty()) {
        let mut pair = pair.splitn(2, |&b| b == b'=');
        let mut part = || {
            let bytes = pair
                .next()
                .unwrap_or_default()
                .iter()
                .map(|&v| if v == b'+' { b' ' } else { v })
                .collect::<Vec<_>>();
            percent_encoding::percent_decode(&bytes).collect::<Vec<u8>>()
        };
        if fields.insert(part(), part()).is_some() {
            return Err(invalid("Duplicate Query field."));
        }
    }
    // Keep the original bytes for duplicate detection. An invalid UTF-8
    // sequence must fail the consuming field's validator after IAM, never
    // be accepted as printable text via a replacement character.
    let field = |bytes: Vec<u8>| String::from_utf8(bytes).unwrap_or_else(|_| String::from("\0"));
    let mut fields: std::collections::BTreeMap<_, _> = fields
        .into_iter()
        .map(|(k, v)| (field(k), field(v)))
        .collect();
    let action = fields.remove("Action").unwrap_or_default();
    if fields.remove("Version").as_deref() != Some("2010-08-01") {
        return Err(invalid("Expected CloudWatch version 2010-08-01."));
    }
    if !matches!(
        action.as_str(),
        "PutMetricData"
            | "GetMetricStatistics"
            | "PutMetricAlarm"
            | "DescribeAlarms"
            | "DeleteAlarms"
    ) {
        return Err(Error(
            "InvalidAction",
            "Unsupported CloudWatch action.".into(),
        ));
    }
    if action != "PutMetricData" && !header(r, "content-encoding").is_empty() {
        return Err(invalid("Only PutMetricData accepts compression."));
    }
    Ok((action, Form(fields)))
}
