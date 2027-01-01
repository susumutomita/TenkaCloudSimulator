//! One place for the address, the query, the conditions and the pages.
use super::{
    OPERATIONS, Operation, PROVIDER, VERSION, moment,
    problem::{self, Problem, Result, invalid},
};
use crate::dataplane::encode;
use base64::{
    Engine, alphabet,
    engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig},
};
use http::{HeaderName, Method, Request, header::AsHeaderName};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_encode};
use rusqlite::Transaction;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::{borrow::Cow, collections::BTreeMap};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::appconfig::{Refusal, condition, filter::MAX_FILTER};
use tenka_sim_wire::local::local_unicode;

/// The place of a page, in the form of the official service. A reader may
/// leave the last bits as they are.
const PLACE: GeneralPurpose = GeneralPurpose::new(
    &alphabet::URL_SAFE,
    GeneralPurposeConfig::new()
        .with_encode_padding(false)
        .with_decode_padding_mode(DecodePaddingMode::RequireNone)
        .with_decode_allow_trailing_bits(true),
);
/// More parameters than this are not read.
const MAX_PARAMETERS: usize = 10_000;

const QUERY: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~');
const SEGMENT: &AsciiSet = &QUERY
    .remove(b'$')
    .remove(b'&')
    .remove(b'+')
    .remove(b'=')
    .remove(b':')
    .remove(b'@');
const PATH: &AsciiSet = &SEGMENT.remove(b'/').remove(b';').remove(b',');

/// A part of the path as it stands in a link.
pub fn segment(text: &[u8]) -> String {
    percent_encode(text, SEGMENT).to_string()
}

/// A query as it stands in a link, by name.
pub fn query<'a>(pairs: impl IntoIterator<Item = (&'a str, &'a [u8])>) -> String {
    pairs
        .into_iter()
        .map(|(name, value)| {
            let name = percent_encode(name.as_bytes(), QUERY);
            format!("{name}={}", percent_encode(value, QUERY))
        })
        .collect::<Vec<_>>()
        .join("&")
}

fn unescape(text: &str) -> Option<Vec<u8>> {
    let whole = text.split('%').skip(1).all(|rest| {
        let digits = rest.as_bytes().get(..2);
        digits.is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit))
    });
    whole.then(|| percent_encoding::percent_decode_str(text).collect())
}

/// The path as it was sent, because a key can hold an encoded slash. A path
/// with a character that had to be encoded is encoded anew as a whole.
fn sent_path(path: &str) -> Option<Cow<'_, str>> {
    let legal = |c: u8| c.is_ascii_alphanumeric() || b"-_.~$&+,/:;=@!'()*[]%".contains(&c);
    if path.bytes().all(legal) {
        return Some(path.into());
    }
    Some(percent_encode(&unescape(path)?, PATH).to_string().into())
}

/// The first value of a header, or "".
pub fn header(request: &Request<Vec<u8>>, name: impl AsHeaderName) -> Cow<'_, str> {
    request
        .headers()
        .get(name)
        .map_or("".into(), |v| String::from_utf8_lossy(v.as_bytes()))
}

/// What a request asks for, before anything is read from the database.
pub struct Target {
    pub operation: &'static Operation,
    pub store: Vec<u8>,
    /// The key or the snapshot in the path.
    pub name: Vec<u8>,
    /// The URL of the store.
    pub base: String,
    /// By names in lower case, as the official clients send them.
    query: BTreeMap<String, Vec<Vec<u8>>>,
    /// The past time that Accept-Datetime asks for.
    pub at: Option<i64>,
}

