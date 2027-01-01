//! Standalone Azure Blob REST operations, after host authentication.
use crate::OWNER;
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use hmac::{Hmac, KeyInit, Mac};
use http::{Request, Response, response::Builder};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2_blob::Sha256;
use std::{
    collections::BTreeMap,
    time::{Duration, UNIX_EPOCH},
};
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::azure::{ACCOUNT, CURSOR_BYTES, ENV, blob::*};
type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;
type Fields = BTreeMap<String, String>;
#[derive(Clone, Copy)]
struct Error(u16, &'static str);
type Result<T> = std::result::Result<T, Error>;
const HEADER: Error = Error(400, "InvalidHeaderValue");
const QUERY: Error = Error(400, "InvalidQueryParameterValue");
const DENIED: Error = Error(403, "AuthorizationPermissionMismatch");
const MISSING: Error = Error(404, "BlobNotFound");
const CONDITION: Error = Error(412, "ConditionNotMet");
const QUOTA: Error = Error(409, "SimulatorQuotaExceeded");
const INTERNAL: Error = Error(500, "InternalError");
const UNSERVED: Error = Error(501, "NotImplemented");
const VERSION: &str = "2023-11-03";
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}

fn failure(Error(status, code): Error, head: bool) -> Reply {
    let body = if head || status == 304 {
        vec![]
    } else {
        format!("<Error><Code>{code}</Code><Message>{code}</Message></Error>").into_bytes()
    };
    Response::builder()
        .status(status)
        .header("x-ms-error-code", code)
        .header("content-type", "application/xml")
        .body(body)
        .unwrap()
}

fn header<'a>(req: &'a Input, name: &str) -> Result<Option<&'a str>> {
    if req.headers().get_all(name).iter().count() > 1 {
        return Err(HEADER);
    }
    req.headers()
        .get(name)
        .map(|v| v.to_str().map_err(|_| HEADER))
        .transpose()
}

fn seconds(date: &str) -> Result<i64> {
    let time = httpdate::parse_http_date(date).map_err(|_| HEADER)?;
    Ok(match time.duration_since(UNIX_EPOCH) {
        Ok(d) => d.as_secs() as i64,
        Err(e) => -(e.duration().as_secs() as i64),
    })
}

fn conditions(req: &Input) -> Result<Conditions<'_>> {
    let c = Conditions {
        if_match: header(req, "if-match")?,
        if_none_match: header(req, "if-none-match")?,
        modified_since: header(req, "if-modified-since")?.map(seconds).transpose()?,
    };
    if c.if_match.is_some() as u8
        + c.if_none_match.is_some() as u8
        + c.modified_since.is_some() as u8
        > 1
    {
        return Err(HEADER);
    }
    for v in [c.if_match, c.if_none_match].into_iter().flatten() {
        if v != "*"
            && (v.len() > 128
                || v.len() < 2
                || !v.bytes().all(|b| (0x20..=0x7e).contains(&b))
                || !v.starts_with('"')
                || !v.ends_with('"')
                || v[1..v.len() - 1].contains([',', '"', '\\']))
        {
            return Err(HEADER);
        }
    }
    Ok(c)
}

fn md5(bytes: &[u8]) -> String {
    use md5::{Digest, Md5};
    STANDARD.encode(Md5::digest(bytes))
}

fn crc64(bytes: &[u8]) -> [u8; 8] {
    let mut crc = !0u64;
    for byte in bytes {
        crc ^= u64::from(*byte);
        for _ in 0..8 {
            crc = (crc >> 1) ^ if crc & 1 == 1 { 0x9a6c9329ac4bc9b5 } else { 0 };
        }
    }
    (!crc).to_le_bytes()
}
const STRUCTURED: &str = "2025-01-05";
const MARKER: &str = "XSM/1.0; properties=crc64";

