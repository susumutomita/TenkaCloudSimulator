//! Native S3 bucket versioning. The caller owns the enclosing IAM/SQLite
//! transaction, including the lazy import triggered by a version listing.
use super::{
    Failure, Input, Reply, internal,
    xml::{HEADER, escape, xml},
};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_rules::{
    buckets::versioning::{self as rules, Operation},
    store,
};

mod listing;
#[cfg(test)]
mod tests;

const NS: &str = "http://s3.amazonaws.com/doc/2006-03-01/";

// The wire format allows one scalar element per field, one S3 namespace on
// the root and no attributes or namespace declarations below the root.
fn parse(body: &[u8]) -> Option<(String, bool)> {
    let source = std::str::from_utf8(body).ok()?;
    if source.starts_with('\u{feff}') {
        return None;
    }
    if let Some(decl) = source
        .strip_prefix("<?xml")
        .and_then(|s| s.split_once("?>"))
        .map(|p| p.0)
    {
        let attrs: String = decl.chars().filter(|c| !c.is_ascii_whitespace()).collect();
        for (field, expected) in [("version", "1.0"), ("encoding", "UTF-8")] {
            if let Some((_, raw)) = attrs.split_once(&format!("{field}=")) {
                let quote = raw.chars().next()?;
                let (value, _) = raw.strip_prefix(quote)?.split_once(quote)?;
                if !value.eq_ignore_ascii_case(expected) {
                    return None;
                }
            }
        }
    }
    let doc = roxmltree::Document::parse(source).ok()?;
    if doc.descendants().any(|n| n.is_pi()) {
        return None;
    }
    let root = doc.root_element();
    if root.tag_name().name() != "VersioningConfiguration"
        || !matches!(root.tag_name().namespace(), None | Some("") | Some(NS))
        || root.attributes().len() != 0
        || root.namespaces().any(|ns| ns.name().is_some())
    {
        return None;
    }
    let mut status = None;
    let mut mfa = false;
    for child in root.children() {
        if child.is_comment() || (child.is_text() && child.text()?.trim().is_empty()) {
            continue;
        }
        if !child.is_element()
            || !matches!(child.tag_name().namespace(), None | Some("") | Some(NS))
            || child.children().any(|n| n.is_element())
            || source[child.range()].split_once('>')?.0.contains('=')
        {
            return None;
        }
        match child.tag_name().name() {
            "Status" if status.is_none() => {
                let text: String = child
                    .children()
                    .filter(|n| n.is_text())
                    .filter_map(|n| n.text())
                    .collect();
                status = Some(text.trim().to_owned());
            }
            "MfaDelete" if !mfa => mfa = true,
            _ => return None,
        }
    }
    Some((status.unwrap_or_default(), mfa))
}

fn status(request: &Input) -> Result<&'static str, Failure> {
    if request.body().len() > rules::BODY_LIMIT {
        return Err(Failure::new("MalformedXML", "Configuration exceeds 4 KiB."));
    }
    super::attributes::checksums(request.headers(), request.body())?;
    let (value, mfa) = parse(request.body()).ok_or_else(|| {
        Failure::new(
            "MalformedXML",
            "Expected a supported VersioningConfiguration.",
        )
    })?;
    rules::status(&value, mfa)
}

fn exists(tx: &Transaction<'_>, name: &str) -> Result<(), Failure> {
    let bucket = tx
        .query_row("SELECT 1 FROM buckets WHERE name=?", [name], |_| Ok(()))
        .optional()
        .map_err(|_| internal())?;
    Ok(store::bucket(bucket)?)
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    name: &str,
    request: &Input,
    params: &[(String, String)],
) -> Result<Reply, Failure> {
    let op = rules::operation(
        params.iter().any(|(key, _)| key == "versions"),
        request.method().as_str(),
    )?;
    let put = match op {
        Operation::List => return listing::list(tx, name, request, params),
        Operation::Get => None,
        Operation::Put => Some(status(request)?),
    };
    exists(tx, name)?;
    let state = tx
        .query_row(
            "SELECT status FROM aws_s3_config WHERE bucket=?",
            [name],
            |row| row.get::<_, String>(0),
        )
        .optional()
        .map_err(|_| internal())?
        .unwrap_or_default();
    if let Some(value) = put {
        tx.execute("INSERT INTO aws_s3_config(bucket,status) VALUES(?,?) ON CONFLICT(bucket) DO UPDATE SET status=excluded.status",[name,value]).map_err(|_|internal())?;
        return Ok(Reply::new(Vec::new()));
    }
    let mut body = format!("{HEADER}<VersioningConfiguration xmlns=\"{NS}\">");
    if !state.is_empty() {
        body.push_str(&format!("<Status>{}</Status>", escape(&state)));
    }
    body.push_str("</VersioningConfiguration>");
    Ok(xml(200, body))
}