impl Target {
    pub fn read(request: &Request<Vec<u8>>) -> Result<Self> {
        let path = sent_path(request.uri().path()).ok_or(problem::NOT_FOUND)?;
        let mut parts = path
            .strip_prefix('/')
            .unwrap_or(&path)
            .split('/')
            .map(unescape)
            .collect::<Option<Vec<_>>>()
            .ok_or(problem::NOT_FOUND)?;
        let name = match parts.len() {
            2 => None,
            3 => parts.pop(),
            _ => return Err(problem::NOT_FOUND),
        };
        let (Some(list), Some(store)) = (parts.pop(), parts.pop()) else {
            return Err(problem::NOT_FOUND);
        };
        let pattern = format!(
            "/{}{}",
            String::from_utf8_lossy(&list),
            match name {
                None => "",
                Some(_) if list == b"snapshots" => "/{name}",
                Some(_) => "/{key}",
            }
        );
        let method = match *request.method() {
            Method::HEAD if pattern != "/operations" => "GET",
            ref method => method.as_str(),
        };
        let mut known = OPERATIONS.iter().filter(|o| o.path == pattern).peekable();
        known.peek().ok_or(problem::NOT_FOUND)?;
        let operation = known.find(|o| o.method == method).ok_or(problem::METHOD)?;
        let query = read_query(request.uri().query().unwrap_or_default(), operation)?;
        let past = header(request, "accept-datetime");
        let at = if past.is_empty() || method != "GET" {
            None
        } else if pattern.starts_with("/snapshots")
            || pattern == "/operations"
            || query.contains_key("snapshot")
        {
            return Err(invalid(
                "Accept-Datetime",
                "A snapshot does not change with time.",
            ));
        } else {
            Some(moment::past(&past).ok_or_else(|| {
                invalid(
                    "Accept-Datetime",
                    "The time must be an HTTP date or ISO 8601.",
                )
            })?)
        };
        let place = format!("/{}", segment(&store));
        let place = if path.starts_with(&place) { &place } else { "" };
        let base = format!(
            "{}://{}{PROVIDER}{place}",
            tenka_sim_wire::scheme(request),
            header(request, http::header::HOST)
        );
        Ok(Self {
            operation,
            store,
            name: name.unwrap_or_default(),
            base,
            query,
            at,
        })
    }
}

fn read_query(raw: &str, operation: &Operation) -> Result<BTreeMap<String, Vec<Vec<u8>>>> {
    const UNREADABLE: &str = "The query cannot be read.";
    if raw.contains(';') || raw.split('&').count() > MAX_PARAMETERS {
        return Err(invalid("query", UNREADABLE));
    }
    let mut given: BTreeMap<Vec<u8>, Vec<Vec<u8>>> = BTreeMap::new();
    for pair in raw.split('&').filter(|pair| !pair.is_empty()) {
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        let read = |text: &str| {
            unescape(&text.replace('+', " ")).ok_or_else(|| invalid("query", UNREADABLE))
        };
        given.entry(read(name)?).or_default().push(read(value)?);
    }
    let mut query = BTreeMap::new();
    for (name, values) in given {
        let name = String::from_utf8_lossy(&name);
        let lower = name.to_lowercase();
        if lower != "api-version" && !operation.query.contains(&lower.as_str()) {
            return Err(invalid(
                &name,
                format!(
                    "The operation {} does not have this parameter here.",
                    operation.id
                ),
            ));
        }
        if query.contains_key(&lower) || values.len() > 1 && lower != "tags" {
            return Err(invalid(&name, "The parameter is given twice."));
        }
        query.insert(lower, values);
    }
    match query.get("api-version").map_or(&b""[..], |v| &v[0]) {
        b"" => Err(problem::version(
            "API version is not specified",
            "An API version is required, but was not specified.",
        )),
        version if version != VERSION.as_bytes() => Err(problem::version(
            "Unsupported API version",
            format!("This simulator serves the API version {VERSION}."),
        )),
        _ => Ok(query),
    }
}

/// The answer of an operation that did what it was asked for.
pub struct Answer {
    pub status: http::StatusCode,
    /// Completes the media type.
    pub kind: &'static str,
    pub body: Option<Value>,
    pub headers: Vec<(HeaderName, String)>,
}

/// One operation in its transaction.
pub struct Call<'a> {
    pub tx: &'a Transaction<'a>,
    pub host: &'a dyn Host,
    pub http: &'a Request<Vec<u8>>,
    pub target: Target,
    /// The key of the store in the resource catalog.
    pub store: String,
    /// The store has the limits of the tiers Free and Developer.
    pub free: bool,
    pub now: i64,
}

