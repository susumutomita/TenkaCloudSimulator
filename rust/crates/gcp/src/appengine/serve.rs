//! The requests to an application: the choice of the version that answers, and
//! one run of its WSGI application in the contained CPython.
use super::store::{self, Service, Version};
use crate::front::{Fault, Result, fault, missing};
use crate::rest::go_json;
use crate::{PROJECT, dataplane};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderName, HeaderValue, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    net::IpAddr,
    sync::{Arc, atomic::AtomicBool},
    time::Duration,
};
use tenka_sim_core::Host;
use tenka_sim_python::{Invocation, Native, Termination, package};
use tenka_sim_rules::gcp::appengine::{firewall::Rule, traffic};

/// How long one request may take.
pub const LIMIT: Duration = Duration::from_secs(10);
/// The module that calls the WSGI application. Deployed files may not use its
/// name.
pub const ADAPTER: &str = "_tcsim_appengine";
const ADAPTER_SOURCE: &[u8] = include_bytes!("../../../../../internal/gcp/appengine/wsgi.py");

pub type Reply = Response<Vec<u8>>;

pub fn plain(code: u16, message: &str) -> Reply {
    Response::builder()
        .status(code)
        .header("content-type", "text/plain; charset=utf-8")
        .body(format!("{message}\n").into_bytes())
        .expect("fixed headers")
}

fn unknown<T>(found: Result<T>, message: &str) -> Result<T> {
    found.map_err(|e| match e {
        Fault::Refused(refusal) if refusal.status == "NOT_FOUND" => missing(message),
        other => other,
    })
}

/// The version that answers a request to the service that locate finds. The
/// split of a service decides with the point that point gives, when locate
/// names no version.
pub fn choose(
    db: &Connection,
    passes: impl FnOnce(&[Rule]) -> bool,
    locate: impl FnOnce(&str) -> Result<Option<(String, String)>>,
    point: impl FnOnce(&Service) -> Result<i64>,
) -> Result<Version> {
    const NOT_FOUND: &str = "The requested URL was not found on this server.";
    let app = unknown(
        store::application(db),
        "The requested application does not exist.",
    )?;
    let (service, mut version) = locate(&app.location)?.ok_or_else(|| missing(NOT_FOUND))?;
    if app.serving_status != "SERVING" {
        return Err(fault(503, "UNAVAILABLE", "The application is disabled."));
    }
    if !passes(&store::rules(db)?) {
        return Err(fault(
            403,
            "PERMISSION_DENIED",
            "Forbidden: the App Engine firewall denied this client address.",
        ));
    }
    let service = unknown(store::service(db, &service), NOT_FOUND)?;
    if version.is_empty() {
        version = traffic::pick(&service.shares, point(&service)?).into();
    }
    let version = unknown(store::version(db, &service.id, &version), NOT_FOUND)?;
    if version.serving_status != "SERVING" {
        return Err(fault(
            503,
            "UNAVAILABLE",
            format!(
                "The version {} of service {} is stopped.",
                version.id, version.service
            ),
        ));
    }
    Ok(version)
}

/// A random point of a split.
pub fn random_point(host: &dyn Host) -> Result<i64> {
    let mut bytes = [0; 8];
    host.random(&mut bytes)?;
    Ok((u64::from_be_bytes(bytes) % traffic::UNITS as u64) as i64)
}

/// The stored code with the adapter.
pub fn bundle(code: &[u8]) -> Option<Vec<u8>> {
    package::with_module(
        code,
        &format!("{ADAPTER}.py"),
        ADAPTER_SOURCE,
        &format!("{ADAPTER}.handle"),
    )
    .ok()
}

/// What the WSGI application gets of a request.
pub struct Call<'a> {
    pub method: &'a str,
    pub mount: &'a str,
    pub path: &'a str,
    pub query: &'a str,
    /// The name of the server and its port.
    pub host: &'a str,
    pub scheme: &'a str,
    pub headers: Vec<(String, String)>,
    pub body: &'a [u8],
    pub client: IpAddr,
    /// No client waits. The run leaves an interpreter to those that do.
    pub background: bool,
    pub gone: Arc<AtomicBool>,
}

fn server(host: &str) -> (&str, &str) {
    let parts = match host.strip_prefix('[') {
        Some(rest) => rest.split_once("]:"),
        None => host
            .rsplit_once(':')
            .filter(|(name, _)| !name.contains(':')),
    };
    parts.unwrap_or((host, "80"))
}

/// Why a run has no reply, not even one that says so.
pub struct Cancelled;