// XSM 1.0 with one segment. The segment and message cover the same payload.
fn structured_body(data: &[u8]) -> Result<Vec<u8>> {
    if data.len() > 4 << 20 {
        return Err(Error(400, "OutOfRangeInput"));
    }
    let size = data.len() + 39;
    let mut wire = Vec::with_capacity(size);
    wire.push(1);
    wire.extend_from_slice(&(size as u64).to_le_bytes());
    wire.extend_from_slice(&[1, 0, 1, 0, 1, 0]);
    wire.extend_from_slice(&(data.len() as u64).to_le_bytes());
    wire.extend_from_slice(data);
    let digest = crc64(data);
    wire.extend_from_slice(&digest);
    wire.extend_from_slice(&digest);
    Ok(wire)
}

fn canonical(fields: &Fields) -> Result<String> {
    // Match encoding/json's HTML escaping for canonical stored metadata.
    let raw = serde_json::to_string(fields)
        .map_err(|_| INTERNAL)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e");
    if fields.len() > MAX_METADATA_FIELDS || raw.len() > MAX_METADATA_BYTES {
        return Err(Error(400, "MetadataTooLarge"));
    }
    if !stored_metadata(
        raw.len(),
        fields.iter().map(|(k, v)| (k.as_str(), v.as_str())),
    ) {
        return Err(Error(400, "InvalidMetadata"));
    }
    Ok(raw)
}

struct Entity {
    tag: String,
    date: String,
    fields: Fields,
}

impl Entity {
    fn new(host: &dyn Host, req: &Input) -> Result<Self> {
        let fields = req
            .headers()
            .iter()
            .filter_map(|(k, v)| {
                k.as_str().strip_prefix("x-ms-meta-").map(|name| {
                    v.to_str()
                        .map(|s| (name.to_owned(), s.to_owned()))
                        .map_err(|_| HEADER)
                })
            })
            .collect::<Result<Fields>>()?;
        let tag = format!("\"0x{}\"", random_hex::<16>(host).map_err(|_| INTERNAL)?);
        let millis = u64::try_from(host.unix_millis()).map_err(|_| INTERNAL)?;
        if millis >= 253402300800000 {
            return Err(INTERNAL);
        }
        let date = httpdate::fmt_http_date(UNIX_EPOCH + Duration::from_millis(millis));
        Ok(Self { tag, date, fields })
    }
    fn load(tag: String, date: String, raw: String) -> Result<Self> {
        if !stored_tag(&tag) || seconds(&date).is_err() || raw.len() > MAX_METADATA_BYTES {
            return Err(INTERNAL);
        }
        let fields = serde_json::from_str(&raw).map_err(|_| INTERNAL)?;
        if canonical(&fields).map_err(|_| INTERNAL)? != raw {
            return Err(INTERNAL);
        }
        Ok(Self { tag, date, fields })
    }
    fn response(&self) -> Builder {
        let mut b = Response::builder()
            .header("etag", &self.tag)
            .header("last-modified", &self.date);
        for (k, v) in &self.fields {
            b = b.header(format!("x-ms-meta-{k}"), v)
        }
        b
    }

    fn empty_blob_reply(&self, status: u16, sum: &str) -> Result<Reply> {
        let mut reply = self.response().status(status).header("content-md5", sum);
        if status == 304 {
            reply = reply.header("x-ms-error-code", "NotModified");
        }
        reply.body(vec![]).map_err(|_| INTERNAL)
    }
}

