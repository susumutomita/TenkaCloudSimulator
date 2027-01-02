//! Storage JSON and media requests under the authenticated GCP provider.
use crate::{NUMBER, OWNER, PROJECT};
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD, URL_SAFE_NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{ENVIRONMENT as ENV, storage::*};
use tenka_sim_wire::google_azure_json::{Protocol, Shape};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub mod source;

type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;
#[derive(Clone, Copy)]
/// HTTP code, Google's name of the reason, and the text for the reader.
struct Error(u16, &'static str, &'static str);
impl Error {
    fn because(self, text: &'static str) -> Self {
        Self(self.0, self.1, text)
    }
}
type Result<T> = std::result::Result<T, Error>;
const INVALID: Error = Error(
    400,
    "invalid",
    "The request is not valid, or uses a field that the simulator does not support.",
);
const DENIED: Error = Error(
    403,
    "forbidden",
    "The selected identity does not have access to this resource, or it may not exist.",
);
const MISSING: Error = Error(404, "notFound", "The requested resource was not found.");
const CONFLICT: Error = Error(409, "conflict", "The resource already exists or is in use.");
const QUOTA: Error = Error(
    429,
    "rateLimitExceeded",
    "The local limit of this exercise is reached.",
);
const INTERNAL: Error = Error(
    500,
    "internalError",
    "The local operation did not complete.",
);
const UNSERVED: Error = Error(
    501,
    "notImplemented",
    "The simulator does not serve this method.",
);
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}

fn json_reply(code: u16, value: Value) -> Reply {
    let reply = Response::builder().status(code);
    if code == 204 {
        return reply.body(vec![]).unwrap();
    }
    reply
        .header("content-type", "application/json; charset=utf-8")
        .body(value.to_string().into_bytes())
        .unwrap()
}

pub fn capabilities() -> Value {
    json!({
       "service":"Cloud Storage","project":PROJECT,"projectNumber":NUMBER,
       "endpoint":"/_simulator/providers/gcp","availability":"partial",
       "operations":["buckets.insert","buckets.list","buckets.get","buckets.delete",
                     "objects.insert","objects.list","objects.get","objects.patch","objects.delete","objects.copy","objects.rewrite"],
       "authorization":"Local configured project owner only",
       "uploadTypes":["media","multipart","resumable"],
       "unsupported":["Google credentials and IAM","nested field selection"]
    })
}

pub fn matches(path: &str) -> bool {
    [
        "/storage/v1/",
        "/upload/storage/v1/",
        "/download/storage/v1/",
    ]
    .iter()
    .any(|prefix| path.starts_with(prefix))
}

pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, req: &Input) -> Reply {
    let result = (|| -> Result<Reply> {
        if actor != OWNER || req.headers().contains_key("authorization") {
            return Err(DENIED);
        }
        let tx = db.transaction()?;
        let bound = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_storage_project_owners o
             JOIN gcp_storage_projects p ON p.environment=o.environment AND
             p.id=o.project
             WHERE o.environment=? AND o.project=? AND o.subject=? AND p.number=?)",
            [ENV, PROJECT.get(), actor, NUMBER.get()],
            |r| r.get::<_, bool>(0),
        )?;
        if !bound {
            return Err(DENIED);
        }
        let reply = serve(&tx, host, req)?;
        tx.commit()?;
        Ok(reply)
    })();
    result.unwrap_or_else(|Error(code, reason, text)| {
        let detail = json!({"domain":"global","reason":reason,"message":text});
        json_reply(
            code,
            json!({"error":{"code":code,"message":text,"errors":[detail]}}),
        )
    })
}

fn decoded(raw: &str) -> Result<String> {
    if raw.match_indices('%').any(|(i, _)| {
        !raw.as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
    }) {
        return Err(INVALID);
    }
    percent_encoding::percent_decode_str(raw)
        .decode_utf8()
        .map(|v| v.into_owned())
        .map_err(|_| INVALID)
}
#[derive(Default)]
struct Query(BTreeMap<String, String>);
impl Query {
    fn parse(req: &Input) -> Result<Self> {
        let raw = req.uri().query().unwrap_or_default();
        if raw.len() > 16384 || raw.contains(';') {
            return Err(INVALID);
        }
        decoded(raw)?;
        let mut q = Self::default();
        for (k, v) in form_urlencoded::parse(raw.as_bytes()) {
            let key = match k.as_ref() {
                "$alt" | "$fields" | "$prettyPrint" => k[1..].to_owned(),
                _ => k.into_owned(),
            };
            if q.0.insert(key, v.into_owned()).is_some() {
                return Err(INVALID);
            }
        }
        if q.0.get("fields").is_some_and(|s| !valid_fields(s)) {
            return Err(INVALID);
        }
        Ok(q)
    }
    // Keep stored documents (including replayable upload results) complete.
    // Filtering applies only to successful JSON responses.
    fn reply(&self, mut doc: Value) -> Reply {
        let selector = self.get("fields");
        if !matches!(selector, "" | "*")
            && let Some(obj) = doc.as_object_mut()
        {
            let names = selector
                .split(',')
                .collect::<std::collections::BTreeSet<_>>();
            obj.retain(|k, _| names.contains(k.as_str()));
        }
        if self.get("prettyPrint") == "true" {
            return Response::builder()
                .status(200)
                .header("content-type", "application/json; charset=utf-8")
                .body(serde_json::to_vec_pretty(&doc).unwrap())
                .unwrap();
        }
        json_reply(200, doc)
    }
    fn get(&self, name: &str) -> &str {
        self.0.get(name).map_or("", String::as_str)
    }
    fn allow(&self, keys: &[&str]) -> Result<()> {
        for (name, v) in &self.0 {
            if !(keys.contains(&name.as_str())
                || matches!(
                    (name.as_str(), v.as_str()),
                    ("alt", "json")
                        | ("projection", "" | "noAcl" | "full")
                        | ("prettyPrint", "" | "true" | "false")
                        | ("fields", _)
                ))
            {
                return Err(INVALID);
            }
        }
        Ok(())
    }
    fn number(&self, k: &str) -> Result<Option<i64>> {
        self.0
            .get(k)
            .map(|s| {
                s.parse::<i64>()
                    .ok()
                    .filter(|n| *n >= 0 && n.to_string() == *s)
                    .ok_or(INVALID)
            })
            .transpose()
    }
}

fn now(host: &dyn Host) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| INTERNAL)?
        .format(&Rfc3339)
        .map_err(|_| INTERNAL)
}