/// The reply of a version, or the one that says why there is none.
pub fn invoke(
    version: &Version,
    call: &Call<'_>,
    python: Option<&Native>,
) -> std::result::Result<Reply, Cancelled> {
    let Some(code) = bundle(&version.code) else {
        return Ok(plain(500, "The stored version could not be prepared."));
    };
    let (name, port) = server(call.host);
    let event = json!({"method":call.method,"path":call.path,"query":call.query,
        "headers":call.headers,"body":STANDARD.encode(call.body),"scriptName":call.mount,
        "serverName":name,"serverPort":port,"scheme":call.scheme,
        "remoteAddr":call.client.to_string()});
    let mut environment = version.environment.clone();
    for (name, value) in [
        ("GAE_ENV", "standard"),
        ("GAE_RUNTIME", &version.runtime),
        ("GAE_SERVICE", &version.service),
        ("GAE_VERSION", &version.id),
        ("GOOGLE_CLOUD_PROJECT", &PROJECT),
        ("PORT", "8080"),
    ] {
        environment.insert(name.into(), value.into());
    }
    let Some(python) = python else {
        return Ok(plain(503, "The local Python runtime is not available."));
    };
    let silent = |why: &str| {
        plain(
            502,
            &format!("The version did not return a response: {why}"),
        )
    };
    let late = || {
        plain(
            504,
            &format!("The request exceeded the local {LIMIT:?} deadline."),
        )
    };
    let result = python.run(Invocation {
        code,
        handler: format!("{ADAPTER}.handle"),
        event: go_json(&event).unwrap_or_default().into_bytes(),
        context: BTreeMap::from([
            ("service".into(), version.service.clone()),
            ("version".into(), version.id.clone()),
        ]),
        environment,
        timeout: LIMIT,
        background: call.background,
        cancelled: call.gone.clone(),
        ..Default::default()
    });
    let run = match result {
        Ok(run) => run,
        // The wait for an interpreter has no other form of an end.
        Err(e) => {
            return match e.to_string().as_str() {
                "context canceled" => Err(Cancelled),
                "context deadline exceeded" => Ok(late()),
                why => Ok(silent(why)),
            };
        }
    };
    Ok(match run.stopped {
        Some(Termination::Cancelled) => return Err(Cancelled),
        Some(Termination::Deadline) => late(),
        Some(Termination::Overflow) => silent("Function output exceeded 256 KiB"),
        Some(Termination::Exit(code)) => silent(&format!(
            "Python sandbox exited before returning: module closed with exit_code({code})"
        )),
        Some(Termination::Trap(why)) => {
            silent(&format!("Python sandbox exited before returning: {why}"))
        }
        Some(Termination::MissingResult) => silent("Python sandbox returned no result"),
        Some(_) => silent("Python sandbox returned an invalid result"),
        None => {
            let payload: Value = tenka_sim_wire::local::local_unicode(&run.payload)
                .and_then(|text| serde_json::from_slice(&text).ok())
                .unwrap_or_default();
            if run.function_error {
                let text = |name: &str| payload[name].as_str().unwrap_or_default();
                plain(
                    500,
                    &format!(
                        "Internal Server Error: the application raised {}: {}",
                        text("errorType"),
                        text("errorMessage")
                    ),
                )
            } else {
                respond(&payload, version, call.method)
                    .unwrap_or_else(|why| plain(502, &format!("The version returned an {why}.")))
            }
        }
    })
}

/// The headers that an application may set. Cookies, caching, the security
/// policy and cross-origin headers stay with the simulator.
const RETURNED: &[&str] = &[
    "content-type",
    "content-language",
    "content-disposition",
    "etag",
    "last-modified",
    "vary",
];

/// The reply in the payload of a run, which is as untrusted as the guest.
fn respond(
    payload: &Value,
    version: &Version,
    method: &str,
) -> std::result::Result<Reply, &'static str> {
    const FORM: &str = "invalid WSGI response";
    const NONE: &Vec<Value> = &Vec::new();
    let text = |value: &Value| match value {
        Value::Null => Ok(String::new()),
        Value::String(text) => Ok(text.clone()),
        _ => Err(FORM),
    };
    let object = payload.as_object().ok_or(FORM)?;
    let member = |name: &str| object.get(name).unwrap_or(&Value::Null);
    let status = text(member("status"))?;
    let body = text(member("body"))?;
    let mut headers = Vec::new();
    for pair in match member("headers") {
        Value::Null => NONE,
        list => list.as_array().ok_or(FORM)?,
    } {
        let pair = match pair {
            Value::Null => NONE,
            pair => pair.as_array().ok_or(FORM)?,
        };
        let part = |i: usize| text(pair.get(i).unwrap_or(&Value::Null));
        headers.push((part(0)?, part(1)?));
    }
    let code = status.split(' ').next().filter(|code| code.len() == 3);
    let code = code
        .and_then(|c| c.parse().ok())
        .filter(|c| (200..=599).contains(c));
    let (Some(code), Ok(mut body)) = (code, STANDARD.decode(body)) else {
        return Err("invalid WSGI status or body");
    };
    if method == "HEAD" || matches!(code, 204 | 304) {
        body.clear();
    }
    let mut reply = Response::new(body);
    *reply.status_mut() = http::StatusCode::from_u16(code).map_err(|_| FORM)?;
    for (name, value) in headers {
        if !dataplane::is_name(&name) || !RETURNED.contains(&name.to_ascii_lowercase().as_str()) {
            continue;
        }
        if let (Ok(name), Ok(value)) = (
            HeaderName::try_from(name),
            HeaderValue::from_bytes(value.as_bytes()),
        ) {
            reply.headers_mut().append(name, value);
        }
    }
    if reply
        .headers()
        .get("content-type")
        .is_none_or(HeaderValue::is_empty)
    {
        reply.headers_mut().insert(
            "content-type",
            HeaderValue::from_static("text/html; charset=utf-8"),
        );
    }
    if code == 304 {
        reply.headers_mut().remove("content-type");
    }
    let shown = format!("{}/{}", version.service, version.id);
    reply.headers_mut().insert(
        "x-simulator-appengine-version",
        HeaderValue::try_from(shown).map_err(|_| FORM)?,
    );
    Ok(reply)
}
