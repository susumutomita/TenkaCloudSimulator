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
                    k.trim().eq_ignore_ascii_case("charset")
                        && v.trim().trim_matches('"').eq_ignore_ascii_case("utf-8")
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
            if gz.header().is_none() {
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
            percent_encoding::percent_decode(&bytes)
                .decode_utf8()
                .map(|s| s.into_owned())
                .map_err(|_| invalid("Malformed URL-encoded metric request."))
        };
        if fields.insert(part()?, part()?).is_some() {
            return Err(invalid("Duplicate Query field."));
        }
    }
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
