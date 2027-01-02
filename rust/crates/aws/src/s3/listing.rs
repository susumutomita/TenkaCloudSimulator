//! Read the S3 current-object view. An object without history predates
//! storage classes and is STANDARD. Listing must not import that history.
use super::{Failure, Input, Reply, internal};
use percent_encoding::percent_decode_str;
use rusqlite::{OptionalExtension, Transaction};
use std::borrow::Cow;
use tenka_sim_rules::{
    buckets::listing::{Api, Object, Selection, check_class},
    store,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod cursor;
mod response;
#[cfg(test)]
mod tests;

fn current(tx: &Transaction<'_>, name: &str) -> Result<Vec<Object>, Failure> {
    let bucket = tx
        .query_row(
            "SELECT region,created FROM buckets WHERE name=?",
            [name],
            |r| {
                let _ = r.get_ref(0)?.as_bytes()?;
                r.get::<_, String>(1)
            },
        )
        .optional()
        .map_err(|_| internal())?;
    OffsetDateTime::parse(&store::bucket(bucket)?, &Rfc3339).map_err(|_| internal())?;
    let sql = "SELECT o.key,length(o.data),o.etag,o.modified,o.content_type,
        coalesce((SELECT v.storage_class FROM aws_s3_versions v
          WHERE v.bucket=o.bucket AND v.key=o.key ORDER BY v.seq DESC LIMIT 1),'STANDARD')
        FROM objects o WHERE o.bucket=? ORDER BY o.key";
    let mut stmt = tx.prepare(sql).map_err(|_| internal())?;
    let rows = stmt
        .query_map([name], |r| {
            let _ = r.get_ref(4)?.as_bytes()?;
            Ok(Object {
                key: r.get(0)?,
                size: r.get(1)?,
                etag: r.get(2)?,
                modified: r.get(3)?,
                class: r.get(5)?,
            })
        })
        .map_err(|_| internal())?;
    rows.map(|r| {
        let mut row = r.map_err(|_| internal())?;
        row.modified = OffsetDateTime::parse(&row.modified, &Rfc3339)
            .map_err(|_| internal())?
            .replace_nanosecond(0)
            .map_err(|_| internal())?
            .format(&Rfc3339)
            .map_err(|_| internal())?;
        check_class(&row.class)?;
        Ok(row)
    })
    .collect()
}

// Recover original octets only if form_urlencoded may have replaced invalid
// UTF-8. The shared parser has already discarded malformed pairs and rejected
// duplicates, including alternate percent-encoded spellings of a key.
fn octets<'a>(request: &Input, params: &'a [(String, String)], key: &str) -> Cow<'a, [u8]> {
    let Some((_, text)) = params.iter().find(|(k, _)| k == key) else {
        return Cow::Borrowed(b"");
    };
    if text.contains(char::REPLACEMENT_CHARACTER) {
        for pair in request.uri().query().unwrap_or_default().split('&') {
            if let Some((_, value)) = pair.split_once('=')
                && super::query(pair).first().is_some_and(|(k, _)| k == key)
            {
                return Cow::Owned(percent_decode_str(&value.replace('+', " ")).collect());
            }
        }
    }
    Cow::Borrowed(text.as_bytes())
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    name: &str,
    request: &Input,
    params: &[(String, String)],
) -> Result<Reply, Failure> {
    let api = Api::select(params)?;
    let rows = current(tx, name)?;
    let valid = |field| std::str::from_utf8(&octets(request, params, field)).is_ok();
    let start = octets(request, params, "start-after");
    let selection = Selection::parse(
        api,
        name,
        params,
        valid("prefix") && valid("delimiter"),
        valid("marker"),
        &start,
    )?;
    let page = selection.page(&rows, cursor::decode(selection.token))?;
    Ok(response::render(&selection, page))
}
