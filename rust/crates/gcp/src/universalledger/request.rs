//! The method of a request, its parameters and the message in its body.
use super::{LOCATION, NETWORK, from_base64, wire};
use crate::front::{Result, Values, fault, missing, parameters, unserved, wrong};
use crate::{is_ours, text};
use tenka_sim_wire::local::valid_unicode_escapes;

const PREFIX: &str = "/universalledger/v1/";
const MAX_BODY: usize = 64 << 10;

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Method {
    Locations,
    Location,
    Endpoints,
    Endpoint,
    Submit,
    Query,
    TransactionState,
    SubmitOperational,
    QueryAccount,
}

/// The method of a request that is for the configured project and an existing
/// location and endpoint.
pub fn route(verb: &str, path: &str) -> Result<Method> {
    let unknown = || missing("The Universal Ledger API v1 has no such method.");
    let path = path.strip_prefix(PREFIX).unwrap_or(path);
    let (path, action) = match path.split_once(':') {
        Some((path, action)) => (path, Some(action)),
        None => (path, None),
    };
    let parts: Vec<&str> = path.split('/').collect();
    let method = match (verb, parts.as_slice(), action) {
        ("GET", ["projects", _, "locations"], None) => Method::Locations,
        ("GET", ["projects", _, "locations", _], None) => Method::Location,
        ("GET", ["projects", _, "locations", _, "endpoints"], None) => Method::Endpoints,
        ("GET", ["projects", _, "locations", _, "endpoints", _], None) => Method::Endpoint,
        (_, ["projects", _, "locations", _, "endpoints", _], Some(action)) => {
            match (verb, action) {
                ("POST", "submitTransaction") => Method::Submit,
                ("POST", "queryData") => Method::Query,
                ("GET", "queryTransactionState") => Method::TransactionState,
                ("POST", "submitOperationalTransaction") => Method::SubmitOperational,
                ("GET", "queryAccount") => Method::QueryAccount,
                _ => return Err(unknown()),
            }
        }
        _ => return Err(unknown()),
    };
    if !is_ours(parts[1]) {
        return Err(fault(
            403,
            "PERMISSION_DENIED",
            "Only the owner of the configured project has access, and only to that project.",
        ));
    }
    let named = |at: usize, name: &str| parts.get(at).is_none_or(|part| *part == name);
    if !named(3, LOCATION) || !named(5, NETWORK) {
        return Err(missing(format!(
            "The simulator has the endpoint {NETWORK} in {LOCATION} only."
        )));
    }
    Ok(method)
}

impl Method {
    /// Refuses a documented method that has no answer here.
    pub fn served(self) -> Result<()> {
        match self {
            Self::SubmitOperational => Err(unserved(wire::refused(6).unwrap_or_default())),
            Self::QueryAccount => Err(unserved(
                "The deprecated queryAccount cannot say which fields it leaves out. Use queryData.",
            )),
            _ => Ok(()),
        }
    }

    /// Refuses every parameter that the method does not define.
    pub fn options(self, query: &str) -> Result<Values> {
        let values = parameters(query).ok_or_else(|| wrong("Malformed query parameters."))?;
        for (name, given) in &values {
            let [value] = given.as_slice() else {
                return Err(wrong("Do not repeat query parameters."));
            };
            match name.as_str() {
                "prettyPrint" => {}
                "alt" | "$alt" if value.starts_with("json") => {}
                "pageSize" if matches!(self, Self::Locations | Self::Endpoints) => {
                    if !value.parse::<i64>().is_ok_and(|n| n >= 0) {
                        return Err(wrong("pageSize must be a number that is not negative."));
                    }
                }
                "transactionDigestHex" if self == Self::TransactionState => {}
                _ => {
                    let name: String = name.chars().take(100).collect();
                    return Err(wrong(format!(
                        "Unsupported query parameter or value: {name}."
                    )));
                }
            }
        }
        Ok(values)
    }

    /// The serialized message in the body, empty for a method without one.
    pub fn message(self, body: &[u8]) -> Result<Vec<u8>> {
        if body.len() > MAX_BODY {
            return Err(wrong(format!(
                "The request body is larger than {MAX_BODY} bytes or unreadable."
            )));
        }
        let member = match self {
            Self::Submit => "serializedSignedTransaction",
            Self::Query => "serializedSignedQueryRequest",
            _ if matches!(String::from_utf8_lossy(body).trim(), "" | "{}") => return Ok(vec![]),
            _ => return Err(wrong("This method takes no request body.")),
        };
        message(body, member).ok_or_else(|| {
            wrong("The request must be a JSON object with the serialized message in Base64.")
        })
    }
}

/// The message in a member, None when the body holds anything else.
fn message(body: &[u8], member: &str) -> Option<Vec<u8>> {
    if !valid_unicode_escapes(body) {
        return None;
    }
    let mut message = Vec::new();
    for (name, value) in text::object(body)? {
        let ours = text::same_name(&name, member);
        if !ours && !MEMBERS.iter().any(|known| text::same_name(&name, known)) {
            return None;
        }
        let data = match value.get() {
            "null" => continue,
            list if list.starts_with('[') => serde_json::from_str::<Vec<Option<u8>>>(list)
                .ok()?
                .into_iter()
                .map(Option::unwrap_or_default)
                .collect(),
            code => from_base64(&serde_json::from_str::<String>(code).ok()?)?,
        };
        if ours {
            message = data;
        } else if !data.is_empty() {
            return None;
        }
    }
    (!message.is_empty()).then_some(message)
}
const MEMBERS: [&str; 2] = [
    "serializedSignedTransaction",
    "serializedSignedQueryRequest",
];