fn parent(tx: &Transaction<'_>, name: &str) -> Result<Option<Entity>> {
    let row = tx
        .query_row(
            "SELECT etag,modified,metadata FROM azure_blob_containers
             WHERE environment=? AND account=? AND name=?",
            [ENV, ACCOUNT, name],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?;
    row.map(|(t, d, m)| Entity::load(t, d, m)).transpose()
}

fn budget(tx: &Transaction<'_>) -> Result<()> {
    let full = tx.query_row(
        "SELECT count(*)>10000 OR
             coalesce(sum(length(body)+length(CAST(metadata AS
             BLOB))+length(CAST(name AS BLOB))+length(CAST(content_type AS
             BLOB))),0)+
             (SELECT coalesce(sum(length(CAST(name AS BLOB))+length(CAST(metadata
             AS BLOB))),0) FROM azure_blob_containers)>67108864
             FROM azure_blob_objects",
        [],
        |r| r.get::<_, bool>(0),
    )?;
    if full {
        return Err(QUOTA);
    }
    Ok(())
}

fn container(tx: &Transaction<'_>, host: &dyn Host, req: &Input, name: &str) -> Result<Reply> {
    let previous = parent(tx, name)?;
    let (entity, status) = if req.method() == "PUT" {
        if previous.is_some() {
            return Err(Error(409, "ContainerAlreadyExists"));
        }
        if tx.query_row(
            "SELECT count(*) FROM azure_blob_containers WHERE environment=? AND
             account=?",
            [ENV, ACCOUNT],
            |r| r.get::<_, i64>(0),
        )? >= 1000
        {
            return Err(QUOTA);
        }
        let e = Entity::new(host, req)?;
        tx.execute(
            "INSERT INTO azure_blob_containers VALUES(?,?,?,?,?,?)",
            params![ENV, ACCOUNT, name, e.tag, e.date, canonical(&e.fields)?],
        )?;
        budget(tx)?;
        (e, 201)
    } else {
        let e = previous.ok_or(Error(404, "ContainerNotFound"))?;
        match req.method().as_str() {
            "HEAD" => (e, 200),
            "DELETE" => {
                // Match the Go handler: remove the addressed container's children
                // and parent atomically. A failed parent removal rolls back both.
                tx.execute(
                    "DELETE FROM azure_blob_objects
                    WHERE environment=? AND account=? AND container=?",
                    [ENV, ACCOUNT, name],
                )?;
                if tx.execute(
                    "DELETE FROM azure_blob_containers
                    WHERE environment=? AND account=? AND name=?",
                    [ENV, ACCOUNT, name],
                )? != 1
                {
                    return Err(INTERNAL);
                }
                (e, 202)
            }
            _ => return Err(UNSERVED),
        }
    };
    entity
        .response()
        .status(status)
        .body(vec![])
        .map_err(|_| INTERNAL)
}

// The shared wire parser checks parameter syntax. Reject repeated names
// separately because its form mode does not check conflicting values.
fn content_type(value: &str) -> bool {
    if value.len() > 256
        || !value.bytes().all(|b| (0x20..=0x7e).contains(&b))
        || tenka_sim_wire::local::form_media_type(value.as_bytes()).is_none()
    {
        return false;
    }
    let mut quoted = false;
    let mut escaped = false;
    let mut parts = value.split(|c| {
        if escaped {
            escaped = false;
        } else if quoted && c == '\\' {
            escaped = true;
        } else if c == '"' {
            quoted = !quoted;
        }
        c == ';' && !quoted
    });
    let base = parts.next().unwrap_or_default().trim();
    let mut names = std::collections::BTreeSet::new();
    let token = |s: &str| {
        !s.is_empty()
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"!#$&^_.+-".contains(&b))
    };
    base.split_once('/')
        .is_some_and(|(a, b)| token(a) && token(b))
        && parts.all(|pair| {
            pair.trim().is_empty()
                || pair
                    .split_once('=')
                    .is_some_and(|(key, _)| names.insert(key.trim().to_ascii_lowercase()))
        })
}

