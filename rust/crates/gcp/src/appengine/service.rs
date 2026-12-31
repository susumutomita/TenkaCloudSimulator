service! {
    name: "appengine",
    requires: &[],
    owns: |_: &str| false,
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::gcp::OWNER,
    capabilities: |_, out| {
        out["gcpAppEngine"] = tenka_sim_gcp::appengine_locations::capabilities();
    },
    before: None,
    handle: |_, actor, request, db| {
        if !request.uri().path().starts_with("/appengine/") {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        // Fail closed if the provider state is poisoned, even for static reads.
        db.get()?;
        Ok(tenka_sim_gcp::appengine_locations::handle(&actor.selected, request))
    },
}
