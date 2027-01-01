//! Requests to the deployed functions: those of the owner of the project below
//! /cloudfunctions/{host of the function}/{ID}, and the events of Eventarc.
use super::{SERVED, interpreter::run, store};
use crate::front::{Fault, Result};
use crate::{OWNER, PROJECT, dataplane, eventarc, jobs, rest::go_json};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderMap, HeaderName, HeaderValue, Request, Response, header};
use serde::Deserialize;
use serde_json::json;
use tenka_sim_rules::gcp::cloudfunctions::{REGIONS, returns, valid_id};

const MOST_BODY: usize = 64 << 10;
const MOST_HEADERS: usize = 32 << 10;
const MOST_URL: usize = 8 << 10;

/// The name of the server that has the functions of a location.
pub fn host(location: &str) -> String {
    format!("{location}-{PROJECT}.cloudfunctions.net")
}

struct Asked<'a> {
    method: &'a str,
    path: &'a [u8],
    query: &'a str,
    client: String,
    headers: Vec<(String, Vec<u8>)>,
    body: &'a [u8],
    /// Whether a client waits for the answer. None waits for that to an event.
    waits: bool,
}

/// Why a run has no value.
pub enum Stop {
    /// Said to the caller, with the status of the answer.
    Said(u16, String),
    Fault(Fault),
}
impl From<Fault> for Stop {
    fn from(fault: Fault) -> Self {
        Self::Fault(fault)
    }
}

