//! What can go to the AWS Emulator, and who sent it. A request for one of its
//! services is not interpreted: every operation, parameter and error stays with the
//! owner. Only operations that Tenka completes are read.
use crate::{
    Input, clock,
    failure::Refusal,
    sign::{
        Canonical, Signature, Signer, UNSIGNED_PAYLOAD, UNSIGNED_TRAILER, Untimely,
        canonical_target, header, header_block, payload_hash, signed_now,
    },
};
use http::{Method, header::COOKIE};
use std::time::Duration;
use tenka_sim_rules::sdk::routes::targets;

/// For one call to the emulator, or one wait for another request.
pub const CALL: Duration = Duration::from_secs(25);
/// For all that a stack needs before its request goes on.
pub const PREPARATION: Duration = Duration::from_secs(120);
/// For a change of a setting that is kept, with every wait.
pub const SETTING: Duration = Duration::from_secs(60);
/// The longest Lambda invocation.
const TRANSFER: Duration = Duration::from_secs(15 * 60);

/// Services with operations that Tenka completes, serves or refuses. It reads the
/// operation from the body or X-Amz-Target of a POST request. AWS also accepts a
/// query operation in the URL, which would escape that reading.
const INTERPRETED: [&str; 4] = ["cloudformation", "cognito-idp", "sts", "wafv2"];

/// Headers that decide what a request means. Repeating one of them could make the
/// simulator and the emulator read different requests.
const SINGLE: [&str; 6] = [
    "authorization",
    "content-type",
    "x-amz-content-sha256",
    "x-amz-date",
    "x-amz-security-token",
    "x-amz-target",
];

pub fn interpreted(service: &str) -> bool {
    INTERPRETED.contains(&service)
}

/// The largest content of a request for the service.
pub fn limit(service: &str) -> usize {
    match service {
        // The content is held here, and Amazon S3 takes more with parts.
        "s3" => 1 << 30,
        // A Lambda archive of 50 MB in base64, with room.
        "lambda" => 96 << 20,
        _ => 16 << 20,
    }
}

/// How long one request for the service can take.
pub fn time(service: &str) -> Duration {
    match service {
        "lambda" | "s3" | "states" => TRANSFER,
        // Two waits and a preparation leave the call its own time.
        _ => PREPARATION + 3 * CALL,
    }
}

/// Accepts every AWS request and refuses what is not one.
pub fn relayable(request: &Input, service: &str) -> Result<(), Refusal> {
    let refuse = |reason: &str| {
        Err(Refusal::new(
            service,
            format!(
                "TenkaCloud Simulator cannot forward this request to the AWS Emulator: {reason}."
            ),
        ))
    };
    let (uri, headers) = (request.uri(), request.headers());
    let path = percent_encoding::percent_decode_str(uri.path()).decode_utf8_lossy();
    if !path.starts_with('/') {
        return refuse("its target is not a path");
    }
    if path.trim_start_matches('/').starts_with('_') {
        return refuse("paths that begin with /_ belong to the simulators");
    }
    if interpreted(service)
        && (request.method() != Method::POST
            || path != "/"
            || uri.query().is_some_and(|query| !query.is_empty()))
    {
        return refuse(&format!(
            "a {service} operation must be a POST request to / without a query"
        ));
    }
    let target = header(headers, "x-amz-target");
    for (owner, prefix) in targets() {
        if owner != service && target.starts_with(prefix) {
            return refuse(&format!(
                "it is signed for {service} and its X-Amz-Target names {owner}"
            ));
        }
    }
    if crate::emulator::dot_segment(&path) {
        return refuse("its path has a . or .. segment");
    }
    if headers.contains_key(COOKIE) {
        return refuse("it carries a browser cookie");
    }
    if headers.contains_key("upgrade") || headers.contains_key("trailer") {
        return refuse("it changes the protocol or has a trailer");
    }
    for name in headers.keys() {
        if name.as_str().starts_with("x-simulator-") {
            return refuse("it selects a local identity with an X-Simulator header");
        }
    }
    for name in SINGLE {
        if headers.get_all(name).iter().nth(1).is_some() {
            let spelling = match name {
                "authorization" => "Authorization",
                "content-type" => "Content-Type",
                "x-amz-content-sha256" => "X-Amz-Content-Sha256",
                "x-amz-date" => "X-Amz-Date",
                "x-amz-security-token" => "X-Amz-Security-Token",
                _ => "X-Amz-Target",
            };
            return refuse(&format!("it repeats the {spelling} header"));
        }
    }
    Ok(())
}

pub enum Invalid {
    /// The signature is not that of the caller, and why does not matter to it.
    Signature,
    Stale,
    Refused(Refusal),
}

