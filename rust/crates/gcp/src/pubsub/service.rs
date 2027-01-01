service! {
    name: "pubsub",
    requires: &[],
    owns: |name: &str| name.starts_with("gcp_pubsub_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::gcp::OWNER,
    capabilities: |_, out| {
        out["gcpPubSub"] = tenka_sim_gcp::pubsub::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !request.uri().path().starts_with(tenka_sim_gcp::pubsub::PREFIX) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        drop(db.guard.take());
        Ok(Some(tenka_sim_gcp::pubsub::handle(
            &sim._state,
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