/// What a function answered, or what Cloud Run would answer for it.
enum Reply {
    Given(Given),
    Failed(u16, String),
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Given {
    status: i64,
    headers: Vec<(String, String)>,
    body: String,
}

/// Sends a request to a function. An error is one of the state, or that there
/// is no such function.
fn invoke(call: &jobs::Call<'_>, location: &str, id: &str, q: &Asked<'_>) -> Result<Reply> {
    let r = jobs::transact(call.db, |tx| store::get(tx, location, id))?;
    let headers: Vec<_> = q
        .headers
        .iter()
        .map(|(name, value)| (name, String::from_utf8_lossy(value)))
        .collect();
    let event = json!({
        "method": q.method, "path": String::from_utf8_lossy(q.path), "query": q.query,
        "url": format!("{}{}", r.function.url, dataplane::escape(q.path)),
        "scheme": "https", "host": host(location), "remoteAddr": q.client,
        "headers": headers, "body": STANDARD.encode(q.body),
    });
    Ok(match run::<Given>(call, &r, event, q.waits) {
        Ok(given) if (200..=599).contains(&given.status) => Reply::Given(given),
        Ok(_) => Reply::Failed(500, "The function returned an invalid status.".into()),
        Err(Stop::Said(status, why)) => Reply::Failed(status, why),
        Err(Stop::Fault(fault)) => return Err(fault),
    })
}

/// Sends an event to a function.
pub fn receive(
    call: &jobs::Call<'_>,
    location: &str,
    function: &str,
    event: &eventarc::Event,
) -> eventarc::Outcome {
    let failed = |code: &str, problem: String| eventarc::Outcome::Failed {
        code: code.into(),
        problem,
    };
    let broken = || {
        failed(
            "INTERNAL",
            "the simulator could not run the function.".into(),
        )
    };
    let Ok(body) = go_json(&event.data) else {
        return broken();
    };
    let asked = Asked {
        method: "POST",
        path: b"/",
        query: "",
        client: String::new(),
        headers: event
            .headers()
            .into_iter()
            .map(|(name, value)| (name, value.into_bytes()))
            .collect(),
        body: body.as_bytes(),
        waits: false,
    };
    let (status, why) = match invoke(call, location, function, &asked) {
        Ok(Reply::Given(given)) => (given.status, String::new()),
        Ok(Reply::Failed(429, _)) => return eventarc::Outcome::Busy,
        Ok(Reply::Failed(status, why)) => (status.into(), why),
        Err(Fault::Refused(refusal)) => return failed(refusal.status, refusal.message),
        Err(Fault::Internal(_)) => return broken(),
    };
    if status > 299 {
        return failed(
            "UNKNOWN",
            format!("the function answered with {status}. {why}"),
        );
    }
    eventarc::Outcome::Taken
}

/// An answer of the simulator itself.
struct Plain(u16, String);

/// Sends a request of the project owner to a deployed function.
pub fn serve(
    call: &jobs::Call<'_>,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut headers = HeaderMap::new();
    let (status, body) = match answer(call, subject, request, &mut headers) {
        Ok((status, body)) => (status, body),
        Err(Plain(status, text)) => {
            let kind = HeaderValue::from_static("text/plain; charset=utf-8");
            headers.insert(header::CONTENT_TYPE, kind);
            (status, format!("{text}\n").into_bytes())
        }
    };
    dataplane::protect(&mut headers);
    headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    let mut response = Response::new(
        if request.method() == "HEAD" || matches!(status, 204 | 304) {
            Vec::new()
        } else {
            body
        },
    );
    *response.headers_mut() = headers;
    *response.status_mut() = http::StatusCode::from_u16(status).expect("a status from 200 to 599");
    response
}

fn answer(
    call: &jobs::Call<'_>,
    subject: &str,
    request: &Request<Vec<u8>>,
    out: &mut HeaderMap,
) -> std::result::Result<(u16, Vec<u8>), Plain> {
    let plain = |status, text: &str| Err(Plain(status, text.into()));
    if subject.is_empty() {
        return plain(401, "An authenticated simulator session is required.");
    }
    if subject != OWNER.get() {
        return plain(
            403,
            "Permission run.routes.invoke denied: only the owner of the local project can call its functions.",
        );
    }
    let path = request.uri().path();
    let mut parts = path.strip_prefix(SERVED).unwrap_or(path).splitn(3, '/');
    let (server, id, rest) = (parts.next(), parts.next(), parts.next());
    let location = REGIONS
        .into_iter()
        .find(|region| server == Some(host(region).as_str()));
    let (Some(location), Some(id)) = (location, id.filter(|id| valid_id(id))) else {
        return plain(
            404,
            &format!(
                "There is no such function. Its address is {SERVED} and the url of the function without https://."
            ),
        );
    };
    let Some(rest) = dataplane::unescape(rest.unwrap_or_default()) else {
        return plain(400, "The path of the request is not valid.");
    };
    let query = request.uri().query().unwrap_or_default();
    if rest.len() + query.len() > MOST_URL {
        return plain(
            414,
            &format!(
                "The path and the query are larger than the limit of the simulator, {MOST_URL} bytes."
            ),
        );
    }
    let mut headers = dataplane::headers(request);
    headers.retain(|(name, _)| name != "Authorization");
    let size: usize = headers.iter().map(|(n, v)| n.len() + v.len()).sum();
    if size > MOST_HEADERS {
        return plain(
            431,
            &format!(
                "The headers are larger than the limit of the simulator, {MOST_HEADERS} bytes."
            ),
        );
    }
    if request.body().len() > MOST_BODY {
        return plain(
            413,
            &format!(
                "The body is larger than the limit of the simulator, {MOST_BODY} bytes, or could not be read."
            ),
        );
    }
    let asked = Asked {
        method: request.method().as_str(),
        path: &[b"/", &rest[..]].concat(),
        query,
        client: dataplane::client(request).map_or_else(String::new, |at| at.to_string()),
        headers,
        body: request.body(),
        waits: true,
    };
    let given = match invoke(call, location, id, &asked) {
        Ok(Reply::Given(given)) => given,
        Ok(Reply::Failed(status, why)) => return Err(Plain(status, why)),
        Err(Fault::Refused(refusal)) => return Err(Plain(refusal.code, refusal.message)),
        Err(Fault::Internal(_)) => {
            return plain(500, "The simulator could not run the function.");
        }
    };
    for (name, value) in &given.headers {
        // A value that HTTP cannot carry is left out.
        if returns(name)
            && let Ok(name) = HeaderName::from_bytes(name.as_bytes())
            && let Ok(value) = HeaderValue::from_bytes(value.trim_matches([' ', '\t']).as_bytes())
        {
            out.append(name, value);
        }
    }
    if given.status == 304 {
        out.remove(header::CONTENT_TYPE);
    } else if out
        .get(header::CONTENT_TYPE)
        .is_none_or(HeaderValue::is_empty)
    {
        let html = HeaderValue::from_static("text/html; charset=utf-8");
        out.insert(header::CONTENT_TYPE, html);
    }
    let status = u16::try_from(given.status).unwrap_or(500);
    match STANDARD.decode(&given.body) {
        Ok(body) => Ok((status, body)),
        Err(_) => plain(
            500,
            "The function returned something that is not a response.",
        ),
    }
}
