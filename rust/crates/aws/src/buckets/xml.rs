use super::{Failure, Reply, internal};
use http::Response;
use tenka_sim_core::store::Bucket;
use tenka_sim_rules::buckets;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const HEADER: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";

fn escape(value: &str) -> String {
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

fn xml(status: u16, body: String) -> Reply {
    Response::builder()
        .status(status)
        .header("content-type", "application/xml")
        .body(body.into_bytes())
        .unwrap()
}

pub(super) fn error(err: Failure, path: &str, id: &str) -> Reply {
    let status = match err.code {
        "InternalError" => 500,
        "NoSuchBucket" => 404,
        "BucketNotEmpty" | "BucketAlreadyExists" | "BucketAlreadyOwnedByYou" => 409,
        "NotImplemented" => 501,
        "AccessDenied" => 403,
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

// encoding/xml selects by local name, keeps the last matching direct child
// and concatenates only its character data, including CDATA.
fn configuration(source: &str) -> Option<String> {
    let doc = roxmltree::Document::parse(source).ok()?;
    let root = doc.root_element();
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
    let location = std::str::from_utf8(body)
        .ok()
        .and_then(configuration)
        .unwrap_or_default();
    buckets::region(&location)?;
    Ok(location)
}
