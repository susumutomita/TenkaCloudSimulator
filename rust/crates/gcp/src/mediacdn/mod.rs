//! Media CDN: the edge cache services, origins and keysets of the Network
//! Services API v1, and the local path to a service.
mod cache;
mod content;
mod deliver;
mod ed25519;
mod fields;
mod store;

use crate::front::{Fault, Result, Values, exhausted, fault, first, parameters, unserved, wrong};
use crate::{OWNER, PROJECT, rest};
use base64::{Engine, alphabet, engine::GeneralPurpose, engine::general_purpose};
use http::{HeaderValue, Request, Response};
use rusqlite::{Connection, Transaction};
use serde::Deserialize;
use serde_json::{Value, json};
use std::{borrow::Cow, fmt::Write};
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::mediacdn::cache::{Invalidation, tag};
use tenka_sim_rules::gcp::mediacdn::check::{is_host_rule, url_path};
use tenka_sim_rules::gcp::mediacdn::model::Service;
use tenka_sim_rules::gcp::mediacdn::{Kind, SERVICES, Tools, clip};

const PREFIX: &str = "/networkservices/v1/";
/// The path of the services. It is the simulator's own: a service has no edge
/// location, address, certificate or DNS name.
const EDGE: &str = "/edgecache/";
const MOST_BODY: usize = 128 << 10;

static TOOLS: Tools = Tools {
    base64: base64url,
    verify: ed25519::verify,
};

/// Base64 in the URL alphabet without padding. As in Go, the bits that the last
/// letter has too many may be set.
fn base64url(text: &str) -> Option<Vec<u8>> {
    const LAX: GeneralPurpose = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        general_purpose::NO_PAD.with_decode_allow_trailing_bits(true),
    );
    let text = text.replace(['\r', '\n'], "");
    LAX.decode(text).ok()
}

/// A path as Go writes it: one with a letter that must be escaped has all of
/// its escapes in one form.
fn escaped(path: &str) -> Cow<'_, str> {
    let plain = |b: u8| b.is_ascii_alphanumeric() || b"$&+,-./:;=@_~".contains(&b);
    if path.bytes().all(|b| plain(b) || b"!'()*[]%".contains(&b)) {
        return path.into();
    }
    let Some(bytes) = tenka_sim_rules::gcp::mediacdn::unescape(path, false) else {
        return path.into();
    };
    let mut out = String::new();
    for byte in bytes {
        if plain(byte) {
            out.push(byte.into());
        } else {
            let _ = write!(out, "%{byte:02X}");
        }
    }
    out.into()
}

/// The parts of a path of the API. The rest of the Network Services API belongs
/// to the catalog.
fn parts(path: &str) -> Option<Vec<&str>> {
    let parts: Vec<&str> = path.strip_prefix(PREFIX)?.split('/').collect();
    let ours = matches!(parts[..], ["projects", _, "locations", _, kind, ..] if kind.starts_with("edgeCache"));
    ours.then_some(parts)
}

