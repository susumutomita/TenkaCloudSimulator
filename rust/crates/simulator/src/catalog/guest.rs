//! Python code of catalog services, in the interpreter of Lambda functions.
use super::{Runtime, catalog::guest};
use http::Request;
use std::sync::{
    Arc,
    atomic::{AtomicBool, Ordering},
};
use tenka_sim_aws::lambda::{Context, Guest};
use tenka_sim_python::package::{validate_code, with_module};

pub(super) struct Sandbox;
impl guest::Interpreter for Sandbox {
    fn bundle(
        &self,
        code: &[u8],
        (file, module): (&str, &[u8]),
        handler: &str,
    ) -> Option<(Vec<u8>, Vec<String>)> {
        let bundle = with_module(code, file, module, handler).ok()?;
        let package = validate_code(&bundle, handler).ok()?;
        let files = package
            .entries
            .into_iter()
            .filter(|entry| entry.content.is_some())
            .map(|entry| entry.name)
            .collect();
        Some((bundle, files))
    }
}

/// Let the service that this request addresses run Python code.
pub fn turn(request: &mut Request<Vec<u8>>, runtime: &Runtime) -> guest::Turn {
    let turn = guest::Turn::new(runtime.guests.clone());
    request.extensions_mut().insert(turn.clone());
    turn
}

/// Do what a service asked for, before it serves its request again.
pub fn work(turn: &guest::Turn, request: &Request<Vec<u8>>, context: &Context<'_>) {
    let left = request.extensions().get::<Arc<AtomicBool>>();
    let left = || left.is_some_and(|left| left.load(Ordering::Acquire));
    turn.work(
        || context.start_interpreter(),
        |run| {
            let began = context.host.elapsed();
            let guest = Guest {
                region: &run.region,
                role: &run.role,
                code: &run.code,
                handler: run.handler,
                event: &run.event,
                environment: &run.environment,
                context: &run.context,
                limit: run.limit,
            };
            let ended = context.run_guest(&guest, &|| left() || run.ticket.stopped());
            match ended.filter(|ended| ended.stopped.is_none()) {
                Some(ended) if ended.function_error => guest::End::Raised,
                Some(ended) => guest::End::Returned(ended.payload),
                None if context.host.elapsed().saturating_sub(began) >= run.limit => {
                    guest::End::Late
                }
                None => guest::End::Stopped,
            }
        },
    );
}
