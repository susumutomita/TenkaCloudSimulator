//! The registry of Amazon ECR: the part of the OCI Distribution API that
//! docker push and docker pull use. Each request is one ECR action of the role
//! that asked for the password:
//! https://docs.aws.amazon.com/AmazonECR/latest/userguide/image-push-iam.html
use super::store::{self, Found};
use http::{
    HeaderValue, Method, Request, Response, StatusCode,
    header::{
        ACCEPT_RANGES, CONTENT_LENGTH, CONTENT_RANGE, CONTENT_TYPE, HeaderName, IF_RANGE, RANGE,
        WWW_AUTHENTICATE,
    },
};
use rusqlite::{Connection, OptionalExtension, Transaction};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, MutexGuard},
};
use tenka_sim_aws_catalog::{
    references,
    store::{Error as StoreError, Row},
    value::Failure,
};
use tenka_sim_rules::aws::ecr::{self as rules, Place};

mod layer;
mod manifests;
#[cfg(test)]
mod tests;
mod uploads;
pub use layer::Layer;

pub use rules::registry as named;
const DIGEST: HeaderName = HeaderName::from_static("docker-content-digest");
const DIGEST_FORM: &str = "The digest must have the form sha256:<64 hexadecimal digits>.";
const UNSUPPORTED: &str = "The operation is unsupported.";

/// What the registry asks of the process that serves it.
pub trait Process {
    /// The IAM decision on an action of the caller for a repository with
    /// these tags. None when the policy cannot be read.
    fn decide(
        &self,
        db: &Connection,
        action: &str,
        arn: &str,
        tags: &BTreeMap<String, String>,
    ) -> Option<String>;
    fn unix_millis(&self) -> i64;
    fn random(&self, bytes: &mut [u8]) -> Result<(), String>;
    fn log(&self, line: &str);
}

/// The body of a request did not arrive completely, or not in time.
pub struct Incomplete;

/// The body of a request, which can be a layer of several GiB.
pub trait Body {
    /// The next bytes, as many as `size`. Fewer only at the end of the body.
    fn part(&mut self, size: usize) -> Result<Vec<u8>, Incomplete>;
}
impl Body for &[u8] {
    fn part(&mut self, size: usize) -> Result<Vec<u8>, Incomplete> {
        let (part, rest) = self.split_at(size.min(self.len()));
        *self = rest;
        Ok(part.into())
    }
}

pub enum Content {
    Bytes(Vec<u8>),
    Layer(Layer),
}
pub type Answer = Response<Content>;
pub type State = Arc<Mutex<Connection>>;

/// A refusal in the form of the OCI Distribution API.
struct Refusal {
    status: u16,
    code: &'static str,
    message: String,
}

enum Stop {
    Refused(Refusal),
    Failed(references::Error),
}
type Result<T, E = Stop> = std::result::Result<T, E>;
impl From<references::Error> for Stop {
    fn from(error: references::Error) -> Self {
        Self::Failed(error)
    }
}
impl From<StoreError> for Stop {
    fn from(error: StoreError) -> Self {
        Self::Failed(error.into())
    }
}
impl From<rusqlite::Error> for Stop {
    fn from(error: rusqlite::Error) -> Self {
        StoreError::from(error).into()
    }
}
impl From<Failure> for Stop {
    fn from(error: Failure) -> Self {
        Self::Failed(error.into())
    }
}

fn refuse(status: u16, code: &'static str, message: impl Into<String>) -> Stop {
    let message = message.into();
    Stop::Refused(Refusal {
        status,
        code,
        message,
    })
}

fn refused(refusal: &Refusal) -> Answer {
    let error = serde_json::json!({"code": refusal.code, "message": refusal.message});
    let body = serde_json::json!({"errors": [error]}).to_string() + "\n";
    let mut answer = empty(refusal.status);
    answer.headers_mut().insert(
        CONTENT_TYPE,
        HeaderValue::from_static("application/json; charset=utf-8"),
    );
    *answer.body_mut() = Content::Bytes(body.into_bytes());
    answer
}

/// Ask a client for the password of the registry.
pub fn sign_in(host: &str) -> Answer {
    let mut answer = refused(&Refusal {
        status: 401,
        code: "UNAUTHORIZED",
        message: "Not Authorized".into(),
    });
    let realm = host.to_ascii_lowercase();
    let wanted = format!(r#"Basic realm="https://{realm}/",service="ecr.amazonaws.com""#);
    if let Ok(wanted) = wanted.parse() {
        answer.headers_mut().insert(WWW_AUTHENTICATE, wanted);
    }
    answer
}

fn empty(status: u16) -> Answer {
    let mut answer = Response::new(Content::Bytes(Vec::new()));
    *answer.status_mut() =
        StatusCode::from_u16(status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
    answer
}

/// An answer with these headers. A value comes from a checked name or number.
fn answer(status: u16, headers: &[(HeaderName, &str)]) -> Result<Answer> {
    let mut answer = empty(status);
    for (name, value) in headers {
        let value = HeaderValue::from_str(value)
            .map_err(|_| StoreError::Invalid("registry response header"))?;
        answer.headers_mut().insert(name, value);
    }
    Ok(answer)
}

/// The registry of one Region for a caller whose password was verified.
pub struct Registry<'a> {
    pub state: &'a State,
    pub process: &'a dyn Process,
    pub region: &'a str,
    pub account: &'a str,
}

/// One request about one repository.
struct Call<'a> {
    registry: &'a Registry<'a>,
    request: &'a Request<()>,
    name: String,
    /// What follows `blobs/`, `uploads/` or `manifests/`.
    reference: String,
    decision: Option<String>,
}