fn bucket(tx: &Transaction<'_>, name: &str) -> Result<Value> {
    if !bucket_name(name) {
        return Err(INVALID);
    }
    let (project, location, created): (String, String, String) = tx
        .query_row(
            "SELECT project,location,created FROM gcp_storage_buckets WHERE
             environment=? AND name=?",
            [ENV, name],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?
        .ok_or(MISSING)?;
    if project != PROJECT {
        return Err(DENIED);
    }
    Ok(
        json!({"kind":"storage#bucket","name":name,"id":name,"projectNumber":NUMBER,"location":location,"storageClass":"STANDARD","metageneration":"1","timeCreated":created,"updated":created}),
    )
}

fn create(tx: &Transaction<'_>, host: &dyn Host, data: &[u8], q: &Query) -> Result<Reply> {
    if data.len() > 65536 {
        return Err(INVALID);
    }
    let doc = Protocol::Google
        .object(
            data,
            "Bucket",
            &[
                ("name", Shape::Text),
                ("location", Shape::Text),
                ("storageClass", Shape::Text),
            ],
        )
        .map_err(|_| INVALID)?;
    if doc.as_object().ok_or(INVALID)?.values().any(Value::is_null) {
        return Err(INVALID);
    }
    let name = doc["name"].as_str().unwrap_or_default();
    if !bucket_name(name) {
        return Err(INVALID.because("Invalid or unsupported bucket name."));
    }
    if !matches!(
        doc["storageClass"].as_str().unwrap_or_default(),
        "" | "STANDARD"
    ) {
        return Err(INVALID.because("Only STANDARD storage is implemented."));
    }
    let location = match doc["location"]
        .as_str()
        .unwrap_or_default()
        .to_ascii_uppercase()
    {
        empty if empty.is_empty() => "US".to_string(),
        given => given,
    };
    if !matches!(
        location.as_str(),
        "US" | "EU" | "US-EAST1" | "US-WEST1" | "ASIA-NORTHEAST1" | "EUROPE-WEST1"
    ) {
        return Err(INVALID.because("Unsupported local bucket location."));
    }
    match bucket(tx, name) {
        Ok(_) => return Err(CONFLICT.because("The globally named bucket already exists.")),
        Err(Error(404, ..)) => {}
        Err(e) => return Err(e),
    }
    if tx.query_row(
        "SELECT count(*) FROM gcp_storage_buckets WHERE environment=?",
        [ENV],
        |r| r.get::<_, i64>(0),
    )? >= 100
    {
        return Err(QUOTA);
    }
    tx.execute(
        "INSERT INTO gcp_storage_buckets VALUES(?,?,?,?,?)",
        params![ENV, name, PROJECT, location, now(host)?],
    )?;
    Ok(q.reply(bucket(tx, name)?))
}

fn digests(bytes: &[u8]) -> (String, String) {
    use md5::{Digest, Md5};
    (
        STANDARD.encode(crate::message::crc32c(bytes).to_be_bytes()),
        STANDARD.encode(Md5::digest(bytes)),
    )
}

fn mime(value: &str) -> bool {
    value.len() <= 256
        && !value.contains(['\r', '\n'])
        && tenka_sim_wire::local::content_type(value).is_some()
}

struct Object {
    data: Vec<u8>,
    doc: Value,
    generation: i64,
    meta: i64,
}

fn load(tx: &Transaction<'_>, b: &str, name: &str) -> Result<Option<Object>> {
    let mut stmt=tx.prepare("SELECT
             length(data),data,content_type,metadata,generation,metageneration,crc32c,md5,created,updated
             FROM gcp_storage_objects WHERE environment=? AND bucket=? AND name=?")?;
    let mut rows = stmt.query([ENV, b, name])?;
    let Some(r) = rows.next()? else {
        return Ok(None);
    };
    if r.get::<_, i64>(0)? > 1 << 20 {
        return Err(INTERNAL);
    }
    let data = r.get::<_, Vec<u8>>(1)?;
    let ty = r.get::<_, String>(2)?;
    let raw = r.get::<_, String>(3)?;
    let generation = r.get::<_, i64>(4)?;
    let meta = r.get::<_, i64>(5)?;
    let revision = StoredRevision {
        generation,
        metageneration: meta,
        bytes: data.len(),
        content_type: &ty,
    };
    let (crc, md) = digests(&data);
    if !revision.valid(
        1 << 20,
        crc == r.get::<_, String>(6)? && md == r.get::<_, String>(7)?,
        mime(&ty),
    ) {
        return Err(INTERNAL);
    }
    let metadata = metadata(&raw).map_err(|_| INTERNAL)?;
    let tag = if meta == 1 {
        generation.to_string()
    } else {
        format!("{generation}/{meta}")
    };
    let doc = json!({
        "kind":"storage#object","id":format!("{b}/{name}/{generation}"),"name":name,"bucket":b,
        "generation":generation.to_string(),"metageneration":meta.to_string(),
        "etag":STANDARD_NO_PAD.encode(tag),"contentType":ty,"storageClass":"STANDARD",
        "size":data.len().to_string(),"crc32c":crc,"md5Hash":md,"metadata":metadata,
        "timeCreated":r.get::<_,String>(8)?,"updated":r.get::<_,String>(9)?
    });
    Ok(Some(Object {
        data,
        doc,
        generation,
        meta,
    }))
}

fn canonical_metadata(raw: &str) -> Result<String> {
    metadata(raw)?;
    Ok(raw
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

fn metadata(raw: &str) -> Result<BTreeMap<String, String>> {
    if raw.len() > 32768 {
        return Err(INVALID);
    }
    let wrapped = format!("{{\"metadata\":{raw}}}");
    let doc = Protocol::Protobuf
        .object(
            wrapped.as_bytes(),
            "Object",
            &[("metadata", Shape::Map(&Shape::Text))],
        )
        .map_err(|_| INVALID)?;
    let fields: BTreeMap<String, String> =
        serde_json::from_value(doc["metadata"].clone()).map_err(|_| INVALID)?;
    if !valid_metadata(fields.iter().map(|(k, v)| (k.as_str(), v.as_str()))) {
        return Err(INVALID.because(if fields.len() > 16 {
            "At most 16 custom metadata entries are supported."
        } else {
            "Invalid bounded custom metadata."
        }));
    }
    Ok(fields)
}

fn read(req: &Input, o: &Object) -> Result<Reply> {
    let tag = format!("\"{}\"", o.doc["etag"].as_str().ok_or(INTERNAL)?);
    let ranges = req
        .headers()
        .get_all("if-range")
        .iter()
        .map(|v| v.to_str().unwrap_or(""))
        .collect::<Vec<_>>();
    let range = req
        .headers()
        .get("range")
        .map(|v| v.to_str().map_err(|_| INVALID))
        .transpose()?
        .unwrap_or("");
    let mut res = Response::builder()
        .header("etag", &tag)
        .header("accept-ranges", "bytes")
        .header("content-disposition", "attachment")
        .header("content-security-policy", "default-src 'none'; sandbox")
        .header("x-content-type-options", "nosniff")
        .header(
            "content-type",
            o.doc["contentType"].as_str().ok_or(INTERNAL)?,
        )
        .header("x-goog-generation", o.generation)
        .header("x-goog-metageneration", o.meta)
        .header("x-goog-storage-class", "STANDARD")
        .header("x-goog-stored-content-length", o.data.len())
        .header(
            "x-goog-hash",
            format!(
                "crc32c={},md5={}",
                o.doc["crc32c"].as_str().ok_or(INTERNAL)?,
                o.doc["md5Hash"].as_str().ok_or(INTERNAL)?
            ),
        );
    let data = match media(&o.data, &tag, range, &ranges) {
        Ok(Media::Full(bytes)) => bytes,
        Ok(Media::Partial { first, bytes }) => {
            res = res.status(206).header(
                "content-range",
                format!("bytes {first}-{}/{}", first + bytes.len() - 1, o.data.len()),
            );
            bytes
        }
        Err(Refusal::RequestedRangeNotSatisfiable) => {
            return Response::builder()
                .status(416)
                .header("content-range", format!("bytes */{}", o.data.len()))
                .body(vec![])
                .map_err(|_| INTERNAL);
        }
        Err(_) => return Err(INVALID),
    };
    res.header("content-length", data.len())
        .body(data.to_vec())
        .map_err(|_| INTERNAL)
}

struct Piece<'a> {
    headers: Vec<(String, String)>,
    data: &'a [u8],
}

impl Piece<'_> {
    fn header(&self, name: &str) -> &str {
        self.headers
            .iter()
            .find(|(k, _)| k == name)
            .map_or("", |(_, v)| v)
    }
}

/// Split a multipart body. A line of the data that only begins like the
/// delimiter stays data, and only the headers of a part are read as text.
fn parts<'a>(body: &'a [u8], boundary: &[u8], most: usize) -> Result<Vec<Piece<'a>>> {
    let marker = [b"--", boundary].concat();
    let blanks = |bytes: &'a [u8]| {
        let n = bytes
            .iter()
            .take_while(|b| matches!(b, b' ' | b'\t'))
            .count();
        &bytes[n..]
    };
    // What comes before the first delimiter does not belong to a part.
    let mut lines = body.split_inclusive(|b| *b == b'\n');
    let mut at = 0;
    let eol: &[u8] = loop {
        let line = lines.next().ok_or(INVALID)?;
        at += line.len();
        match line.strip_prefix(marker.as_slice()).map(blanks) {
            Some(b"\r\n") => break b"\r\n",
            Some(b"\n") => break b"\n",
            _ => {}
        }
    };
    let mut rest = &body[at..];
    let mut found = vec![];
    loop {
        let mut headers: Vec<(String, String)> = vec![];
        loop {
            let end = rest.iter().position(|b| *b == b'\n').ok_or(INVALID)?;
            let line = std::str::from_utf8(&rest[..end]).map_err(|_| INVALID)?;
            let line = line.strip_suffix('\r').unwrap_or(line);
            rest = &rest[end + 1..];
            if line.is_empty() {
                break;
            }
            let (name, value) = line.split_once(':').ok_or(INVALID)?;
            headers.push((name.to_ascii_lowercase(), value.trim().to_owned()));
        }
        let after = |from: usize| {
            let tail = rest[from..].strip_prefix(marker.as_slice())?;
            (tail.is_empty() || tail.starts_with(b"--") || b" \t\r\n".contains(&tail[0]))
                .then_some(tail)
        };
        let (data, tail) = match after(0) {
            Some(tail) => (&rest[..0], tail),
            None => (0..rest.len())
                .filter(|i| rest[*i..].starts_with(eol))
                .find_map(|i| Some((&rest[..i], after(i + eol.len())?)))
                .ok_or(INVALID)?,
        };
        found.push(Piece { headers, data });
        if let Some(end) = tail.strip_prefix(b"--").map(blanks) {
            return if end.is_empty() || end.starts_with(eol) {
                Ok(found)
            } else {
                Err(INVALID)
            };
        }
        rest = blanks(tail).strip_prefix(eol).ok_or(INVALID)?;
        if found.len() == most {
            return Err(INVALID);
        }
    }
}

