use super::{Failure, Reply, internal};
use http::Response;
use tenka_sim_core::store::Bucket;
use tenka_sim_rules::buckets;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) const HEADER: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";

pub(super) fn escape(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for c in value.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            '\t' => out.push_str("&#x9;"),
            '\r' => out.push_str("&#xD;"),
            '\n' => out.push_str("&#xA;"),
            '\0'..='\u{1f}' | '\u{fffe}' | '\u{ffff}' => out.push(char::REPLACEMENT_CHARACTER),
            _ => out.push(c),
        }
    }
    out
}

pub(super) fn xml(status: u16, body: String) -> Reply {
    Response::builder()
        .status(status)
        .header("content-type", "application/xml")
        .body(body.into_bytes())
        .unwrap()
}

pub(super) fn error(err: Failure, path: &str, id: &str) -> Reply {
    let status = match err.code {
        "InternalError" => 500,
        "NoSuchBucket"
        | "NoSuchKey"
        | "NoSuchVersion"
        | "NoSuchUpload"
        | "NoSuchTagSet"
        | "NoSuchPublicAccessBlockConfiguration"
        | "NoSuchLifecycleConfiguration" => 404,
        "MethodNotAllowed" => 405,
        "EntityTooLarge" => 413,
        "PreconditionFailed" => 412,
        "InvalidRange" => 416,
        "BucketNotEmpty"
        | "BucketAlreadyExists"
        | "BucketAlreadyOwnedByYou"
        | "ConditionalRequestConflict" => 409,
        "NotImplemented" => 501,
        "AccessDenied"
        | "InvalidAccessKeyId"
        | "RequestTimeTooSkewed"
        | "SignatureDoesNotMatch" => 403,
        "ServiceUnavailable" => 503,
        _ => 400,
    };
    xml(
        status,
        format!(
            "{HEADER}<Error><Code>{}</Code><Message>{}</Message><Resource>{}</Resource><RequestId>{id}</RequestId></Error>",
            err.code,
            escape(&err.message),
            escape(path)
        ),
    )
}

pub(super) fn list(rows: Vec<Bucket>) -> Result<Reply, Failure> {
    let mut body = format!(
        "{HEADER}<ListAllMyBucketsResult xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><Buckets>"
    );
    for row in rows {
        let date = OffsetDateTime::parse(&row.created, &Rfc3339)
            .map_err(|_| internal())?
            .replace_nanosecond(0)
            .map_err(|_| internal())?
            .format(&Rfc3339)
            .map_err(|_| internal())?;
        body.push_str(&format!("<Bucket><Name>{}</Name><CreationDate>{date}</CreationDate><BucketRegion>{}</BucketRegion></Bucket>",escape(&row.name),escape(&row.region)));
    }
    body.push_str("</Buckets></ListAllMyBucketsResult>");
    Ok(xml(200, body))
}

