//! Verify an unmodified native S3 request received over the local listener. Never
//! infer TLS, trusted instance routing or delegation from caller headers.
use super::{Authority, Host, Input, Verified, digest_text, field, verify_mac};
use http::HeaderMap;
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_decode_str, percent_encode};
use tenka_sim_rules::sdk::{
    self, Service,
    s3::{self as rules, Error, Query, Target},
};
use time::{PrimitiveDateTime, macros::format_description};

#[cfg(test)]
mod tests;

const ENCODE: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'.')
    .remove(b'_')
    .remove(b'~');
const PATH: &AsciiSet = &ENCODE.remove(b'/');

fn query(input: &str) -> Result<Query, Error> {
    let decode = |s: &str| {
        if s.match_indices('%').any(|(i, _)| {
            !s.as_bytes()
                .get(i + 1..i + 3)
                .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
        }) {
            return Err(Error::Unrouted);
        }
        Ok(percent_decode_str(&s.replace('+', " ")).collect::<Vec<_>>())
    };
    if input.len() > rules::QUERY_LIMIT || input.contains(';') {
        return Err(Error::Unrouted);
    }
    let mut values = Query::new();
    for pair in input.split('&').filter(|s| !s.is_empty()) {
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        let name = String::from_utf8(decode(name)?).map_err(|_| Error::Unrouted)?;
        if values.insert(name, decode(value)?).is_some() {
            return Err(Error::Unrouted);
        }
    }
    Ok(values)
}

const TRAILER: &str = "STREAMING-UNSIGNED-PAYLOAD-TRAILER";
fn secure(r: &Input) -> bool {
    r.extensions().get::<rules::LocalTls>().is_some() && r.uri().scheme_str() == Some("https")
}
fn trailer(r: &Input) -> bool {
    secure(r) && r.method() == "PUT" && field(r, "x-amz-content-sha256") == Some(TRAILER)
}

fn canonical_query(r: &Input) -> Result<String, Error> {
    let uri = r.uri();
    let headers = r.headers();
    if !secure(r) && (uri.scheme().is_some() || uri.authority().is_some())
        || uri.query() == Some("")
        || !trailer(r) && headers.contains_key("transfer-encoding")
        || headers.contains_key("trailer")
        || headers
            .keys()
            .any(|k| k.as_str().starts_with("x-simulator-"))
        || headers.get("x-amz-target").is_some_and(|v| !v.is_empty())
        || !trailer(r)
            && headers
                .get("x-amz-content-sha256")
                .is_some_and(|v| v.as_bytes().starts_with(b"STREAMING-"))
        || !trailer(r)
            && headers.get_all("content-encoding").iter().any(|v| {
                v.as_bytes()
                    .split(|&b| b == b',')
                    .any(|c| c.trim_ascii().eq_ignore_ascii_case(b"aws-chunked"))
            })
    {
        return Err(Error::Unrouted);
    }
    let decoded: Vec<u8> = percent_decode_str(uri.path()).collect();
    if percent_encode(&decoded, PATH).to_string() != uri.path() {
        return Err(Error::Unrouted);
    }
    let query = query(uri.query().unwrap_or_default())?;
    let styled = match r.extensions().get::<rules::HostBucket>() {
        Some(bucket) => [b"/", bucket.0.as_bytes(), &decoded].concat(),
        None => decoded,
    };
    Target {
        method: r.method().as_str(),
        path: &styled,
        query: &query,
        copy: headers.contains_key("x-amz-copy-source"),
    }
    .admit()?;
    // The admitted names are all ASCII and unreserved, in decoded sort order.
    Ok(query
        .iter()
        .map(|(name, value)| format!("{name}={}", percent_encode(value, ENCODE)))
        .collect::<Vec<_>>()
        .join("&"))
}

