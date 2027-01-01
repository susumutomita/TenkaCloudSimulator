//! Standard catalog protocols. Native data-plane routes run before these.
//! Execution owns authorization and persistence and is never inferred from
//! an operation merely appearing in the embedded models.
use crate::{
    Route, Service, failure, form, query,
    raw::{self, Fault, Raw},
    region, response, rest,
    route::{Index, header},
    validate,
    value::{Canonical, Failure},
    wire,
};
use http::{Request, Response};
use std::collections::BTreeMap;
pub(crate) mod question;
mod special;
#[cfg(all(test, any(feature = "all-services", feature = "service-rds")))]
mod tests;

type Reply = Response<Vec<u8>>;
pub type Fields = BTreeMap<String, Raw>;

pub struct Context<'a> {
    pub service: &'a Service,
    pub name: &'a str,
    pub spec: &'a serde_json::Value,
    pub request: &'a Request<Vec<u8>>,
    pub principal: &'a str,
    pub endpoint: &'a str,
    pub region: String,
    pub caller_region: String,
    pub request_id: &'a str,
}

pub trait Executor {
    /// Distinguish declaration availability from input validation.
    fn available(&self, service: &Service, name: &str) -> bool;

    /// Local read-only questions are not modeled AWS mutations or audit events.
    fn answer(&mut self, _call: &Context<'_>, _params: form::Form) -> Result<Raw, Failure> {
        Err(Fault {
            kind: "unimplemented".into(),
            message: "Question unavailable.".into(),
        }
        .into())
    }
    /// None means no handler is available. An empty successful output must be explicit.
    fn execute(
        &mut self,
        call: &Context<'_>,
        input: BTreeMap<String, Canonical>,
        decision: &mut Option<String>,
    ) -> Option<Result<Fields, Failure>>;
    /// Includes failures of modeled input validation, excludes protocol errors.
    fn audit(&mut self, call: &Context<'_>, reply: &Reply);
}

pub struct Dispatcher<'a> {
    pub index: &'a Index,
    pub regions: &'a [String],
    pub default_principal: &'a str,
}

fn fail(s: &Service, name: &str, err: Failure, id: &str) -> Reply {
    let (code, status, message) = failure::mapped(s, name, &err.fault, err.code.as_deref());
    crate::detail::error(s, name, &code, status, &message, id, &err)
}

/// Refuse a request that is served beside the operations, in the way of one.
pub fn refuse(s: &Service, name: &str, err: Failure, id: &str) -> Reply {
    fail(s, name, err, id)
}

fn unavailable(service: &Service, name: &str, id: &str) -> Reply {
    response::error(
        Some(service.model()),
        "UnknownOperationException",
        501,
        &format!(
            "The simulator does not implement {} {name}.",
            service.definition().title
        ),
        id,
    )
}

impl Dispatcher<'_> {
    pub fn serve(&self, r: &Request<Vec<u8>>, id: &str, executor: &mut dyn Executor) -> Reply {
        if let Some(answer) = self.question(r, id, executor) {
            return answer;
        }
        if let Some(s) = self.index.cbor(r) {
            return special::cbor(s);
        }
        if let Some(s) = self.index.query(r) {
            let (name, params) = match form::parse(s, r) {
                Ok(form) => form,
                Err(f) if f.kind == "validation" => return fail(s, "", f.into(), id),
                Err(f) => {
                    return response::error(
                        Some(s.model()),
                        &f.kind,
                        if f.kind == "UnknownOperationException" {
                            501
                        } else {
                            400
                        },
                        &f.message,
                        id,
                    );
                }
            };
            let endpoint = match region::region(s, r, self.regions) {
                Ok(v) => v,
                Err(f) => return fail(s, &name, f.into(), id),
            };
            if !executor.available(s, &name) {
                return unavailable(s, &name, id);
            }
            let raw = match query::input_bytes(s.model(), &s.model().operations[&name], &params) {
                Ok(v) => v,
                Err(f) => return fail(s, &name, f.into(), id),
            };
            let call = self.context(s, &name, &endpoint, r, id);
            return run(&call, &raw, executor);
        }
        let resolved = match self.index.resolve(r) {
            Ok(v) => v,
            Err(e) => {
                return response::error(
                    e.service.map(Service::model),
                    e.code,
                    e.status,
                    &e.message,
                    id,
                );
            }
        };
        let s = resolved.service;
        let name = &resolved.name;
        let refused = |f: Fault| fail(s, name, f.into(), id);
        if let Err(f) = wire::headers(s, r) {
            return refused(f);
        }
        let endpoint = match region::region(s, r, self.regions) {
            Ok(v) => v,
            Err(f) => return refused(f),
        };
        if !executor.available(s, name) {
            return unavailable(s, name, id);
        }
        let call = self.context(s, name, &endpoint, r, id);
        let limit = call.spec["BodyLimit"].as_u64().unwrap_or_default() as usize;
        let body = match form::read(r.body(), limit) {
            Ok(v) => v,
            Err(_)
                if s.definition().model == "appconfig"
                    && name == "CreateHostedConfigurationVersion" =>
            {
                return special::too_large(s, r);
            }
            Err(f) => return refused(f),
        };
        if let Err(f) = wire::body(s, name, call.spec, r) {
            return refused(f);
        }
        let model = s.model();
        let raw = if model.metadata.protocol == "json" {
            raw::json_object(body)
        } else {
            rest::input(model, &model.operations[name], r, &resolved.labels, body)
        };
        match raw {
            Ok(fields) => run(&call, &Raw::Object(fields), executor),
            Err(f) => refused(f),
        }
    }

    fn context<'a>(
        &'a self,
        service: &'a Service,
        name: &'a str,
        endpoint: &'a str,
        request: &'a Request<Vec<u8>>,
        request_id: &'a str,
    ) -> Context<'a> {
        let Route::Declared { spec, .. } = service.route(name) else {
            unreachable!("resolved catalog declaration")
        };
        let principal = match header(request, "x-simulator-principal") {
            "" => self.default_principal,
            v => v,
        };
        Context {
            service,
            name,
            spec,
            request,
            principal,
            endpoint,
            request_id,
            region: region::scope(
                service,
                spec["Resource"].as_str().unwrap_or_default(),
                endpoint,
            ),
            caller_region: region::caller(request),
        }
    }
}

fn run(call: &Context<'_>, raw: &Raw, executor: &mut dyn Executor) -> Reply {
    let (s, name, id) = (call.service, call.name, call.request_id);
    let model = s.model();
    let mut decision = None;
    let mut reply = match validate::input(s, name, raw).map_or_else(
        |e| Some(Err(e)),
        |input| executor.execute(call, input, &mut decision),
    ) {
        None => unavailable(s, name, id),
        Some(Err(e)) => fail(s, name, e, id),
        Some(Ok(out)) => response::output(model, name, &model.operations[name], &out, id),
    };
    if let Some(value) = decision.and_then(|d| http::HeaderValue::from_str(&d).ok()) {
        reply
            .headers_mut()
            .insert("x-simulator-iam-decision", value);
    }
    executor.audit(call, &reply);
    reply
}
