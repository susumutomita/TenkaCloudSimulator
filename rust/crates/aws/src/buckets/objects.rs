//! Request transaction and HTTP representation of an S3 object version.
use super::Authorization;
use super::{
    Call, Failure, HeaderMap, HeaderValue, Host, Reply, Response, attributes, internal, rules,
    value, versions,
};
use md5::{Digest, Md5};
use rules::objects;
use rusqlite::Transaction;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) fn text<'a>(h: &'a HeaderMap, key: &str) -> &'a str {
    std::str::from_utf8(value(h, key)).unwrap_or("\u{fffd}")
}
fn set(out: &mut HeaderMap, key: &'static str, data: &str) -> Result<(), Failure> {
    out.insert(key, HeaderValue::from_str(data).map_err(|_| internal())?);
    Ok(())
}
impl Call<'_> {
    pub(super) fn object(
        &mut self,
        tx: Transaction<'_>,
        host: &dyn Host,
        key: &str,
        keys: &[String],
        snapshot: &Authorization,
        source: Option<rules::copy::Source>,
    ) -> Result<Reply, Failure> {
        let method = self.request.method().as_str();
        let h = self.request.headers();
        let headers: Vec<_> = h
            .keys()
            .map(|k| (k.as_str(), value(h, k.as_str())))
            .collect();
        let class = text(h, "x-amz-storage-class");
        let class_ok = h.get_all("x-amz-storage-class").iter().count() == 1
            && matches!(class, "STANDARD" | "INTELLIGENT_TIERING")
            && super::valid_query(self.request.uri().query().unwrap_or_default());
        rules::request_options(
            &headers,
            keys,
            if source.is_some() { "COPY" } else { method },
            class_ok,
        )?;
        let id = objects::validate(
            method,
            self.name,
            key,
            &self.params,
            self.utf8,
            super::selection_utf8(self.request, &["versionId"]),
        )?;
        if let Some(from) = source {
            return self.copy(tx, host, key, from);
        }
        match method {
            "PUT" => {
                let meta = attributes::metadata(h)?;
                let data = self.request.body();
                if data.len() > tenka_sim_rules::store::MAX_OBJECT_BYTES {
                    return Err(Failure::new(
                        "EntityTooLarge",
                        "Object exceeds the 8 MiB simulator limit.",
                    ));
                }
                let mut reply = Response::new(Vec::new());
                let attrs = meta.finish(h, data, reply.headers_mut())?;
                let etag = format!("\"{:x}\"", Md5::digest(data));
                let v = versions::put_request(
                    &tx,
                    host,
                    self.name,
                    key,
                    versions::Write {
                        content_type: attributes::content_type(h),
                        etag: &etag,
                        class,
                        if_match: text(h, "if-match"),
                        if_none: text(h, "if-none-match"),
                        attributes: &attrs,
                        data,
                    },
                    self.request.extensions().get(),
                )?;
                tx.commit().map_err(|_| internal())?;
                set(reply.headers_mut(), "etag", &v.etag)?;
                if !v.id.is_empty() {
                    set(reply.headers_mut(), "x-amz-version-id", &v.id)?;
                }
                Ok(reply)
            }
            "GET" | "HEAD" => {
                let checksum = attributes::checksum_mode(h)?;
                let result = versions::get(&tx, self.name, key, id);
                if result.is_ok() {
                    tx.commit().map_err(|_| internal())?;
                }
                if result.as_ref().is_err_and(|e| e.code == "NoSuchKey")
                    || result.as_ref().is_ok_and(|v| v.marker && id.is_empty())
                {
                    let action = "s3:ListBucket";
                    let decision =
                        snapshot.decision(action, &format!("arn:aws:s3:::{}", self.name));
                    self.decision = Some(decision);
                    rules::authorize(decision, self.principal, action)?;
                }
                self.read(result?, !id.is_empty(), checksum)
            }
            "DELETE" => {
                let v = versions::delete_request(
                    &tx,
                    host,
                    self.name,
                    key,
                    id,
                    self.request.extensions().get(),
                )?;
                let header = (!v.id.is_empty())
                    .then(|| HeaderValue::from_str(&v.id))
                    .transpose()
                    .map_err(|_| internal())?;
                tx.commit().map_err(|_| internal())?;
                if let Some(header) = header {
                    self.extra.insert("x-amz-version-id", header);
                }
                if v.marker {
                    set(&mut self.extra, "x-amz-delete-marker", "true")?;
                }
                Ok(Response::builder().status(204).body(Vec::new()).unwrap())
            }
            _ => Err(Failure::new(
                "MethodNotAllowed",
                "Unsupported object method.",
            )),
        }
    }

    fn read(
        &mut self,
        v: versions::Version,
        explicit: bool,
        checksum: bool,
    ) -> Result<Reply, Failure> {
        let out = &mut self.extra;
        let h = self.request.headers();
        if !v.id.is_empty() {
            set(out, "x-amz-version-id", &v.id)?;
        }
        let modified = OffsetDateTime::parse(&v.modified, &Rfc3339).map_err(|_| internal())?;
        let seconds = u64::try_from(modified.unix_timestamp()).map_err(|_| internal())?;
        let date = std::time::UNIX_EPOCH + std::time::Duration::from_secs(seconds);
        if v.marker {
            set(out, "x-amz-delete-marker", "true")?;
            if explicit {
                set(out, "last-modified", &httpdate::fmt_http_date(date))?;
                return Err(Failure::new(
                    "MethodNotAllowed",
                    "The specified version is a delete marker.",
                ));
            }
            return Err(Failure::new(
                "NoSuchKey",
                "The current version is a delete marker.",
            ));
        }
        set(out, "etag", &v.etag)?;
        set(out, "last-modified", &httpdate::fmt_http_date(date))?;
        set(out, "accept-ranges", "bytes")?;
        if !v.class.is_empty() && v.class != "STANDARD" {
            set(out, "x-amz-storage-class", &v.class)?;
        }
        let fields: Vec<_> = h.get_all("if-match").iter().map(|x| x.as_bytes()).collect();
        use objects::Representation;
        let signed = !value(h, "authorization").is_empty();
        let when = |name| super::xml::http_time(text(h, name));
        let date = modified.unix_timestamp();
        let tags = (!fields.is_empty()).then(|| fields.join(&b','));
        let conditions = objects::Conditions {
            if_match: tags.as_deref(),
            none: value(h, "if-none-match"),
            range: text(h, "range"),
            unmodified_failed: when("if-unmodified-since").is_some_and(|t| t < date),
            unchanged: when("if-modified-since").is_some_and(|t| date <= t),
            if_range: text(h, "if-range"),
            same_date: when("if-range") == Some(date),
        };
        let (status, mut body) = match objects::select(conditions, &v.etag, v.data.len())? {
            Representation::Full => (200, v.data),
            Representation::Partial(r) => {
                set(
                    out,
                    "content-range",
                    &format!("bytes {}-{}/{}", r.start, r.end - 1, v.data.len()),
                )?;
                (206, v.data[r].to_vec())
            }
            Representation::PreconditionFailed => (412, Vec::new()),
            Representation::NotModified { keep_modified } => {
                if !keep_modified {
                    out.remove("last-modified");
                }
                (304, Vec::new())
            }
        };
        if matches!(status, 200 | 206) {
            set(out, "content-length", &body.len().to_string())?;
            if self.request.method() == "HEAD" {
                body.clear();
            }
        }
        if status != 304 {
            out.insert(
                "content-type",
                HeaderValue::from_bytes(&v.content_type).map_err(|_| internal())?,
            );
        }
        attributes::restore(&v.attributes, checksum, signed, status, out)?;
        Ok(Response::builder().status(status).body(body).unwrap())
    }
}