// Go's strings.Fields collapses Unicode whitespace while preserving
// non-UTF-8 bytes in metadata. The MAC must cover those original bytes.
fn append_value(out: &mut Vec<u8>, value: &[u8]) {
    let mut space = false;
    let mut started = false;
    for chunk in value.utf8_chunks() {
        for c in chunk.valid().chars() {
            if c.is_whitespace() {
                space = started;
                continue;
            }
            if space {
                out.push(b' ');
                space = false;
            }
            out.extend_from_slice(c.encode_utf8(&mut [0; 4]).as_bytes());
            started = true;
        }
        if !chunk.invalid().is_empty() {
            if space {
                out.push(b' ');
                space = false;
            }
            out.extend_from_slice(chunk.invalid());
            started = true;
        }
    }
}

fn block(headers: &HeaderMap, names: &str, len: usize) -> Result<Vec<u8>, Error> {
    rules::signed_names(names, headers.keys().map(|n| n.as_str()))?;
    let mut out = Vec::new();
    for name in names.split(';') {
        out.extend_from_slice(name.as_bytes());
        out.push(b':');
        match name {
            "host" => {
                let mut values = headers.get_all(name).iter();
                let host = values
                    .next()
                    .filter(|h| !h.is_empty())
                    .ok_or(Error::Signature)?;
                if values.next().is_some() {
                    return Err(Error::Signature);
                }
                out.extend_from_slice(host.as_bytes());
            }
            "content-length" => {
                // Go lifts Content-Length out of the normal header map.
                // For a fixed-length body, use the received size, never a hint.
                let mut values = headers.get_all(name).iter();
                let supplied = values
                    .next()
                    .map_or(Some(0), |v| v.to_str().ok()?.parse::<usize>().ok());
                if supplied != Some(len) || values.next().is_some() {
                    return Err(Error::Signature);
                }
                out.extend_from_slice(len.to_string().as_bytes());
            }
            _ => {
                if !headers.contains_key(name) {
                    return Err(Error::Signature);
                }
                for (i, value) in headers.get_all(name).iter().enumerate() {
                    if i != 0 {
                        out.push(b',');
                    }
                    append_value(&mut out, value.as_bytes());
                }
            }
        }
        out.push(b'\n');
    }
    Ok(out)
}

fn signed_time(stamp: &str, day: &str) -> Result<i64, Error> {
    if stamp.len() != 16 || !stamp.starts_with(day) {
        return Err(Error::Signature);
    }
    let parsed = PrimitiveDateTime::parse(
        stamp,
        format_description!("[year][month][day]T[hour][minute][second]Z"),
    )
    .map_err(|_| Error::Signature)?;
    Ok(parsed.assume_utc().unix_timestamp() * 1000)
}

impl Authority {
    /// Only the ingress guard may select this local SDK path. Mixed browser
    /// and token identities are rejected there, before reading credentials.
    pub fn verify_s3(&self, r: &Input, host: &dyn Host) -> Result<Verified, Error> {
        if r.headers().get_all("authorization").iter().count() != 1 {
            return Err(Error::Header);
        }
        let sig = rules::parse(field(r, "authorization").ok_or(Error::Header)?)?;
        let now = host.unix_millis();
        let (mac, session) = self
            .lookup(
                sig.key,
                field(r, "x-amz-security-token").ok_or(Error::Key)?,
                now,
            )
            .ok_or(Error::Key)?;
        let query = canonical_query(r)?;
        if sdk::UNIQUE
            .into_iter()
            .any(|name| r.headers().get_all(name).iter().count() > 1)
        {
            return Err(Error::Signature);
        }
        let stamp = field(r, "x-amz-date").ok_or(Error::Signature)?;
        let signed = signed_time(stamp, sig.date)?;
        rules::lifetime(signed, now, None)?;
        let headers = block(r.headers(), sig.headers, r.body().len())?;
        if r.body().len() > rules::LIMIT
            || (!matches!(r.method().as_str(), "PUT" | "POST") && !r.body().is_empty())
        {
            return Err(Error::Signature);
        }

        let supplied = field(r, "x-amz-content-sha256").ok_or(Error::Signature)?;
        let payload = match supplied {
            TRAILER if trailer(r) => TRAILER.to_owned(),
            "UNSIGNED-PAYLOAD" if secure(r) => supplied.to_owned(),
            _ => digest_text(r.body()),
        };
        if !supplied.is_empty() && supplied != payload {
            return Err(Error::Signature);
        }
        let mut request = format!("{}\n{}\n{query}\n", r.method(), r.uri().path()).into_bytes();
        request.extend_from_slice(&headers);
        request.extend_from_slice(format!("\n{}\n{payload}", sig.headers).as_bytes());
        verify_mac(mac, &sig, stamp, &request).ok_or(Error::Signature)?;
        let verified = Verified {
            service: Service::S3,
            session,
            s3_signed_millis: Some(signed),
            routed: self.region(&sig),
        };
        verified.check_s3_time(host.unix_millis())?;
        Ok(verified)
    }
}

