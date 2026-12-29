use super::{Failure, HEADER, Input, NS, Reply, Transaction, escape, exists, internal, xml};
use percent_encoding::{NON_ALPHANUMERIC, utf8_percent_encode};
use tenka_sim_rules::buckets::versioning::{Selection, Version};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

fn history(tx: &Transaction<'_>, name: &str) -> Result<Vec<Version>, Failure> {
    exists(tx, name)?;
    tx.execute("INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
        SELECT bucket,key,'null',0,content_type,etag,modified,data FROM objects o
        WHERE bucket=? AND NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key)",[name]).map_err(|_|internal())?;
    let mut stmt = tx
        .prepare(
            "SELECT key,seq,version,marker,content_type,etag,modified,length(data),storage_class
        FROM aws_s3_versions WHERE bucket=? ORDER BY key,seq DESC",
        )
        .map_err(|_| internal())?;
    let rows = stmt
        .query_map([name], |r| {
            let _ = r.get_ref(4)?.as_bytes()?;
            Ok(Version {
                key: r.get(0)?,
                sequence: r.get(1)?,
                id: r.get(2)?,
                deleted: r.get(3)?,
                etag: r.get(5)?,
                modified: r.get(6)?,
                size: r.get(7)?,
                class: r.get(8)?,
            })
        })
        .map_err(|_| internal())?;
    rows.map(|r| {
        let mut row = r.map_err(|_| internal())?;
        row.modified = OffsetDateTime::parse(&row.modified, &Rfc3339)
            .map_err(|_| internal())?
            .format(&Rfc3339)
            .map_err(|_| internal())?;
        Ok(row)
    })
    .collect()
}

fn field(body: &mut String, name: &str, value: &str) {
    if !value.is_empty() {
        body.push_str(&format!("<{name}>{}</{name}>", escape(value)));
    }
}

pub(super) fn list(
    tx: &Transaction<'_>,
    name: &str,
    request: &Input,
    params: &[(String, String)],
) -> Result<Reply, Failure> {
    let selection = Selection::parse(
        params,
        super::super::selection_utf8(
            request,
            &["prefix", "delimiter", "key-marker", "version-id-marker"],
        ),
    )?;
    let rows = history(tx, name)?;
    let page = selection.page(&rows)?;
    let encode = |s: &str| {
        if selection.url {
            const ENCODE: &percent_encoding::AsciiSet = &NON_ALPHANUMERIC
                .remove(b'-')
                .remove(b'.')
                .remove(b'_')
                .remove(b'~');
            utf8_percent_encode(s, ENCODE).to_string()
        } else {
            s.to_owned()
        }
    };
    let mut body = format!(
        "{HEADER}<ListVersionsResult xmlns=\"{NS}\"><Name>{}</Name><Prefix>{}</Prefix><KeyMarker>{}</KeyMarker><VersionIdMarker>{}</VersionIdMarker>",
        escape(name),
        escape(&encode(selection.prefix)),
        escape(&encode(selection.marker)),
        escape(selection.version)
    );
    if let Some((key, id)) = page.next {
        field(&mut body, "NextKeyMarker", &encode(key));
        field(&mut body, "NextVersionIdMarker", id);
    }
    body.push_str(&format!(
        "<MaxKeys>{}</MaxKeys><IsTruncated>{}</IsTruncated>",
        selection.limit,
        page.next.is_some()
    ));
    field(&mut body, "Delimiter", &encode(selection.delimiter));
    if selection.url {
        field(&mut body, "EncodingType", "url");
    }
    for (row, latest) in page.items {
        let tag = if row.deleted {
            "DeleteMarker"
        } else {
            "Version"
        };
        body.push_str(&format!("<{tag}><Key>{}</Key><VersionId>{}</VersionId><IsLatest>{latest}</IsLatest><LastModified>{}</LastModified>",escape(&encode(&row.key)),escape(&row.id),row.modified));
        if !row.deleted {
            field(&mut body, "ETag", &row.etag);
            field(&mut body, "Size", &row.size.to_string());
            field(&mut body, "StorageClass", &row.class);
        }
        body.push_str(&format!("</{tag}>"));
    }
    for prefix in page.prefixes {
        body.push_str(&format!(
            "<CommonPrefixes><Prefix>{}</Prefix></CommonPrefixes>",
            escape(&encode(prefix))
        ));
    }
    body.push_str("</ListVersionsResult>");
    Ok(xml(200, body))
}
