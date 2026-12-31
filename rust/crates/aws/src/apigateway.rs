//! Regional API Gateway REST management and authenticated local stage dispatch.
mod control;
#[cfg(not(target_family = "wasm"))]
pub(crate) mod guest;
mod routing;
pub(crate) mod store;
use crate::lambda::{Context, policy, store as functions};
use http::{Request, Response};
use routing::{Endpoint, Target};
#[cfg(not(target_family = "wasm"))]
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
#[cfg(not(target_family = "wasm"))]
pub fn handle(context: &Context<'_>, r: &Input) -> Output {
    dispatch(
        context,
        r,
        |reply| reply,
        |t| serve(context, r, t, None).unwrap_or_else(control::error),
    )
}

#[cfg(all(feature = "browser-stack", target_family = "wasm"))]
pub fn begin(context: &Context<'_>, r: &Input) -> crate::lambda::Start {
    use crate::lambda::Start;
    dispatch(context, r, Start::Ready, |t| match prepare(context, r, t) {
        Ok((function, event)) => context.begin_proxy(function, event),
        Err(e) => Start::Ready(control::error(e)),
    })
}

#[cfg(all(feature = "browser-stack", target_family = "wasm"))]
pub(crate) fn finish(result: Option<tenka_sim_python::Execution>) -> Output {
    result
        .filter(|r| r.stopped.is_none() && !r.function_error)
        .ok_or_else(proxy)
        .and_then(|r| routing::response(&r.payload, false))
        .unwrap_or_else(control::error)
}

fn dispatch<T>(
    context: &Context<'_>,
    r: &Input,
    ready: fn(Output) -> T,
    invoke: impl FnOnce(&Target) -> T,
) -> T {
    ready(match routing::endpoint(r) {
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
                return ready(control::error(internal()));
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
        Ok(Endpoint::Invoke(t)) => return invoke(&t),
    })
}
#[cfg(not(target_family = "wasm"))]
/// A local HTTP caller can shorten execution or cancel the request. No
/// CloudFormation writer or execution-role authority crosses this boundary.
#[derive(Clone, Copy)]
pub(crate) struct Caller<'a> {
    pub answer: Duration,
    pub deadline: Instant,
    pub stop: &'a dyn Fn() -> bool,
}

#[cfg(not(target_family = "wasm"))]
fn serve(ctx: &Context<'_>, r: &Input, t: &Target, answer: Option<Caller<'_>>) -> Result<Output> {
    let (function, event) = prepare(ctx, r, t)?;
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

fn prepare(ctx: &Context<'_>, r: &Input, t: &Target) -> Result<(functions::Function, Vec<u8>)> {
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
        // Until the WAF evaluator is attached, never invoke a protected stage.
        if tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_wafv2_associations WHERE region=? AND api_id=? AND stage_name=?)", [region,&route.api.id,&route.stage.stage_name],|r|r.get::<_,bool>(0))?{return Err(proxy())}
        let integration = route.method.method_integration.as_ref().ok_or_else(proxy)?;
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
    Ok((function, event))
}

/// Go 0044818b, GET /_simulator/v1/capabilities, services.apigateway.
pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("apigateway/capabilities.json"))
        .expect("checked REST capability document")
}
