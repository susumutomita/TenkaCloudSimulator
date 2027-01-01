service! {
    name: "earthengine",
    requires: &[],
    owns: |name: &str| name.starts_with("gcp_earthengine_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_gcp::OWNER,
    capabilities: |_, out| {
        out["gcpEarthEngine"] = tenka_sim_gcp::earthengine::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        use tenka_sim_gcp::earthengine;
        if !earthengine::owns(request.uri().path()) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        Ok(Some(earthengine::handle(
            db.release(),
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
