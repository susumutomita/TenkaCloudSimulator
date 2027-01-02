//! An object as the answer to a request with conditions and ranges, by RFC 9110
//! and in the details like http.ServeContent of Go.
use crate::moment;
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_rules::gcp::mediacdn::route::Headers;

/// The object that is served.
pub struct Content<'a> {
    pub data: &'a [u8],
    /// With its quotation marks.
    pub etag: &'a str,
    /// Seconds since 1970.
    pub updated: i64,
}

const DAYS: [&str; 7] = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS: [&str; 12] = [
    "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
];

fn date(seconds: i64) -> String {
    let (days, time) = (seconds.div_euclid(86_400), seconds.rem_euclid(86_400));
    let (year, month, day) = moment::date(days);
    format!(
        "{}, {day:02} {} {year:04} {:02}:{:02}:{:02} GMT",
        DAYS[(days + 4).rem_euclid(7) as usize],
        MONTHS[month as usize - 1],
        time / 3600,
        time / 60 % 60,
        time % 60
    )
}

/// A date in one of the three forms of HTTP. A fraction of a second is ignored.
fn parse(text: &[u8]) -> Option<i64> {
    static FORMS: LazyLock<[Regex; 3]> = LazyLock::new(|| {
        let month = format!("(?P<month>(?i:{}))", MONTHS.join("|"));
        let day = format!("(?i:{})", DAYS.join("|"));
        let long = "(?i:Sunday|Monday|Tuesday|Wednesday|Thursday|Friday|Saturday)";
        let time = r"(?P<hour>\d\d?):(?P<minute>\d\d):(?P<second>\d\d)(?:[.,]\d+)?";
        let zone = r"(?:[A-Z]{3}|[A-Z]{3,4}T|WITA|ChST|MeST|GMT[+-]\d\d?|[+-]\d\d)";
        [
            format!(r"^{day}, +(?P<day>\d\d) +{month} +(?P<year>\d{{4}}) +{time} +GMT$"),
            format!(r"^{long}, +(?P<day>\d\d)-{month}-(?P<year>\d\d) +{time} +{zone}$"),
            format!(r"^{day} +{month} +(?P<day>\d\d?) +{time} +(?P<year>\d{{4}})$"),
        ]
        .map(|form| Regex::new(&form).expect("fixed pattern"))
    });
    let text = std::str::from_utf8(text).ok()?;
    let found = FORMS.iter().find_map(|form| form.captures(text))?;
    let number = |name: &str| found[name].parse::<i64>().ok();
    let mut year = number("year")?;
    if found["year"].len() == 2 {
        year += if year >= 69 { 1900 } else { 2000 };
    }
    let mut months = MONTHS.iter();
    let month = months.position(|m| m.eq_ignore_ascii_case(&found["month"]))? as i64 + 1;
    let days = moment::days(year, month, number("day")?);
    let (hour, minute, second) = (number("hour")?, number("minute")?, number("second")?);
    // A day that the month does not have is another date.
    let real = moment::date(days) == (year, month, number("day")?);
    (real && hour < 24 && minute < 60 && second < 60)
        .then_some(days * 86_400 + hour * 3600 + minute * 60 + second)
}

/// The entity tag at the beginning of a text, and what comes after it.
fn tag(text: &[u8]) -> Option<(&[u8], &[u8])> {
    let text = text.trim_ascii();
    let start = if text.starts_with(b"W/") { 2 } else { 0 };
    let inside = text[start..].strip_prefix(b"\"")?;
    let length = inside
        .iter()
        .position(|b| !matches!(b, 0x21 | 0x23..=0x7e | 0x80..))?;
    (inside[length] == b'"').then(|| text.split_at(start + length + 2))
}

/// Whether a list of entity tags, or a star, names the one of the object.
fn names(mut list: &[u8], etag: &str, weak: bool) -> bool {
    loop {
        list = list.trim_ascii();
        match list.first() {
            None => return false,
            Some(b',') => list = &list[1..],
            Some(b'*') => return true,
            _ => {
                let Some((given, rest)) = tag(list) else {
                    return false;
                };
                let given = match given.strip_prefix(b"W/") {
                    Some(bare) if weak => bare,
                    _ => given,
                };
                if given == etag.as_bytes() {
                    return true;
                }
                list = rest;
            }
        }
    }
}

struct Span {
    start: usize,
    length: usize,
}

