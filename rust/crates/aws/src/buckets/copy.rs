//! CopyObject reads both identities and the source in the destination transaction.
use super::objects::text;
use super::{
    Call, Failure, HeaderMap, Host, Reply, attributes, internal, rules, value, versions, xml,
};
use md5::{Digest, Md5};
use percent_encoding::percent_decode;
use rules::copy::{self as policy, Source};
use rusqlite::Transaction;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

fn fields(h: &HeaderMap, key: &str) -> Option<Vec<u8>> {
    let parts: Vec<_> = h.get_all(key).iter().map(|v| v.as_bytes()).collect();
    (!parts.is_empty()).then(|| parts.join(&b','))
}

pub(super) fn source(h: &HeaderMap) -> Result<Source, Failure> {
    let raw = fields(h, "x-amz-copy-source").ok_or_else(policy::invalid)?;
    let mut parts = raw
        .strip_prefix(b"/")
        .unwrap_or(&raw)
        .splitn(2, |&b| b == b'?');
    let decode = |s: &[u8]| -> Result<Vec<u8>, Failure> {
        if s.iter().enumerate().any(|(i, &c)| {
            c == b'%'
                && !s
                    .get(i + 1..i + 3)
                    .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
        }) {
            return Err(policy::invalid());
        }
        Ok(percent_decode(s).collect())
    };
    let path = decode(parts.next().unwrap_or_default())?;
    policy::check_path(&path)?;
    let path = std::str::from_utf8(&path).map_err(|_| policy::invalid())?;
    let version = parts
        .next()
        .map(|v| {
            let mut raw = v
                .strip_prefix(b"versionId=")
                .ok_or_else(policy::invalid)?
                .to_vec();
            for b in &mut raw {
                if *b == b'+' {
                    *b = b' '
                }
            }
            String::from_utf8(decode(&raw)?).map_err(|_| policy::invalid())
        })
        .transpose()?;
    policy::source(path, version)
}
fn conditions(h: &HeaderMap) -> Result<policy::Conditions, Failure> {
    let date = |name: &str| {
        let raw = text(h, name);
        (!raw.is_empty())
            .then(|| {
                xml::http_time(raw).ok_or_else(|| {
                    Failure::new("InvalidArgument", format!("{name} must be an HTTP date."))
                })
            })
            .transpose()
    };
    Ok(policy::Conditions {
        matches: fields(h, "x-amz-copy-source-if-match"),
        none: fields(h, "x-amz-copy-source-if-none-match"),
        modified: date("x-amz-copy-source-if-modified-since")?,
        unmodified: date("x-amz-copy-source-if-unmodified-since")?,
    })
}
impl Call<'_> {
    pub(super) fn copy(
        &mut self,
        tx: Transaction<'_>,
        host: &dyn Host,
        key: &str,
        source: Source,
    ) -> Result<Reply, Failure> {
        if !self.request.body().is_empty() {
            if self.request.body().len() > 1 {
                self.extra
                    .insert("connection", http::HeaderValue::from_static("close"));
            }
            return Err(Failure::new(
                "InvalidArgument",
                "CopyObject requires an empty body.",
            ));
        }
        let h = self.request.headers();
        let algorithm = policy::algorithm(text(h, "x-amz-checksum-algorithm"))?;
        let condition = conditions(h)?;
        let replacement = match value(h, "x-amz-metadata-directive") {
            b"" | b"COPY" => None,
            b"REPLACE" => {
                let meta = attributes::metadata(h)?;
                rules::versions::size(attributes::content_type(h).len(), 0)?;
                Some(meta)
            }
            _ => {
                return Err(Failure::new(
                    "InvalidArgument",
                    "Unknown metadata directive.",
                ));
            }
        };
        super::versioning::exists(&tx, self.name)?;
        let from = versions::get(&tx, &source.bucket, &source.key, &source.version)?;
        if from.marker {
            return Err(source.marker());
        }
        condition.check(
            &from.etag,
            OffsetDateTime::parse(&from.modified, &Rfc3339)
                .map_err(|_| internal())?
                .unix_timestamp(),
        )?;
        let class = text(h, "x-amz-storage-class");
        source.destination(self.name, key, replacement.is_some(), class)?;
        let content_type = if replacement.is_some() {
            attributes::content_type(h)
        } else {
            &from.content_type
        };
        let (attrs, checksum) =
            attributes::copy(&from.attributes, replacement, algorithm, &from.data)?;
        let etag = format!("\"{:x}\"", Md5::digest(&from.data));
        let v = versions::put(
            &tx,
            host,
            self.name,
            key,
            versions::Write {
                content_type,
                etag: &etag,
                class,
                if_match: text(h, "if-match"),
                if_none: text(h, "if-none-match"),
                attributes: &attrs,
                data: &from.data,
            },
        )?;
        let stamp = OffsetDateTime::parse(&v.modified, &Rfc3339)
            .map_err(|_| internal())?
            .replace_nanosecond(0)
            .map_err(|_| internal())?
            .format(&Rfc3339)
            .map_err(|_| internal())?;
        let mut reply = xml::xml(
            200,
            format!(
                "{}<CopyObjectResult xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><LastModified>{stamp}</LastModified><ETag>{}</ETag>{checksum}</CopyObjectResult>",
                xml::HEADER,
                xml::escape(&v.etag)
            ),
        );
        for (name, id) in [
            ("x-amz-version-id", v.id),
            ("x-amz-copy-source-version-id", from.id),
        ] {
            if !id.is_empty() {
                reply
                    .headers_mut()
                    .insert(name, id.parse().map_err(|_| internal())?);
            }
        }
        tx.commit().map_err(|_| internal())?;
        Ok(reply)
    }
}
