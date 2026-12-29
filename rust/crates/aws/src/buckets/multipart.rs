//! One transaction spans IAM admission, the bucket generation, upload and
//! version writes. The caller commits only a successful response.
use super::{
    Failure, HeaderMap, HeaderValue, Host, Input, Reply, Response,
    attributes::{self, multipart as saved},
    internal, selection_utf8, value, versions,
    xml::{HEADER, escape, xml},
};
use base64::{Engine, engine::general_purpose::STANDARD};
use md5::{Digest, Md5};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_core::{clock, id};
use tenka_sim_rules::buckets::{
    attributes::{self as attr, Algorithm},
    multipart::{
        self as rules, Operation, Query,
        checksum::{self, Plan},
    },
    versions::written,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

mod completion;
mod listing;
mod state;
#[cfg(test)]
mod tests;

const NS: &str = "http://s3.amazonaws.com/doc/2006-03-01/";
type Result<T> = std::result::Result<T, Failure>;

struct Upload {
    key: String,
    id: String,
    initiated: String,
    content_type: String,
    class: String,
    attributes: attributes::Attributes,
    plan: Option<Plan>,
}

struct Request<'a> {
    tx: &'a Transaction<'a>,
    host: &'a dyn Host,
    bucket: &'a str,
    key: &'a str,
    request: &'a Input,
    query: Query<'a>,
    extra: &'a mut HeaderMap,
}

pub(super) fn handle(
    tx: &Transaction<'_>,
    host: &dyn Host,
    bucket: &str,
    key: &str,
    request: &Input,
    params: &[(String, String)],
    extra: &mut HeaderMap,
) -> Result<Reply> {
    let mut request = Request {
        tx,
        host,
        bucket,
        key,
        request,
        query: Query(params),
        extra,
    };
    request.run()
}

fn set(headers: &mut HeaderMap, name: &'static str, text: &str) -> Result<()> {
    headers.insert(name, HeaderValue::from_str(text).map_err(|_| internal())?);
    Ok(())
}
fn field(body: &mut String, name: &str, text: &str) {
    body.push_str(&format!("<{name}>{}</{name}>", escape(text)));
}
fn result(tag: &str, body: String) -> Reply {
    xml(200, format!("{HEADER}<{tag} xmlns=\"{NS}\">{body}</{tag}>"))
}
fn valid_date(raw: &str) -> Result<()> {
    OffsetDateTime::parse(raw, &Rfc3339)
        .map(|_| ())
        .map_err(|_| internal())
}

impl Request<'_> {
    fn header(&self, key: &str) -> &str {
        std::str::from_utf8(value(self.request.headers(), key)).unwrap_or("\u{fffd}")
    }
    fn close(&mut self) {
        if self.request.version() == http::Version::HTTP_11 {
            self.extra
                .insert(http::header::CONNECTION, HeaderValue::from_static("close"));
        }
    }
    fn empty(&mut self, op: Operation) -> Result<()> {
        let len = self.request.body().len();
        if len > 1 {
            self.close();
        }
        rules::empty(op, len)
    }
    fn run(&mut self) -> Result<Reply> {
        use Operation::*;
        let op = self.query.operation(
            self.request.method().as_str(),
            self.key.is_empty(),
            selection_utf8(self.request, &["uploadId"]),
            self.request
                .headers()
                .keys()
                .any(|key| key.as_str().starts_with("if-")),
        )?;
        let region = rules::region(
            self.header("x-simulator-region"),
            self.header("authorization"),
        )?;
        let (actual, created): (String, String) = self
            .tx
            .query_row(
                "SELECT region,created FROM buckets WHERE name=?",
                [self.bucket],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )
            .optional()
            .map_err(|_| internal())?
            .ok_or_else(|| Failure::new("NoSuchBucket", "The specified bucket does not exist."))?;
        valid_date(&created)?;
        if actual != region {
            set(self.extra, "x-amz-bucket-region", &actual)?;
            return Err(Failure::new(
                "IllegalLocationConstraintException",
                "Use the bucket's region for multipart operations.",
            ));
        }
        if matches!(op, List | Parts | Abort) {
            self.empty(op)?;
        }
        match op {
            Create => self.create(),
            Part => self.part(),
            List => self.list_uploads(),
            Parts => self.list_parts(),
            Complete => self.complete(),
            Abort => {
                let upload = self.upload()?;
                self.remove(&upload.id)?;
                Ok(Response::builder().status(204).body(Vec::new()).unwrap())
            }
        }
    }
}
