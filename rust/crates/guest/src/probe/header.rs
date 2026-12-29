//! Header-only private observation. Count bytes and raw fields cumulatively,
//! before MIME normalization, and discard all metadata except the final
//! status. Never drain the body or follow an informational/redirect target.
use super::{Error, Result, wire::Time};
use tokio::io::{AsyncBufReadExt, AsyncRead, AsyncReadExt, BufReader};

#[cfg(test)]
mod tests;

const MAX_BYTES: u64 = 8 << 10;
const MAX_FIELDS: usize = 64;
const MAX_INFORMATIONAL: usize = 8;

/// As in the Go adapter, a bounded buffer can read ahead. No additional
/// read is issued for a body. The owner enforces the observation deadline.
pub async fn read(
    reader: &mut (impl AsyncRead + Unpin + ?Sized),
    now: impl FnOnce() -> Time,
) -> Result<(u16, Time)> {
    let mut reader = BufReader::with_capacity(1024, reader.take(MAX_BYTES));
    let mut count = 0;
    let mut raw = Vec::new();
    for _ in 0..=MAX_INFORMATIONAL {
        raw.clear();
        loop {
            let start = raw.len();
            reader
                .read_until(b'\n', &mut raw)
                .await
                .map_err(|_| Error::HttpResponse)?;
            let line = raw[start..]
                .strip_suffix(b"\r\n")
                .ok_or(Error::HttpResponse)?;
            if start > 0 {
                if line.is_empty() {
                    break;
                }
                count += 1;
                if count > MAX_FIELDS || matches!(line[0], b' ' | b'\t') {
                    return Err(Error::HttpResponse);
                }
            }
        }
        let status = parse(&raw).ok_or(Error::HttpResponse)?;
        if status >= 200 {
            return Ok((status, now()));
        }
    }
    Err(Error::HttpResponse)
}

fn parse(raw: &[u8]) -> Option<u16> {
    let mut lines = raw.split(|b| *b == b'\n');
    let status_line = lines.next()?.strip_suffix(b"\r")?;
    let mut pieces = status_line.split(|b| *b == b' ');
    let http11 = match pieces.next()? {
        b"HTTP/1.1" => true,
        b"HTTP/1.0" => false,
        _ => return None,
    };
    let [a, b, c] = pieces.find(|s| !s.is_empty())? else {
        return None;
    };
    if ![a, b, c].into_iter().all(u8::is_ascii_digit) {
        return None;
    }
    let status = u16::from(*a - b'0') * 100 + u16::from(*b - b'0') * 10 + u16::from(*c - b'0');
    if !(100..=599).contains(&status) || status == 101 {
        return None;
    }
    let mut length = None;
    let mut chunked = false;
    let mut invalid_trailer = false;
    for line in lines {
        let line = line.strip_suffix(b"\r")?;
        if line.is_empty() {
            return (!(chunked && invalid_trailer)).then_some(status);
        }
        let colon = line.iter().position(|b| *b == b':')?;
        let name = &line[..colon];
        let value = &line[colon + 1..];
        // Go textproto accepts names with internal spaces without canonicalizing
        // them. Such a field never matches one of the framing names below.
        if name.is_empty()
            || !name
                .iter()
                .all(|b| b.is_ascii_alphanumeric() || b" !#$%&'*+-.^_`|~".contains(b))
            || value.iter().any(|&b| b != b'\t' && (b < 32 || b == 127))
        {
            return None;
        }
        let value = value.trim_ascii();
        if name.eq_ignore_ascii_case(b"content-length") {
            if length.is_some_and(|n| n != value)
                || value.is_empty()
                || !value.iter().all(u8::is_ascii_digit)
            {
                return None;
            }
            std::str::from_utf8(value).ok()?.parse::<i64>().ok()?;
            length = Some(value);
        } else if http11 && name.eq_ignore_ascii_case(b"transfer-encoding") {
            if chunked || !value.eq_ignore_ascii_case(b"chunked") {
                return None;
            }
            chunked = true;
        } else if name.eq_ignore_ascii_case(b"trailer") {
            invalid_trailer |= value.split(|b| *b == b',').any(|token| {
                let key = token.trim_ascii();
                key.eq_ignore_ascii_case(b"transfer-encoding")
                    || key.eq_ignore_ascii_case(b"trailer")
                    || key.eq_ignore_ascii_case(b"content-length")
            });
        }
    }
    None
}