impl Span {
    fn text(&self, size: usize) -> String {
        // A span without bytes ends before its start, as in Go.
        let last = (self.start + self.length) as i64 - 1;
        format!("bytes {}-{last}/{size}", self.start)
    }
}

enum Spans {
    Invalid,
    /// Every span begins after the last byte.
    Outside,
    Some(Vec<Span>),
}

fn spans(text: &[u8], size: usize) -> Spans {
    const MOST: usize = 200;
    if text.is_empty() {
        return Spans::Some(Vec::new());
    }
    let list = std::str::from_utf8(text).ok();
    let Some(list) = list.and_then(|text| text.strip_prefix("bytes=")) else {
        return Spans::Invalid;
    };
    let (mut out, mut outside) = (Vec::new(), false);
    if list.split(',').count() > MOST {
        return Spans::Some(out);
    }
    let number = |text: &str| {
        let n = text.parse::<i64>().ok()?;
        // A plus sign and -0 are numbers for Go too.
        u64::try_from(n).ok()
    };
    let size = size as u64;
    for part in list.split(',').map(str::trim_ascii) {
        if part.is_empty() {
            continue;
        }
        let Some((start, end)) = part.split_once('-') else {
            return Spans::Invalid;
        };
        let (start, end) = (start.trim_ascii(), end.trim_ascii());
        let (start, end) = if start.is_empty() {
            match number(end).filter(|_| !end.starts_with('-')) {
                Some(length) => (size - length.min(size), size),
                None => return Spans::Invalid,
            }
        } else {
            let Some(start) = number(start) else {
                return Spans::Invalid;
            };
            if start >= size {
                outside = true;
                continue;
            }
            let end = if end.is_empty() {
                size
            } else {
                match number(end).filter(|end| *end >= start) {
                    Some(end) => end.saturating_add(1).min(size),
                    None => return Spans::Invalid,
                }
            };
            (start, end)
        };
        out.push(Span {
            start: start as usize,
            length: (end - start) as usize,
        });
    }
    if outside && out.is_empty() {
        return Spans::Outside;
    }
    Spans::Some(out)
}

/// Whether the conditions let the request through, else the status.
fn conditions(request: &Headers, content: &Content<'_>) -> Result<(), u16> {
    let since = |name: &str| parse(request.first(name)).map(|at| content.updated <= at);
    let given = request.first("if-match");
    let holds = if given.is_empty() {
        since("if-unmodified-since").unwrap_or(true)
    } else {
        names(given, content.etag, false)
    };
    if !holds {
        return Err(412);
    }
    let given = request.first("if-none-match");
    let fresh = if given.is_empty() {
        since("if-modified-since").unwrap_or(false)
    } else {
        names(given, content.etag, true)
    };
    if fresh { Err(304) } else { Ok(()) }
}

/// Whether the Range header counts: If-Range names this version or is absent.
fn resumes(request: &Headers, content: &Content<'_>) -> bool {
    let given = request.first("if-range");
    given.is_empty()
        || match tag(given) {
            Some((tag, _)) => tag == content.etag.as_bytes(),
            None => parse(given) == Some(content.updated),
        }
}

/// An error in plain text, which a HEAD request learns by its length.
fn refuse(reply: &mut Headers, text: &str) -> (u16, Vec<u8>) {
    for name in ["etag", "last-modified"] {
        reply.remove(name);
    }
    reply.set("content-type", "text/plain; charset=utf-8");
    reply.set("content-length", (text.len() + 1).to_string());
    (416, format!("{text}\n").into_bytes())
}