// The Go adapter reads one element, not an entire XML document. It matches
// names by local part, accepts unbound prefixes and never projects attributes
// onto this configuration. Adapt those differences in a bounded lexical pass.
// The tree parser still checks tag pairing, names, character data and entities.
fn first_element(mut input: &str) -> Option<String> {
    let mut out = String::from("<input>");
    let mut depth = 0usize;
    while let Some((text, rest)) = input.split_once('<') {
        out.push_str(text);
        if let Some(special) = [("!--", "-->"), ("![CDATA[", "]]>"), ("?", "?>")]
            .into_iter()
            .find(|(start, _)| rest.starts_with(start))
        {
            let (chunk, tail) = rest.split_once(special.1)?;
            if let Some(declaration) = chunk.strip_prefix("?xml").filter(|s| s.starts_with(space)) {
                let mut attrs = declaration;
                while !attrs.trim_matches(space).is_empty() {
                    let (key, value, next) = attribute(attrs)?;
                    let value = &value[1..value.len() - 1];
                    if (key == "version" && value != "1.0")
                        || (key == "encoding" && !value.eq_ignore_ascii_case("utf-8"))
                    {
                        return None;
                    }
                    attrs = next;
                }
            } else {
                out.push('<');
                out.push_str(chunk);
                out.push_str(special.1);
            }
            input = tail;
            continue;
        }
        if let Some(directive) = rest.strip_prefix('!') {
            input = after_directive(directive)?;
            continue;
        }
        if let Some(close) = rest.strip_prefix('/') {
            let (name, tail) = close.split_once('>')?;
            out.push_str("</");
            out.push_str(name);
            out.push('>');
            depth = depth.checked_sub(1)?;
            input = tail;
        } else {
            let end = rest.find(|c| space(c) || matches!(c, '/' | '>'))?;
            let (name, mut tail) = rest.split_at(end);
            if name.is_empty() {
                return None;
            }
            out.push('<');
            out.push_str(name);
            if let Some((prefix, _)) = name.split_once(':').filter(|(prefix, _)| *prefix != "xml") {
                out.push_str(" xmlns:");
                out.push_str(prefix);
                out.push_str("='urn:local'");
            }
            loop {
                let next = tail.trim_start_matches(space);
                if let Some(rem) = next.strip_prefix("/>") {
                    out.push_str("/>");
                    input = rem;
                    break;
                }
                if let Some(rem) = next.strip_prefix('>') {
                    out.push('>');
                    depth += 1;
                    input = rem;
                    break;
                }
                let (key, value, rem) = attribute(tail)?;
                // A distinct suffix avoids namespace and duplicate attribute
                // checks. Keep original quoted values for entity validation.
                out.push(' ');
                out.push_str(&key.replace(':', "."));
                out.push('_');
                out.push_str(&tail.len().to_string());
                out.push('=');
                out.push_str(value);
                tail = rem;
            }
        }
        if depth == 0 {
            out.push_str("</input>");
            return Some(out);
        }
    }
    None
}

// encoding/xml consumes directives but does not register entities. Discard
// the entire declaration, including its internal subset, before tree parsing.
// The input is capped at 4096 bytes and no external identifiers are resolved.
fn after_directive(mut tail: &str) -> Option<&str> {
    let mut depth = 0;
    while let Some(first) = tail.as_bytes().first().copied() {
        if let Some(comment) = tail.strip_prefix("<!--") {
            tail = comment.split_once("-->")?.1;
            continue;
        }
        match first {
            b'<' => depth += 1,
            b'>' if depth == 0 => return Some(&tail[1..]),
            b'>' => depth -= 1,
            b'\'' | b'"' => {
                tail = tail[1..].split_once(char::from(first))?.1;
                continue;
            }
            _ => {}
        }
        tail = &tail[tail.chars().next()?.len_utf8()..];
    }
    None
}

fn space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\n' | '\r')
}

fn attribute(input: &str) -> Option<(&str, &str, &str)> {
    if !input.starts_with(space) {
        return None;
    }
    let (name, value) = input.trim_start_matches(space).split_once('=')?;
    let key = name.trim_end_matches(space);
    if key.is_empty() || key.contains(space) || key.matches(':').count() > 1 {
        return None;
    }
    let value = value.trim_start_matches(space);
    let quote = value.chars().next().filter(|c| matches!(c, '\'' | '"'))?;
    let end = value[1..].find(quote)? + 2;
    Some((key, &value[..end], &value[end..]))
}

// encoding/xml selects by local name, keeps the last matching direct child
// and concatenates only its character data, including CDATA.
fn configuration(source: &str) -> Option<String> {
    let element = first_element(source)?;
    let doc = roxmltree::Document::parse(&element).ok()?;
    let root = doc.root_element().first_element_child()?;
    if root.tag_name().name() != "CreateBucketConfiguration" {
        return None;
    }
    let location = root
        .children()
        .rev()
        .find(|n| n.is_element() && n.tag_name().name() == "LocationConstraint")?;
    Some(
        location
            .children()
            .filter(|n| n.is_text())
            .filter_map(|n| n.text())
            .collect(),
    )
}

