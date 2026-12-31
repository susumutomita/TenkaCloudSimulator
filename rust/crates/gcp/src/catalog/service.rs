service! {
    name: "catalog",
    requires: &[],
    owns: |name: &str| name.starts_with("gcp_catalog_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::gcp::OWNER,
    capabilities: |_, out| {
        out["gcpCatalog"] = tenka_sim_gcp::catalog::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !tenka_sim_gcp::catalog::handles(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        Ok(tenka_sim_gcp::catalog::handle(db.get()?, &sim.host, &actor.selected, false, request))
    },
}
