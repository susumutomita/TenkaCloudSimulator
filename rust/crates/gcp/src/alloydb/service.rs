service! {
    name: "alloydb",
    requires: &["catalog"],
    owns: |_: &str| false,
    capabilities: |_, _| {},
    before: None,
    handle: |sim, actor, request, db| {
        if !request.uri().path().starts_with("/alloydb/") {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        Ok(Some(tenka_sim_gcp::alloydb::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
