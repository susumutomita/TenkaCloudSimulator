//! S3 REST bucket operations after the simulator selected a principal.
//! Object and configuration subresources are dispatched separately.
mod attributes;
mod batch;
pub mod catalog;
pub(crate) mod config;
mod copy;
pub mod lifecycle;
mod listing;
mod multipart;
mod objects;
pub mod pipeline;
pub(crate) mod public_access;
pub(crate) mod state;
#[cfg(test)]
mod tests;
mod versioning;
pub(crate) mod versions;
mod xml;

use http::{HeaderMap, HeaderValue, Request, Response};
use percent_encoding::percent_decode_str;
use rusqlite::Connection;
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Identities},
};
use tenka_sim_rules::buckets::{self as rules, Failure, Operation};

pub const OPERATIONS: &[&str] = include!(concat!(env!("OUT_DIR"), "/s3_ops.rs"));

type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;

fn internal() -> Failure {
    Failure::new("InternalError", "Simulator S3 state operation failed.")
}

fn valid_pair(part: &str) -> bool {
    !part.contains(';')
        && part.match_indices('%').all(|(i, _)| {
            part.as_bytes()
                .get(i + 1..i + 3)
                .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
        })
}
fn valid_query(raw: &str) -> bool {
    raw.match_indices('&')
        .nth(rules::MAX_QUERY_FIELDS - 1)
        .is_none()
        && raw.split('&').all(valid_pair)
}

// ParseQuery retains well-formed pairs even if a separate pair contains an
// unescaped semicolon or malformed percent escape.
fn query(raw: &str) -> Vec<(String, String)> {
    // net/url counts empty and malformed fields before parsing any pair.
    // Above the default limit ParseQuery returns an empty map and an error.
    if raw
        .match_indices('&')
        .nth(rules::MAX_QUERY_FIELDS - 1)
        .is_some()
    {
        return Vec::new();
    }
    raw.split('&')
        .filter(|part| valid_pair(part))
        .flat_map(|part| form_urlencoded::parse(part.as_bytes()).into_owned())
        .collect()
}

fn value<'a>(headers: &'a HeaderMap, name: &str) -> &'a [u8] {
    headers.get(name).map(|v| v.as_bytes()).unwrap_or_default()
}

// form_urlencoded replaces malformed input with U+FFFD. Go checks the raw
// decoded octets for selected fields and also accepts an actual U+FFFD.
fn selection_utf8(request: &Input, names: &[&str]) -> bool {
    request
        .uri()
        .query()
        .unwrap_or_default()
        .split('&')
        .all(|pair| {
            let Some((key, value)) = pair.split_once('=') else {
                return true;
            };
            if !valid_pair(pair) {
                return true;
            }
            !matches!(
                percent_decode_str(key).decode_utf8().as_deref(),
                Ok(name) if names.contains(&name)
            ) || percent_decode_str(value).decode_utf8().is_ok()
        })
}

fn preflight(
    deleting: bool,
    h: &HeaderMap,
    params: &[(String, String)],
) -> Result<Vec<String>, Failure> {
    let auth = value(h, "authorization");
    let authorization = String::from_utf8_lossy(auth);
    let credential = (!auth.is_empty()).then(|| {
        authorization
            .split_once("Credential=")
            .and_then(|(_, scope)| scope.split('/').next())
            .unwrap_or_default()
    });
    let encodings = h
        .get_all("content-encoding")
        .iter()
        .flat_map(|v| v.as_bytes().split(|b| *b == b','))
        .map(|v| std::str::from_utf8(v).unwrap_or_default().trim())
        .collect();
    rules::common(
        deleting,
        params,
        &rules::Preflight {
            credential,
            session_token: !value(h, "x-amz-security-token").is_empty(),
            encodings,
            payload_hash: value(h, "x-amz-content-sha256"),
            if_match: !value(h, "if-match").is_empty(),
            if_none_match: !value(h, "if-none-match").is_empty(),
        },
    )
}

fn options(h: &HeaderMap, keys: &[String]) -> Result<(), Failure> {
    let headers: Vec<_> = h
        .keys()
        .map(|key| (key.as_str(), value(h, key.as_str())))
        .collect();
    rules::options(&headers, keys)
}

#[derive(Clone, Copy)]
enum Target<'a> {
    Multipart(&'a str),
    Config,
    PublicAccess,
    Lifecycle,
    Head,
    Location,
    Listing,
    Batch,
    Bucket(Operation),
    Object(&'a str),
    Versioning(bool),
}

struct Call<'a> {
    target: Target<'a>,
    extra: HeaderMap,
    utf8: bool,
    name: &'a str,
    principal: &'a str,
    request: &'a Input,
    params: Vec<(String, String)>,
    decision: Option<Decision>,
    audit: Option<public_access::Audit>,
}

