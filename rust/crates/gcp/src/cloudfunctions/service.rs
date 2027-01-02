service! {
    name: "cloudfunctions",
    requires: &[],
    owns: |_: &str| false,
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_gcp::OWNER,
    capabilities: |_, out| {
        out["gcpCloudFunctions"] = tenka_sim_gcp::cloudfunctions::capabilities();
    },
    before: None,
    handle: |_, actor, request, db| {
        use tenka_sim_gcp::cloudfunctions;
        if !cloudfunctions::handles(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        // Keep the normal provider connection guard and fail closed on a poisoned state.
        // The location inventory itself needs no SQL.
        db.get()?;
        Ok(Some(cloudfunctions::handle(&actor.selected, request)))
    },
}
