//! The JSON API of Cloud Storage under the authenticated provider of Google
//! Cloud. A request runs in one transaction.
use crate::{NUMBER, OWNER, PROJECT, rest};
use http::{Request, Response};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Value, json};
use std::{borrow::Cow, collections::BTreeMap};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::{ENVIRONMENT as ENV, storage::*};

mod buckets;
mod change;
mod download;
mod multipart;
mod objects;
mod session;
mod source;
mod strict;
mod upload;
pub use source::{
    Served, Unread, Unwritten, list_project_objects, read_project_object, serve_project_object,
    write_project_text,
};

type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;

/// Why a request has no result.
#[derive(Debug)]
enum Fault {
    Refused(Refusal),
    /// The state or the host failed. The caller sees no detail.
    State(String),
}
type Result<T = ()> = std::result::Result<T, Fault>;

impl From<Refusal> for Fault {
    fn from(refusal: Refusal) -> Self {
        Self::Refused(refusal)
    }
}
impl From<rusqlite::Error> for Fault {
    fn from(error: rusqlite::Error) -> Self {
        Self::State(error.to_string())
    }
}
impl From<serde_json::Error> for Fault {
    fn from(error: serde_json::Error) -> Self {
        Self::State(error.to_string())
    }
}
impl From<http::Error> for Fault {
    fn from(error: http::Error) -> Self {
        Self::State(error.to_string())
    }
}
impl From<String> for Fault {
    fn from(error: String) -> Self {
        Self::State(error)
    }
}
impl From<&str> for Fault {
    fn from(error: &str) -> Self {
        Self::State(error.into())
    }
}

/// Changes a table in exactly one row.
fn one(changed: rusqlite::Result<usize>) -> Result {
    match changed? {
        1 => Ok(()),
        _ => Err("a change did not find its row".into()),
    }
}

/// What a request works with.
struct Call<'a> {
    tx: &'a Transaction<'a>,
    host: &'a dyn Host,
    actor: &'a str,
}

impl Call<'_> {
    fn now(&self) -> String {
        crate::moment::shortest(self.host.unix_nanos())
    }

    /// Only the owner of the project may act.
    fn permit(&self, permission: &str) -> Result {
        if self.actor == OWNER {
            Ok(())
        } else {
            Err(denied(permission).into())
        }
    }
}

pub fn capabilities() -> Value {
    json!({
        "service": "Cloud Storage", "project": PROJECT, "projectNumber": NUMBER,
        "endpoint": "/_simulator/providers/gcp",
        "operations": ["buckets.insert", "buckets.list", "buckets.get", "buckets.delete",
            "objects.insert", "objects.list", "objects.get", "objects.patch", "objects.copy",
            "objects.rewrite", "objects.delete"],
        "authorization": "Local configured project owner only; not Google IAM",
        "unsupported": ["Google credentials/OAuth", "ACLs and IAM policies", "changes of buckets",
            "objects.update, compose and move", "batch requests", "cloud project provisioning"]
    })
}

pub fn matches(path: &str) -> bool {
    matches!(path, "/storage" | "/batch/storage/v1")
        || ["/storage/", "/upload/storage/", "/download/storage/"]
            .iter()
            .any(|prefix| path.starts_with(prefix))
}

/// Everything but 204 and the answers of an upload in parts has a JSON body.
fn answer(code: u16, document: &Value) -> Result<Reply> {
    let text = rest::go_json(document)? + "\n";
    Ok(Response::builder()
        .status(code)
        .header("content-type", "application/json; charset=utf-8")
        .body(text.into_bytes())?)
}

fn refused(host: &dyn Host, fault: Fault) -> Result<Reply> {
    let Refusal {
        code,
        reason,
        message,
    } = match fault {
        Fault::Refused(refusal) => refusal,
        Fault::State(detail) => {
            host.log(&format!("Cloud Storage: {detail}"));
            Refusal {
                code: 500,
                reason: "internalError",
                message: "The local Storage state operation failed.".into(),
            }
        }
    };
    let detail = json!({"domain": "global", "reason": reason, "message": message});
    answer(
        code,
        &json!({"error": {"code": code, "message": message, "errors": [detail]}}),
    )
}

pub fn handle(db: &mut Connection, host: &dyn Host, actor: &str, request: &Input) -> Reply {
    let result = (|| {
        let tx = db.transaction()?;
        let call = Call {
            tx: &tx,
            host,
            actor,
        };
        let reply = serve(&call, request)?;
        tx.commit()?;
        Ok(reply)
    })();
    let mut reply = result
        .or_else(|fault| refused(host, fault))
        .expect("fixed headers");
    // No answer may run as a page of the simulator.
    reply.headers_mut().insert(
        http::header::CONTENT_SECURITY_POLICY,
        http::HeaderValue::from_static("default-src 'none'; sandbox"),
    );
    reply
}