struct Authorization {
    snapshot: tenka_sim_core::policy::Snapshot,
    caller: Option<tenka_sim_core::policy::PolicyContext>,
}

impl Authorization {
    fn decision(&self, action: &str, resource: &str) -> Decision {
        match &self.caller {
            Some(values) => self.snapshot.decision_known(action, resource, values, &[]),
            None => self.snapshot.decision(action, resource),
        }
    }
}

fn authorization(
    db: &Connection,
    host: &dyn Host,
    request: &Input,
    name: &str,
) -> Result<Authorization, Failure> {
    use tenka_sim_rules::sdk::{Service, s3::Error};
    let local = || Identities::snapshot_in(db, name).map_err(|_| Error::State.failure());
    let Some(proof) = request.extensions().get::<crate::sdk::Verified>() else {
        return Ok(Authorization {
            snapshot: local()?,
            caller: None,
        });
    };
    if proof.service() != Service::S3 {
        return Err(Error::Unrouted.failure());
    }
    let snapshot = match proof.role() {
        Some(role) if role.name() == name => role.checked_snapshot(db).map_err(Error::failure)?,
        Some(_) => return Err(Error::Key.failure()),
        None => local()?,
    };
    proof
        .check_s3_time(host.unix_millis())
        .map_err(Error::failure)?;
    let caller = Some([("aws:userid".into(), proof.caller().0.into())].into());
    Ok(Authorization { snapshot, caller })
}