fn put(tx: &Transaction<'_>, host: &dyn Host, req: &Input, c: &str, key: &str) -> Result<Reply> {
    if header(req, "x-ms-blob-type")? != Some("BlockBlob") {
        return Err(Error(400, "InvalidBlobType"));
    }
    let ty = header(req, "x-ms-blob-content-type")?
        .filter(|s| !s.is_empty())
        .or(header(req, "content-type")?.filter(|s| !s.is_empty()))
        .unwrap_or("application/octet-stream");
    if !content_type(ty) {
        return Err(HEADER);
    }
    if req.body().len() > 8 << 20 {
        return Err(Error(413, "RequestBodyTooLarge"));
    }
    let sum = md5(req.body());
    for name in ["content-md5", "x-ms-blob-content-md5"] {
        if header(req, name)?.is_some_and(|s| s != sum) {
            return Err(Error(400, "Md5Mismatch"));
        }
    }
    let e = Entity::new(host, req)?;
    let changed = tx.execute(
        "INSERT INTO azure_blob_objects VALUES(?,?,?,?,?,?,?,?,?,?)
             ON CONFLICT(environment,account,container,name) DO UPDATE SET
             body=excluded.body,etag=excluded.etag,
             modified=excluded.modified,metadata=excluded.metadata,content_type=excluded.content_type,md5=excluded.md5",
        params![ENV, ACCOUNT, c, key, req.body(), e.tag, e.date, canonical(&e.fields)?, ty, sum],
    )?;
    if changed != 1 {
        return Err(INTERNAL);
    }
    budget(tx)?;
    e.empty_blob_reply(201, &sum)
}

fn refusal(e: Refusal) -> Error {
    match e {
        Refusal::NotModified => Error(304, "NotModified"),
        Refusal::ConditionNotMet => CONDITION,
        Refusal::InvalidHeaderValue => HEADER,
        Refusal::InvalidRange => Error(416, "InvalidRange"),
        Refusal::OutOfRangeInput => Error(400, "OutOfRangeInput"),
    }
}

fn object(tx: &Transaction<'_>, host: &dyn Host, req: &Input, c: &str, key: &str) -> Result<Reply> {
    let cond = conditions(req)?;
    let h = Headers {
        range: header(req, "range")?,
        native_range: header(req, "x-ms-range")?,
        md5: header(req, "x-ms-range-get-content-md5")?,
        crc64: header(req, "x-ms-range-get-content-crc64")?,
    }
    .admit()
    .map_err(refusal)?;
    parent(tx, c)?.ok_or(Error(404, "ContainerNotFound"))?;
    let row = tx
        .query_row(
            "SELECT etag,modified,metadata,content_type,md5,length(body)
             FROM azure_blob_objects WHERE environment=? AND account=? AND
             container=? AND name=?",
            [ENV, ACCOUNT, c, key],
            |r| {
                Ok((
                    r.get(0)?,
                    r.get(1)?,
                    r.get(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, String>(4)?,
                    r.get::<_, i64>(5)?,
                ))
            },
        )
        .optional()?;
    let Some((tag, date, raw, ty, sum, len)) = row else {
        if req.method() != "PUT" {
            return Err(MISSING);
        }
        cond.check_write(None).map_err(refusal)?;
        return put(tx, host, req, c, key);
    };
    let e = Entity::load(tag, date, raw)?;
    if !stored_properties(key, &e.tag, &ty, len)
        || STANDARD.decode(&sum).map_or(true, |s| s.len() != 16)
    {
        return Err(INTERNAL);
    }
    if matches!(req.method().as_str(), "PUT" | "DELETE") {
        cond.check_write(Some(&e.tag)).map_err(refusal)?;
        if req.method() == "PUT" {
            return put(tx, host, req, c, key);
        }
        if tx.execute(
            "DELETE FROM azure_blob_objects WHERE environment=? AND account=? AND
             container=? AND name=? AND etag=?",
            [ENV, ACCOUNT, c, key, &e.tag],
        )? != 1
        {
            return Err(INTERNAL);
        }
        return e.empty_blob_reply(202, &sum);
    }
    let data = tx.query_row(
        "SELECT body FROM azure_blob_objects WHERE environment=? AND account=?
             AND container=? AND name=?",
        [ENV, ACCOUNT, c, key],
        |r| r.get::<_, Vec<u8>>(0),
    )?;
    if data.len() as i64 != len || md5(&data) != sum {
        return Err(INTERNAL);
    }
    // Only the authorized, integrity-checked revision may supply validators.
    let selected = match h.select(&data, &e.tag, seconds(&e.date)?, cond) {
        Ok(selected) => selected,
        Err(Refusal::NotModified) => return e.empty_blob_reply(304, &sum),
        Err(err) => return Err(refusal(err)),
    };
    let mut res = e
        .response()
        .header("x-ms-blob-type", "BlockBlob")
        .header("accept-ranges", "bytes")
        .header("content-type", ty)
        .header("content-disposition", "attachment")
        .header(
            "content-security-policy",
            "default-src 'none'; sandbox; frame-ancestors 'none'",
        )
        .header("x-content-type-options", "nosniff");
    let structured = header(req, "x-ms-version")? == Some(STRUCTURED);
    let bytes = match selected {
        Download::Full(body) => {
            if !structured {
                res = res.header("content-md5", sum);
            }
            body
        }
        Download::Partial {
            first,
            bytes,
            checksum,
        } => {
            res = res
                .status(206)
                .header(
                    "content-range",
                    format!("bytes {first}-{}/{len}", first + bytes.len() - 1),
                )
                .header("x-ms-blob-content-md5", sum);
            res = match checksum {
                Checksum::None => res,
                Checksum::Md5 => res.header("content-md5", md5(bytes)),
                Checksum::Crc64 => res.header("x-ms-content-crc64", STANDARD.encode(crc64(bytes))),
            };
            bytes
        }
    };
    if structured {
        let wire = structured_body(bytes)?;
        return res
            .header("x-ms-structured-body", MARKER)
            .header("x-ms-structured-content-length", bytes.len())
            .header("content-length", wire.len())
            .body(wire)
            .map_err(|_| INTERNAL);
    }
    res.header("content-length", bytes.len())
        .body(if req.method() == "HEAD" {
            vec![]
        } else {
            bytes.to_vec()
        })
        .map_err(|_| INTERNAL)
}

fn escape(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&#34;")
        .replace('\'', "&#39;")
}

fn decode(s: &str) -> Result<String> {
    if s.match_indices('%').any(|(i, _)| {
        !s.as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|b| b.iter().all(u8::is_ascii_hexdigit))
    }) {
        return Err(QUERY);
    }
    percent_encoding::percent_decode_str(s)
        .decode_utf8()
        .map(|v| v.into_owned())
        .map_err(|_| QUERY)
}

