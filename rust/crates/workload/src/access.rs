//! The AWS access of one build: sessions of its service role, and the requests
//! that are made for the build as that role.
use crate::{
    agent::Written,
    failure::{Failure, Result},
    front::{Answer, Front, OBJECT},
    log::{Book, Deliver, Event, lock},
    routes::{Routes, Session},
    service::{Handler, Reply, full, refusal},
    sign::Request,
};
use hyper::{Method, StatusCode, body::Incoming};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_catalog_compute::codebuild::container::line::SESSION;
use time::{OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

/// The longest session that every role allows. A build that needs more gets a
/// new one through its credential endpoint.
const LIFETIME: Duration = Duration::from_secs(3600);
/// The least time left of a session that is handed out. SDKs start to renew
/// credentials 15 minutes before they expire.
const REST: time::Duration = time::Duration::minutes(20);
/// The size of a part. The AWS Emulator accepts no request above 16 MiB.
const PART: usize = 8 << 20;

/// One admitted build, as its container and its role see it.
#[derive(Clone, Debug, Default)]
pub struct Order {
    pub region: String,
    pub account: String,
    pub role: String,
    pub project: String,
    pub id: String,
    /// The name of the CodeBuild image.
    pub image: String,
    /// Empty when the build has no CloudWatch Logs.
    pub group: String,
    pub stream: String,
    pub privileged: bool,
}

impl Order {
    pub fn uuid(&self) -> &str {
        self.id.split_once(':').map_or("", |(_, uuid)| uuid)
    }
    pub fn session(&self) -> String {
        format!("{SESSION}{}", self.uuid())
    }
}

/// The clock and the log of the simulator.
pub trait Desk: Send + Sync {
    fn now(&self) -> OffsetDateTime;
    fn log(&self, line: &str);
}

pub struct Access {
    pub order: Order,
    pub routes: Arc<dyn Routes>,
    pub front: Front,
    pub desk: Arc<dyn Desk>,
    pub book: Arc<Mutex<Book>>,
    session: tokio::sync::Mutex<Option<Session>>,
    /// Whether the log lost lines before.
    lost: Mutex<bool>,
}

/// An error of a service in the terms of a build phase.
fn refused(operation: &str, status: u16, code: &str, message: &str) -> Failure {
    let denied = status == 403 || code.starts_with("AccessDenied");
    let mut reason = format!("{} {}", code.trim(), message.trim());
    reason = reason.trim().to_owned();
    if reason.is_empty() {
        reason = format!("HTTP {status}");
    }
    let message = format!("{operation}: {reason}");
    if denied {
        Failure::denied(message)
    } else {
        Failure::client(message)
    }
}

fn target(service: &str) -> &'static str {
    match service {
        "logs" => "Logs_20140328.",
        "secretsmanager" => "secretsmanager.",
        "states" => "AWSStepFunctions.",
        _ => "AmazonSSM.",
    }
}

/// The text of an element right below the root of an answer of S3.
fn element(answer: &[u8], name: &str) -> (String, String) {
    let text = std::str::from_utf8(answer).unwrap_or_default();
    let Ok(document) = roxmltree::Document::parse(text) else {
        return Default::default();
    };
    let root = document.root_element();
    let found = root.children().find(|n| n.tag_name().name() == name);
    (
        root.tag_name().name().to_owned(),
        found.and_then(|n| n.text()).unwrap_or_default().to_owned(),
    )
}

impl Access {
    pub fn new(order: Order, routes: Arc<dyn Routes>, front: Front, desk: Arc<dyn Desk>) -> Self {
        Self {
            order,
            routes,
            front,
            desk,
            book: Arc::default(),
            session: tokio::sync::Mutex::new(None),
            lost: Mutex::new(false),
        }
    }

    pub fn hide(&self, value: &str) {
        lock(&self.book).hide(value);
    }

    /// A session of the service role with enough time left.
    pub async fn role(&self) -> Result<Session> {
        let mut known = self.session.lock().await;
        if let Some(session) = &*known
            && session.expires - self.desk.now() > REST
        {
            return Ok(session.clone());
        }
        let Order {
            region,
            account,
            role,
            project,
            ..
        } = &self.order;
        let source = format!("arn:aws:codebuild:{region}:{account}:project/{project}");
        // The session is one of the operator, whom the role admits as well. The
        // role must also trust CodeBuild, now and at every renewal.
        let routes = &self.routes;
        let trusted = routes
            .trusts(role, "codebuild.amazonaws.com", &source)
            .await;
        let session = match trusted {
            Ok(()) => {
                let name = self.order.session();
                routes.assume(region, role, &name, LIFETIME).await
            }
            Err(reason) => Err(reason),
        };
        let session = session.map_err(|reason| {
            Failure::denied(format!(
                "the build cannot use the service role {role}: {reason}"
            ))
        })?;
        for private in [&session.key, &session.secret, &session.token] {
            self.hide(private);
        }
        *known = Some(session.clone());
        Ok(session)
    }

