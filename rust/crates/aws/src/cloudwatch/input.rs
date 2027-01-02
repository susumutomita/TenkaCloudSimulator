use super::*;
use flate2::bufread::GzDecoder;
use std::{borrow::Cow, io::Read};
use tenka_sim_rules::{aws::REGIONS, logs::media_parameters};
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
// MIME extended parameters take precedence over ordinary parameters.
// Concatenate numbered fragments only up to the first gap.
fn unescape(value: &str) -> Option<String> {
    let bytes = value.as_bytes();
    for (i, b) in bytes.iter().enumerate() {
        if *b == b'%'
            && !bytes
                .get(i + 1..i + 3)
                .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
        {
            return None;
        }
    }
    Some(
        percent_encoding::percent_decode_str(value)
            .decode_utf8_lossy()
            .into_owned(),
    )
}
fn extended(value: &str) -> Option<String> {
    let (enc, rest) = value.split_once(char::from(39))?;
    let (_, encoded) = rest.split_once(char::from(39))?;
    if !enc.eq_ignore_ascii_case("utf-8") && !enc.eq_ignore_ascii_case("us-ascii") {
        return None;
    }
    unescape(encoded)
}
fn query_type(media: &str) -> bool {
    let Some(params) = media_parameters(media, "application/x-www-form-urlencoded") else {
        return false;
    };
    let mut plain = std::collections::BTreeMap::new();
    let mut bases = std::collections::BTreeSet::new();
    for (key, value) in &params {
        if let Some((base, _)) = key.split_once('*') {
            bases.insert(base);
        } else {
            plain.insert(key.as_str(), value.clone());
        }
    }
    for base in bases {
        if let Some(v) = params.get(&format!("{base}*")) {
            if let Some(value) = extended(v) {
                plain.insert(base, value);
            }
            continue;
        }
        let mut joined = String::new();
        for i in 0.. {
            let key = format!("{base}*{i}");
            if let Some(v) = params.get(&key) {
                joined.push_str(v);
            } else if let Some(v) = params.get(&format!("{key}*")) {
                let part = if i == 0 { extended(v) } else { unescape(v) };
                joined.push_str(&part.unwrap_or_default());
            } else {
                if i > 0 {
                    plain.insert(base, joined);
                }
                break;
            }
        }
    }
    plain.is_empty()
        || (plain.len() == 1
            && plain
                .get("charset")
                .is_some_and(|s| s.eq_ignore_ascii_case("utf-8")))
}

#[cfg(test)]
#[test]
fn mime_continuation_and_precedence() {
    let check = |s: &str| query_type(&format!("application/x-www-form-urlencoded; {s}"));
    assert!(check("charset*0=utf-; charset*1=8"));
    assert!(check("charset=us-ascii; charset*=utf-8''utf-8"));
    assert!(check("charset*0*=utf-8'en'ut; charset*1*=f%2D8"));
    assert!(!check("charset*0=utf-; charset*2=8"));
    assert!(!check("charset=utf-8; charset*=utf-8''ascii"));
    assert!(!check("charset=utf-8; extra=1"));
}
fn wire(r: &Input) -> Result<Cow<'_, [u8]>> {
    let media = header(r, "content-type");
    if !query_type(media) {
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
    if !crate::shared::query::valid_form(&raw) {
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