impl Verified {
    /// Repeat after the transaction reads the live role and its generation.
    pub fn check_s3_time(&self, now: i64) -> Result<(), Error> {
        let signed = self.s3_signed_millis.ok_or(Error::Signature)?;
        rules::lifetime(signed, now, self.role().map(|s| s.expires()))
    }
}

/// Writes the bucket of the host into the path, as every handler expects it.
fn path_style(r: &mut Input) -> Result<(), Error> {
    let Some(rules::HostBucket(bucket)) = r.extensions_mut().remove() else {
        return Ok(());
    };
    let mut parts = r.uri().clone().into_parts();
    let rest = parts.path_and_query.as_ref().map_or("/", |p| p.as_str());
    let target = format!("/{bucket}{rest}").parse();
    parts.path_and_query = Some(target.map_err(|_| Error::Unrouted)?);
    *r.uri_mut() = http::Uri::from_parts(parts).map_err(|_| Error::Unrouted)?;
    Ok(())
}

impl Verified {
    /// Apply the SDK framing only after the signature check, which covers the
    /// request as it was sent. Preserve any object encoding that preceded the
    /// aws-chunked wrapper.
    pub fn finish_s3(&self, r: &mut Input) -> Result<(), Error> {
        path_style(r)?;
        if self.service() != Service::S3 || !trailer(r) {
            return Ok(());
        }
        let name = field(r, "x-amz-trailer")
            .ok_or(Error::Chunks)?
            .to_ascii_lowercase();
        let key = http::HeaderName::from_bytes(name.as_bytes()).map_err(|_| Error::Chunks)?;
        if r.headers().get(&key).is_some_and(|v| !v.is_empty()) {
            return Err(Error::Chunks);
        }
        let length = field(r, "x-amz-decoded-content-length")
            .and_then(|v| v.parse::<i64>().ok())
            .and_then(|n| usize::try_from(n).ok())
            .ok_or(Error::Chunks)?;
        let (content, sum) = rules::chunks::decode(r.body(), length, &name)?;
        let value = http::HeaderValue::from_bytes(sum).map_err(|_| Error::Chunks)?;
        let mut codings = Vec::new();
        for raw in r.headers().get_all("content-encoding") {
            for item in raw
                .to_str()
                .map_err(|_| Error::Chunks)?
                .split(',')
                .map(str::trim)
            {
                if !item.is_empty() && !item.eq_ignore_ascii_case("aws-chunked") {
                    codings.push(item)
                }
            }
        }
        let coding = codings.join(",");
        let h = r.headers_mut();
        for k in [
            "x-amz-trailer",
            "x-amz-decoded-content-length",
            "x-amz-content-sha256",
            "content-encoding",
            "transfer-encoding",
        ] {
            h.remove(k);
        }
        if !coding.is_empty() {
            h.insert(
                "content-encoding",
                coding.parse().map_err(|_| Error::Chunks)?,
            );
        }
        h.insert(key, value);
        h.insert("content-length", length.into());
        *r.body_mut() = content;
        Ok(())
    }
}