impl Registry<'_> {
    pub fn serve(&self, request: &Request<()>, body: &mut dyn Body) -> Answer {
        let mut decision = None;
        let mut answer = match self.route(request, body, &mut decision) {
            Ok(answer) => answer,
            Err(stop) => refused(&self.refusal(stop)),
        };
        let headers = answer.headers_mut();
        headers.insert(
            "docker-distribution-api-version",
            HeaderValue::from_static("registry/2.0"),
        );
        if let Some(value) = decision.and_then(|d| HeaderValue::from_str(&d).ok()) {
            headers.insert("x-simulator-iam-decision", value);
        }
        answer
    }

    fn refusal(&self, stop: Stop) -> Refusal {
        let fault = match stop {
            Stop::Refused(refusal) => return refusal,
            Stop::Failed(references::Error::Modeled(failure)) => failure.fault,
            Stop::Failed(references::Error::Store(StoreError::Fault(fault))) => fault,
            Stop::Failed(references::Error::Store(error)) => {
                self.process
                    .log(&format!("The image registry failed: {error}"));
                return broken();
            }
        };
        let (status, code) = match fault.kind.as_str() {
            "denied" | "limit" => (403, "DENIED"),
            "notfound" => (404, "NAME_UNKNOWN"),
            _ => {
                self.process.log("The image registry failed.");
                return broken();
            }
        };
        Refusal {
            status,
            code,
            message: fault.message,
        }
    }

    fn route(
        &self,
        request: &Request<()>,
        body: &mut dyn Body,
        decision: &mut Option<String>,
    ) -> Result<Answer> {
        let path = percent_encoding::percent_decode_str(request.uri().path()).decode_utf8_lossy();
        let method = request.method();
        let read = matches!(*method, Method::GET | Method::HEAD);
        if matches!(&*path, "/v2/" | "/v2") {
            return if read {
                Ok(empty(200))
            } else {
                Err(refuse(405, "UNSUPPORTED", UNSUPPORTED))
            };
        }
        let (name, place, reference) = rules::place(&path).ok_or_else(|| {
            let only = "The simulator's registry has blobs and manifests only.";
            refuse(404, "UNSUPPORTED", only)
        })?;
        let mut call = Call {
            registry: self,
            request,
            name: name.into(),
            reference: reference.into(),
            decision: None,
        };
        let answer = match (method.as_str(), place) {
            ("HEAD", Place::Blobs) => call.layer("BatchCheckLayerAvailability"),
            ("GET", Place::Blobs) => call.layer("GetDownloadUrlForLayer"),
            ("POST", Place::Uploads) if reference.is_empty() => call.start_upload(),
            ("GET", Place::Uploads) => call.upload_status(),
            ("PATCH", Place::Uploads) => call.upload(body, None),
            ("PUT", Place::Uploads) => {
                let digest = call.query("digest").unwrap_or_default();
                call.upload(body, Some(&digest))
            }
            ("DELETE", Place::Uploads) => call.cancel_upload(),
            ("HEAD" | "GET", Place::Manifests) => call.manifest(),
            ("PUT", Place::Manifests) => call.put_manifest(body),
            _ => Err(refuse(405, "UNSUPPORTED", UNSUPPORTED)),
        };
        *decision = call.decision;
        answer
    }
}

fn broken() -> Refusal {
    Refusal {
        status: 500,
        code: "UNKNOWN",
        message: "The simulator could not read or store its state.".into(),
    }
}

fn lock(state: &State) -> Result<MutexGuard<'_, Connection>> {
    Ok(state
        .lock()
        .map_err(|_| StoreError::Invalid("registry state is unavailable"))?)
}