/// The first value of a header, empty when it was not sent.
fn header<'a>(request: &'a Input, name: &str) -> Cow<'a, str> {
    request
        .headers()
        .get(name)
        .map_or(Cow::Borrowed(""), |v| String::from_utf8_lossy(v.as_bytes()))
}

/// All values of a header.
fn headers(request: &Input, name: &str) -> Option<String> {
    let values: Vec<_> = request
        .headers()
        .get_all(name)
        .iter()
        .map(|v| String::from_utf8_lossy(v.as_bytes()))
        .collect();
    (!values.is_empty()).then(|| values.join(","))
}

/// The metadata in the X-Goog-Meta-KEY headers. Their keys are "always added to
/// the object's metadata using lowercase characters":
/// https://docs.cloud.google.com/storage/docs/json_api/v1/parameters#xgoogmeta
fn metadata_headers(request: &Input) -> BTreeMap<String, String> {
    request
        .headers()
        .keys()
        .filter_map(|name| {
            let key = name.as_str().strip_prefix("x-goog-meta-")?;
            Some((key.to_owned(), headers(request, name.as_str())?))
        })
        .collect()
}

/// The body, when it is within a limit.
fn body(request: &Input, most: usize) -> Result<&[u8]> {
    if request.body().len() > most {
        return Err(too_large().into());
    }
    Ok(request.body())
}
/// The most bytes of a JSON body.
const DOCUMENT: usize = 64 << 10;

/// A percent-encoded part of a URL. Text that is not UTF-8 gets a NUL, which no
/// name or prefix may hold.
fn decoded(raw: &str) -> Option<String> {
    let bytes = raw.as_bytes();
    let complete = raw.match_indices('%').all(|(i, _)| {
        bytes
            .get(i + 1..i + 3)
            .is_some_and(|hex| hex.iter().all(u8::is_ascii_hexdigit))
    });
    complete.then(|| {
        let bytes = percent_encoding::percent_decode_str(raw).collect();
        String::from_utf8(bytes)
            .unwrap_or_else(|e| format!("{}\0", String::from_utf8_lossy(e.as_bytes())))
    })
}

struct Query(BTreeMap<String, String>);

impl Query {
    fn parse(raw: &str) -> Result<Self> {
        let malformed = || invalid("Malformed query encoding.");
        let repeated = || invalid("Repeated query parameters are not supported.");
        let mut all = BTreeMap::new();
        for pair in raw.split('&').filter(|pair| !pair.is_empty()) {
            let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
            let text = |raw: &str| decoded(&raw.replace('+', " ")).ok_or_else(malformed);
            if pair.contains(';') {
                return Err(malformed().into());
            }
            all.entry(text(name)?)
                .or_insert_with(Vec::new)
                .push(text(value)?);
        }
        let mut out = BTreeMap::new();
        for (name, mut values) in all {
            let (Some(value), true) = (values.pop(), values.is_empty()) else {
                return Err(repeated().into());
            };
            // Every method has these, with and without the dollar sign.
            let name = match name.as_str() {
                "$alt" | "$fields" | "$prettyPrint" => name[1..].to_owned(),
                _ => name,
            };
            if out.insert(name, value).is_some() {
                return Err(repeated().into());
            }
        }
        Ok(Self(out))
    }

    fn has(&self, name: &str) -> bool {
        self.0.contains_key(name)
    }

    fn get(&self, name: &str) -> &str {
        self.0.get(name).map_or("", String::as_str)
    }

    /// Refuses parameters that the method does not have, and values of the common
    /// ones that the simulator cannot follow.
    fn allow(&self, names: &[&str]) -> Result {
        const COMMON: &[&str] = &["alt", "fields", "prettyPrint", "projection"];
        if let Some(name) = self
            .0
            .keys()
            .find(|name| !COMMON.contains(&name.as_str()) && !names.contains(&name.as_str()))
        {
            let name = crate::message::quoted(name, 64);
            return Err(invalid(format!("Unsupported query parameter: {name}")).into());
        }
        if self.has("alt") && self.get("alt") != "json" {
            return Err(invalid("Unsupported alt: this method answers alt=json, and only objects.get answers alt=media.").into());
        }
        // Objects have no access control lists, so there is none to add.
        if !matches!(self.get("projection"), "" | "noAcl" | "full") {
            return Err(invalid("projection must be noAcl or full.").into());
        }
        if !matches!(self.get("prettyPrint"), "" | "true" | "false") {
            return Err(invalid("prettyPrint must be true or false.").into());
        }
        if self.has("fields") && !fields(self.get("fields")) {
            return Err(invalid("fields must be * or the names of members of the response separated by commas. Selection inside a member is not supported.").into());
        }
        Ok(())
    }