    /// Whether the service role allows an action on a resource.
    pub async fn allows(&self, action: &str, resource: &str) -> Result<()> {
        let Order { region, role, .. } = &self.order;
        let session = self.order.session();
        let answer = self
            .routes
            .refusal(region, role, &session, action, resource);
        match answer.await {
            Ok(None) => Ok(()),
            Ok(Some(_)) => Err(Failure::denied(format!(
                "the service role {role} does not allow {action} on {resource}"
            ))),
            Err(doubt) => Err(doubt.reason.into()),
        }
    }

    async fn send(
        &self,
        service: &str,
        method: &str,
        path: &str,
        query: &[(&str, &str)],
        headers: BTreeMap<String, String>,
        body: &[u8],
    ) -> Result<Answer> {
        let session = self.role().await?;
        let request = Request {
            region: &self.order.region,
            service,
            method,
            path,
            query,
            headers,
            body,
        };
        let answer = self.front.call(&session, self.desk.now(), request).await;
        answer.ok_or_else(|| {
            format!("the local endpoint does not answer a request for {service}").into()
        })
    }

    /// Make one JSON request to a service as the build's role.
    pub async fn call(&self, service: &str, operation: &str, input: Value) -> Result<Value> {
        let headers = BTreeMap::from([
            (
                "content-type".into(),
                "application/x-amz-json-1.1".to_owned(),
            ),
            (
                "x-amz-target".into(),
                format!("{}{operation}", target(service)),
            ),
        ]);
        let body = input.to_string();
        let answer = self
            .send(service, "POST", "/", &[], headers, body.as_bytes())
            .await?;
        let data = serde_json::from_slice::<Value>(&answer.body);
        if answer.status != 200 {
            let data = data.unwrap_or_default();
            let text = |name: &str| data[name].as_str().unwrap_or_default();
            let kind = text("__type");
            let code = kind.split_once('#').map_or(kind, |(_, code)| code);
            let message = format!("{}{}", text("message"), text("Message"));
            let operation = format!("{service}:{operation}");
            return Err(refused(&operation, answer.status, code, &message));
        }
        Ok(data.unwrap_or_default())
    }

    /// The same for an operation whose answer matters.
    async fn ask(&self, service: &str, operation: &str, input: Value) -> Result<Value> {
        let answer = self.call(service, operation, input).await?;
        if answer.is_object() {
            return Ok(answer);
        }
        Err(format!("{service}:{operation} gave an invalid answer").into())
    }

    async fn put(
        &self,
        path: &str,
        headers: BTreeMap<String, String>,
        data: &[u8],
    ) -> Result<Answer> {
        if data.len() <= PART {
            return self.send("s3", "PUT", path, &[], headers, data).await;
        }
        // A large object goes in parts, as the AWS SDKs send it.
        let start = self
            .send("s3", "POST", path, &[("uploads", "")], headers, &[])
            .await?;
        if start.status != 200 {
            return Ok(start);
        }
        let (_, id) = element(&start.body, "UploadId");
        if id.is_empty() {
            return Err("the object store gave an upload without an ID".into());
        }
        let answer = self.parts(path, &id, data).await;
        if !answer.as_ref().is_ok_and(|answer| answer.status == 200) {
            let query = [("uploadId", &*id)];
            let _ = self
                .send("s3", "DELETE", path, &query, BTreeMap::new(), &[])
                .await;
        }
        answer
    }

    async fn parts(&self, path: &str, id: &str, data: &[u8]) -> Result<Answer> {
        let mut whole = String::from("<CompleteMultipartUpload>");
        for (i, part) in data.chunks(PART).enumerate() {
            let number = (i + 1).to_string();
            let query = [("partNumber", &*number), ("uploadId", id)];
            let answer = self
                .send("s3", "PUT", path, &query, BTreeMap::new(), part)
                .await?;
            if answer.status != 200 {
                return Ok(answer);
            }
            let tag = answer.headers.get("etag").and_then(|v| v.to_str().ok());
            let tag = tag.unwrap_or_default().replace('&', "&amp;");
            let tag = tag.replace('<', "&lt;").replace('"', "&#34;");
            whole += &format!("<Part><PartNumber>{number}</PartNumber><ETag>{tag}</ETag></Part>");
        }
        whole += "</CompleteMultipartUpload>";
        let mut answer = self
            .send(
                "s3",
                "POST",
                path,
                &[("uploadId", id)],
                BTreeMap::new(),
                whole.as_bytes(),
            )
            .await?;
        // S3 can answer 200 and then report a failure.
        if answer.status == 200 && element(&answer.body, "").0 == "Error" {
            answer.status = 500;
        }
        Ok(answer)
    }

