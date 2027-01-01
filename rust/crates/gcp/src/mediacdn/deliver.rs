//! The delivery of the objects of local buckets.
//! /_simulator/providers/gcp/edgecache/SERVICE/HOST/PATH stands for a request to
//! http://HOST/PATH that reached the service.
use super::cache::{self, Answer, Kept, Place};
use super::content::{self, Content};
use super::store::{self, hex};
use super::{TOOLS, nanos};
use crate::front::{Fault, Result};
use crate::{PROJECT, moment};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{HeaderName, HeaderValue, Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use std::collections::BTreeSet;
use std::net::{IpAddr, SocketAddr};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::ENVIRONMENT;
use tenka_sim_rules::gcp::mediacdn::cache::{Mode, Outcome, client_control, keeps};
use tenka_sim_rules::gcp::mediacdn::check::{METHODS, is_host};
use tenka_sim_rules::gcp::mediacdn::model::{CacheKeyPolicy, Keyset, Origin, Service};
use tenka_sim_rules::gcp::mediacdn::route::{
    Asked, Chosen, Headers, cookies, normalize, redirect_code,
};
use tenka_sim_rules::gcp::mediacdn::sign::{self, Signature, UNSIGNED};
use tenka_sim_rules::gcp::mediacdn::{KEYSETS, ORIGINS, SERVICES, last, unescape};

pub const PREFIX: &str = "/_simulator/providers/gcp/edgecache/";
/// The documented bounds of a request.
const MOST_HEADER: usize = 16 << 10;
const MOST_BODY: usize = 16 << 10;
/// Over all origins of a request.
const MOST_ATTEMPTS: i64 = 4;
/// The same bound as the one of Cloud Storage for an object.
const MOST_OBJECT: i64 = 1 << 20;
const SECOND: i64 = 1_000_000_000;

const ROUTE: &str = "x-simulator-media-cdn-route";
const LOCATION: &str = "x-simulator-media-cdn-location";
const REASON: &str = "x-simulator-media-cdn-reason";
const CACHE: &str = "x-simulator-media-cdn-cache";
const ORIGIN: &str = "x-simulator-media-cdn-origin";
const CONTROL: &str = "x-simulator-media-cdn-cache-control";

/// Keeps served HTML in an opaque sandbox without scripts: it never runs code
/// with the authority of the origin of the simulator.
const SECURITY: &str = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox";

/// The status and the body of an answer.
type Body = (u16, Vec<u8>);

fn plain(reply: &mut Headers, status: u16, message: &str) -> Body {
    reply.set("content-type", "text/plain; charset=utf-8");
    (status, format!("{message}\n").into_bytes())
}

/// The headers that the client meant for the served content: those of the
/// simulator, its credentials and those of the connection are left out.
fn meant(headers: &http::HeaderMap) -> Headers {
    const LEFT_OUT: [&str; 10] = [
        "cookie",
        "connection",
        "keep-alive",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
        "content-length",
        "x-amz-security-token",
        "host",
    ];
    let own = |value: &HeaderValue| {
        let value = String::from_utf8_lossy(value.as_bytes());
        value.contains("Credential=TCSIM")
    };
    let mut out = Headers::default();
    for (name, value) in headers {
        let text = name.as_str();
        if ["x-simulator-", "x-tenkacloud-", "proxy-"]
            .iter()
            .any(|prefix| text.starts_with(prefix))
            || LEFT_OUT.contains(&text)
            || text == "authorization" && headers.get(name).is_some_and(own)
        {
            continue;
        }
        out.0.push((text.into(), value.as_bytes().to_vec()));
    }
    let lines = headers.get_all("cookie");
    let kept: Vec<Vec<u8>> = cookies(lines.iter().map(HeaderValue::as_bytes))
        .into_iter()
        .filter(|(name, _)| !name.starts_with(b"tcsim_"))
        .map(|(name, value)| [name, value].join(&b'='))
        .collect();
    if !kept.is_empty() {
        out.set("cookie", kept.join(&b"; "[..]));
    }
    out
}

/// What a request is, or the refusal of it.
fn read<'a>(
    request: &'a Request<Vec<u8>>,
    address: &str,
) -> std::result::Result<Asked<'a>, (u16, String)> {
    let (authority, path) = address.split_once('/').unwrap_or((address, ""));
    let authority = tenka_sim_rules::policy::lower(authority);
    let (host, port) = authority.split_once(':').unwrap_or((&authority, ""));
    let number = port.bytes().all(|b| b.is_ascii_digit()) && port.parse::<u16>().is_ok();
    if !(port.is_empty() || number) || !is_host(host) {
        let message = format!("Name a service, a host and a path: {PREFIX}SERVICE/HOST/PATH");
        return Err((400, message));
    }
    let asked = Asked {
        method: request.method().as_str(),
        scheme: tenka_sim_wire::scheme(request),
        host: host.into(),
        authority,
        path: format!("/{path}"),
        query: request.uri().query().unwrap_or_default().into(),
        headers: meant(request.headers()),
    };
    let list = &asked.headers.0;
    let names: BTreeSet<&str> = list.iter().map(|(name, _)| name.as_str()).collect();
    let size = asked.path.len()
        + asked.query.len()
        + names.iter().map(|name| name.len()).sum::<usize>()
        + list.iter().map(|(_, value)| value.len()).sum::<usize>();
    let refused = |status, message: &str| Err((status, message.into()));
    if size > MOST_HEADER {
        return refused(
            431,
            "The path and the headers of a request have at most 16 KiB.",
        );
    }
    if request.body().len() > MOST_BODY {
        return refused(413, "The body of a request has at most 16 KiB.");
    }
    if !request.body().is_empty() {
        return refused(
            400,
            "The simulator only reads objects through Media CDN, so the request must not have a body.",
        );
    }
    Ok(asked)
}

