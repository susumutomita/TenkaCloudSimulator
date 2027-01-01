//! The local address of the application: /appspot/{host}/{path}.
use super::APPSPOT;
use super::{
    serve::{self, Call, Reply, plain},
    store::{self, State},
    target::is_reserved,
};
use crate::PROJECT;
use crate::dataplane;
use crate::front::{Fault, Result};
use crate::text::lossy;
use http::{HeaderValue, Request};
use rusqlite::Connection;
use std::sync::{Arc, atomic::AtomicBool};
use tenka_sim_python::Native;
use tenka_sim_rules::gcp::appengine::{firewall, source::unescape, traffic};

const MOST_BODY: usize = 64 << 10;
const MOST_HEADERS: usize = 32 << 10;
/// Keeps a client at its version when the split is by cookie.
const COOKIE: &str = "GOOGAPPUID";

/// Answers a request to the application under the origin of the simulator.
pub fn handle<'a>(
    state: State<'_>,
    python: &(dyn Fn() -> Option<&'a Native> + 'a),
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Reply {
    let mut cookie = None;
    let mut reply =
        answer(state, python, subject, request, &mut cookie).unwrap_or_else(|fault| match fault {
            Fault::Refused(refusal) => plain(refusal.code, &refusal.message),
            Fault::Internal(_) => plain(500, "The simulator could not read the application state."),
        });
    let headers = reply.headers_mut();
    dataplane::protect(headers);
    headers.insert("cache-control", HeaderValue::from_static("no-store"));
    if let Some(Ok(cookie)) = cookie.map(HeaderValue::try_from) {
        headers.append("set-cookie", cookie);
    }
    reply
}

fn answer<'a>(
    state: State<'_>,
    python: &(dyn Fn() -> Option<&'a Native> + 'a),
    subject: &str,
    request: &Request<Vec<u8>>,
    cookie: &mut Option<String>,
) -> Result<Reply> {
    let uri = request.uri();
    let path = uri.path().strip_prefix("/appspot").unwrap_or_default();
    let path = path.strip_prefix('/').unwrap_or_default();
    let (host, _) = path.split_once('/').unwrap_or((path, ""));
    if host.is_empty() {
        let text = format!(
            "Name an App Engine hostname: {APPSPOT}<PROJECT_ID>.<REGION_ID>.r.appspot.com/"
        );
        return Ok(plain(404, &text));
    }
    if subject.is_empty() {
        let text = "An authenticated simulator session is required.";
        return Ok(plain(401, text));
    }
    let mount = format!("{APPSPOT}{host}");
    let Some(mut path) = unescape(&path[host.len()..]) else {
        return Ok(plain(400, "The request path is not valid."));
    };
    if path.is_empty() {
        path.push(b'/');
    }
    let Some(client) = dataplane::client(request) else {
        let text = "Forbidden: the client address is unknown.";
        return Ok(plain(403, text));
    };
    let scheme = uri.scheme_str().unwrap_or("http");
    let version = state.read(|db| {
        serve::choose(
            db,
            |rules| firewall::allows(rules, client),
            |location| locate(db, host, location),
            |service| match service.shard_by.as_str() {
                "RANDOM" => serve::random_point(state.host),
                "COOKIE" => {
                    let given = dataplane::cookies(request.headers()).find(|c| c.0 == COOKIE);
                    if let Some(point) = given.and_then(|(_, value)| traffic::kept(value)) {
                        return Ok(point);
                    }
                    let point = serve::random_point(state.host)?;
                    // A client without TLS would not send a Secure one back.
                    let secure = if scheme == "https" { " Secure;" } else { "" };
                    *cookie = Some(format!(
                        "{COOKIE}={point}; Path={mount}/; HttpOnly;{secure} SameSite=Strict"
                    ));
                    Ok(point)
                }
                _ => Ok(traffic::point(&service.id, client)),
            },
        )
    });
    // The cookie is only for a client that reached its version.
    let version = version.inspect_err(|_| *cookie = None)?;
    let headers: Vec<(String, String)> = dataplane::headers(request.headers())
        .into_iter()
        .filter(|(name, _)| *name != "authorization" && !is_reserved(name))
        .map(|(name, value)| (name.to_owned(), lossy(&value)))
        .collect();
    let size: usize = headers.iter().map(|(n, v)| n.len() + v.len()).sum();
    if size > MOST_HEADERS {
        return Ok(plain(431, "Request headers exceed the local 32 KiB limit."));
    }
    if request.body().len() > MOST_BODY {
        let text = "Request bodies are limited locally to 64 KiB.";
        return Ok(plain(413, text));
    }
    let server = request.headers().get("host");
    let server = server.and_then(|host| host.to_str().ok());
    let call = Call {
        method: request.method().as_str(),
        mount: &mount,
        path: &lossy(&path),
        query: uri.query().unwrap_or_default(),
        host: server
            .or(uri.authority().map(|a| a.as_str()))
            .unwrap_or_default(),
        scheme,
        headers,
        body: request.body(),
        client,
        background: false,
        gone: request
            .extensions()
            .get::<Arc<AtomicBool>>()
            .cloned()
            .unwrap_or_default(),
    };
    // Nobody reads the reply of a client that is gone.
    Ok(serve::invoke(&version, &call, python())
        .unwrap_or_else(|_| plain(502, "The version did not return a response.")))
}

/// The service and the version that a host names, the version empty for the
/// split of the service.
fn locate(db: &Connection, host: &str, location: &str) -> Result<Option<(String, String)>> {
    use traffic::Named;
    let found = |answer: Result<()>| match answer {
        Ok(()) => Ok(true),
        Err(Fault::Refused(_)) => Ok(false),
        Err(e) => Err(e),
    };
    Ok(match traffic::host(host, &PROJECT, location) {
        None => None,
        Some(Named::Service(service)) => Some((service, String::new())),
        Some(Named::Version(service, version)) => Some((service, version)),
        Some(Named::Either(id)) => {
            if found(store::service(db, &id).map(drop))? {
                Some((id, String::new()))
            } else if found(store::version(db, "default", &id).map(drop))? {
                Some(("default".into(), id))
            } else {
                None
            }
        }
    })
}