impl From<Refusal> for Invalid {
    fn from(refusal: Refusal) -> Self {
        Self::Refused(refusal)
    }
}

/// Authenticates a request of any shape and returns the hash of its content, or the
/// literal that stands for it.
pub fn verify(request: &Input, signature: &Signature, secret: &str) -> Result<String, Invalid> {
    let service = signature.service.as_str();
    relayable(request, service)?;
    let stamp = header(request.headers(), "x-amz-date");
    match signed_now(stamp, &signature.date, clock::now()) {
        Ok(()) => {}
        Err(Untimely::Stale) => return Err(Invalid::Stale),
        Err(Untimely::Wrong) => return Err(Invalid::Signature),
    }
    let (path, query) = canonical_target(service, request.uri()).ok_or(Invalid::Signature)?;
    if secret.is_empty() || !signature.covers(request) {
        return Err(Invalid::Signature);
    }
    let stated = header(request.headers(), "x-amz-content-sha256");
    let whole = limit(service);
    if request.body().len() > whole {
        return Err(Refusal::new(
            service,
            format!("TenkaCloud Simulator forwards {service} requests of up to {whole} bytes."),
        )
        .into());
    }
    // A hash that the caller states is not used. The signature covers the hash of
    // the content itself.
    let payload = if service != "s3" || stated.is_empty() {
        payload_hash(request.body())
    } else if stated.len() == 64 && stated.bytes().all(|b| b.is_ascii_hexdigit()) {
        if stated != payload_hash(request.body()) {
            return Err(Invalid::Signature);
        }
        stated.to_owned()
    } else if stated == UNSIGNED_PAYLOAD || stated == UNSIGNED_TRAILER {
        stated.to_owned()
    } else {
        return Err(Refusal::new(service, "TenkaCloud Simulator cannot sign the chunks of this upload again for the AWS Emulator. Use an HTTPS endpoint, so that the client sends unsigned chunks.").into());
    };
    let canonical = Canonical {
        method: request.method().as_str(),
        path: &path,
        query: &query,
        headers: &header_block(&signature.headers, request.headers(), request.body().len()),
        payload: &payload,
    };
    if !signature.matches(secret, stamp, &canonical) {
        return Err(Invalid::Signature);
    }
    Ok(payload)
}

/// Whether the holder of a session signed this request with its content, before any
/// call is made for it. The issuer verifies the forwarded request again and
/// evaluates its policies.
pub fn signed_by(signer: &Signer, request: &Input, signature: &Signature, body: &[u8]) -> bool {
    let stamp = header(request.headers(), "x-amz-date");
    !signer.secret.is_empty()
        && signed_now(stamp, &signature.date, clock::now()).is_ok()
        && canonical_target(&signature.service, request.uri()).is_some_and(|(path, query)| {
            let canonical = Canonical {
                method: request.method().as_str(),
                path: &path,
                query: &query,
                headers: &header_block(&signature.headers, request.headers(), body.len()),
                payload: &payload_hash(body),
            };
            signature.matches(&signer.secret, stamp, &canonical)
        })
}

/// An address at which the emulator gives out codes and tokens of a user pool, with
/// or without the name of its domain. Another service can have a resource there,
/// for example one with the name login. The emulator takes a path with :// for a
/// whole URL and reads only what follows its host.
pub fn sign_in_page(path: &str) -> bool {
    let path = percent_encoding::percent_decode_str(path).decode_utf8_lossy();
    let page = |path: &str| {
        let parts = path
            .split('/')
            .filter(|part| !part.is_empty())
            .collect::<Vec<_>>();
        let page = |rest: &[&str]| {
            matches!(
                rest,
                ["login"] | ["authorize"] | ["oauth2", "authorize"] | ["oauth2", "token"]
            )
        };
        // The name of a domain can only stand after the first slash.
        page(&parts) || parts.len() > 1 && page(&parts[1..])
    };
    page(&path)
        || path.match_indices("://").any(|(at, _)| {
            let rest = &path[at + 3..];
            page(rest) || page(&rest[rest.find('/').unwrap_or(rest.len())..])
        })
}

#[test]
fn a_sign_in_page_is_found_in_every_spelling() {
    for path in [
        "/login",
        "//login/",
        "/name/login",
        "/oauth2/token",
        "/oauth2//token",
        "/name//oauth2/authorize",
        "/x://host/login",
        "/%6Cogin",
    ] {
        assert!(sign_in_page(path), "{path}");
    }
    for path in ["/", "/token", "/a/b/login", "/functions/login/url"] {
        assert!(!sign_in_page(path), "{path}");
    }
}
