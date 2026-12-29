use super::super::xml::{HEADER, escape, xml};
use super::{Reply, cursor};
use percent_encoding::{NON_ALPHANUMERIC, percent_encode};
use tenka_sim_rules::buckets::listing::{Api, Page, Selection};

fn encode(value: &[u8], url: bool) -> String {
    if url {
        const ESCAPE: &percent_encoding::AsciiSet = &NON_ALPHANUMERIC
            .remove(b'-')
            .remove(b'.')
            .remove(b'_')
            .remove(b'~');
        return percent_encode(value, ESCAPE).to_string();
    }
    let mut out = String::new();
    for chunk in value.utf8_chunks() {
        out.push_str(&escape(chunk.valid()));
        out.extend(std::iter::repeat_n(
            char::REPLACEMENT_CHARACTER,
            chunk.invalid().len(),
        ));
    }
    out
}

pub(super) fn render(selection: &Selection<'_>, page: Page<'_>) -> Reply {
    let text = |key: &str| encode(key.as_bytes(), selection.url);
    let mut body = format!(
        "{HEADER}<ListBucketResult xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><Name>{}</Name><Prefix>{}</Prefix>",
        escape(selection.name),
        text(selection.prefix)
    );
    if !selection.delimiter.is_empty() {
        body.push_str(&format!(
            "<Delimiter>{}</Delimiter>",
            text(selection.delimiter)
        ));
    }
    body.push_str(&format!("<MaxKeys>{}</MaxKeys>", selection.limit));
    if selection.api == Api::V2 {
        body.push_str(&format!(
            "<KeyCount>{}</KeyCount>",
            page.objects.len() + page.prefixes.len()
        ));
    }
    body.push_str(&format!("<IsTruncated>{}</IsTruncated>", page.truncated));
    if selection.api == Api::V1 {
        body.push_str(&format!("<Marker>{}</Marker>", text(selection.marker)));
    }
    if let Some(marker) = page.next_marker {
        body.push_str(&format!("<NextMarker>{}</NextMarker>", text(marker)));
    }
    if !selection.token.is_empty() {
        body.push_str(&format!(
            "<ContinuationToken>{}</ContinuationToken>",
            escape(selection.token)
        ));
    }
    if let Some(token) = page.next_token {
        body.push_str(&format!(
            "<NextContinuationToken>{}</NextContinuationToken>",
            cursor::encode(&token)
        ));
    }
    if !selection.start_after.is_empty() {
        body.push_str(&format!(
            "<StartAfter>{}</StartAfter>",
            encode(selection.start_after, selection.url)
        ));
    }
    if selection.url {
        body.push_str("<EncodingType>url</EncodingType>");
    }
    for obj in page.objects {
        body.push_str(&format!("<Contents><Key>{}</Key><LastModified>{}</LastModified><ETag>{}</ETag><Size>{}</Size><StorageClass>{}</StorageClass></Contents>",
            text(&obj.key),obj.modified,escape(&obj.etag),obj.size,escape(&obj.class)));
    }
    for prefix in page.prefixes {
        body.push_str(&format!(
            "<CommonPrefixes><Prefix>{}</Prefix></CommonPrefixes>",
            text(prefix)
        ));
    }
    body.push_str("</ListBucketResult>");
    xml(200, body)
}
