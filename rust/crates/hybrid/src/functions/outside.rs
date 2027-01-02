//! The requests of functions to hosts outside of Tenka, and once more to the emulator.
use super::{
    client::CONTENT,
    hosts::{self, NoAnswer},
    message::{self, Answer, Request, Target},
};
use crate::{
    Input, Reply,
    clock::{self, Ctx},
    grants::Grant,
    ports::Conditions,
    sign::{Signature, Signer},
};
use http::{HeaderName, HeaderValue, Method, StatusCode};
use tenka_sim_rules::aws::REGIONS;

/// The headers that Tenka writes when it signs a request.
const OWN_SIGNATURE: [&str; 3] = ["x-amz-content-sha256", "x-amz-date", "x-amz-security-token"];

/// Evaluates conditions for the emulator. The refusal that a function told is marked,
/// so that it is not taken for a new answer.
#[derive(Clone)]
struct Told;

/// The response of a service, whose size nobody has bounded yet.
pub(super) fn received(name: &str, reply: Reply) -> Answer {
    if reply.body().len() > CONTENT {
        return too_large(name);
    }
    Answer::of(reply)
}

fn too_large(name: &str) -> Answer {
    Answer::failed(format_args!("the response of {name} has more than 6 MiB"))
}

/// Sends a request to the host that the operator chose for its name.
pub(super) fn reach(host: &hosts::Host, ctx: &Ctx, request: Request, target: &Target) -> Answer {
    let name = &target.host;
    let invalid = || Answer::failed(format_args!("invalid request"));
    let method = match request.method.as_str() {
        "" => Ok(Method::GET),
        method => Method::from_bytes(method.as_bytes()),
    };
    let (Some(uri), Ok(method)) = (target.at(&host.address), method) else {
        return invalid();
    };
    if matches!(method, Method::CONNECT | Method::TRACE) {
        return invalid();
    }
    let unreachable =
        |reason: String| Answer::failed(format_args!("cannot reach {name}: {reason}"));
    let headers = match message::outbound(&request.headers) {
        Ok(headers) => headers,
        Err(reason) => return unreachable(reason),
    };
    let mut outbound = Input::new(request.body);
    *outbound.method_mut() = method;
    *outbound.uri_mut() = uri;
    *outbound.headers_mut() = headers;
    match host.way.send(ctx, outbound) {
        Ok(reply) => received(name, reply),
        Err(NoAnswer::Unreachable(_)) if ctx.ended() => {
            Answer::refused("timed_out", format_args!("{name} did not answer in time"))
        }
        Err(NoAnswer::Unreachable(reason)) => unreachable(reason),
        Err(NoAnswer::Broken) => Answer::failed(format_args!("cannot read the response of {name}")),
        Err(NoAnswer::Large) => too_large(name),
    }
}

/// The request as it goes to the emulator once more, without what the function signed,
/// and the region and the service of its signature.
fn repeated(request: &Request, target: &Target) -> Option<(Input, Signature)> {
    let (region, service) = request.scope.split_once('/')?;
    let named = !service.is_empty()
        && service.len() <= 64
        && service
            .bytes()
            .all(|byte| matches!(byte, b'a'..=b'z' | b'0'..=b'9' | b'-'));
    if !REGIONS.contains(&region) || !named || service == "execute-api" {
        return None;
    }
    let now = clock::now();
    let mut sent = Input::new(request.body.clone());
    *sent.method_mut() = request.method.parse().ok()?;
    *sent.uri_mut() = target.at(&target.host)?;
    let headers = sent.headers_mut();
    headers.insert("x-amz-date", clock::stamp(now).parse().ok()?);
    for (name, value) in &request.headers {
        let name = name.to_ascii_lowercase();
        let goes = matches!(name.as_str(), "content-type" | "content-encoding")
            || name.starts_with("x-amz-") && !OWN_SIGNATURE.contains(&name.as_str());
        if goes {
            let name = HeaderName::from_bytes(name.as_bytes()).ok()?;
            headers.append(name, HeaderValue::from_str(value).ok()?);
        }
    }
    Some((sent, Signature::fresh(service, region, now)))
}

/// Sends a request again that the emulator refused only because it cannot evaluate a
/// condition, as Tenka does for a role that sends its requests here. The function tells
/// what the emulator refused. It gains nothing if that is wrong, because the conditions
/// of its role decide about just this permission. A refusal for every resource counts
/// as one that names none: otherwise a denial of the resource that the function really
/// uses would seem to be about another one. Without a status in the reply, the function
/// keeps the first answer.
pub(super) fn judge(
    conditions: &dyn Conditions,
    ctx: &Ctx,
    sender: &str,
    request: Request,
    target: &Target,
) -> Answer {
    let mut session = Grant::operator(&Signer {
        key: String::new(),
        secret: String::new(),
        token: String::new(),
    });
    session.session = sender.into();
    session.told = true;
    let Some((sent, signature)) = repeated(&request, target)
        .filter(|(sent, signature)| conditions.repeatable(sent, signature, &session))
    else {
        return Answer::failed(format_args!(
            "nobody evaluates the conditions for this request"
        ));
    };
    let refusal = request.refusal.unwrap_or_default();
    let mut first = Reply::new(refusal.body);
    *first.status_mut() = StatusCode::from_u16(refusal.status).unwrap_or(StatusCode::BAD_REQUEST);
    if let Ok(kind) = HeaderValue::from_str(&refusal.kind) {
        first.headers_mut().insert("x-amzn-errortype", kind);
    }
    first.extensions_mut().insert(Told);
    match conditions.repeat(ctx, &sent, &signature, &session, &request.body, first) {
        Err(_) => Answer::failed(format_args!("cannot reach the AWS Emulator")),
        Ok(reply) if reply.extensions().get::<Told>().is_some() => Answer::failed(format_args!(
            "the policies of the role do not allow this request"
        )),
        Ok(reply) => received(&signature.service, reply),
    }
}