pub fn serve(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
    rest: &str,
) -> Response<Vec<u8>> {
    let mut reply = Headers::default();
    for (name, value) in [
        ("content-security-policy", SECURITY),
        ("x-content-type-options", "nosniff"),
        ("referrer-policy", "no-referrer"),
        ("cross-origin-resource-policy", "same-origin"),
        ("cache-control", "no-store"),
    ] {
        reply.set(name, value);
    }
    let (id, address) = rest.split_once('/').unwrap_or((rest, ""));
    let (status, mut body) = if subject.is_empty() {
        let message = "An authenticated simulator session is required.";
        plain(&mut reply, 401, message)
    } else {
        match read(request, address) {
            Ok(asked) => {
                let edge = Edge { host, request, id };
                edge.answer(db, asked, &mut reply).unwrap_or_else(|_| {
                    let message = "The simulator could not read the configuration or the object.";
                    plain(&mut reply, 500, message)
                })
            }
            Err((status, message)) => plain(&mut reply, status, &message),
        }
    };
    if request.method() == "HEAD" {
        body.clear();
    }
    let mut response = Response::new(body);
    *response.status_mut() = http::StatusCode::from_u16(status).unwrap_or_default();
    for (name, value) in reply.0 {
        // The configuration holds only valid headers, and an object a valid type.
        if let (Ok(name), Ok(value)) = (HeaderName::try_from(name), HeaderValue::try_from(value)) {
            response.headers_mut().append(name, value);
        }
    }
    response
}

/// An answer of an origin or the cache, with what the cache did and why it did
/// not store it.
struct Fetched {
    kept: Option<Kept>,
    outcome: Outcome,
    why: String,
}

struct Edge<'a> {
    host: &'a dyn Host,
    request: &'a Request<Vec<u8>>,
    /// Of the service.
    id: &'a str,
}