impl Call<'_> {
    fn query(&self, key: &str) -> Option<String> {
        let query = self.request.uri().query().unwrap_or_default();
        form_urlencoded::parse(query.as_bytes())
            .find(|(name, _)| name == key)
            .map(|(_, value)| value.into_owned())
    }

    /// Authorize the action on the repository, whether or not it exists.
    fn allow(&mut self, db: &Connection, action: &str) -> Result<()> {
        let Registry {
            region, account, ..
        } = *self.registry;
        let tags = store::known(db, region, &self.name)?
            .map(|row| row.tags)
            .unwrap_or_default();
        let arn = rules::arn(region, account, &self.name);
        let process = self.registry.process;
        let decision = process
            .decide(db, &format!("ecr:{action}"), &arn, &tags)
            .ok_or(StoreError::Invalid("the policy of the caller"))?;
        let allowed = decision == "allowed";
        let message = format!("IAM evaluation: {decision}");
        self.decision = Some(decision);
        if !allowed {
            return Err(refuse(403, "DENIED", message));
        }
        Ok(())
    }

    fn repository(&self, db: &Connection) -> Result<Row> {
        let Registry {
            region, account, ..
        } = *self.registry;
        Ok(store::repository(db, region, account, &self.name)?)
    }

    fn unknown_blob(&self) -> Stop {
        let (digest, name) = (&self.reference, &self.name);
        let message =
            format!("The layer {digest} does not exist in the repository with name '{name}'.");
        refuse(404, "BLOB_UNKNOWN", message)
    }

    /// Send a stored layer, or a part of it for a client that resumes.
    fn layer(&mut self, action: &str) -> Result<Answer> {
        if !rules::digest(&self.reference) {
            return Err(refuse(400, "DIGEST_INVALID", DIGEST_FORM));
        }
        let (blob, size) = {
            let db = lock(self.registry.state)?;
            self.allow(&db, action)?;
            let repository = self.repository(&db)?;
            blob(&db, &repository.arn, &self.reference)?.ok_or_else(|| self.unknown_blob())?
        };
        let headers = self.request.headers();
        // A stored layer has no version, so If-Range never holds.
        let wanted = match headers
            .get(RANGE)
            .filter(|_| !headers.contains_key(IF_RANGE))
        {
            Some(range) => rules::range(range.to_str().unwrap_or("?"), size),
            None => Ok(None),
        };
        let mut sent = [
            (DIGEST, self.reference.clone()),
            (CONTENT_TYPE, "application/octet-stream".into()),
        ]
        .to_vec();
        let (status, start, length) = match wanted {
            Ok(None) => (200, 0, size),
            Ok(Some((start, length))) => {
                let last = start + length - 1;
                sent.push((CONTENT_RANGE, format!("bytes {start}-{last}/{size}")));
                (206, start, length)
            }
            Err(beyond) => {
                let mut message = "invalid range\n";
                if beyond {
                    message = "invalid range: failed to overlap\n";
                    sent.push((CONTENT_RANGE, format!("bytes */{size}")));
                }
                sent[1].1 = "text/plain; charset=utf-8".into();
                let mut answer = answer(416, &borrowed(&sent))?;
                *answer.body_mut() = Content::Bytes(message.into());
                return Ok(answer);
            }
        };
        sent.push((ACCEPT_RANGES, "bytes".into()));
        sent.push((CONTENT_LENGTH, length.to_string()));
        let mut answer = answer(status, &borrowed(&sent))?;
        if self.request.method() == Method::GET {
            let layer = Layer::new(self.registry.state.clone(), blob, start, start + length);
            *answer.body_mut() = Content::Layer(layer);
        }
        Ok(answer)
    }

    /// Send the manifest of an image as it was stored.
    fn manifest(&mut self) -> Result<Answer> {
        let (image, manifest) = {
            let db = lock(self.registry.state)?;
            self.allow(&db, "BatchGetImage")?;
            let repository = self.repository(&db)?;
            let (digest, tag) = if rules::digest(&self.reference) {
                (self.reference.as_str(), "")
            } else {
                ("", self.reference.as_str())
            };
            match store::find(&db, &repository.arn, digest, tag)? {
                Found::Image(image, manifest) => (image, manifest),
                _ => {
                    let missing = "Requested image not found";
                    return Err(refuse(404, "MANIFEST_UNKNOWN", missing));
                }
            }
        };
        let length = manifest.len().to_string();
        let mut answer = answer(
            200,
            &[
                (CONTENT_TYPE, &image.media),
                (DIGEST, &image.digest),
                (CONTENT_LENGTH, &length),
            ],
        )?;
        if self.request.method() == Method::GET {
            *answer.body_mut() = Content::Bytes(manifest);
        }
        Ok(answer)
    }
}

fn borrowed(headers: &[(HeaderName, String)]) -> Vec<(HeaderName, &str)> {
    headers
        .iter()
        .map(|(name, value)| (name.clone(), value.as_str()))
        .collect()
}

/// The layer of that digest in a repository, with its size.
fn blob(db: &Connection, repository: &str, digest: &str) -> Result<Option<(i64, i64)>> {
    Ok(db
        .query_row(
            "SELECT b.id, b.size FROM aws_ecr_blobs b JOIN aws_ecr_layers l ON l.blob=b.id
             WHERE l.repository=? AND b.digest=?",
            [repository, digest],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?)
}

fn begin(db: &mut Connection) -> Result<Transaction<'_>> {
    Ok(db.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?)
}
