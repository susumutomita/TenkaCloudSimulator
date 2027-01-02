//! The services of an account with one role, which the builds reach at the
//! endpoint of the simulator.
use crate::{
    certificate,
    front::read,
    routes::{Doubt, Later, Registry, Routes, Session, Sites},
    service::{self, Body, Handler, Reply, full},
};
use bytes::Bytes;
use hyper::{Method, Request, Response, body::Incoming};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use time::OffsetDateTime;

pub const ROLE: &str = "arn:aws:iam::000000000000:role/tide-build";

#[derive(Default)]
pub struct Harbour {
    pub objects: Mutex<BTreeMap<String, Vec<u8>>>,
    /// The parts of one upload.
    pub parts: Mutex<Vec<Vec<u8>>>,
    pub lines: Mutex<String>,
    pub told: Mutex<Vec<String>>,
    /// The lifetime of a session.
    pub lifetime: Duration,
    pub issued: Mutex<u32>,
    pub sites: Mutex<Sites>,
}

/// Answers every request with the host that it asked for.
pub struct Echo;
impl Handler for Echo {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        Box::pin(async move {
            let host = service::host(&request);
            Response::new(full(format!("high water, asked as {host}")))
        })
    }
}

/// Accept TLS connections for `handler`. Returns the address and the CA.
pub async fn listen(handler: Arc<dyn Handler>) -> (String, String) {
    let now = OffsetDateTime::now_utc().unix_timestamp_nanos();
    let (ca, tls) = certificate::create(&["127.0.0.1".into()], now).unwrap();
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap().to_string();
    tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            tokio::spawn(service::serve(stream, handler.clone(), Some(tls.clone())));
        }
    });
    (address, ca)
}

impl Harbour {
    pub async fn listen(self: Arc<Self>) -> (String, String) {
        listen(self).await
    }

    pub fn log(&self) -> String {
        self.lines.lock().unwrap().clone()
    }