impl Call<'_> {
    /// A parameter, or nothing when it is not given.
    pub fn given(&self, name: &str) -> Option<&[u8]> {
        self.target.query.get(name).map(|values| &*values[0])
    }

    pub fn param(&self, name: &str) -> &[u8] {
        self.given(name).unwrap_or_default()
    }

    pub fn tags(&self) -> impl ExactSizeIterator<Item = &[u8]> {
        let tags = self.target.query.get("tags").map_or(&[][..], |v| v);
        tags.iter().map(Vec::as_slice)
    }

    pub fn etag(&self) -> Result<String> {
        tenka_sim_core::id::random_text(self.host).map_err(|_| problem::INTERNAL)
    }

    /// Check the conditions of the request against the current entity tag.
    pub fn condition(&self, etag: Option<&str>) -> Result<(), Refusal> {
        let all = |name| {
            let values = self.http.headers().get_all(name).iter();
            values
                .map(|v| String::from_utf8_lossy(v.as_bytes()))
                .collect::<Vec<_>>()
                .join(",")
        };
        condition(
            &all(http::header::IF_MATCH),
            &all(http::header::IF_NONE_MATCH),
            etag,
            matches!(*self.http.method(), Method::GET | Method::HEAD),
        )
    }

    /// Apply the conditions of a request that only reads. When nothing changed,
    /// the headers stay: a client goes on to the next page with them.
    pub fn conditional(&self, mut answer: Answer, etag: &str) -> Result<Answer> {
        match self.condition(Some(etag)) {
            Err(Refusal::Unchanged) => {
                answer.status = http::StatusCode::NOT_MODIFIED;
                answer.body = None;
                Ok(answer)
            }
            other => Ok(other.map(|()| answer)?),
        }
    }

    /// The fields that $select names.
    pub fn selected(&self, fields: &'static [&'static str]) -> Result<Fields> {
        let list = self.param("$select");
        if matches!(list, b"" | b"*") {
            return Ok(Fields(None));
        }
        if list.len() > MAX_FILTER {
            return Err(invalid("$select", "The list of fields is too long."));
        }
        let list = String::from_utf8_lossy(list);
        let chosen = list
            .split(',')
            .map(|name| fields.iter().find(|f| **f == name.trim()).copied())
            .collect::<Option<Vec<_>>>()
            .ok_or_else(|| invalid("$select", format!("The fields are {}.", fields.join(", "))))?;
        Ok(Fields(Some(chosen)))
    }

    /// The place after which the page starts, or nothing for the first page.
    pub fn after<const N: usize>(&self) -> Result<Option<[String; N]>> {
        let token: Vec<u8> = self
            .param("after")
            .iter()
            .copied()
            .filter(|c| !matches!(c, b'\r' | b'\n'))
            .collect();
        if self.param("after").is_empty() {
            return Ok(None);
        }
        let read = || {
            let data = PLACE.decode(token).ok()?;
            let data = String::from_utf8_lossy(&data);
            let data = local_unicode(data.as_bytes())?;
            let place: Vec<Option<String>> = serde_json::from_slice(&data).ok()?;
            let place = place.into_iter().map(Option::unwrap_or_default);
            place.collect::<Vec<_>>().try_into().ok()
        };
        read().map(Some).ok_or_else(unknown_place)
    }

    /// The relative URI of the same list, from the place after.
    fn link(&self, list: &str, after: Option<&str>) -> String {
        let mut given = self.target.query.clone();
        given.remove("after");
        if let Some(after) = after {
            given.insert("after".into(), vec![after.into()]);
        }
        let pairs = given
            .iter()
            .flat_map(|(name, values)| values.iter().map(|v| (name.as_str(), &**v)));
        format!("{list}?{}", query(pairs))
    }

    /// Add the headers of a response that shows a past time, and the links.
    pub fn dated(&self, answer: &mut Answer, path: &str, mut links: Vec<String>) {
        if let Some(at) = self.target.at {
            let name = HeaderName::from_static("memento-datetime");
            answer.headers.push((name, moment::http_date(at)));
            links.push(format!("<{}>; rel=\"original\"", self.link(path, None)));
        }
        if !links.is_empty() {
            answer.headers.push((http::header::LINK, links.join(", ")));
        }
    }

    /// One page of a list with the relative link to the next one, which starts
    /// after `next`. Its entity tag stands for exactly these items.
    pub fn page(
        &self,
        kind: &'static str,
        list: &str,
        items: Vec<Value>,
        next: Option<Value>,
    ) -> Result<Answer> {
        let mut body = json!({"items": items});
        let mut links = Vec::new();
        if let Some(place) = next {
            let link = self.link(list, Some(&PLACE.encode(encode(&place))));
            links.push(format!("<{link}>; rel=\"next\""));
            body["@nextLink"] = link.into();
        }
        let etag = PLACE.encode(Sha256::digest(encode(&body)));
        if kind == "kvset" {
            body["etag"] = json!(etag);
        }
        let mut answer = Answer {
            status: http::StatusCode::OK,
            kind,
            body: Some(body),
            headers: vec![(http::header::ETAG, format!("\"{etag}\""))],
        };
        self.dated(&mut answer, list, links);
        self.conditional(answer, &etag)
    }
}

pub fn unknown_place() -> Problem {
    invalid(
        "After",
        "The value must be that of the link to the next page.",
    )
}

/// The fields of an item that the caller wants. None are all.
pub struct Fields(Option<Vec<&'static str>>);

impl Fields {
    pub fn of(&self, mut item: Value) -> Value {
        if let (Some(chosen), Some(members)) = (&self.0, item.as_object_mut()) {
            members.retain(|name, _| chosen.contains(&name.as_str()));
        }
        item
    }
}