impl Edge<'_> {
    fn answer(&self, db: &mut Connection, asked: Asked<'_>, reply: &mut Headers) -> Result<Body> {
        let tx = db.transaction()?;
        let (seq, service) = match store::read::<Service>(&tx, &SERVICES, self.id) {
            Err(Fault::Refused(_)) => {
                let message = "The project has no Media CDN service of this name.";
                return Ok(plain(reply, 404, message));
            }
            other => other?,
        };
        let body = self.route(&tx, (seq, &service), asked, reply)?;
        tx.commit()?;
        Ok(body)
    }

    fn route(
        &self,
        tx: &Transaction<'_>,
        (seq, service): (i64, &Service),
        mut asked: Asked<'_>,
        reply: &mut Headers,
    ) -> Result<Body> {
        // A signed path component is not a part of the URL. Without a route that
        // asks for signatures, it is a path like any other.
        let sent = asked.path.clone();
        let split = sign::without_token(&sent);
        let (mut raw, mut component) = (split.rest, split.signed);
        asked.path = normalize(&raw);
        let mut route = service.route(&asked);
        let signed = |route: &std::result::Result<Chosen<'_>, String>| {
            route
                .as_ref()
                .is_ok_and(|chosen| sign::keyset(chosen.rule.policy()).is_some())
        };
        if component.is_some() && !signed(&route) {
            (raw, component) = (sent.clone(), None);
            asked.path = normalize(&raw);
            route = service.route(&asked);
        }
        let chosen = match route {
            Ok(chosen) => chosen,
            Err(why) => return Ok(plain(reply, 404, &why)),
        };
        reply.set(
            ROUTE,
            format!("{}/{}", chosen.matcher, chosen.rule.priority),
        );
        let allowed: Vec<&str> = match &chosen.rule.route_methods {
            Some(methods) => methods.allowed_methods.iter().map(String::as_str).collect(),
            None => METHODS.to_vec(),
        };
        if !allowed.contains(&asked.method) {
            reply.set("allow", allowed.join(", "));
            return Ok(plain(reply, 405, "The route does not allow this method."));
        }
        let mut unique = [0; 16];
        self.host.random(&mut unique)?;
        reply.set("server", "Google-Edge-Cache");
        reply.set("x-request-id", hex(&unique));
        if let Some(redirect) = &chosen.rule.url_redirect {
            respond(&chosen, reply, &asked, "", "");
            // The browser stays in the simulator. LOCATION has what Media CDN
            // sends.
            let (host, rest) = chosen.target(redirect, &asked);
            let target = format!("{}://{host}{rest}", asked.scheme);
            reply.set("location", format!("{PREFIX}{}/{host}{rest}", self.id));
            let code = redirect_code(&redirect.redirect_response_code).ok_or("unknown code")?;
            let answer = plain(reply, code, &format!("The route redirects to {target}"));
            reply.set(LOCATION, target);
            return Ok(answer);
        }
        let policy = chosen.rule.policy();
        if let (Some(policy), Some(name)) = (policy, sign::keyset(policy)) {
            let signature = Signature::of(&mut asked, &raw, component, &TOOLS);
            let name = last(name);
            let (_, keyset) = store::read::<Keyset>(tx, &KEYSETS, name)?;
            let client = self.request.extensions().get::<SocketAddr>();
            let client: Option<IpAddr> = client.map(|at| at.ip().to_canonical());
            let now = nanos(self.host).div_euclid(SECOND);
            let why = match signature {
                Some(signature) => {
                    let keys = (name, &keyset.public_keys[..]);
                    signature.refusal(&asked, policy, keys, now, client, &TOOLS)
                }
                None => Some(UNSIGNED),
            };
            if let Some(why) = why {
                return Ok(plain(reply, 403, why));
            }
        }
        if asked.method == "OPTIONS" {
            let message = "The simulator does not send OPTIONS to a bucket.";
            return Ok(plain(reply, 501, message));
        }
        let Fetched { kept, outcome, why } = self.fetch(tx, seq, &chosen, &mut asked)?;
        if !why.is_empty() {
            reply.set(REASON, why.as_str());
        }
        let Some(Kept {
            answer,
            filled,
            expires,
        }) = kept
        else {
            respond(&chosen, reply, &asked, "", "");
            let message = format!("502 Bad Gateway: no origin answered. {why}");
            return Ok(plain(reply, 502, &message));
        };
        reply.set(CACHE, outcome.text());
        reply.set(ORIGIN, answer.origin.as_str());
        reply.set("content-type", answer.kind.as_str());
        if outcome == Outcome::Hit {
            let age = (nanos(self.host) - filled) / SECOND;
            reply.set("age", age.to_string());
        }
        let stored = (expires - filled) / SECOND;
        reply.set(CONTROL, client_control(policy, outcome, stored));
        if answer.status != 200 {
            respond(&chosen, reply, &asked, outcome.text(), &answer.origin);
            return Ok((answer.status, answer.data));
        }
        reply.set("etag", answer.etag.as_str());
        respond(&chosen, reply, &asked, outcome.text(), &answer.origin);
        let mut boundary = [0; 30];
        self.host.random(&mut boundary)?;
        let object = Content {
            data: &answer.data,
            etag: &answer.etag,
            updated: answer.updated,
        };
        let mut given = Headers::default();
        for (name, value) in self.request.headers() {
            given
                .0
                .push((name.as_str().into(), value.as_bytes().to_vec()));
        }
        Ok(content::serve(&given, reply, &object, &hex(&boundary)))
    }

    /// The answer from the cache or an origin.
    fn fetch(
        &self,
        tx: &Transaction<'_>,
        seq: i64,
        chosen: &Chosen<'_>,
        asked: &mut Asked<'_>,
    ) -> Result<Fetched> {
        let policy = chosen.rule.policy();
        if let Some(action) = &chosen.rule.header_action {
            let (remove, add) = (
                &action.request_headers_to_remove,
                &action.request_headers_to_add,
            );
            let authority = &asked.authority;
            asked.headers.change(remove, add, |_| authority.clone());
        }
        let now = nanos(self.host);
        let unkept = |answer: Option<Answer>| {
            answer.map(|answer| Kept {
                answer,
                filled: now,
                expires: now,
            })
        };
        if Mode::of(policy) == Mode::Bypass {
            let (answer, why) = fill(tx, chosen, &asked.path)?;
            return Ok(Fetched {
                kept: unkept(answer),
                outcome: Outcome::Bypassed,
                why,
            });
        }
        let usual = CacheKeyPolicy::default();
        let named = policy.and_then(|policy| policy.cache_key_policy.as_ref());
        let key = named.unwrap_or(&usual).key(asked);
        let place = Place {
            service: seq,
            key: &key,
            host: &asked.host,
            path: &asked.path,
        };
        if let Some(kept) = cache::get(tx, &place, now)? {
            return Ok(Fetched {
                kept: Some(kept),
                outcome: Outcome::Hit,
                why: String::new(),
            });
        }
        let (answer, why) = fill(tx, chosen, &asked.path)?;
        let mut fetched = Fetched {
            kept: unkept(answer),
            outcome: Outcome::Uncached,
            why,
        };
        if let Some(kept) = &mut fetched.kept {
            match keeps(policy, kept.answer.status, &asked.headers) {
                // With a TTL of 0 the next request asks the origin again.
                Ok(seconds) => {
                    kept.expires = now.saturating_add(seconds.saturating_mul(SECOND));
                    cache::put(tx, &place, kept)?;
                    fetched.outcome = Outcome::Miss;
                }
                Err(why) => fetched.why = why.into(),
            }
        }
        Ok(fetched)
    }
}

