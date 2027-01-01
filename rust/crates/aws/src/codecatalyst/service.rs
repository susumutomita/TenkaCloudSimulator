service! {
    name: "codecatalyst",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_cc_"),
    console: |actor: &Principal| actor.is_operator(),
    capabilities: |_, out| out["services"]["codecatalyst"] = aws::codecatalyst::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        use aws::codecatalyst::{self, Actor, Error};
        use std::sync::{Arc, atomic::{AtomicBool, Ordering}};
        if !codecatalyst::matches(request) {
            return Ok(None);
        }
        let caller = Actor {
            operator: actor.is_operator() && actor.console_scope.is_none(),
            authenticated: &actor.authenticated,
            selected: &actor.selected,
            temporary: request.extensions().get::<aws::sdk::Session>().is_some(),
        };
        Ok(Some(codecatalyst::http_api::serve(
            db.get()?,
            || request.extensions().get::<Arc<AtomicBool>>().is_some_and(|c| c.load(Ordering::Acquire)),
            &caller,
            request,
            || tenka_sim_core::id::random_text(&sim.host).map_err(|_| Error::Internal),
        )))
    },
}