impl Call<'_> {
    fn execute(&mut self, db: &mut Connection, host: &dyn Host) -> Result<Reply, Failure> {
        let method = self.request.method().as_str();
        let keys = preflight(method == "DELETE", self.request.headers(), &self.params)?;
        let source = (matches!(self.target, Target::Object(_))
            && method == "PUT"
            && !value(self.request.headers(), "x-amz-copy-source").is_empty())
        .then(|| copy::source(self.request.headers()))
        .transpose()?;
        self.audit = public_access::Audit::begin(db, self.name, self.request, &self.params);
        let tx = db
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .map_err(|_| internal())?;
        let snapshot = authorization(&tx, host, self.request, self.principal)?;
        if matches!(self.target, Target::Batch) {
            options(self.request.headers(), &keys)?;
            rules::collection(self.name, &self.params, true)?;
            return self.batch(tx, host, &snapshot);
        }
        let (action, resource) = match self.target {
            Target::Batch => unreachable!(),
            Target::Multipart(key) => rules::multipart_permission(method, self.name, key, &keys),
            Target::Lifecycle => (
                rules::lifecycle::permission(method),
                format!("arn:aws:s3:::{}", self.name),
            ),
            Target::Location => (
                "s3:GetBucketLocation",
                format!("arn:aws:s3:::{}", self.name),
            ),
            Target::Head | Target::Listing => {
                ("s3:ListBucket", format!("arn:aws:s3:::{}", self.name))
            }
            Target::Bucket(op) => op.permission(self.name),
            Target::Object(key) => rules::objects::permission(
                method,
                self.name,
                key,
                keys.iter().any(|k| k == "versionId"),
            ),
            Target::Config | Target::PublicAccess | Target::Versioning(_) => (
                rules::configuration_permission(method, &keys),
                format!("arn:aws:s3:::{}", self.name),
            ),
        };
        // DeleteObjects is authorized per key. Even when a multipart
        // selector invalidates the request, no bucket action is evaluated.
        let mixed_batch = matches!(self.target, Target::Multipart(""))
            && method == "POST"
            && keys.iter().any(|k| k == "delete");
        if !mixed_batch {
            let decision = snapshot.decision(action, &resource);
            self.decision = Some(decision);
            rules::authorize(decision, self.principal, action)?;
        }
        if let Some(from) = &source {
            let (action, resource) = rules::objects::permission(
                "GET",
                &from.bucket,
                &from.key,
                !from.version.is_empty(),
            );
            let decision = snapshot.decision(action, &resource);
            self.decision = Some(decision);
            rules::authorize(decision, self.principal, action)?;
        }
        let op = match self.target {
            Target::Batch => unreachable!(),
            Target::Multipart(key) => {
                let h = self.request.headers();
                let headers: Vec<_> = h
                    .keys()
                    .map(|k| (k.as_str(), value(h, k.as_str())))
                    .collect();
                let class_ok = h.get_all("x-amz-storage-class").iter().count() == 1
                    && matches!(
                        value(h, "x-amz-storage-class"),
                        b"STANDARD" | b"INTELLIGENT_TIERING"
                    )
                    && valid_query(self.request.uri().query().unwrap_or_default());
                rules::multipart_options(
                    method,
                    self.name,
                    key,
                    &self.params,
                    &keys,
                    &headers,
                    (class_ok, self.utf8),
                )?;
                let reply = multipart::handle(
                    &tx,
                    host,
                    self.name,
                    key,
                    self.request,
                    &self.params,
                    &mut self.extra,
                )?;
                tx.commit().map_err(|_| internal())?;
                return Ok(reply);
            }
            Target::Config | Target::PublicAccess => {
                options(self.request.headers(), &keys)?;
                let reply = if matches!(self.target, Target::PublicAccess) {
                    public_access::handle(
                        &tx,
                        self.name,
                        self.request,
                        &self.params,
                        self.audit.as_mut(),
                    )?
                } else {
                    config::handle(&tx, self.name, self.request, &self.params)?
                };
                tx.commit().map_err(|_| internal())?;
                return Ok(reply);
            }
            Target::Lifecycle => {
                options(self.request.headers(), &keys)?;
                let reply = lifecycle::handle(&tx, host, self.name, self.request, &self.params)?;
                tx.commit().map_err(|_| internal())?;
                return Ok(reply);
            }
            Target::Location | Target::Head => {
                options(self.request.headers(), &keys)?;
                let head = matches!(self.target, Target::Head);
                if head || method != "GET" {
                    Operation::Create.check(self.name, &keys)?
                } else {
                    rules::collection(self.name, &self.params, false)?
                }
                let region = state::region(&tx, self.name)?;
                if head {
                    return Response::builder()
                        .header("x-amz-bucket-region", region)
                        .body(Vec::new())
                        .map_err(|_| internal());
                }
                let text = if region == "us-east-1" {
                    String::new()
                } else {
                    xml::escape(&region)
                };
                return Ok(xml::xml(
                    200,
                    format!(
                        "{}<LocationConstraint xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\">{text}</LocationConstraint>",
                        xml::HEADER
                    ),
                ));
            }
            Target::Listing => {
                options(self.request.headers(), &keys)?;
                rules::collection(self.name, &self.params, false)?;
                let reply = listing::handle(&tx, self.name, self.request, &self.params)?;
                tx.commit().map_err(|_| internal())?;
                return Ok(reply);
            }
            Target::Bucket(op) => op,
            Target::Object(key) => return self.object(tx, host, key, &keys, &snapshot, source),
            Target::Versioning(list) => {
                options(self.request.headers(), &keys)?;
                rules::objects::versioning(self.name, &self.params, list)?;
                let result = versioning::handle(&tx, self.name, self.request, &self.params);
                // Listing imports legacy rows before looking up a version cursor.
                if result.is_ok()
                    || list
                        && result.as_ref().is_err_and(|e| {
                            e.code == "InvalidArgument"
                                && e.message
                                    == "The version cursor does not identify an existing version."
                        })
                {
                    tx.commit().map_err(|_| internal())?;
                }
                return result;
            }
        };
        options(self.request.headers(), &keys)?;
        op.check(self.name, &keys)?;
        let reply = match op {
            Operation::List => xml::list(state::list(&tx, host)?)?,
            Operation::Create => {
                let region = xml::region(self.request.body())?;
                state::create(&tx, host, self.name, &region)?;
                Response::builder()
                    .header("location", format!("/{}", self.name))
                    .header("x-amz-bucket-region", region)
                    .body(Vec::new())
                    .unwrap()
            }
            Operation::Delete => {
                state::delete(&tx, self.name)?;
                Response::builder().status(204).body(Vec::new()).unwrap()
            }
        };
        tx.commit().map_err(|_| internal())?;
        Ok(reply)
    }
}