/// The status and the body of the answer to a GET or HEAD request. The reply has
/// the type and the tag of the object. The boundary is random.
pub fn serve(
    request: &Headers,
    reply: &mut Headers,
    content: &Content<'_>,
    boundary: &str,
) -> (u16, Vec<u8>) {
    let size = content.data.len();
    reply.set("last-modified", date(content.updated));
    match conditions(request, content) {
        Err(304) => {
            reply.remove("content-type");
            reply.remove("last-modified");
            return (304, Vec::new());
        }
        Err(status) => return (status, Vec::new()),
        Ok(()) => {}
    }
    let range = request.first("range");
    let range = if resumes(request, content) {
        range
    } else {
        b""
    };
    let spans = match spans(range, size) {
        Spans::Invalid => return refuse(reply, "invalid range"),
        Spans::Outside if size > 0 => {
            reply.set("content-range", format!("bytes */{size}"));
            return refuse(reply, "invalid range: failed to overlap");
        }
        // More bytes than the object has are an attack or a mistake.
        Spans::Some(spans) if spans.iter().map(|span| span.length).sum::<usize>() <= size => spans,
        _ => Vec::new(),
    };
    let part = |span: &Span| &content.data[span.start..span.start + span.length];
    let (status, body) = match spans.as_slice() {
        [] => (200, content.data.to_vec()),
        [span] => {
            reply.set("content-range", span.text(size));
            (206, part(span).to_vec())
        }
        spans => {
            let kind = String::from_utf8_lossy(reply.first("content-type")).into_owned();
            let mut body = Vec::new();
            for (i, span) in spans.iter().enumerate() {
                let lead = if i == 0 { "" } else { "\r\n" };
                let range = span.text(size);
                body.extend_from_slice(
                    format!("{lead}--{boundary}\r\nContent-Range: {range}\r\nContent-Type: {kind}\r\n\r\n")
                        .as_bytes(),
                );
                body.extend_from_slice(part(span));
            }
            body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
            reply.set(
                "content-type",
                format!("multipart/byteranges; boundary={boundary}"),
            );
            (206, body)
        }
    };
    reply.set("accept-ranges", "bytes");
    reply.set("content-length", body.len().to_string());
    (status, body)
}

#[cfg(test)]
mod tests {
    use super::*;

    const AT: i64 = 784_111_777;

    fn answer(request: &[(&str, &str)]) -> (u16, String, Headers) {
        let (mut given, mut reply) = (Headers::default(), Headers::default());
        for (name, value) in request {
            given.set(name, *value);
        }
        reply.set("content-type", "text/plain");
        let content = Content {
            data: b"0123456789",
            etag: "\"v\"",
            updated: AT,
        };
        let (status, body) = serve(&given, &mut reply, &content, "b");
        (status, String::from_utf8(body).unwrap(), reply)
    }

    #[test]
    fn dates_are_read_in_all_forms_of_http() {
        assert_eq!(date(AT), "Sun, 06 Nov 1994 08:49:37 GMT");
        for text in [
            "Sun, 06 Nov 1994 08:49:37 GMT",
            "sunday, 06-nov-94 8:49:37.5 UTC",
            "Sun Nov  6 08:49:37 1994",
        ] {
            assert_eq!(parse(text.as_bytes()), Some(AT), "{text}");
        }
        for text in ["Sun, 31 Feb 1994 08:49:37 GMT", "1994-11-06", ""] {
            assert_eq!(parse(text.as_bytes()), None, "{text}");
        }
    }

    #[test]
    fn conditions_go_before_ranges() {
        let day_before = date(AT - 86_400);
        for (request, status, body) in [
            (vec![], 200, "0123456789"),
            (vec![("if-match", "\"x\", \"v\"")], 200, "0123456789"),
            (vec![("if-match", "W/\"v\"")], 412, ""),
            (vec![("if-none-match", "W/\"v\"")], 304, ""),
            (vec![("if-none-match", "*")], 304, ""),
            (vec![("if-modified-since", &*date(AT))], 304, ""),
            (vec![("if-unmodified-since", &*day_before)], 412, ""),
            (vec![("range", "bytes=2-3")], 206, "23"),
            (vec![("range", "bytes=-3")], 206, "789"),
            (vec![("range", "bytes=8-99")], 206, "89"),
            (vec![("range", "bytes=0-,-10")], 200, "0123456789"),
            (
                vec![("range", "bytes=1-2"), ("if-range", "\"x\"")],
                200,
                "0123456789",
            ),
            (
                vec![("range", "bytes=1-2"), ("if-range", &*date(AT))],
                206,
                "12",
            ),
            (
                vec![("range", "bytes=10-")],
                416,
                "invalid range: failed to overlap\n",
            ),
            (vec![("range", "bytes=3-1")], 416, "invalid range\n"),
            (
                vec![("range", "bytes=0-0, 9-")],
                206,
                "--b\r\nContent-Range: bytes 0-0/10\r\nContent-Type: text/plain\r\n\r\n0\r\n--b\r\nContent-Range: bytes 9-9/10\r\nContent-Type: text/plain\r\n\r\n9\r\n--b--\r\n",
            ),
        ] {
            let (got, text, reply) = answer(&request);
            assert_eq!((got, text.as_str()), (status, body), "{request:?}");
            if matches!(got, 200 | 206) {
                assert_eq!(
                    reply.first("content-length"),
                    body.len().to_string().as_bytes()
                );
            }
        }
    }
}