/// Applies the response header actions of the route.
fn respond(
    chosen: &Chosen<'_>,
    reply: &mut Headers,
    asked: &Asked<'_>,
    outcome: &str,
    origin: &str,
) {
    if let Some(action) = &chosen.rule.header_action {
        let (remove, add) = (
            &action.response_headers_to_remove,
            &action.response_headers_to_add,
        );
        reply.change(remove, add, |variable| {
            match variable {
                "{host}" => &asked.authority,
                "{origin_name}" => origin,
                "{cdn_cache_status}" => outcome,
                _ => "",
            }
            .into()
        });
    }
}

/// Asks the origin of the route and then its failover origins. An answer that
/// makes another attempt is not returned to the client.
fn fill(tx: &Transaction<'_>, chosen: &Chosen<'_>, path: &str) -> Result<(Option<Answer>, String)> {
    let path = chosen.rewrite(path);
    let mut id = last(&chosen.rule.origin).to_owned();
    let (mut why, mut attempts) = (String::new(), 0);
    while !id.is_empty() {
        let (_, origin) = store::read::<Origin>(tx, &ORIGINS, &id)?;
        for _ in 0..origin.max_attempts.max(1).min(MOST_ATTEMPTS - attempts) {
            attempts += 1;
            let answer = ask(tx, &origin, &id, &path)?;
            let status = answer.as_ref().map(|answer| answer.status);
            let again = origin.retries(status);
            why = match answer {
                Some(answer) if !again => return Ok((Some(answer), String::new())),
                Some(_) => {
                    format!("The origin {id} answered with a status that its retryConditions name.")
                }
                None => format!(
                    "The origin {id} is not a bucket of the simulator, which contacts no other origin."
                ),
            };
            if !again {
                return Ok((None, why));
            }
        }
        if attempts == MOST_ATTEMPTS {
            break;
        }
        id = last(&origin.failover_origin).to_owned();
    }
    Ok((None, why))
}