// The media part stays opaque.
fn multipart<'a>(body: &'a [u8], ty: &str) -> Result<(Value, &'a [u8], String)> {
    let (kind, params) = tenka_sim_wire::local::content_type(ty).ok_or(INVALID)?;
    let boundary = params
        .get("boundary")
        .filter(|b| kind == "multipart/related" && !b.is_empty())
        .ok_or(INVALID)?;
    let parts = parts(body, boundary, 2)?;
    let [document, media] = parts.as_slice() else {
        return Err(INVALID);
    };
    if parts
        .iter()
        .any(|p| !matches!(p.header("content-transfer-encoding"), "" | "binary"))
        || tenka_sim_wire::local::content_type(document.header("content-type"))
            .is_none_or(|(kind, _)| kind != "application/json")
    {
        return Err(INVALID);
    }
    if document.data.len() > 65536 {
        return Err(TOO_LARGE);
    }
    let content = match media.header("content-type") {
        "" => "application/octet-stream",
        content => content,
    };
    Ok((object_input(document.data)?, media.data, content.to_owned()))
}

fn object_input(raw: &[u8]) -> Result<Value> {
    use Shape::*;
    let doc = Protocol::Protobuf
        .object(
            raw,
            "Object",
            &[
                ("name", Text),
                ("bucket", Text),
                ("metadata", Map(&Text)),
                ("storageClass", Text),
                ("contentType", Text),
                ("md5Hash", Text),
                ("crc32c", Text),
            ],
        )
        .map_err(|_| INVALID)?;
    if doc.as_object().ok_or(INVALID)?.values().any(Value::is_null) {
        return Err(INVALID);
    }
    Ok(doc)
}

const TOO_LARGE: Error = Error(
    413,
    "uploadTooLarge",
    "The object is larger than the limit of the local store.",
);

fn header<'a>(req: &'a Input, key: &str) -> Result<&'a str> {
    let mut values = req.headers().get_all(key).iter();
    let first = values
        .next()
        .map(|v| v.to_str().map_err(|_| INVALID))
        .transpose()?;
    if values.next().is_some() {
        return Err(INVALID);
    }
    Ok(first.unwrap_or_default())
}

fn begin_upload(
    tx: &Transaction<'_>,
    host: &dyn Host,
    req: &Input,
    b: &str,
    q: &Query,
) -> Result<Reply> {
    if req.body().len() > 65536 {
        return Err(TOO_LARGE);
    }
    let mut input = if req.body().is_empty() {
        json!({})
    } else {
        object_input(req.body())?
    };
    if let Some(name) = q.0.get("name") {
        input["name"] = json!(name);
    }
    if input["contentType"].as_str().unwrap_or_default().is_empty() {
        let ty = header(req, "x-upload-content-type")?;
        input["contentType"] = json!(if ty.is_empty() {
            "application/octet-stream"
        } else {
            ty
        });
    }
    let name = input["name"].as_str().ok_or(INVALID)?;
    if !object_name(name)
        || !mime(input["contentType"].as_str().ok_or(INVALID)?)
        || input["storageClass"]
            .as_str()
            .is_some_and(|v| !matches!(v, "" | "STANDARD"))
        || q.number("ifMetagenerationMatch")? == Some(0)
    {
        return Err(INVALID);
    }
    if let Some(m) = input.get("metadata") {
        metadata(&m.to_string())?;
    }
    let total = match header(req, "x-upload-content-length")? {
        "" => -1,
        v => v.parse::<i64>().ok().filter(|n| *n >= 0).ok_or(INVALID)?,
    };
    if total > OBJECT_BYTES as i64 {
        return Err(TOO_LARGE);
    }
    preconditions(q, load(tx, b, name)?.as_ref())?;
    let mut conditions = json!({});
    for (key, field) in [
        ("ifGenerationMatch", "generation"),
        ("ifMetagenerationMatch", "metageneration"),
    ] {
        if let Some(v) = q.number(key)? {
            conditions[field] = json!(v);
        }
    }
    // Preserve the Go uploadRequest layout across a change of executable.
    let saved = json!({"Input":input,"Match":conditions,"Total":total}).to_string();
    let now = host.unix_millis() / 1000;
    tx.execute(
        "DELETE FROM gcp_storage_uploads WHERE environment=? AND created<=?",
        params![ENV, now - SESSION_SECONDS],
    )?;
    tx.execute(
        "DELETE FROM gcp_storage_uploads WHERE environment=? AND id IN
        (SELECT id FROM gcp_storage_uploads WHERE environment=? AND result<>'' ORDER BY created,id
         LIMIT max(0,(SELECT count(*) FROM gcp_storage_uploads WHERE environment=?)-?))",
        params![ENV, ENV, ENV, MAX_UPLOADS - 1],
    )?;
    let id = tenka_sim_core::id::random_text(host).map_err(|_| INTERNAL)?;
    if tx.execute("INSERT INTO gcp_storage_uploads(environment,id,bucket,subject,request,data,result,created)
                   SELECT ?,?,?,?,?,X'','',? WHERE (SELECT count(*) FROM gcp_storage_uploads WHERE environment=?)<?",
       params![ENV,id,b,OWNER,saved,now,ENV,MAX_UPLOADS])?!=1{return Err(QUOTA);}
    // Only the native loopback mount is supported. Never follow a forwarded origin.
    let authority = header(req, "host")?
        .parse::<http::uri::Authority>()
        .map_err(|_| INVALID)?;
    if authority.as_str().contains('@')
        || !matches!(authority.host(), "localhost" | "127.0.0.1" | "[::1]")
    {
        return Err(INVALID);
    }
    let mut link = form_urlencoded::Serializer::new(String::new());
    link.append_pair("uploadType", "resumable")
        .append_pair("upload_id", &id);
    for key in ["alt", "fields", "prettyPrint", "projection"] {
        if let Some(value) = q.0.get(key) {
            link.append_pair(key, value);
        }
    }
    Response::builder()
        .status(200)
        .header(
            "location",
            format!(
                "{}://{authority}/_simulator/providers/gcp/upload/storage/v1/b/{b}/o?{}",
                tenka_sim_wire::scheme(req),
                link.finish()
            ),
        )
        .header("x-guploader-uploadid", id)
        .header("content-length", 0)
        .body(vec![])
        .map_err(|_| INTERNAL)
}

fn upload_error(error: UploadError) -> Error {
    match error {
        UploadError::TooLarge => TOO_LARGE,
        UploadError::Invalid => INVALID,
    }
}