pub fn capabilities() -> Value {
    json!({
        "service":"Blob Storage","account":ACCOUNT,"endpoint":format!("/_simulator/providers/azure/{ACCOUNT}"),
        "apiVersion":VERSION,"availability":"partial",
        "operations":["CreateContainer","ListContainers","GetContainerProperties",
                      "PutBlob","GetBlob","GetBlobProperties","ListBlobs"],
        "authorization":"Local configured account owner only",
        "metadata":{"write":["CreateContainer","PutBlob"],"list":"include=metadata","replaceWithBody":true},
        "unsupported":["DeleteContainer","DeleteBlob","Set Blob Metadata","Azure credentials and SharedKey","SAS","block staging and commit","other accounts"]
    })
}

pub struct Account([u8; CURSOR_BYTES]);
impl Account {
    pub fn open(db: &Connection) -> std::result::Result<Self, &'static str> {
        let bytes = db
            .query_row(
                "SELECT cursor_key FROM azure_blob_accounts WHERE environment=? AND
             account=? AND owner=?",
                [ENV, ACCOUNT, OWNER.get()],
                |r| r.get::<_, Vec<u8>>(0),
            )
            .map_err(|_| "Azure Blob account binding unavailable")?;
        Ok(Self(
            bytes
                .try_into()
                .map_err(|_| "Azure Blob cursor binding invalid")?,
        ))
    }
    fn mac(&self, data: &[u8]) -> Result<Hmac<Sha256>> {
        let mut mac = Hmac::<Sha256>::new_from_slice(&self.0).map_err(|_| INTERNAL)?;
        mac.update(data);
        Ok(mac)
    }
    fn list(&self, tx: &Transaction<'_>, container: &str, q: &Fields) -> Result<Reply> {
        let get = |k: &str| q.get(k).map_or("", String::as_str);
        let limit = q
            .get("maxresults")
            .filter(|s| !s.is_empty())
            .map_or(Ok(1000), |s| s.parse::<i64>().map_err(|_| QUERY))?
            .min(1000);
        let prefix = get("prefix");
        if !matches!(get("include"), "" | "metadata") {
            return Err(Error(400, "UnsupportedQueryParameter"));
        }
        if limit < 1 || (!prefix.is_empty() && !blob_name(prefix)) || get("marker").len() > 16000 {
            return Err(QUERY);
        }
        let (kind, sql) = if container.is_empty() {
            (
                "Container",
                "SELECT name,etag,modified,metadata FROM azure_blob_containers WHERE
             environment=?1 AND account=?2 AND ?3=''",
            )
        } else {
            parent(tx, container)?.ok_or(Error(404, "ContainerNotFound"))?;
            (
                "Blob",
                "SELECT name,etag,modified,metadata,content_type,md5,length(body)
             FROM azure_blob_objects WHERE environment=?1 AND account=?2 AND
             container=?3",
            )
        };
        let mut scope = json!({"Environment":ENV,"Account":ACCOUNT,"Container":container,"Operation":format!("List{kind}s"),"Prefix":prefix,"After":""});
        let mut after = String::new();
        if let Some(token) = q.get("marker").filter(|s| !s.is_empty()) {
            let (raw, signature) = token.split_once('.').ok_or(QUERY)?;
            let data = URL_SAFE_NO_PAD.decode(raw).map_err(|_| QUERY)?;
            self.mac(&data)?
                .verify_slice(&URL_SAFE_NO_PAD.decode(signature).map_err(|_| QUERY)?)
                .map_err(|_| QUERY)?;
            let mut saved: Value = serde_json::from_slice(&data).map_err(|_| QUERY)?;
            after = saved["After"].as_str().ok_or(QUERY)?.to_owned();
            saved["After"] = json!("");
            if saved != scope {
                return Err(QUERY);
            }
        }
        let attribute = if container.is_empty() {
            String::new()
        } else {
            format!(" ContainerName=\"{container}\"")
        };
        let mut xml = format!(
            "<EnumerationResults ServiceEndpoint=\"/{ACCOUNT}/\"{attribute}><Prefix>{}</Prefix><MaxResults>{limit}</MaxResults><{kind}s>",
            escape(prefix)
        );
        let mut stmt = tx.prepare(&format!(
            "{sql} AND name>?4 AND instr(name,?5)=1 ORDER BY name LIMIT ?6"
        ))?;
        let mut rows = stmt.query(params![ENV, ACCOUNT, container, after, prefix, limit + 1])?;
        let mut next = String::new();
        let mut count = 0;
        while let Some(r) = rows.next()? {
            if count == limit {
                let bytes = scope.to_string();
                let sig = self.mac(bytes.as_bytes())?.finalize().into_bytes();
                next = format!(
                    "{}.{}",
                    URL_SAFE_NO_PAD.encode(bytes),
                    URL_SAFE_NO_PAD.encode(sig)
                );
                break;
            }
            let name = r.get::<_, String>(0)?;
            let entity = Entity::load(r.get(1)?, r.get(2)?, r.get(3)?)?;
            xml.push_str(&format!("<{kind}><Name>{}</Name><Properties><Last-Modified>{}</Last-Modified><Etag>{}</Etag>",escape(&name),escape(&entity.date),escape(&entity.tag)));
            if !container.is_empty() {
                let ty = r.get::<_, String>(4)?;
                let sum = r.get::<_, String>(5)?;
                let len = r.get::<_, i64>(6)?;
                if !stored_properties(&name, &entity.tag, &ty, len)
                    || STANDARD.decode(&sum).map_or(true, |v| v.len() != 16)
                {
                    return Err(INTERNAL);
                }
                xml.push_str(&format!("<Content-Length>{len}</Content-Length><Content-Type>{}</Content-Type><Content-MD5>{}</Content-MD5><BlobType>BlockBlob</BlobType>",escape(&ty),escape(&sum)));
            } else if !container_name(&name) {
                return Err(INTERNAL);
            }
            xml.push_str("</Properties>");
            if get("include") == "metadata" {
                xml.push_str("<Metadata>");
                for (k, v) in entity.fields {
                    xml.push_str(&format!("<{k}>{}</{k}>", escape(&v)))
                }
                xml.push_str("</Metadata>");
            }
            xml.push_str(&format!("</{kind}>"));
            scope["After"] = json!(name);
            count += 1;
        }
        xml.push_str(&format!(
            "</{kind}s><NextMarker>{next}</NextMarker></EnumerationResults>"
        ));
        if xml.len() > 16 << 20 {
            return Err(Error(413, "SimulatorResponseTooLarge"));
        }
        Response::builder()
            .header("content-type", "application/xml")
            .header("content-length", xml.len())
            .body(xml.into_bytes())
            .map_err(|_| INTERNAL)
    }
    fn serve(&self, tx: &Transaction<'_>, host: &dyn Host, req: &Input) -> Result<Reply> {
        let structured = match header(req, "x-ms-version")? {
            Some(VERSION) => false,
            Some(STRUCTURED) if header(req, "x-ms-structured-body")? == Some(MARKER) => true,
            _ => return Err(HEADER),
        };
        let mut path = req
            .uri()
            .path()
            .strip_prefix('/')
            .ok_or(QUERY)?
            .splitn(3, '/');
        if path.next() != Some(ACCOUNT) {
            return Err(DENIED);
        }
        let c = decode(path.next().unwrap_or(""))?;
        let key = path.next().map(decode).transpose()?;
        if (!c.is_empty() && !container_name(&c))
            || key.as_ref().is_some_and(|k| c.is_empty() || !blob_name(k))
        {
            return Err(Error(400, "InvalidResourceName"));
        }
        let verb = req.method().as_str();
        let read = key.is_some() && verb == "GET";
        if structured
            && (!read
                || req.headers().contains_key("x-ms-range-get-content-crc64")
                || req.headers().contains_key("x-ms-range-get-content-md5"))
        {
            return Err(HEADER);
        }
        if header(req, "content-encoding")?.is_some_and(|s| !s.is_empty()) {
            return Err(Error(400, "UnsupportedHeader"));
        }
        let put = key.is_some() && verb == "PUT";
        if !put && !req.body().is_empty() {
            return Err(HEADER);
        }
        for name in req.headers().keys() {
            let name = name.as_str();
            if !name.starts_with("x-ms-")
                && !name.starts_with("if-")
                && !matches!(name, "range" | "content-md5")
            {
                continue;
            }
            header(req, name)?;
            let allowed = match name {
                "x-ms-structured-body" => structured,
                "x-ms-version" | "x-ms-date" | "x-ms-client-request-id" => true,
                "range"
                | "x-ms-range"
                | "x-ms-range-get-content-md5"
                | "x-ms-range-get-content-crc64" => read,
                "if-modified-since" => read || (key.is_some() && verb == "HEAD"),
                "if-match" | "if-none-match" => key.is_some(),
                "content-md5"
                | "x-ms-blob-content-md5"
                | "x-ms-blob-type"
                | "x-ms-blob-content-type" => put,
                _ => verb == "PUT" && name.starts_with("x-ms-meta-"),
            };
            if !allowed {
                return Err(Error(400, "UnsupportedHeader"));
            }
        }
        let raw = req.uri().query().unwrap_or("");
        if raw.len() > 16384 || raw.contains(';') {
            return Err(QUERY);
        }
        decode(raw)?;
        let mut q = Fields::new();
        for (k, v) in form_urlencoded::parse(raw.as_bytes()) {
            if q.insert(k.into_owned(), v.into_owned()).is_some() {
                return Err(QUERY);
            }
        }
        if let Some(t) = q.remove("timeout")
            && !matches!(t.parse::<u8>(), Ok(1..=30))
        {
            return Err(QUERY);
        }
        let list = q.get("comp").is_some_and(|s| s == "list");
        if !c.is_empty() && key.is_none() && q.remove("restype").as_deref() != Some("container") {
            return Err(UNSERVED);
        }
        if list && key.is_none() && verb == "GET" {
            if q.keys().any(|s| {
                !matches!(
                    s.as_str(),
                    "comp" | "include" | "maxresults" | "prefix" | "marker"
                )
            }) {
                return Err(QUERY);
            }
            return self.list(tx, &c, &q);
        }
        if !q.is_empty() || c.is_empty() {
            return Err(UNSERVED);
        }
        match key {
            Some(name) if matches!(verb, "PUT" | "GET" | "HEAD" | "DELETE") => {
                object(tx, host, req, &c, &name)
            }
            None if matches!(verb, "PUT" | "HEAD" | "DELETE") => container(tx, host, req, &c),
            _ => Err(UNSERVED),
        }
    }
    pub fn handle(&self, db: &mut Connection, host: &dyn Host, actor: &str, req: &Input) -> Reply {
        let result = (|| -> Result<Reply> {
            if actor != OWNER {
                return Err(DENIED);
            }
            if req.headers().contains_key("authorization") {
                return Err(Error(403, "AuthenticationFailed"));
            }
            let tx = db.transaction()?;
            let bound = Self::open(&tx).map_err(|_| INTERNAL)?;
            if !constant_time_eq::constant_time_eq(&self.0, &bound.0) {
                return Err(INTERNAL);
            }
            let id = header(req, "x-ms-client-request-id")?.unwrap_or_default();
            if id.len() > 1024 || !id.bytes().all(|b| (0x20..=0x7e).contains(&b)) {
                return Err(HEADER);
            }
            let mut reply = self.serve(&tx, host, req)?;
            if !id.is_empty() {
                reply.headers_mut().insert(
                    "x-ms-client-request-id",
                    req.headers()["x-ms-client-request-id"].clone(),
                );
            }
            tx.commit()?;
            Ok(reply)
        })();
        let mut reply = result.unwrap_or_else(|e| failure(e, req.method() == "HEAD"));
        let version = if header(req, "x-ms-version").ok().flatten() == Some(STRUCTURED)
            && (reply.status().is_success() || reply.status() == 304)
        {
            STRUCTURED
        } else {
            VERSION
        };
        reply
            .headers_mut()
            .insert("x-ms-version", http::HeaderValue::from_static(version));
        reply
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn conditional_replies_keep_the_revision_without_media() {
        let entity = Entity {
            tag: "\"0x0123456789abcdef0123456789abcdef\"".into(),
            date: "Mon, 02 Jan 2023 00:00:00 GMT".into(),
            fields: Fields::from([("label".into(), "new & retained".into())]),
        };
        let sum = md5(b"body");
        for status in [201, 304, 202] {
            let reply = entity.empty_blob_reply(status, &sum).ok().unwrap();
            assert_eq!(reply.status(), status);
            assert!(reply.body().is_empty());
            let headers = reply.headers();
            assert_eq!(headers["etag"], entity.tag);
            assert_eq!(headers["last-modified"], entity.date);
            assert_eq!(headers["x-ms-meta-label"], "new & retained");
            assert_eq!(headers["content-md5"], sum);
            assert_eq!(headers.contains_key("x-ms-error-code"), status == 304);
        }
        assert!(content_type("text/plain; charset=utf-8; note=\"a;b\""));
        for bad in [
            "text",
            "text/plain; broken",
            "text/plain; charset=utf-8; CHARSET=ascii",
        ] {
            assert!(!content_type(bad));
        }
    }
}
