service! {
    name: "storage",
    requires: &[],
    owns: |name: &str| name.starts_with("gcp_storage_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::gcp::OWNER,
    capabilities: |_, out| {
        out["cloudStorage"]["gcp"] = tenka_sim_gcp::storage::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !tenka_sim_gcp::storage::matches(request.uri().path()) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        Ok(Some(tenka_sim_gcp::storage::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