fn resume(tx: &Transaction<'_>, host: &dyn Host, req: &Input, b: &str, q: &Query) -> Result<Reply> {
    if !matches!(req.method().as_str(), "PUT" | "POST" | "DELETE") {
        return Err(Error(
            405,
            "methodNotAllowed",
            "This path does not take this HTTP method.",
        ));
    }
    q.allow(&["uploadType", "upload_id"])?;
    if q.get("uploadType") != "resumable" {
        return Err(INVALID);
    }
    let id = q.get("upload_id");
    let part =
        Part::parse(header(req, "content-range")?, req.body().len()).map_err(upload_error)?;
    let mut hashes = BTreeMap::new();
    for h in req.headers().get_all("x-goog-hash") {
        for pair in h.to_str().map_err(|_| INVALID)?.split(',') {
            let (kind, sum) = pair.trim().split_once('=').ok_or(INVALID)?;
            if !matches!(kind, "crc32c" | "md5")
                || sum.is_empty()
                || hashes.insert(kind, sum).is_some()
            {
                return Err(INVALID);
            }
        }
    }
    let mut extra = BTreeMap::new();
    for key in req.headers().keys() {
        if let Some(k) = key.as_str().strip_prefix("x-goog-meta-") {
            let values = req
                .headers()
                .get_all(key)
                .iter()
                .map(|v| v.to_str().map_err(|_| INVALID))
                .collect::<Result<Vec<_>>>()?;
            extra.insert(k, values.join(","));
        }
    }
    let (saved,mut bytes,result):(String,Vec<u8>,String)=tx.query_row(
         "SELECT request,data,result FROM gcp_storage_uploads WHERE environment=? AND id=? AND bucket=? AND subject=? AND created>?",
         params![ENV,id,b,OWNER,host.unix_millis()/1000-SESSION_SECONDS],
         |r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).optional()?.ok_or(MISSING)?;
    if req.method() == "DELETE" {
        if !result.is_empty() {
            return Err(INVALID);
        }
        if tx.execute(
            "DELETE FROM gcp_storage_uploads WHERE environment=? AND id=?",
            params![ENV, id],
        )? != 1
        {
            return Err(INTERNAL);
        }
        return Response::builder()
            .status(499)
            .header("content-length", 0)
            .body(vec![])
            .map_err(|_| INTERNAL);
    }
    if !result.is_empty() {
        let doc: Value = serde_json::from_str(&result).map_err(|_| INTERNAL)?;
        if extra.iter().any(|(k, v)| doc["metadata"][*k] != **v) {
            return Err(INVALID);
        }
        return Ok(q.reply(doc));
    }
    let saved: Value = serde_json::from_str(&saved).map_err(|_| INTERNAL)?;
    if !saved["Match"].as_object().is_some_and(|m| {
        m.keys()
            .all(|k| matches!(k.as_str(), "generation" | "metageneration"))
    }) {
        return Err(INTERNAL);
    }
    let declared = match saved["Total"].as_i64() {
        Some(-1) => None,
        Some(n) if (0..=OBJECT_BYTES as i64).contains(&n) => Some(n as u64),
        _ => return Err(INTERNAL),
    };
    if bytes.len() > OBJECT_BYTES {
        return Err(INTERNAL);
    }
    let (skip, done) = part
        .advance(bytes.len(), declared, !extra.is_empty())
        .map_err(upload_error)?;
    bytes.extend_from_slice(&req.body()[skip..]);
    if !done {
        if skip < req.body().len() {
            if tx.execute(
                "UPDATE gcp_storage_uploads SET data=? WHERE environment=? AND id=?",
                params![bytes, ENV, id],
            )? != 1
            {
                return Err(INTERNAL);
            }
            limits(tx, host)?;
        }
        let mut reply = Response::builder().status(308).header("content-length", 0);
        if !bytes.is_empty() {
            reply = reply.header("range", format!("bytes=0-{}", bytes.len() - 1));
        }
        return reply.body(vec![]).map_err(|_| INTERNAL);
    }
    let input = &saved["Input"];
    let name = input["name"].as_str().ok_or(INTERNAL)?;
    let content = input["contentType"].as_str().ok_or(INTERNAL)?;
    if !object_name(name) || !mime(content) {
        return Err(INTERNAL);
    }
    let mut conditions = Query::default();
    for (key, field) in [
        ("ifGenerationMatch", "generation"),
        ("ifMetagenerationMatch", "metageneration"),
    ] {
        if let Some(v) = saved["Match"].get(field) {
            conditions
                .0
                .insert(key.into(), v.as_i64().ok_or(INTERNAL)?.to_string());
        }
    }
    let mut fields = input.get("metadata").cloned().unwrap_or_else(|| json!({}));
    if !fields.is_object() {
        return Err(INTERNAL);
    }
    for (k, v) in extra {
        fields[k] = json!(v);
    }
    let (crc, md) = digests(&bytes);
    for (field, kind, sum) in [("md5Hash", "md5", &md), ("crc32c", "crc32c", &crc)] {
        if input.get(field).is_some_and(|v| v != "" && v != sum)
            || hashes.get(kind).is_some_and(|v| *v != sum)
        {
            return Err(INVALID);
        }
    }
    // Move the data out of the session before applying the shared byte quota.
    // Any failure (including a stale generation) rolls back both writes.
    if tx.execute(
        "UPDATE gcp_storage_uploads SET data=X'' WHERE environment=? AND id=?",
        params![ENV, id],
    )? != 1
    {
        return Err(INTERNAL);
    }
    let doc = write_object(
        tx,
        host,
        &conditions,
        b,
        name,
        Payload {
            bytes: &bytes,
            content,
            metadata: &fields.to_string(),
            crc: &crc,
            md: &md,
        },
    )?;
    if tx.execute(
        "UPDATE gcp_storage_uploads SET result=? WHERE environment=? AND id=?",
        params![doc.to_string(), ENV, id],
    )? != 1
    {
        return Err(INTERNAL);
    }
    Ok(q.reply(doc))
}

fn limits(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    let expired = host.unix_millis() / 1000 - SESSION_SECONDS;
    let full = tx.query_row(
        "SELECT count(*)>10000 OR
             coalesce(sum(length(data)+length(CAST(metadata AS BLOB))),0)+
             (SELECT coalesce(sum(length(data)),0) FROM gcp_storage_uploads WHERE
             environment=? AND created>?)>67108864
             FROM gcp_storage_objects WHERE environment=?",
        params![ENV, expired, ENV],
        |r| r.get::<_, bool>(0),
    )?;
    if full {
        return Err(QUOTA);
    }
    Ok(())
}

fn preconditions(q: &Query, o: Option<&Object>) -> Result<()> {
    if let Some(n) = q.number("generation")?
        && o.is_none_or(|item| item.generation != n)
    {
        return Err(MISSING);
    }
    check_version(
        o.map(|v| (v.generation, v.meta)),
        q.number("ifGenerationMatch")?,
        q.number("ifMetagenerationMatch")?,
    )
    .map_err(|_| {
        Error(
            412,
            "conditionNotMet",
            "The generation or metageneration condition is not met.",
        )
    })
}

