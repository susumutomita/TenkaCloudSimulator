//! A worker may issue other requests while a function runs. Only the
//! simulator owns execution roles, pending requests and the SQLite state.
use super::*;
use std::collections::BTreeMap;
use tenka_sim_aws::lambda::{self, Pending, Start};

#[derive(Default)]
pub(super) struct Calls {
    last: u32,
    active: BTreeMap<u32, Box<Pending>>,
}

#[derive(Clone)]
struct Async;
#[derive(Clone)]
struct Id(u32);

impl<H: Host> Simulator<H> {
    /// The id and invocation envelope are handed only to the embedding
    /// worker. Normal HTTP requests cannot opt in via headers or paths.
    pub fn begin_worker(&self, mut request: Request<Vec<u8>>) -> (u32, Reply) {
        request.extensions_mut().insert(Async);
        let mut response = self.handle(request);
        let id = response
            .extensions_mut()
            .remove::<Id>()
            .map_or(0, |id| id.0);
        (id, response)
    }

    pub(super) fn function(
        &self,
        actor: &super::super::Principal,
        request: &Request<Vec<u8>>,
    ) -> Option<Reply> {
        let visit = request.uri().path().starts_with("/_lambda-url/")
            && request
                .headers()
                .get("x-simulator-service")
                .is_none_or(|v| v.is_empty());
        let ctx = lambda::Context {
            runtime: &self.lambda,
            sequence: &self.sequence,
            state: &self._state,
            host: &self.host,
            principal: &actor.selected,
            bound: actor.console_scope.is_some(),
            key: self.ssm_key.as_ref(),
        };
        let start = match () {
            #[cfg(feature = "aws-cloudformation")]
            _ if actor.console_scope.is_none() && tenka_sim_aws::apigateway::matches(request) => {
                tenka_sim_aws::apigateway::begin(&ctx, request)
            }
            _ if visit => ctx.begin_visit(request),
            _ if lambda::matches(request) => ctx.begin(request),
            _ => return None,
        };
        Some(match start {
            Start::Ready(reply) => reply,
            Start::Run(call) => {
                if request.extensions().get::<Async>().is_none() {
                    return Some(error(
                        StatusCode::NOT_IMPLEMENTED,
                        "Lambda invocation requires an asynchronous worker",
                    ));
                }
                let mut calls = self.calls.borrow_mut();
                let Some(id) = calls
                    .last
                    .checked_add(1)
                    .filter(|_| calls.active.len() < 16)
                else {
                    return Some(error(
                        StatusCode::TOO_MANY_REQUESTS,
                        "Too many pending invocations",
                    ));
                };
                let mut output = Reply::new(call.frame().to_vec());
                calls.last = id;
                calls.active.insert(id, call);
                output.extensions_mut().insert(Id(id));
                output
            }
        })
    }

    pub fn worker_timeout(&self, id: u32) -> u32 {
        self.calls.borrow().active.get(&id).map_or(0, |call| {
            #[cfg(feature = "aws-cloudformation")]
            {
                call.remaining_ms(&self.host)
            }
            #[cfg(not(feature = "aws-cloudformation"))]
            {
                call.timeout_ms()
            }
        })
    }

    pub fn worker_exchange(&self, id: u32, body: &[u8]) -> Option<Vec<u8>> {
        self.calls.borrow().active.get(&id)?.exchange(
            &self._state,
            &self.host,
            self.ssm_key.as_ref(),
            body,
        )
    }

    pub fn worker_complete(&self, id: u32, output: Option<&[u8]>) -> Option<Reply> {
        let pending = self.calls.borrow_mut().active.remove(&id)?;
        let reply = match output {
            Some(bytes) => pending.finish(&self._state, &self.host, bytes),
            None => pending.cancel(&self._state, &self.host),
        };
        Some(Self::response_headers(Self::service_headers(reply), false))
    }
}