    fn generation(&self, name: &str, least: i64) -> Result<Option<i64>> {
        let Some(text) = self.0.get(name) else {
            return Ok(None);
        };
        match text.parse::<i64>() {
            Ok(n) if n >= least && n.to_string() == *text => Ok(Some(n)),
            _ => Err(invalid(format!(
                "{name} must be a canonical integer of at least {least}."
            ))
            .into()),
        }
    }

    /// The conditions if{of}GenerationMatch and if{of}MetagenerationMatch.
    fn condition(&self, of: &str) -> Result<Condition> {
        Ok(Condition {
            generation: self.generation(&format!("if{of}GenerationMatch"), 0)?,
            metageneration: self.generation(&format!("if{of}MetagenerationMatch"), 1)?,
        })
    }

    /// The members of a result that the request asks for.
    fn reply(&self, mut document: Value) -> Result<Reply> {
        let chosen = self.get("fields");
        if !matches!(chosen, "" | "*")
            && let Some(members) = document.as_object_mut()
        {
            members.retain(|name, _| chosen.split(',').any(|field| field == name));
        }
        let mut reply = answer(200, &document)?;
        if self.get("prettyPrint") == "true" {
            let mut text = serde_json::to_vec_pretty(&document)?;
            text.push(b'\n');
            *reply.body_mut() = text;
        }
        Ok(reply)
    }
}

fn nothing() -> Result<Reply> {
    Ok(Response::builder().status(204).body(vec![])?)
}

/// What the named parts of a bucket are for. They are refused.
fn part_of_bucket(name: &str) -> Option<&'static str> {
    Some(match name {
        "acl" => "access control lists of buckets",
        "defaultObjectAcl" => "default access control lists of objects",
        "iam" => "IAM policies of buckets. Access follows the owner of the project",
        "notificationConfigs" => "Pub/Sub notifications of buckets",
        "lockRetentionPolicy" => "retention policies",
        "folders" => "folders",
        "managedFolders" => "managed folders",
        "anywhereCaches" => "Anywhere Cache",
        "storageLayout" => "the storage layout of buckets",
        "restore" => "soft delete and restore",
        "relocate" => "bucket relocation",
        "operations" => "long-running operations of buckets",
        _ => return None,
    })
}

fn part_of_object(name: &str) -> &'static str {
    match name {
        "acl" => "access control lists of objects",
        "iam" => "IAM policies of objects",
        "compose" => "objects.compose",
        "moveTo" => "objects.move. Use objects.rewrite and objects.delete",
        "restore" => "soft delete and restore",
        _ => "this part of an object. Encode slashes inside the object-name segment",
    }
}

#[derive(Clone, Copy, PartialEq)]
enum Door {
    Api,
    Upload,
    Download,
}