fn upload(tx: &Transaction<'_>, host: &dyn Host, req: &Input, b: &str, q: &Query) -> Result<Reply> {
    q.allow(&[
        "name",
        "uploadType",
        "ifGenerationMatch",
        "ifMetagenerationMatch",
    ])?;
    if q.get("uploadType") == "resumable" {
        return begin_upload(tx, host, req, b, q);
    }
    let ty = req
        .headers()
        .get("content-type")
        .map(|v| v.to_str().map_err(|_| INVALID))
        .transpose()?
        .unwrap_or("application/octet-stream");
    if req.body().len() > (1 << 20) + 65536 {
        return Err(TOO_LARGE);
    }
    let (doc, bytes, content) = match q.get("uploadType") {
        "media" => (json!({}), req.body().as_slice(), ty.to_owned()),
        "multipart" => multipart(req.body(), ty)?,
        _ => return Err(UNSERVED),
    };
    let name =
        q.0.get("name")
            .map(String::as_str)
            .or_else(|| doc["name"].as_str())
            .ok_or(INVALID)?;
    if !object_name(name)
        || doc.get("bucket").is_some_and(|s| s != b)
        || doc.get("storageClass").is_some_and(|s| s != "STANDARD")
    {
        return Err(INVALID);
    }
    let content = doc["contentType"].as_str().unwrap_or(&content);
    if !mime(content) {
        return Err(INVALID);
    }
    if bytes.len() > 1 << 20 {
        return Err(TOO_LARGE);
    }
    let (crc, md) = digests(bytes);
    if doc.get("crc32c").is_some_and(|c| *c != crc)
        || doc.get("md5Hash").is_some_and(|s| *s != md)
        || req
            .headers()
            .get("content-md5")
            .is_some_and(|v| v != md.as_str())
    {
        return Err(INVALID);
    }
    let raw = doc
        .get("metadata")
        .map_or_else(|| "{}".into(), Value::to_string);
    let doc = write_object(
        tx,
        host,
        q,
        b,
        name,
        Payload {
            bytes,
            content,
            metadata: &raw,
            crc: &crc,
            md: &md,
        },
    )?;
    Ok(q.reply(doc))
}

struct Payload<'a> {
    bytes: &'a [u8],
    content: &'a str,
    metadata: &'a str,
    crc: &'a str,
    md: &'a str,
}

fn object_changes(body: &[u8], patch: bool) -> Result<Value> {
    use Shape::*;
    if body.len() > 65536 {
        return Err(TOO_LARGE);
    }
    if body.is_empty() {
        return Ok(json!({}));
    }
    // PATCH accepts null metadata entries, unlike copy. Derive the nullable
    // schema only, then validate the original bytes for exact keys and
    // duplicates before using any values.
    let shape: Value = if patch {
        serde_json::from_slice(body).map_err(|_| INVALID)?
    } else {
        Value::Null
    };
    let keys: Vec<_> = shape["metadata"]
        .as_object()
        .into_iter()
        .flat_map(|m| m.keys())
        .map(|k| (k.as_str(), Text))
        .collect();
    let metadata = if patch { Object(&keys) } else { Map(&Text) };
    let mut fields = vec![
        ("metadata", metadata),
        ("componentCount", Integer),
        ("owner", Object(&[("entity", Text), ("entityId", Text)])),
        (
            "customerEncryption",
            Object(&[("encryptionAlgorithm", Text), ("keySha256", Text)]),
        ),
    ];
    for key in [
        "name",
        "contentType",
        "storageClass",
        "md5Hash",
        "crc32c",
        "bucket",
        "etag",
        "generation",
        "hardDeleteTime",
        "id",
        "kind",
        "mediaLink",
        "metageneration",
        "restoreToken",
        "retentionExpirationTime",
        "selfLink",
        "size",
        "softDeleteTime",
        "timeCreated",
        "timeDeleted",
        "timeFinalized",
        "timeStorageClassUpdated",
        "updated",
        "cacheControl",
    ] {
        fields.push((key, Text));
    }
    let unsupported = [
        "acl",
        "contentDisposition",
        "contentEncoding",
        "contentLanguage",
        "contexts",
        "customTime",
        "eventBasedHold",
        "retention",
        "temporaryHold",
    ];
    fields.extend(unsupported.map(|key| (key, Text)));
    let doc = Protocol::Protobuf
        .object(body, "Object", &fields)
        .map_err(|_| INVALID)?;
    if unsupported.iter().any(|k| !doc[*k].is_null())
        || doc["cacheControl"]
            .as_str()
            .is_some_and(|s| patch || s != "no-store")
        || doc["storageClass"]
            .as_str()
            .is_some_and(|s| !matches!(s, "" | "STANDARD"))
    {
        return Err(INVALID);
    }
    Ok(doc)
}

fn copy_object(
    tx: &Transaction<'_>,
    host: &dyn Host,
    req: &Input,
    q: &Query,
    b: &str,
    route: [&str; 4],
) -> Result<Reply> {
    if req.method() != "POST" {
        return Err(Error(
            405,
            "methodNotAllowed",
            "This path does not take this HTTP method.",
        ));
    }
    let [from, operation, target, name] = route;
    let (from, target, name) = (decoded(from)?, decoded(target)?, decoded(name)?);
    if !object_name(&from) || !bucket_name(&target) || !object_name(&name) {
        return Err(INVALID);
    }
    q.allow(&[
        "sourceGeneration",
        "ifSourceGenerationMatch",
        "ifSourceMetagenerationMatch",
        "ifGenerationMatch",
        "ifMetagenerationMatch",
    ])?;
    let selected = q.number("sourceGeneration")?;
    let generation = q.number("ifSourceGenerationMatch")?;
    let meta = q.number("ifSourceMetagenerationMatch")?;
    q.number("ifGenerationMatch")?;
    if selected == Some(0) || meta == Some(0) || q.number("ifMetagenerationMatch")? == Some(0) {
        return Err(INVALID);
    }
    let doc = object_changes(req.body(), false)?;
    // A denial on either side takes precedence over a missing bucket.
    let src = bucket(tx, b);
    let dst = bucket(tx, &target);
    if let Err(Error(403, ..)) = dst {
        return Err(DENIED);
    }
    src?;
    dst?;
    let source = load(tx, b, &from)?.ok_or(MISSING)?;
    if selected.is_some_and(|n| n != source.generation) {
        return Err(MISSING);
    }
    check_version(Some((source.generation, source.meta)), generation, meta).map_err(|_| {
        Error(
            412,
            "conditionNotMet",
            "The generation or metageneration condition is not met.",
        )
    })?;
    let ty = doc["contentType"].as_str().filter(|s| !s.is_empty());
    let keep = ty.is_none() && doc["metadata"].is_null();
    let (content, raw) = if keep {
        (
            source.doc["contentType"].as_str().ok_or(INTERNAL)?,
            source.doc["metadata"].to_string(),
        )
    } else {
        (
            ty.unwrap_or("application/octet-stream"),
            if doc["metadata"].is_null() {
                "{}".into()
            } else {
                doc["metadata"].to_string()
            },
        )
    };
    if !mime(content) {
        return Err(INVALID);
    }
    // load verified both checksums against the snapshot, even for a self-copy.
    let resource = write_object(
        tx,
        host,
        q,
        &target,
        &name,
        Payload {
            bytes: &source.data,
            content,
            metadata: &raw,
            crc: source.doc["crc32c"].as_str().ok_or(INTERNAL)?,
            md: source.doc["md5Hash"].as_str().ok_or(INTERNAL)?,
        },
    )?;
    let size = source.data.len().to_string();
    Ok(q.reply(
        if operation == "rewriteTo" {
            json!({"kind":"storage#rewriteResponse","totalBytesRewritten":size,"objectSize":size,"done":true,"resource":resource})
        } else {
            resource
        },
    ))
}

fn write_object(
    tx: &Transaction<'_>,
    host: &dyn Host,
    q: &Query,
    b: &str,
    name: &str,
    payload: Payload<'_>,
) -> Result<Value> {
    let Payload {
        bytes,
        content,
        metadata,
        crc,
        md,
    } = payload;
    let raw = canonical_metadata(metadata)?;
    let old = load(tx, b, name)?;
    preconditions(q, old.as_ref())?;
    let generation = tx.query_row(
        "UPDATE gcp_storage_sequence SET next_generation=next_generation+1
             WHERE environment=? AND next_generation>=0 AND
             next_generation<9223372036854775807 RETURNING next_generation",
        [ENV],
        |r| r.get::<_, i64>(0),
    )?;
    let stamp = now(host)?;
    tx.execute("INSERT INTO
             gcp_storage_objects(environment,bucket,name,data,content_type,metadata,generation,metageneration,crc32c,md5,created,updated)
             VALUES(?,?,?,?,?,?,?,1,?,?,?,?) ON CONFLICT(environment,bucket,name)
             DO UPDATE SET
             data=excluded.data,content_type=excluded.content_type,metadata=excluded.metadata,generation=excluded.generation,
             metageneration=1,crc32c=excluded.crc32c,md5=excluded.md5,created=excluded.created,updated=excluded.updated",
 params![ENV,b,name,bytes,content,raw,generation,crc,md,stamp,stamp])?;
    limits(tx, host)?;
    Ok(load(tx, b, name)?.ok_or(INTERNAL)?.doc)
}

