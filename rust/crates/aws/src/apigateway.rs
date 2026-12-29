//! Regional API Gateway REST management and authenticated local stage dispatch.
mod control;
pub(crate) mod guest;
mod routing;
pub(crate) mod store;
use crate::lambda::{Context, policy, store as functions};
use http::{Request, Response};
use routing::{Endpoint, Target};
use std::time::{Duration, Instant};
use tenka_sim_rules::apigateway as rules;

#[derive(Debug)]
pub(crate) struct Error(pub &'static str, pub String);
type Result<T> = std::result::Result<T, Error>;
type Input = Request<Vec<u8>>;
type Output = Response<Vec<u8>>;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
fn internal() -> Error {
    Error(
        "InternalServerErrorException",
        "Local REST API operation failed.".into(),
    )
}
fn proxy() -> Error {
    Error(
        "BadGatewayException",
        "The local Lambda proxy integration failed.".into(),
    )
}
pub fn matches(r: &Input) -> bool {
    routing::matches(r)
}
pub fn handle(context: &Context<'_>, r: &Input) -> Output {
    match routing::endpoint(r) {
        Err(e) => {
            let close = e.1 == "REST body exceeds256KiB." && r.version() == http::Version::HTTP_11;
            let mut reply = control::error(e);
            if close {
                reply
                    .headers_mut()
                    .insert("connection", http::HeaderValue::from_static("close"));
            }
            reply
        }
        Ok(Endpoint::Control(region)) => {
            let Ok(mut db) = context.state.lock() else {
                return control::error(internal());
            };
            control::handle(
                &mut db,
                context.host,
                context.principal,
                context.bound,
                &region,
                r,
            )
        }
        Ok(Endpoint::Invoke(t)) => serve(context, r, &t, None).unwrap_or_else(control::error),
    }
}
fn serve(
    ctx: &Context<'_>,
    r: &Input,
    t: &Target,
    answer: Option<(Duration, Instant)>,
) -> Result<Output> {
    let method = r.method().as_str();
    if !rules::http_method(method) || method == "ANY" || !rules::stage_name(&t.stage) {
        return Err(Error(
            "BadRequestException",
            "Unsupported local REST invocation method or stage.".into(),
        ));
    }
    let region = &t.region;
    let (function, event) = {
        let mut db = ctx.state.lock().map_err(|_| internal())?;
        let tx = db.transaction()?;
        let route = routing::resolve(&tx, t, method)?;
        let event = routing::event(r, t, &route, ctx.sequence)?;
        let integration = route.method.method_integration.as_ref().ok_or_else(proxy)?;
        let stage = format!(
            "arn:aws:apigateway:{region}::/restapis/{}/stages/{}",
            route.api.id, route.stage.stage_name
        );
        let client = r.extensions().get::<std::net::SocketAddr>().map(|a| a.ip());
        let traffic = tenka_sim_rules::waf::Traffic {
            path: &t.path,
            body: r.body(),
            client,
            balancer: false,
        };
        if crate::waf::blocked(&tx, ctx.host, region, &stage, traffic).map_err(|_| proxy())? {
            tx.commit()?;
            return forbidden(answer.is_some());
        }
        tx.commit()?;
        let tx = db.transaction()?;
        let prefix = format!(
            "arn:aws:apigateway:{region}:lambda:path/2015-03-31/functions/{}",
            functions::arn(region, "")
        );
        if integration.http_method != "POST" || integration.r#type != "AWS_PROXY" {
            return Err(proxy());
        }
        let name = integration
            .uri
            .strip_prefix(&prefix)
            .and_then(|s| s.strip_suffix("/invocations"))
            .filter(|n| tenka_sim_rules::lambda::name(n))
            .ok_or_else(proxy)?;
        let source = format!(
            "arn:aws:execute-api:{region}:000000000000:{}/{}/{method}/{}",
            route.api.id,
            route.stage.stage_name,
            t.path.strip_prefix('/').unwrap_or(&t.path)
        );
        let f = functions::get(&tx, region, name).map_err(|_| proxy())?;
        if f.name != name
            || f.region != *region
            || !policy::allows_api(&tx, region, name, &source).map_err(|_| proxy())?
        {
            return Err(proxy());
        }
        functions::execution_role(&tx, &f.role).map_err(|_| proxy())?;
        tx.commit()?;
        (f, event)
    };
    let result = ctx
        .execute_proxy(&function, event, answer)
        .map_err(|_| proxy())?;
    if result.stopped == Some(tenka_sim_python::Termination::Answer) {
        return Err(Error("Timeout", "The read operation timed out".into()));
    }
    if result.stopped.is_some() || result.function_error {
        return Err(proxy());
    }
    routing::response(&result.payload, answer.is_some())
}

/// Go 0044818b, GET /_simulator/v1/capabilities, services.apigateway.
pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("apigateway/capabilities.json"))
        .expect("checked REST capability document")
}

fn forbidden(guest: bool) -> Result<Output> {
    routing::response(br#"{"statusCode":403,"headers":{"Content-Type":"application/json"},"body":"{\"message\":\"Forbidden\"}"}"#,guest)
}

#[cfg(test)]
#[test]
fn denied_stage_uses_the_same_projection_as_a_proxy_reply() {
    let download = forbidden(false).unwrap();
    assert_eq!(download.status(), 403);
    assert_eq!(
        download.headers()["content-type"],
        "application/octet-stream"
    );
    assert!(download.headers().contains_key("content-security-policy"));
    let guest = forbidden(true).unwrap();
    assert_eq!(guest.headers()["content-type"], "application/json");
    assert_eq!(guest.body(), br#"{"message":"Forbidden"}"#);
    assert_eq!(guest.body(), download.body());
}