fn serve(call: &Call, request: &Input) -> Result<Reply> {
    let sent = |name: &str| !header(request, name).is_empty();
    if sent("content-encoding") || sent("if-match") || sent("if-none-match") {
        return Err(
            invalid("Content encodings and HTTP ETag conditions are outside this subset.").into(),
        );
    }
    if request.headers().keys().any(|name| {
        let name = name.as_str();
        name.starts_with("x-goog-encryption-")
            || matches!(name, "x-goog-user-project" | "x-http-method-override")
    }) {
        return Err(invalid(
            "Customer encryption, requester-pays and method overrides are unsupported.",
        )
        .into());
    }
    let mut query = Query::parse(request.uri().query().unwrap_or_default())?;
    // A slash separates parts of the path before the one segment of an object
    // name is decoded. /o/foo/acl/entity is no object, and an encoded slash
    // belongs to the name.
    let path = request.uri().path();
    if path == "/batch/storage/v1" {
        return Err(unserved("batch requests. Send each request on its own").into());
    }
    let (door, rest) = if let Some(rest) = path.strip_prefix("/upload/storage/v1/") {
        (Door::Upload, Some(rest))
    } else if let Some(rest) = path.strip_prefix("/download/storage/v1/") {
        (Door::Download, Some(rest))
    } else {
        (Door::Api, path.strip_prefix("/storage/v1/"))
    };
    let method = request.method().as_str();
    let media = method == "GET" && query.get("alt") == "media";
    if door == Door::Download {
        if method != "GET" {
            return Err(wrong_method("Download endpoint supports GET only.").into());
        }
        if !media {
            return Err(invalid("Download endpoint requires alt=media.").into());
        }
    }
    if sent("range") && !media {
        return Err(invalid("A byte range applies only to a download with alt=media.").into());
    }
    if !metadata_headers(request).is_empty()
        && (door != Door::Upload || !query.has("upload_id") || method == "DELETE")
    {
        return Err(invalid("X-Goog-Meta headers belong to the last request of a resumable upload. Send the metadata of an object in a JSON body.").into());
    }
    let rest = rest.ok_or_else(absent)?;
    if matches!(rest, "b" | "b/") {
        return buckets::collection(call, request, &query, door);
    }
    let Some(rest) = rest.strip_prefix("b/") else {
        let first = rest.split('/').next().unwrap_or_default();
        if matches!(first, "projects" | "channels") {
            return Err(unserved(&format!("the {first} methods of the Cloud Storage API (service accounts, HMAC keys and notification channels)")).into());
        }
        return Err(absent().into());
    };
    let (bucket, tail) = match rest.split_once('/') {
        Some((bucket, tail)) => (bucket, Some(tail)),
        None => (rest, None),
    };
    let bucket = decoded(bucket).ok_or_else(|| invalid("Invalid escaped bucket segment."))?;
    if !bucket_name(&bucket) {
        return Err(invalid("Invalid bucket name.").into());
    }
    let Some(tail) = tail else {
        return buckets::single(call, method, &query, &bucket, door);
    };
    match (door, tail) {
        (Door::Upload, "o" | "o/") => upload::serve(call, request, &query, &bucket),
        (Door::Api, "o") => {
            if method != "GET" {
                return Err(
                    wrong_method("Object collection supports GET; use /upload for POST.").into(),
                );
            }
            query.allow(&["prefix", "delimiter", "maxResults", "pageToken", "versions"])?;
            // Only live versions exist, so both values give the same list.
            if query.has("versions")
                && !matches!(
                    query.get("versions").to_lowercase().as_str(),
                    "true" | "false"
                )
            {
                return Err(invalid("versions must be true or false.").into());
            }
            query.reply(objects::list(call, &bucket, &query)?)
        }
        (Door::Upload, _) | (Door::Download, "o") => Err(absent().into()),
        _ => {
            let Some(segments) = tail.strip_prefix("o/") else {
                let first = tail.split('/').next().unwrap_or_default();
                return Err(match part_of_bucket(first) {
                    Some(what) if door == Door::Api => unserved(what),
                    _ => absent(),
                }
                .into());
            };
            let segments: Vec<&str> = segments.split('/').collect();
            let name = object_segment(segments[0])?;
            match segments[1..] {
                [] => {}
                [how @ ("copyTo" | "rewriteTo"), "b", target, "o", copy] if door == Door::Api => {
                    return change::copy(
                        call,
                        request,
                        &query,
                        (&bucket, &name),
                        (target, copy),
                        how == "rewriteTo",
                    );
                }
                _ => return Err(unserved(part_of_object(segments[1])).into()),
            }
            if method == "PUT" {
                return Err(unserved("objects.update. Use objects.patch").into());
            }
            if media {
                query.0.remove("alt");
            }
            query.allow(&["generation", "ifGenerationMatch", "ifMetagenerationMatch"])?;
            let wanted = objects::Wanted {
                bucket: &bucket,
                name: &name,
                condition: query.condition("")?,
                generation: query.generation("generation", 1)?,
            };
            match method {
                "PATCH" => query.reply(change::patch(call, request, &wanted)?),
                "DELETE" => {
                    objects::delete(call, &wanted)?;
                    nothing()
                }
                "GET" => {
                    let object = call.object("storage.objects.get", &wanted)?;
                    if media {
                        return download::reply(call, request, &object);
                    }
                    query.reply(object.document())
                }
                _ => Err(wrong_method("Object supports GET, PATCH or DELETE.").into()),
            }
        }
    }
}

fn object_segment(raw: &str) -> Result<String> {
    let name = decoded(raw).ok_or_else(|| invalid("Invalid escaped object-name segment."))?;
    if !object_name(&name) {
        return Err(invalid("Invalid object name.").into());
    }
    Ok(name)
}