fn list(tx: &Transaction<'_>, q: &Query, b: Option<&str>) -> Result<Reply> {
    use sha2::{Digest, Sha256};
    if b.is_some() {
        q.allow(&["maxResults", "prefix", "pageToken", "delimiter", "versions"])?;
        if q.0
            .get("versions")
            .is_some_and(|v| !v.eq_ignore_ascii_case("true") && !v.eq_ignore_ascii_case("false"))
        {
            return Err(INVALID);
        }
    } else {
        q.allow(&["project", "maxResults", "prefix", "pageToken"])?;
    }
    let delimiter = q.get("delimiter");
    if !matches!(delimiter, "" | "/") {
        return Err(INVALID);
    }
    let limit = q.number("maxResults")?.unwrap_or(1000);
    let prefix = q.get("prefix");
    if !(1..=1000).contains(&limit) || prefix.len() > 1024 || prefix.contains(['\0', '\r', '\n']) {
        return Err(INVALID);
    }
    let (kind, scope, sql, owner) = if let Some(bucket) = b {
        (
            "objects",
            format!("{PROJECT}/{bucket}"),
            "SELECT name FROM gcp_storage_objects WHERE environment=? AND bucket=?",
            bucket,
        )
    } else {
        (
            "buckets",
            PROJECT.to_owned(),
            "SELECT name FROM gcp_storage_buckets WHERE environment=? AND project=?",
            PROJECT.get(),
        )
    };
    let actor = URL_SAFE_NO_PAD.encode(Sha256::digest(format!("{ENV}\0{OWNER}")));
    let mut page = json!({"Kind":kind,"Scope":scope,"Prefix":prefix,"Delimiter":delimiter,"Actor":actor,"Cursor":""});
    let mut after = String::new();
    if let Some(token) = q.0.get("pageToken").filter(|v| !v.is_empty()) {
        if token.len() > 8192 {
            return Err(INVALID);
        }
        let data = URL_SAFE_NO_PAD.decode(token).map_err(|_| INVALID)?;
        let mut saved = Protocol::Protobuf
            .object(
                &data,
                "page",
                &[
                    ("Kind", Shape::Text),
                    ("Scope", Shape::Text),
                    ("Actor", Shape::Text),
                    ("Prefix", Shape::Text),
                    ("Delimiter", Shape::Text),
                    ("Cursor", Shape::Text),
                ],
            )
            .map_err(|_| INVALID)?;
        after = saved["Cursor"].as_str().ok_or(INVALID)?.to_owned();
        saved["Cursor"] = json!("");
        if saved != page || after.is_empty() {
            return Err(INVALID);
        }
    }
    // A single prefix may span more rows than the page size. Ordered names
    // make its children contiguous; skip them before counting page entries.
    let mut stmt = tx.prepare(&format!(
        "{sql} AND name>? AND instr(name,?)=1 ORDER BY name"
    ))?;
    let mut rows = stmt.query(params![ENV, owner, after, prefix])?;
    let mut items = vec![];
    let mut prefixes = vec![];
    let mut doc = json!({"kind":format!("storage#{kind}")});
    while let Some(row) = rows.next()? {
        let name = row.get::<_, String>(0)?;
        let (key, group) = listing_key(&name, prefix, delimiter).ok_or(INTERNAL)?;
        if key <= after.as_str() {
            continue;
        }
        if items.len() + prefixes.len() == limit as usize {
            page["Cursor"] = json!(after);
            doc["nextPageToken"] = json!(URL_SAFE_NO_PAD.encode(page.to_string()));
            break;
        }
        if group {
            prefixes.push(json!(key));
        } else if let Some(bucket_name) = b {
            items.push(load(tx, bucket_name, key)?.ok_or(INTERNAL)?.doc);
        } else {
            items.push(bucket(tx, key)?);
        }
        after = key.to_owned();
    }
    if b.is_some() {
        doc["prefixes"] = Value::Array(prefixes);
    }
    doc["items"] = Value::Array(items);
    Ok(q.reply(doc))
}

fn patch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    changes: Value,
    b: &str,
    name: &str,
    q: &Query,
) -> Result<Reply> {
    let o = load(tx, b, name)?.ok_or(MISSING)?;
    preconditions(q, Some(&o))?;
    for field in ["name", "storageClass", "md5Hash", "crc32c"] {
        if changes.get(field).is_some_and(|v| v != &o.doc[field]) {
            return Err(INVALID);
        }
    }
    let ty = match changes.get("contentType") {
        Some(Value::Null) => "application/octet-stream",
        Some(v) => v.as_str().ok_or(INVALID)?,
        None => o.doc["contentType"].as_str().ok_or(INTERNAL)?,
    };
    if !mime(ty) {
        return Err(INVALID);
    }
    let mut fields = o.doc["metadata"].as_object().ok_or(INTERNAL)?.clone();
    if let Some(value) = changes.get("metadata") {
        if value.is_null() {
            fields.clear()
        } else {
            for (k, v) in value.as_object().ok_or(INVALID)? {
                if v.is_null() {
                    fields.remove(k);
                } else {
                    fields.insert(k.to_owned(), v.clone());
                }
            }
        }
    }
    let raw = Value::Object(fields).to_string();
    let raw = canonical_metadata(&raw)?;
    if tx.execute(
        "UPDATE gcp_storage_objects SET
             metadata=?,content_type=?,updated=?,metageneration=metageneration+1
             WHERE environment=? AND bucket=? AND name=? AND generation=? AND
             metageneration=? AND metageneration<9223372036854775807",
        params![raw, ty, now(host)?, ENV, b, name, o.generation, o.meta],
    )? != 1
    {
        return Err(INTERNAL);
    }
    limits(tx, host)?;
    Ok(q.reply(load(tx, b, name)?.ok_or(INTERNAL)?.doc))
}

