//! AWS Query request decoding and STS XML envelopes.
use super::sdk::Verified;
use http::{Request, Response};
use tenka_sim_rules::sdk::{self, Fields, QueryError, Service};

type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;
const XML: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";
const NS: &str = "https://sts.amazonaws.com/doc/2011-06-15/";

// IAM and STS reject every ParseQuery error before checking the action or
// duplicate fields. form_urlencoded skips empty fields and tolerates bad escapes.
pub(super) fn valid_form(bytes: &[u8]) -> bool {
    let mut fields = 1;
    bytes.iter().enumerate().all(|(i, &b)| match b {
        b'&' => {
            fields += 1;
            fields <= tenka_sim_rules::aws::MAX_QUERY_FIELDS
        }
        b';' => false,
        b'%' => bytes
            .get(i + 1..i + 3)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit)),
        _ => true,
    })
}

fn form(bytes: &[u8]) -> Result<Fields, QueryError> {
    if bytes.len() > 32768 {
        return Err(QueryError::invalid("STS Query body exceeds 32KiB."));
    }
    if !valid_form(bytes) {
        return Err(QueryError::invalid("Malformed STS Query body."));
    }
    let mut fields = Fields::new();
    for (key, value) in form_urlencoded::parse(bytes).into_owned() {
        if fields.insert(key, value).is_some() {
            return Err(QueryError::invalid(
                "Duplicate STS Query fields are unsupported.",
            ));
        }
    }
    Ok(fields)
}

fn error(id: &str, QueryError(status, code, message): QueryError) -> Reply {
    Response::builder().status(status).header("Content-Type","application/xml")
    .body(format!("{XML}<ErrorResponse xmlns=\"{NS}\"><Error><Type>Sender</Type><Code>{code}</Code><Message>{message}</Message></Error><RequestId>{id}</RequestId></ErrorResponse>").into_bytes()).unwrap()
}
fn success(id: &str, action: &str, inner: &str) -> Reply {
    Response::builder().header("Content-Type","text/xml")
    .body(format!("{XML}<{action}Response xmlns=\"{NS}\"><{action}Result>{inner}</{action}Result><ResponseMetadata><RequestId>{id}</RequestId></ResponseMetadata></{action}Response>").into_bytes()).unwrap()
}

fn sts_fields(r: &Input) -> Result<Fields, QueryError> {
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|q| !q.is_empty())
    {
        return Err(QueryError::invalid(
            "Use root POST with STS Query parameters.",
        ));
    }
    if !r
        .extensions()
        .get::<Verified>()
        .is_some_and(|v| v.service() == Service::Sts)
    {
        return Err(QueryError(
            403,
            "InvalidClientTokenId",
            "Authenticated simulator SDK credentials are required.",
        ));
    }
    form(r.body())
}

pub fn sts(
    db: &mut rusqlite::Connection,
    host: &dyn tenka_sim_core::Host,
    authority: Option<&super::sdk::Authority>,
    r: &Input,
    sequence: &std::sync::atomic::AtomicU64,
) -> Option<Reply> {
    let header = |name: &str| {
        r.headers()
            .get(name)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("")
    };
    if header("x-simulator-service") != "sts"
        && !header("authorization").contains("/sts/aws4_request")
    {
        return None;
    }
    let id = format!(
        "sts-local-{:016x}",
        sequence
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed)
            .wrapping_add(1)
    );
    let fields = match sts_fields(r) {
        Ok(fields) => fields,
        Err(e) => {
            let over =
                e.0 == 400 && r.body().len() > 32768 && r.extensions().get::<Verified>().is_some();
            let mut reply = error(&id, e);
            if over && r.version() == http::Version::HTTP_11 {
                reply.headers_mut().insert(
                    http::header::CONNECTION,
                    http::HeaderValue::from_static("close"),
                );
            }
            return Some(reply);
        }
    };
    let caller = r
        .extensions()
        .get::<Verified>()
        .expect("verified in sts_fields");
    Some(match sdk::sts_action(&fields) {
        Err(e) => error(&id, e),
        Ok("GetCallerIdentity") => {
            let (user, account, arn) = caller.caller();
            success(
                &id,
                "GetCallerIdentity",
                &format!("<UserId>{user}</UserId><Account>{account}</Account><Arn>{arn}</Arn>"),
            )
        }
        Ok(action) => match authority
            .ok_or(sdk::DENIED)
            .and_then(|authority| authority.assume(caller, &fields, db, host))
        {
            Ok(inner) => success(&id, action, &inner),
            Err(e) => error(&id, e),
        },
    })
}

#[test]
fn sts_field_limit_precedes_duplicate_check() {
    let mut body = format!(
        "Action=GetCallerIdentity&Version=2011-06-15{}",
        "&".repeat(9998)
    );
    assert_eq!(
        form(body.as_bytes()).unwrap()["Action"],
        "GetCallerIdentity"
    );
    body.push_str("&Action=GetCallerIdentity");
    let QueryError(status, code, message) = form(body.as_bytes()).unwrap_err();
    assert_eq!(
        (status, code, message),
        (400, "ValidationError", "Malformed STS Query body.")
    );
}