pub fn owns(path: &str) -> bool {
    path.starts_with(EDGE) || parts(path).is_some()
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Verb {
    Create,
    List,
    Get,
    Patch,
    Delete,
    Invalidate,
}

impl Verb {
    const ALL: [Self; 6] = [
        Self::Create,
        Self::List,
        Self::Get,
        Self::Patch,
        Self::Delete,
        Self::Invalidate,
    ];

    /// The name in the discovery document and the one of the IAM permission.
    fn names(self) -> (&'static str, &'static str) {
        match self {
            Self::Create => ("create", "create"),
            Self::List => ("list", "list"),
            Self::Get => ("get", "get"),
            Self::Patch => ("patch", "update"),
            Self::Delete => ("delete", "delete"),
            Self::Invalidate => ("invalidateCache", "invalidateCache"),
        }
    }

    fn of(kind: &Kind, method: &str, custom: Option<Option<&str>>) -> Option<Self> {
        Some(match (method, custom) {
            ("POST", None) => Self::Create,
            ("GET", None) => Self::List,
            ("GET", Some(None)) => Self::Get,
            ("PATCH", Some(None)) => Self::Patch,
            ("DELETE", Some(None)) => Self::Delete,
            ("POST", Some(Some("invalidateCache"))) if *kind == SERVICES => Self::Invalidate,
            _ => return None,
        })
    }
}

pub fn capabilities(_: &Connection) -> rusqlite::Result<Option<Value>> {
    let mut methods: Vec<String> = store::KINDS
        .iter()
        .flat_map(|kind| Verb::ALL.map(|verb| (*kind, verb)))
        .filter(|(kind, verb)| *verb != Verb::Invalidate || **kind == SERVICES)
        .map(|(kind, verb)| format!("projects.locations.{}.{}", kind.collection, verb.names().0))
        .collect();
    methods.sort_unstable();
    Ok(Some(json!({
        "console": true,
        "project": PROJECT,
        "endpoint": "/_simulator/providers/gcp/networkservices/v1",
        "delivery": format!("{}{{service}}/{{host}}/{{path}}", deliver::PREFIX),
        "reference": "/_simulator/docs/gcp-media-cdn.html",
        "methods": methods,
    })))
}

fn query(raw: &str, known: &[&str]) -> Result<Values> {
    let values = parameters(raw).ok_or_else(|| wrong("Malformed query parameters."))?;
    for (name, given) in &values {
        let common = match name.as_str() {
            "prettyPrint" => true,
            "alt" => given[0] == "json",
            "$alt" => given[0].starts_with("json"),
            _ => false,
        };
        if given.len() != 1 || !common && !known.contains(&name.as_str()) {
            return Err(wrong(format!(
                "The query parameter {} is repeated or not one of this method.",
                clip(name)
            )));
        }
    }
    Ok(values)
}

/// A request to a served method, before any other check.
struct Call<'a> {
    parts: Vec<&'a str>,
    kind: &'static Kind,
    verb: Verb,
    /// Of the resource, empty for a method of the collection.
    id: &'a str,
}

impl<'a> Call<'a> {
    fn of(method: &str, path: &'a str) -> Option<Self> {
        let parts = parts(path)?;
        let kind = store::KINDS.iter().find(|k| k.collection == parts[4])?;
        let (id, custom) = match parts[5..] {
            [] => ("", None),
            [id] => match id.split_once(':') {
                Some((id, custom)) => (id, Some(Some(custom))),
                None => (id, Some(None)),
            },
            _ => return None,
        };
        let verb = Verb::of(kind, method, custom)?;
        Some(Self {
            parts,
            kind,
            verb,
            id,
        })
    }

    fn permission(&self) -> String {
        let permission = self.verb.names().1;
        format!("networkservices.{}.{permission}", self.kind.collection)
    }

    fn answer(
        &self,
        db: &mut Connection,
        host: &dyn Host,
        subject: &str,
        request: &Request<Vec<u8>>,
    ) -> Result<Value> {
        // The owner of the project holds every permission of it, any other
        // identity none.
        if subject != OWNER || self.parts[1] != PROJECT {
            return Err(fault(
                403,
                "PERMISSION_DENIED",
                format!(
                    "Permission '{}' denied on resource '{}' (or it may not exist).",
                    self.permission(),
                    self.parts.join("/")
                ),
            ));
        }
        if self.parts[3] != "global" {
            return Err(wrong("Media CDN resources are in the location global."));
        }
        let new = format!("{}Id", self.kind.one);
        let known: &[&str] = match self.verb {
            Verb::Create => &[&new],
            Verb::List => &["pageSize", "pageToken"],
            Verb::Patch => &["updateMask"],
            _ => &[],
        };
        let query = query(request.uri().query().unwrap_or_default(), known)?;
        if request.body().len() > MOST_BODY {
            return Err(wrong(
                "The request body is larger than 128 KiB or could not be read.",
            ));
        }
        let body = request.body().trim_ascii();
        if !body.is_empty() {
            if !matches!(self.verb, Verb::Create | Verb::Patch | Verb::Invalidate) {
                return Err(wrong("The request body must be empty."));
            }
            let media = request.headers().get("content-type");
            let media = media.and_then(|value| std::str::from_utf8(value.as_bytes()).ok());
            let media = media.and_then(tenka_sim_wire::local::content_type);
            if media.is_none_or(|(media, _)| media != "application/json") {
                return Err(wrong("The request body must be application/json."));
            }
        }
        let tx = db.transaction()?;
        let (kind, id) = (self.kind, self.id);
        let reply = match self.verb {
            Verb::Create => store::create(&tx, host, kind, first(&query, &new), body)?,
            Verb::List => {
                let (size, token) = (first(&query, "pageSize"), first(&query, "pageToken"));
                store::list(&tx, kind, size, token)?
            }
            Verb::Get => store::get(&tx, kind, id)?,
            Verb::Patch => store::patch(&tx, host, kind, id, first(&query, "updateMask"), body)?,
            Verb::Delete => store::delete(&tx, host, kind, id)?,
            Verb::Invalidate => invalidate(&tx, host, id, body)?,
        };
        tx.commit()?;
        Ok(reply)
    }
}