fn serve(tx: &Transaction<'_>, host: &dyn Host, req: &Input) -> Result<Reply> {
    if req.headers().keys().any(|k| {
        k.as_str().starts_with("x-goog-encryption-")
            || matches!(
                k.as_str(),
                "x-goog-user-project"
                    | "x-http-method-override"
                    | "content-encoding"
                    | "if-match"
                    | "if-none-match"
            )
    }) {
        return Err(INVALID);
    }
    let q = Query::parse(req)?;
    let path = req.uri().path();
    let method = req.method().as_str();
    let session = path.starts_with("/upload/storage/v1/") && q.0.contains_key("upload_id");
    if (!session || method == "DELETE")
        && req
            .headers()
            .keys()
            .any(|k| k.as_str().starts_with("x-goog-meta-"))
    {
        return Err(INVALID);
    }
    if req.headers().contains_key("range") && (method != "GET" || q.get("alt") != "media") {
        return Err(INVALID);
    }
    if matches!(method, "PUT" | "PATCH")
        && path
            .strip_prefix("/storage/v1/b/")
            .is_some_and(|bucket| !bucket.is_empty() && !bucket.contains('/'))
    {
        return Err(UNSERVED.because(
            "The simulator does not serve changes of a bucket (buckets.patch and buckets.update).",
        ));
    }
    if !(matches!(method, "POST" | "PATCH") || session && method == "PUT") && !req.body().is_empty()
    {
        return Err(INVALID);
    }
    if q.0.contains_key("project") && q.get("project") != PROJECT {
        return Err(DENIED);
    }
    if path == "/storage/v1/b" {
        if q.get("project") != PROJECT {
            return Err(INVALID);
        }
        return match method {
            "POST" => {
                q.allow(&["project"])?;
                create(tx, host, req.body(), &q)
            }
            "GET" => list(tx, &q, None),
            _ => Err(UNSERVED),
        };
    }
    let tail = path
        .strip_prefix("/upload")
        .or_else(|| path.strip_prefix("/download"))
        .unwrap_or(path)
        .strip_prefix("/storage/v1/b/")
        .ok_or(MISSING)?;
    let (b, rest) = tail.split_once('/').unwrap_or((tail, ""));
    let b = decoded(b)?;
    if path.starts_with("/storage/")
        && let Some(tail) = rest.strip_prefix("o/")
        && let [from, op @ ("copyTo" | "rewriteTo"), "b", target, "o", name] =
            tail.split('/').collect::<Vec<_>>().as_slice()
    {
        return copy_object(tx, host, req, &q, &b, [from, op, target, name]);
    }
    let info = bucket(tx, &b)?;
    if path.starts_with("/upload/") {
        if session && rest == "o" {
            return resume(tx, host, req, &b, &q);
        }
        if method != "POST" || rest != "o" {
            return Err(UNSERVED);
        }
        return upload(tx, host, req, &b, &q);
    }
    if path.starts_with("/download/") && (method != "GET" || !rest.starts_with("o/")) {
        return Err(UNSERVED);
    }
    if rest.is_empty() {
        q.allow(&[])?;
        return match method {
            "GET" => Ok(q.reply(info)),
            "DELETE" => {
                if tx.query_row(
                    "SELECT EXISTS(SELECT 1 FROM gcp_storage_objects WHERE environment=?
             AND bucket=?)",
                    [ENV, &b],
                    |r| r.get::<_, bool>(0),
                )? {
                    return Err(CONFLICT.because("Bucket is not empty."));
                }
                tx.execute(
                    "DELETE FROM gcp_storage_buckets WHERE environment=? AND name=?",
                    [ENV, &b],
                )?;
                Ok(json_reply(204, Value::Null))
            }
            _ => Err(UNSERVED),
        };
    }
    if rest == "o" && method == "GET" {
        return list(tx, &q, Some(&b));
    }
    let raw = rest.strip_prefix("o/").ok_or(UNSERVED)?;
    if raw.contains('/') {
        return Err(UNSERVED);
    }
    let name = decoded(raw)?;
    if !object_name(&name) {
        return Err(INVALID);
    }
    q.allow(&[
        "generation",
        "ifGenerationMatch",
        "ifMetagenerationMatch",
        "alt",
    ])?;
    if q.number("ifMetagenerationMatch")? == Some(0)
        || q.number("generation")? == Some(0)
        || q.0
            .get("alt")
            .is_some_and(|v| !matches!(v.as_str(), "json" | "media"))
        || (method != "GET" && q.get("alt") == "media")
    {
        return Err(INVALID);
    }
    if method == "PATCH" {
        return patch(tx, host, object_changes(req.body(), true)?, &b, &name, &q);
    }
    let o = load(tx, &b, &name)?.ok_or(MISSING)?;
    preconditions(&q, Some(&o))?;
    match method {
        "GET" if q.get("alt") == "media" || path.starts_with("/download/") => read(req, &o),
        "GET" => Ok(q.reply(o.doc)),
        "DELETE" => {
            if tx.execute(
                "DELETE FROM gcp_storage_objects WHERE environment=? AND bucket=? AND
             name=? AND generation=?",
                params![ENV, b, name, o.generation],
            )? != 1
            {
                return Err(INTERNAL);
            }
            Ok(json_reply(204, Value::Null))
        }
        _ => Err(UNSERVED),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;
    use tenka_sim_core::Task;

    struct Clock;
    impl Host for Clock {
        fn unix_millis(&self) -> i64 {
            1_800_000_000_000
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
            bytes.fill(42);
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {}
    }

    fn storage_db() -> Connection {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        let tx = db.transaction().unwrap();
        crate::schema::bind(&tx, &Clock).unwrap();
        tx.commit().unwrap();
        db
    }

    #[test]
    fn media_keeps_lines_that_only_begin_like_the_delimiter() {
        let body = b"--b\r\nContent-Type: application/json\r\n\r\n{}\r\n--b\r\nContent-Type: text/plain; charset=\"utf-8\"\r\n\r\nx\r\n--b-suffix\r\ny\r\n--b--\r\n";
        let (_, data, content) = multipart(body, "multipart/related; boundary=\"b\"")
            .ok()
            .unwrap();
        assert_eq!(data, b"x\r\n--b-suffix\r\ny");
        assert_eq!(content, "text/plain; charset=\"utf-8\"");
        assert!(mime(&content) && mime("application/pdf; version=1.7"));
        assert!(!mime("text/plain; a=1; a=2") && !mime(""));
    }
    #[test]
    fn bucket_defaults_and_validation_follow_the_json_api() {
        let mut db = storage_db();
        let mut create = |body: Value, status: u16| {
            let req = Request::post(format!("/storage/v1/b?project={PROJECT}"))
                .body(body.to_string().into_bytes())
                .unwrap();
            let response = handle(&mut db, &Clock, OWNER.get(), &req);
            assert_eq!(response.status(), status);
            serde_json::from_slice::<Value>(response.body()).unwrap()
        };
        for (input, message) in [
            (json!({"name":"AB"}), "Invalid or unsupported bucket name."),
            (
                json!({"name":"local-bucket","storageClass":"COLDLINE"}),
                "Only STANDARD storage is implemented.",
            ),
            (
                json!({"name":"local-bucket","location":"other"}),
                "Unsupported local bucket location.",
            ),
        ] {
            assert_eq!(create(input, 400)["error"]["message"], message);
        }
        let bucket = create(
            json!({"name":"local-bucket","location":"","storageClass":""}),
            200,
        );
        assert_eq!(bucket["location"], "US");
        assert_eq!(bucket["storageClass"], "STANDARD");
        assert_eq!(
            create(json!({"name":"local-bucket"}), 409)["error"]["message"],
            "The globally named bucket already exists."
        );
        let europe = create(
            json!({"name":"region-bucket","location":"europe-west1"}),
            200,
        );
        assert_eq!(europe["location"], "EUROPE-WEST1");
        let request = Request::get("/storage/v1/b/local-bucket")
            .body(vec![])
            .unwrap();
        let response = handle(&mut db, &Clock, OWNER.get(), &request);
        assert_eq!(response.status(), 200);
        assert_eq!(
            serde_json::from_slice::<Value>(response.body()).unwrap(),
            bucket
        );
        let list = Request::get(format!("/storage/v1/b?project={PROJECT}&prefix=local-"))
            .body(vec![])
            .unwrap();
        let response = handle(&mut db, &Clock, OWNER.get(), &list);
        assert_eq!(response.status(), 200);
        assert_eq!(
            serde_json::from_slice::<Value>(response.body()).unwrap()["items"],
            json!([bucket])
        );
        for status in [204, 404] {
            let delete = Request::delete("/storage/v1/b/local-bucket")
                .body(vec![])
                .unwrap();
            let response = handle(&mut db, &Clock, OWNER.get(), &delete);
            assert_eq!(response.status(), status);
            if status == 204 {
                assert!(response.body().is_empty());
            }
        }
    }

    #[test]
    fn patch_round_trip_keeps_unselected_state_and_checks_versions() {
        let mut db = storage_db();
        let mut call = |request: Input, status: u16| {
            let response = handle(&mut db, &Clock, OWNER.get(), &request);
            assert_eq!(response.status(), status);
            serde_json::from_slice::<Value>(response.body()).unwrap()
        };
        call(
            Request::post(format!("/storage/v1/b?project={PROJECT}"))
                .body(br#"{"name":"patch-bucket"}"#.to_vec())
                .unwrap(),
            200,
        );
        let mut doc = call(
            Request::post("/upload/storage/v1/b/patch-bucket/o?uploadType=media&name=file")
                .body(b"bytes".to_vec())
                .unwrap(),
            200,
        );
        let path = "/storage/v1/b/patch-bucket/o/file";
        doc["metadata"] = json!({"A":"first","a":"second"});
        let update = format!("{path}?ifMetagenerationMatch=1&fields=metageneration");
        let selected = call(
            Request::patch(&update)
                .body(doc.to_string().into_bytes())
                .unwrap(),
            200,
        );
        assert_eq!(selected, json!({"metageneration":"2"}));
        call(
            Request::patch(&update)
                .body(br#"{"metadata":null}"#.to_vec())
                .unwrap(),
            412,
        );
        call(
            Request::patch(path)
                .body(br#"{"metadata":{"a":null,"a":"new"}}"#.to_vec())
                .unwrap(),
            400,
        );
        let too_many: serde_json::Map<_, _> = (0..17)
            .map(|n| (format!("tag{n}"), json!("local")))
            .collect();
        for (fields, message) in [
            (
                json!(too_many),
                "At most 16 custom metadata entries are supported.",
            ),
            (
                json!({"tag":"x".repeat(257)}),
                "Invalid bounded custom metadata.",
            ),
        ] {
            let refused = call(
                Request::patch(path)
                    .body(json!({"metadata":fields}).to_string().into_bytes())
                    .unwrap(),
                400,
            );
            assert_eq!(refused["error"]["message"], message);
        }
        let result = call(
            Request::patch(path)
                .body(br#"{"metadata":{"A":null}}"#.to_vec())
                .unwrap(),
            200,
        );
        assert_eq!(result["metadata"], json!({"a":"second"}));
        assert_eq!(result["generation"], doc["generation"]);
        assert_eq!(result["metageneration"], "3");
    }

    #[test]
    fn another_service_reads_and_writes_only_in_buckets_of_the_project() {
        use source::{Trouble, list_objects, read_object, write_text};
        let mut db = storage_db();
        let tx = db.transaction().unwrap();
        tx.execute(
            "INSERT INTO gcp_storage_projects VALUES(?,'other','2')",
            [ENV],
        )
        .unwrap();
        for (name, project) in [("ours", PROJECT.get()), ("theirs", "other")] {
            tx.execute(
                "INSERT INTO gcp_storage_buckets VALUES(?,?,?,'US','2026-01-01T00:00:00Z')",
                [ENV, name, project],
            )
            .unwrap();
        }
        let put = |bucket, name: &str, text: &[u8]| write_text(&tx, &Clock, bucket, name, text);
        for (name, text) in [("a/2", "two"), ("a/1", "one"), ("b", "no"), ("a/1", "ein")] {
            put("ours", name, text.as_bytes()).unwrap();
        }
        assert_eq!(
            list_objects(&tx, "ours", "a/").unwrap(),
            [("a/1".to_owned(), 3), ("a/2".to_owned(), 3)]
        );
        let read = read_object(&tx, "ours", "a/1", 3).unwrap();
        assert_eq!((&read.data[..], read.generation), (&b"ein"[..], 4));
        assert_eq!(read.content_type, "text/plain");
        assert_eq!(read.etag, "ffef75ef03094771fb011905bf579fdb");
        assert_eq!(read.updated, Clock.unix_nanos());
        let refused = [
            read_object(&tx, "ours", "a/1", 2).err(),
            read_object(&tx, "theirs", "a/1", 9).err(),
            list_objects(&tx, "theirs", "").err(),
            put("theirs", "a", b"").err(),
            put("ours", "..", b"").err(),
            put("ours", "long", &vec![b'a'; OBJECT_BYTES + 1]).err(),
        ];
        assert!(matches!(
            refused,
            [
                Some(Trouble::TooLarge),
                Some(Trouble::NoObject),
                Some(Trouble::NoBucket),
                Some(Trouble::NoBucket),
                Some(Trouble::Refused),
                Some(Trouble::Refused),
            ]
        ));
    }

    #[test]
    fn upload_retries_do_not_allocate_another_generation() {
        let mut db = storage_db();
        let create = Request::post(format!("/storage/v1/b?project={PROJECT}"))
            .body(br#"{"name":"upload-bucket"}"#.to_vec())
            .unwrap();
        assert_eq!(handle(&mut db, &Clock, OWNER.get(), &create).status(), 200);
        let start=Request::post("/upload/storage/v1/b/upload-bucket/o?uploadType=resumable&name=file&ifGenerationMatch=0")
            .header("host","127.0.0.1:4566").body(vec![]).unwrap();
        // Over TLS the client has to send the parts over TLS too.
        let mut secure = start.clone();
        *secure.uri_mut() = format!("https://127.0.0.1:4566{}", start.uri())
            .parse()
            .unwrap();
        let reply = handle(&mut db, &Clock, OWNER.get(), &secure);
        assert!(
            reply.headers()["location"]
                .to_str()
                .unwrap()
                .starts_with("https://127.0.0.1:4566/_simulator/providers/gcp/upload/")
        );
        db.execute("DELETE FROM gcp_storage_uploads", []).unwrap();
        let reply = handle(&mut db, &Clock, OWNER.get(), &start);
        let path = reply.headers()["location"]
            .to_str()
            .unwrap()
            .strip_prefix("http://127.0.0.1:4566/_simulator/providers/gcp")
            .unwrap();
        let put = |db: &mut Connection, span: &str, data: Vec<u8>| {
            let req = Request::put(path)
                .header("content-range", span)
                .body(data)
                .unwrap();
            handle(db, &Clock, OWNER.get(), &req)
        };
        let part = put(&mut db, "bytes 0-262143/*", vec![1; 256 << 10]);
        assert_eq!(part.status(), 308);
        assert_eq!(part.headers()["range"], "bytes=0-262143");
        let done = put(&mut db, "bytes 262144-262144/262145", vec![2]);
        assert_eq!(done.status(), 200);
        assert_eq!(put(&mut db, "bytes */*", vec![]).body(), done.body());
        let state:(i64,i64)=db.query_row("SELECT length(data),next_generation FROM gcp_storage_uploads JOIN gcp_storage_sequence USING(environment)",[],|r|Ok((r.get(0)?,r.get(1)?))).unwrap();
        assert_eq!(state, (0, 1));
        db.execute(
            "UPDATE gcp_storage_uploads SET created=created-?",
            [SESSION_SECONDS],
        )
        .unwrap();
        assert_eq!(put(&mut db, "bytes */*", vec![]).status(), 404);
    }

    #[test]
    fn copy_and_rewrite_preserve_snapshot_and_reject_stale_versions() {
        let mut db = storage_db();
        let mut post = |actor: &str, path: &str, body: &str, code: u16| {
            let req = Request::post(path).body(body.as_bytes().to_vec()).unwrap();
            let reply = handle(&mut db, &Clock, actor, &req);
            assert_eq!(reply.status(), code, "{path}");
            serde_json::from_slice::<Value>(reply.body()).unwrap()
        };
        for b in ["src-bucket", "dst-bucket"] {
            post(
                OWNER.get(),
                &format!("/storage/v1/b?project={PROJECT}"),
                &json!({"name":b}).to_string(),
                200,
            );
        }
        let src = post(
            OWNER.get(),
            "/upload/storage/v1/b/src-bucket/o?uploadType=media&name=a%2Fb",
            "bytes",
            200,
        );
        let copy = "/storage/v1/b/src-bucket/o/a%2Fb/copyTo/b/dst-bucket/o/c";
        post("other", copy, "{}", 403);
        post(OWNER.get(), copy, r#"{"metadata":{"k":"a","k":"b"}}"#, 400);
        post(
            OWNER.get(),
            &format!("{copy}?ifSourceGenerationMatch=0"),
            "{}",
            412,
        );
        let dest = post(
            OWNER.get(),
            &format!("{copy}?ifGenerationMatch=0"),
            r#"{"metadata":{"k":"v"}}"#,
            200,
        );
        assert_eq!(dest["generation"], "2");
        post(
            OWNER.get(),
            &format!("{copy}?ifGenerationMatch=0"),
            "{}",
            412,
        );
        let result = post(
            OWNER.get(),
            "/storage/v1/b/dst-bucket/o/c/rewriteTo/b/dst-bucket/o/c?ifSourceGenerationMatch=2&ifGenerationMatch=2",
            "{}",
            200,
        );
        assert_eq!(result["done"], true);
        assert_eq!(result["totalBytesRewritten"], "5");
        assert_eq!(result["resource"]["generation"], "3");
        assert_eq!(result["resource"]["metadata"]["k"], "v");
        assert_eq!(result["resource"]["md5Hash"], src["md5Hash"]);
    }
}