    fn object(operation: &str, bucket: &str, key: &str, answer: Answer) -> Result<Vec<u8>> {
        if answer.status == 200 {
            return Ok(answer.body);
        }
        Err(refused(
            &format!("s3:{operation} arn:aws:s3:::{bucket}/{key}"),
            answer.status,
            &element(&answer.body, "Code").1,
            &element(&answer.body, "Message").1,
        ))
    }

    pub async fn read(&self, bucket: &str, key: &str) -> Result<Vec<u8>> {
        let path = format!("/{bucket}/{key}");
        let answer = self
            .send("s3", "GET", &path, &[], BTreeMap::new(), &[])
            .await?;
        Self::object("GetObject", bucket, key, answer)
    }

    pub async fn store(
        &self,
        bucket: &str,
        key: &str,
        data: &[u8],
        metadata: &BTreeMap<&str, String>,
    ) -> Result<()> {
        debug_assert!(data.len() <= OBJECT);
        let headers = metadata
            .iter()
            .map(|(name, value)| (format!("x-amz-meta-{name}"), value.clone()))
            .collect();
        let answer = self.put(&format!("/{bucket}/{key}"), headers, data).await?;
        Self::object("PutObject", bucket, key, answer).map(|_| ())
    }

    pub async fn parameter(&self, name: &str) -> Result<String> {
        let input = json!({"Name": name, "WithDecryption": true});
        let answer = self.ask("ssm", "GetParameter", input).await?;
        Ok(answer["Parameter"]["Value"]
            .as_str()
            .unwrap_or_default()
            .into())
    }

    pub async fn secret(&self, id: &str, stage: &str, version: &str) -> Result<String> {
        let mut input = json!({"SecretId": id});
        for (name, value) in [("VersionStage", stage), ("VersionId", version)] {
            if !value.is_empty() {
                input[name] = value.into();
            }
        }
        let answer = self.ask("secretsmanager", "GetSecretValue", input).await?;
        match answer["SecretString"].as_str() {
            Some(text) => Ok(text.into()),
            None => Err(Failure::client(format!("the secret {id} has no text"))),
        }
    }
}

impl Deliver for Access {
    fn millis(&self) -> i64 {
        (self.desk.now().unix_timestamp_nanos() / 1_000_000) as i64
    }

    fn deliver(&self, events: Vec<Event>) -> Written<'_> {
        Box::pin(async move {
            let events: Vec<_> = events
                .into_iter()
                .map(|event| json!({"timestamp": event.time, "message": event.message}))
                .collect();
            let input = json!({
                "logGroupName": self.order.group,
                "logStreamName": self.order.stream,
                "logEvents": events,
            });
            let call = self.call("logs", "PutLogEvents", input);
            let reason = match tokio::time::timeout(Duration::from_secs(10), call).await {
                Ok(Ok(_)) => return,
                Ok(Err(failure)) => failure.to_string(),
                Err(_) => "the local endpoint does not answer a request for logs".into(),
            };
            // A log that cannot be written does not change the result of a build.
            if !std::mem::replace(&mut *lock(&self.lost), true) {
                let id = &self.order.id;
                self.desk
                    .log(&format!("the log of the build {id} lacks lines: {reason}"));
            }
        })
    }
}

/// The container credential endpoint that AWS SDKs read.
pub struct Credentials {
    pub access: Arc<Access>,
    pub token: String,
}

impl Handler for Credentials {
    fn handle<'a>(&'a self, request: hyper::Request<Incoming>) -> Reply<'a> {
        Box::pin(async move {
            let token = request.headers().get("authorization");
            let known = token.is_some_and(|token| {
                token.len() == self.token.len()
                    && openssl::memcmp::eq(token.as_bytes(), self.token.as_bytes())
            });
            if request.method() != Method::GET || request.uri().path() != "/role" || !known {
                return refusal(StatusCode::NOT_FOUND, "not found");
            }
            let unavailable = || {
                refusal(
                    StatusCode::SERVICE_UNAVAILABLE,
                    "the service role is not available",
                )
            };
            let Ok(session) = self.access.role().await else {
                return unavailable();
            };
            let expires = session.expires.to_offset(UtcOffset::UTC);
            let expires = expires.replace_nanosecond(0).unwrap_or(expires);
            let Ok(expires) = expires.format(&Rfc3339) else {
                return unavailable();
            };
            let body = json!({
                "AccessKeyId": session.key,
                "Expiration": expires,
                "RoleArn": self.access.order.role,
                "SecretAccessKey": session.secret,
                "Token": session.token,
            });
            let mut response = hyper::Response::new(full(format!("{body}\n")));
            response.headers_mut().insert(
                "content-type",
                http::HeaderValue::from_static("application/json"),
            );
            response
        })
    }
}