fn nanos(host: &dyn Host) -> i64 {
    i64::try_from(host.unix_nanos()).unwrap_or(i64::MAX)
}

/// Removes cached answers of a service.
fn invalidate(tx: &Transaction<'_>, host: &dyn Host, id: &str, body: &[u8]) -> Result<Value> {
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "camelCase")]
    struct Given {
        host: String,
        path: String,
        cache_tags: Vec<String>,
    }
    let given = store::object("InvalidateCacheRequest", body, fields::INVALIDATION)?;
    let given: Given = serde_json::from_value(given.into())?;
    let (seq, _) = store::read::<Service>(tx, &SERVICES, id)?;
    if given.host.is_empty() && given.path.is_empty() && given.cache_tags.is_empty() {
        return Err(wrong(
            "Name what to invalidate with host, path or cacheTags.",
        ));
    }
    if !given.host.is_empty() && !is_host_rule(&given.host) {
        return Err(wrong(
            "host must be a lowercase host name, which can have a wildcard such as *.example.com.",
        ));
    }
    if !given.path.is_empty() {
        let path = given.path.strip_suffix('*').unwrap_or(&given.path);
        url_path("path", path, 1024).map_err(wrong)?;
    }
    if given.cache_tags.len() > 10 {
        return Err(wrong("cacheTags must have 0 to 10 entries."));
    }
    if given.cache_tags.iter().any(|text| tag(text).is_none()) {
        return Err(wrong(
            "cacheTags can have status=CODE, origin=NAME and content-type=TYPE. The buckets of the simulator send no Cache-Tag header, so no answer has another tag.",
        ));
    }
    let what = Invalidation {
        host: &given.host,
        path: &given.path,
        tags: &given.cache_tags,
    };
    if !cache::invalidate(tx, seq, &what, nanos(host))? {
        return Err(exhausted(
            "A service has at most 10 invalidations per minute.",
        ));
    }
    Ok(json!({}))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    subject: &str,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let path = escaped(request.uri().path());
    if let Some(rest) = path.strip_prefix(EDGE) {
        return deliver::serve(db, host, subject, request, rest);
    }
    let call = Call::of(request.method().as_str(), &path);
    let answer = match &call {
        Some(call) => call.answer(db, host, subject, request),
        None => Err(unserved(
            "The simulator does not serve this method of the edge cache resources.",
        )),
    };
    let mut response = match answer {
        Ok(body) => rest::reply(200, &body),
        Err(Fault::Refused(refusal)) => rest::refused(&refusal),
        Err(Fault::Internal(_)) => rest::error(
            500,
            "INTERNAL",
            "The local Media CDN operation did not complete.",
        ),
    };
    if let Some(Ok(permission)) = call.map(|call| HeaderValue::try_from(call.permission())) {
        let headers = response.headers_mut();
        headers.insert("x-simulator-gcp-permission", permission);
    }
    response
}