    fn command(&self, target: &str, body: &[u8]) -> (u16, Value) {
        let input: Value = serde_json::from_slice(body).unwrap();
        let (_, operation) = target.split_once('.').unwrap();
        match operation {
            "GetParameter" if input["Name"] == "/tides/key" => {
                (200, json!({"Parameter": {"Value": "deep-secret"}}))
            }
            "GetSecretValue" => (200, json!({"SecretString": r#"{"user":"moon-secret"}"#})),
            "PutLogEvents" => {
                let mut lines = self.lines.lock().unwrap();
                for event in input["logEvents"].as_array().unwrap() {
                    lines.push_str(event["message"].as_str().unwrap());
                }
                (200, json!({}))
            }
            "CreateLogGroup" | "CreateLogStream" => (200, json!({})),
            _ => (
                400,
                json!({"__type": "com.amazon#AccessDeniedException", "message": "no"}),
            ),
        }
    }

    fn object(&self, method: &Method, path: &str, query: &str, body: Vec<u8>) -> (u16, Vec<u8>) {
        if path.contains("closed") {
            return (403, b"<Error><Code>AccessDenied</Code></Error>".into());
        }
        let mut objects = self.objects.lock().unwrap();
        match (method.as_str(), query) {
            ("GET" | "HEAD", _) => match objects.get(path) {
                Some(data) => (200, data.clone()),
                None => (404, b"<Error><Code>NoSuchKey</Code></Error>".into()),
            },
            ("POST", "uploads=") => {
                let id = b"<Result><UploadId>upload&amp;1</UploadId></Result>";
                (200, id.to_vec())
            }
            ("PUT", query) if query.contains("uploadId=upload%261") => {
                self.parts.lock().unwrap().push(body);
                (200, Vec::new())
            }
            ("POST", "uploadId=upload%261") => {
                let whole = String::from_utf8(body).unwrap();
                let parts = std::mem::take(&mut *self.parts.lock().unwrap());
                assert_eq!(whole.matches("<Part>").count(), parts.len(), "{whole}");
                objects.insert(path.into(), parts.concat());
                (200, b"<Done/>".into())
            }
            ("PUT", _) => {
                objects.insert(path.into(), body);
                (200, Vec::new())
            }
            _ => (501, Vec::new()),
        }
    }
}

fn answer(status: u16, body: impl Into<Bytes>) -> Response<Body> {
    let mut response = Response::new(full(body));
    *response.status_mut() = status.try_into().unwrap();
    response
}

impl Handler for Harbour {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> Reply<'a> {
        Box::pin(async move {
            let (parts, body) = request.into_parts();
            let header = |name: &str| {
                let value = parts.headers.get(name);
                value.map_or("", |value| value.to_str().unwrap()).to_owned()
            };
            let (signed, target) = (header("authorization"), header("x-amz-target"));
            assert!(signed.contains("Credential=ASIATIDE"), "{signed}");
            assert!(header("x-amz-security-token").starts_with("tide-session-"));
            let data = read(body, 64 << 20).await.unwrap();
            if !target.is_empty() {
                let (status, value) = self.command(&target, &data);
                return answer(status, value.to_string());
            }
            let path = percent_encoding::percent_decode_str(parts.uri.path())
                .decode_utf8()
                .unwrap()
                .into_owned();
            let query = parts.uri.query().unwrap_or_default();
            let (status, data) = self.object(&parts.method, &path, query, data);
            let size = data.len();
            let mut response = answer(status, if parts.method == "HEAD" { vec![] } else { data });
            let headers = response.headers_mut();
            headers.insert("content-length", size.into());
            headers.insert("etag", http::HeaderValue::from_static("\"tide&1\""));
            let modified = "Wed, 04 Mar 2026 05:06:07 GMT";
            headers.insert("last-modified", http::HeaderValue::from_static(modified));
            response
        })
    }
}

impl Routes for Harbour {
    fn trusts<'a>(
        &'a self,
        role: &'a str,
        service: &'a str,
        source: &'a str,
    ) -> Later<'a, Result<(), String>> {
        assert_eq!((role, service), (ROLE, "codebuild.amazonaws.com"));
        assert_eq!(
            source,
            "arn:aws:codebuild:us-east-1:000000000000:project/tides"
        );
        Box::pin(async { Ok(()) })
    }
    fn assume<'a>(
        &'a self,
        _: &'a str,
        _: &'a str,
        name: &'a str,
        _: Duration,
    ) -> Later<'a, Result<Session, String>> {
        assert!(name.starts_with("AWSCodeBuild-0000000"));
        let mut issued = self.issued.lock().unwrap();
        *issued += 1;
        let session = Session {
            key: "ASIATIDE".into(),
            secret: "synthetic-key".into(),
            token: format!("tide-session-{issued}"),
            expires: OffsetDateTime::now_utc() + self.lifetime,
        };
        Box::pin(async { Ok(session) })
    }
    fn refusal<'a>(
        &'a self,
        _: &'a str,
        _: &'a str,
        _: &'a str,
        _: &'a str,
        _: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>> {
        Box::pin(async { Ok(None) })
    }
    fn registry<'a>(&'a self, _: &'a str) -> Later<'a, Result<Option<Registry>, String>> {
        Box::pin(async { Ok(None) })
    }
    fn entra(&self) -> Option<Arc<dyn Handler>> {
        None
    }
    fn zones(&self) -> Vec<String> {
        if self.sites.lock().unwrap().is_empty() {
            return Vec::new();
        }
        vec!["*.cloudfront.net".into(), "127.0.0.1".into()]
    }
    fn distributions(&self) -> Later<'_, Option<Sites>> {
        let sites = self.sites.lock().unwrap().clone();
        Box::pin(async { Some(sites) })
    }
    fn entries(&self) -> Later<'_, Option<Sites>> {
        Box::pin(async { None })
    }
    fn progress(&self, name: &str, text: &str, done: bool) {
        let line = format!("{name}: {text} {done}");
        self.told.lock().unwrap().push(line);
    }
}
