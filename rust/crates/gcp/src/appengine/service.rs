service! {
    name: "appengine",
    requires: &["storage"],
    owns: |name: &str| name.starts_with("gcp_appengine_"),
    worker: &tenka_sim_gcp::appengine::WORKER,
    capabilities: |_, out| {
        out["gcpAppEngine"] = tenka_sim_gcp::appengine::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        use tenka_sim_gcp::appengine;
        if !appengine::owns(request.uri().path()) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        Ok(Some(appengine::handle(
            db.release(),
            &sim.host,
            &|| sim.python(),
            &actor.selected,
            request,
        )))
    },
}
