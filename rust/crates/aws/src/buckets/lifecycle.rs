//! Native S3 lifecycle configuration. Request transactions are owned by the
//! bucket dispatcher. The periodic sweep is independent of HTTP access.
use super::{Connection, Failure, Host, Input, Reply, attributes, internal, value, versions, xml};
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::id;
use tenka_sim_rules::{
    buckets::lifecycle::{self as rules, Operation, Rule},
    store,
};

mod document;
mod lexical;
mod sweep;
pub use sweep::{expire_objects, expire_until};
#[cfg(test)]
mod tests;

fn read(raw: &str) -> Result<Vec<Rule>, Failure> {
    let data = tenka_sim_core::policy::normalize_json(raw.as_bytes());
    serde_json::from_slice::<Option<Vec<Rule>>>(&data)
        .map(Option::unwrap_or_default)
        .map_err(|_| internal())
}

fn decode(host: &dyn Host, request: &Input) -> Result<String, Failure> {
    let body = request.body();
    if body.len() > rules::BODY_LIMIT {
        return Err(Failure::new(
            "MalformedXML",
            "Lifecycle configuration exceeds 64 KiB.",
        ));
    }
    let headers = request.headers();
    attributes::checksums(headers, body)?;
    rules::checksum(|name| value(headers, name))?;
    let mut entries = document::parse(body).ok_or_else(rules::malformed)?;
    rules::validate(&mut entries, || {
        id::random_hex::<16>(host).map_err(|_| internal())
    })?;
    Ok(crate::parameters::wire::encode(&entries))
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    request: &Input,
    params: &[(String, String)],
) -> Result<Reply, Failure> {
    let operation = rules::operation(bucket, request.method().as_str(), params)?;
    let config = if matches!(operation, Operation::Put) {
        Some(decode(host, request)?)
    } else {
        None
    };
    let sql = "SELECT coalesce(c.status,'') FROM buckets b
        LEFT JOIN aws_s3_config c ON c.bucket=b.name WHERE b.name=?";
    let row = tx
        .query_row(sql, [bucket], |r| r.get::<_, String>(0))
        .optional()
        .map_err(|_| internal())?;
    store::bucket(row)?;
    match operation {
        Operation::Get => {
            let raw = tx
                .query_row(
                    "SELECT lifecycle FROM aws_s3_config WHERE bucket=?",
                    [bucket],
                    |r| r.get::<_, Option<String>>(0),
                )
                .optional()
                .map_err(|_| internal())?
                .flatten()
                .ok_or_else(|| {
                    Failure::new(
                        "NoSuchLifecycleConfiguration",
                        "The lifecycle configuration does not exist",
                    )
                })?;
            Ok(document::render(&read(&raw)?))
        }
        Operation::Put => {
            let sql = "INSERT INTO aws_s3_config(bucket,status,lifecycle) VALUES(?,'',?)
                ON CONFLICT(bucket) DO UPDATE SET lifecycle=excluded.lifecycle";
            tx.execute(sql, (bucket, config.ok_or_else(internal)?))
                .map_err(|_| internal())?;
            Ok(Reply::new(Vec::new()))
        }
        Operation::Delete => {
            tx.execute(
                "UPDATE aws_s3_config SET lifecycle=NULL WHERE bucket=?",
                [bucket],
            )
            .map_err(|_| internal())?;
            Ok(http::Response::builder()
                .status(204)
                .body(Vec::new())
                .unwrap())
        }
    }
}