/// Reads an object as Cloud Storage serves it, None if the origin is not a
/// bucket: the simulator does not contact it.
fn ask(tx: &Transaction<'_>, origin: &Origin, id: &str, path: &str) -> Result<Option<Answer>> {
    let Some(bucket) = origin.bucket() else {
        return Ok(None);
    };
    let name = unescape(path.strip_prefix('/').unwrap_or(path), false)
        .and_then(|name| String::from_utf8(name).ok())
        .filter(|name| !name.is_empty());
    let found = match name {
        Some(name) => object(tx, id, bucket, &name)?,
        None => None,
    };
    Ok(Some(found.unwrap_or_else(|| Answer {
        status: 404,
        origin: id.into(),
        data: b"<?xml version='1.0' encoding='UTF-8'?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>".to_vec(),
        kind: "application/xml; charset=UTF-8".into(),
        etag: String::new(),
        updated: 0,
    })))
}

/// An object of a bucket of the project.
fn object(tx: &Transaction<'_>, id: &str, bucket: &str, name: &str) -> Result<Option<Answer>> {
    let found: Option<(i64, Vec<u8>, String, String, String)> = tx
        .query_row(
            "SELECT length(o.data), CASE WHEN length(o.data)<=?1 THEN o.data ELSE x'' END, o.content_type, o.md5, o.updated FROM gcp_storage_objects o
 JOIN gcp_storage_buckets b ON b.environment=o.environment AND b.name=o.bucket WHERE b.environment=?2 AND b.project=?3 AND b.name=?4 AND o.name=?5",
            params![MOST_OBJECT, ENVIRONMENT, PROJECT.get(), bucket, name],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
        )
        .optional()?;
    let Some((size, data, kind, digest, updated)) = found else {
        return Ok(None);
    };
    if size > MOST_OBJECT {
        return Err("the object is too large".into());
    }
    let digest = STANDARD
        .decode(digest)
        .map_err(|error| Fault::Internal(error.to_string()))?;
    let updated = moment::parse(&updated).ok_or("the time of the object is not valid")?;
    Ok(Some(Answer {
        status: 200,
        origin: id.into(),
        data,
        kind,
        etag: format!("\"{}\"", hex(&digest)),
        updated: i64::try_from(updated.div_euclid(moment::SECOND)).unwrap_or_default(),
    }))
}
