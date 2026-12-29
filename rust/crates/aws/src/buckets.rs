//! S3 REST bucket operations after the simulator selected a principal.
//! Object and configuration subresources are dispatched separately.
mod state;
#[cfg(test)]
mod tests;
mod xml;

use http::{HeaderMap, HeaderValue, Request, Response};
use percent_encoding::percent_decode_str;
use rusqlite::Connection;
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Identities},
};
use tenka_sim_rules::buckets::{self as rules, Failure, Operation};

type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;

fn internal() -> Failure {
    Failure::new("InternalError", "Simulator S3 state operation failed.")
}

// ParseQuery retains well-formed pairs even if a separate pair contains an
// unescaped semicolon or malformed percent escape.
fn query(raw: &str) -> Vec<(String, String)> {
    // net/url counts empty and malformed fields before parsing any pair.
    // Above the default limit ParseQuery returns an empty map and an error.
    if raw
        .match_indices('&')
        .nth(rules::MAX_QUERY_FIELDS - 1)
        .is_some()
    {
        return Vec::new();
    }
    raw.split('&')
        .filter(|part| {
            !part.contains(';')
                && part.match_indices('%').all(|(index, _)| {
                    part.as_bytes()
                        .get(index + 1..index + 3)
                        .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
                })
        })
        .flat_map(|part| form_urlencoded::parse(part.as_bytes()).into_owned())
        .collect()
}

fn value<'a>(headers: &'a HeaderMap, name: &str) -> &'a [u8] {
    headers.get(name).map(|v| v.as_bytes()).unwrap_or_default()
}

fn preflight(
    op: Operation,
    h: &HeaderMap,
    params: &[(String, String)],
) -> Result<Vec<String>, Failure> {
    let auth = value(h, "authorization");
    let authorization = String::from_utf8_lossy(auth);
    let credential = (!auth.is_empty()).then(|| {
        authorization
            .split_once("Credential=")
            .and_then(|(_, scope)| scope.split('/').next())
            .unwrap_or_default()
    });
    let encodings = h
        .get_all("content-encoding")
        .iter()
        .flat_map(|v| v.as_bytes().split(|b| *b == b','))
        .map(|v| std::str::from_utf8(v).unwrap_or_default().trim())
        .collect();
    rules::preflight(
        op,
        params,
        &rules::Preflight {
            credential,
            session_token: !value(h, "x-amz-security-token").is_empty(),
            encodings,
            payload_hash: value(h, "x-amz-content-sha256"),
            if_match: !value(h, "if-match").is_empty(),
            if_none_match: !value(h, "if-none-match").is_empty(),
        },
    )
}

fn options(h: &HeaderMap, keys: &[String]) -> Result<(), Failure> {
    let headers: Vec<_> = h
        .keys()
        .map(|key| (key.as_str(), value(h, key.as_str())))
        .collect();
    rules::options(&headers, keys)
}

struct Call<'a> {
    op: Operation,
    name: &'a str,
    principal: &'a str,
    request: &'a Input,
    params: Vec<(String, String)>,
    decision: Option<Decision>,
}

impl Call<'_> {
    fn execute(&mut self, db: &mut Connection, host: &dyn Host) -> Result<Reply, Failure> {
        let keys = preflight(self.op, self.request.headers(), &self.params)?;
        let (action, resource) = self.op.permission(self.name);
        let tx = db
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .map_err(|_| internal())?;
        let decision = Identities::snapshot_in(&tx, self.principal)
            .map_err(|_| Failure::new("InternalError", "Identity state could not be read."))?
            .decision(action, &resource);
        self.decision = Some(decision);
        rules::authorize(decision, self.principal, action)?;
        options(self.request.headers(), &keys)?;
        self.op.check(self.name, &keys)?;
        let reply = match self.op {
            Operation::List => xml::list(state::list(&tx, host)?)?,
            Operation::Create => {
                let region = xml::region(self.request.body())?;
                state::create(&tx, host, self.name, &region)?;
                Response::builder()
                    .header("location", format!("/{}", self.name))
                    .header("x-amz-bucket-region", region)
                    .body(Vec::new())
                    .unwrap()
            }
            Operation::Delete => {
                state::delete(&tx, self.name)?;
                Response::builder().status(204).body(Vec::new()).unwrap()
            }
        };
        tx.commit().map_err(|_| internal())?;
        Ok(reply)
    }
}

/// List spans all regions. Create uses LocationConstraint, defaulting to
/// us-east-1 even if a different request signing region was selected.
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    _region: &str,
    request: &Input,
) -> Option<Reply> {
    let headers = request.headers();
    let hint = value(headers, "x-simulator-service");
    let authorization = String::from_utf8_lossy(value(headers, "authorization"));
    let signed_service = authorization
        .split_once("Credential=")
        .and_then(|(_, scope)| scope.split('/').nth(3));
    if !value(headers, "x-amz-target").is_empty()
        || (!hint.is_empty() && hint != b"s3")
        || signed_service.is_some_and(|name| name != "s3")
    {
        return None;
    }
    let path = percent_decode_str(request.uri().path()).decode_utf8_lossy();
    let rest = path.strip_prefix('/')?;
    let (name, key) = rest.split_once('/').unwrap_or((rest, ""));
    let op = match (request.method().as_str(), name, key) {
        ("GET", "", "") => Operation::List,
        ("PUT", name, "") if !name.is_empty() => Operation::Create,
        ("DELETE", name, "") if !name.is_empty() => Operation::Delete,
        _ => return None,
    };
    let params = query(request.uri().query().unwrap_or_default());
    if op != Operation::List && params.iter().any(|(key, _)| rules::subresource(key)) {
        return None;
    }
    let mut call = Call {
        op,
        name,
        principal,
        request,
        params,
        decision: None,
    };
    let id = id::random_text(host).map(|s| s[..16].to_owned());
    let mut reply = match &id {
        Ok(id) => call.execute(db, host).unwrap_or_else(|err| {
            // The Go reader closes HTTP/1.1 only if XML decoding actually
            // crossed the cap. Admission failures never read the body.
            let overflow = err.code == "MalformedXML" && request.body().len() > 4096;
            let mut reply = xml::error(err, &path, id);
            if overflow && request.version() == http::Version::HTTP_11 {
                reply
                    .headers_mut()
                    .insert(http::header::CONNECTION, HeaderValue::from_static("close"));
            }
            reply
        }),
        Err(_) => xml::error(internal(), &path, ""),
    };
    let headers = reply.headers_mut();
    if let Ok(id) = id {
        headers.insert("x-amz-request-id", HeaderValue::from_str(&id).unwrap());
    }
    headers.insert("content-security-policy",HeaderValue::from_static("sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"));
    headers.insert(
        "x-content-type-options",
        HeaderValue::from_static("nosniff"),
    );
    if let Some(decision) = call.decision {
        headers.insert(
            "x-simulator-iam-decision",
            HeaderValue::from_static(decision.as_str()),
        );
    }
    Some(reply)
}