pub(super) fn region(body: &[u8]) -> Result<String, Failure> {
    if body.is_empty() {
        return Ok("us-east-1".into());
    }
    if body.len() > 4096 {
        return Err(Failure::new(
            "MalformedXML",
            "Bucket configuration exceeds 4 KiB.",
        ));
    }
    // Invalid UTF-8 after the first element is outside the decoded value.
    let source = body.utf8_chunks().next().map_or("", |c| c.valid());
    let location = configuration(source).unwrap_or_default();
    buckets::region(&location)?;
    Ok(location)
}

#[cfg(test)]
mod tests;

fn declaration<'a>(text: &'a str, field: &str) -> &'a str {
    for (i, _) in text.match_indices(field) {
        let rest = &text[i + field.len()..];
        if let Some(quote @ ('\'' | '"')) = rest.chars().next() {
            return rest[1..].split_once(quote).map_or("", |v| v.0);
        }
    }
    ""
}

// encoding/xml accepts XML processing instructions only before the root element.
// Remove the preamble so declarations and comments may be interleaved.
pub(super) fn content(mut input: &str) -> Option<&str> {
    loop {
        input = input.trim_start();
        if let Some(rest) = input.strip_prefix("<!--") {
            let (comment, tail) = rest.split_once("-->")?;
            if comment.contains("--") || comment.ends_with('-') {
                return None;
            }
            input = tail;
        } else if let Some(rest) = input.strip_prefix("<?xml") {
            let (fields, tail) = rest.split_once("?>")?;
            if !fields.is_empty() && !fields.starts_with([' ', '\t', '\n', '\r']) {
                return None;
            }
            let version = declaration(fields, "version=");
            let encoding = declaration(fields, "encoding=");
            if !matches!(version, "" | "1.0")
                || (!encoding.is_empty() && !encoding.eq_ignore_ascii_case("utf-8"))
            {
                return None;
            }
            input = tail;
        } else {
            return (!input.starts_with('\u{feff}')).then_some(input);
        }
    }
}

// Go's http.ParseTime treats weekday names as syntax only. httpdate
// validates the weekday and cannot represent a time before the epoch.
pub(super) fn http_time(raw: &str) -> Option<i64> {
    if let Ok(t) = httpdate::parse_http_date(raw) {
        return i64::try_from(t.duration_since(std::time::UNIX_EPOCH).ok()?.as_secs()).ok();
    }
    use time::{PrimitiveDateTime, macros::format_description};
    let short = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];
    let long = [
        "Monday",
        "Tuesday",
        "Wednesday",
        "Thursday",
        "Friday",
        "Saturday",
        "Sunday",
    ];
    let (weekday, rest) = raw.split_once(' ')?;
    let short_name = |v: &str| short.iter().any(|s| v.eq_ignore_ascii_case(s));
    let parsed = if let Some(day) = weekday.strip_suffix(',') {
        if short_name(day) {
            PrimitiveDateTime::parse(rest,format_description!("[day] [month repr:short case_sensitive:false] [year] [hour]:[minute]:[second] GMT")).ok()?
        } else if long.iter().any(|s| day.eq_ignore_ascii_case(s)) {
            let (prefix, tail) = rest.split_at_checked(7)?;
            let (year, tail) = tail.split_at_checked(2)?;
            let year = year.parse::<u8>().ok()?;
            let century = if year >= 69 { 19 } else { 20 };
            PrimitiveDateTime::parse(&format!("{prefix}{century}{year:02}{tail}"),format_description!("[day]-[month repr:short case_sensitive:false]-[year] [hour]:[minute]:[second] GMT")).ok()?
        } else {
            return None;
        }
    } else if short_name(weekday) {
        PrimitiveDateTime::parse(rest,format_description!("[month repr:short case_sensitive:false] [day padding:space] [hour]:[minute]:[second] [year]")).ok()?
    } else {
        return None;
    };
    Some(parsed.assume_utc().unix_timestamp())
}