/// List spans all regions. Create uses LocationConstraint, defaulting to
/// us-east-1 even if a different request signing region was selected.
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    _region: &str,
    request: &Input,
) -> Option<Reply> {
    let headers = request.headers();
    let hint = value(headers, "x-simulator-service");
    let authorization = String::from_utf8_lossy(value(headers, "authorization"));
    let signed_service = authorization
        .split_once("Credential=")
        .and_then(|(_, scope)| scope.split('/').nth(3));
    if !value(headers, "x-amz-target").is_empty()
        || (!hint.is_empty() && hint != b"s3")
        || signed_service.is_some_and(|name| name != "s3")
    {
        return None;
    }
    let path = percent_decode_str(request.uri().path()).decode_utf8_lossy();
    let rest = path.strip_prefix('/')?;
    let (name, key) = rest.split_once('/').unwrap_or((rest, ""));
    let params = query(request.uri().query().unwrap_or_default());
    let target = if !name.is_empty() && params.iter().any(|(k, _)| rules::multipart(k)) {
        Target::Multipart(key)
    } else if !name.is_empty() && !key.is_empty() {
        Target::Object(key)
    } else if !name.is_empty()
        && request.method() == "POST"
        && params.iter().any(|(k, _)| k == "delete")
    {
        Target::Batch
    } else if !name.is_empty()
        && request.method() == "GET"
        && !params.iter().any(|(k, _)| rules::subresource(k))
    {
        Target::Listing
    } else if !name.is_empty()
        && params.iter().any(|(k, _)| k == "publicAccessBlock")
        && !params.iter().any(|(k, _)| k == "versioning")
    {
        Target::PublicAccess
    } else if !name.is_empty()
        && params
            .iter()
            .any(|(k, _)| k == "versions" || k == "versioning")
    {
        Target::Versioning(params.iter().any(|(k, _)| k == "versions"))
    } else if !name.is_empty()
        && params
            .iter()
            .any(|(k, _)| k == "tagging" || k == "default-storage-class")
    {
        Target::Config
    } else if !name.is_empty() && params.iter().any(|(k, _)| k == "lifecycle") {
        Target::Lifecycle
    } else if !name.is_empty() && params.iter().any(|(k, _)| k == "location") {
        Target::Location
    } else if !name.is_empty() && request.method() == "HEAD" {
        Target::Head
    } else {
        let op = match (request.method().as_str(), name, key) {
            ("GET", "", "") => Operation::List,
            ("PUT", name, "") if !name.is_empty() => Operation::Create,
            ("DELETE", name, "") if !name.is_empty() => Operation::Delete,
            _ => return None,
        };
        if op != Operation::List && params.iter().any(|(key, _)| rules::subresource(key)) {
            return None;
        }
        Target::Bucket(op)
    };
    let mut call = Call {
        target,
        extra: HeaderMap::new(),
        utf8: percent_decode_str(request.uri().path())
            .decode_utf8()
            .is_ok(),
        name,
        principal,
        request,
        params,
        decision: None,
        audit: None,
    };
    let id = id::random_text(host).map(|s| s[..16].to_owned());
    let mut reply = match &id {
        Ok(id) => {
            let result = call.execute(db, host);
            if let Some(audit) = call.audit.take() {
                audit.finish(db, host, request, principal, id, result.as_ref().err());
            }
            result.unwrap_or_else(|err| {
                // The Go reader closes HTTP/1.1 only if XML decoding actually
                // crossed the cap. Admission failures never read the body.
                let overflow = err.code == "MalformedXML"
                    && request.body().len()
                        > if matches!(target, Target::Lifecycle) {
                            rules::lifecycle::BODY_LIMIT
                        } else if matches!(target, Target::Config)
                            && call.params.iter().any(|(k, _)| k == "tagging")
                        {
                            rules::config::TAG_LIMIT
                        } else if matches!(target, Target::Multipart(_)) {
                            1 << 20
                        } else if matches!(target, Target::Batch) {
                            tenka_sim_rules::store::MAX_OBJECT_BYTES
                        } else {
                            4096
                        };
                let mut reply = xml::error(err, &path, id);
                if overflow && request.version() == http::Version::HTTP_11 {
                    reply
                        .headers_mut()
                        .insert(http::header::CONNECTION, HeaderValue::from_static("close"));
                }
                reply
            })
        }
        Err(_) => xml::error(internal(), &path, ""),
    };
    let headers = reply.headers_mut();
    headers.extend(call.extra);
    response_headers(headers, id.ok());
    if let Some(decision) = call.decision {
        headers.insert(
            "x-simulator-iam-decision",
            HeaderValue::from_static(decision.as_str()),
        );
    }
    Some(reply)
}

fn response_headers(headers: &mut HeaderMap, id: Option<String>) {
    if let Some(id) = id {
        headers.insert("x-amz-request-id", HeaderValue::from_str(&id).unwrap());
    }
    headers.insert("content-security-policy",HeaderValue::from_static("sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"));
    headers.insert(
        "x-content-type-options",
        HeaderValue::from_static("nosniff"),
    );
}

pub fn refuse_signed(
    host: &dyn Host,
    request: &Input,
    err: tenka_sim_rules::sdk::s3::Error,
) -> Reply {
    let path = percent_decode_str(request.uri().path()).decode_utf8_lossy();
    let id = id::random_text(host).map(|id| id[..16].to_owned()).ok();
    let mut reply = xml::error(err.failure(), &path, id.as_deref().unwrap_or_default());
    response_headers(reply.headers_mut(), id);
    reply
}
