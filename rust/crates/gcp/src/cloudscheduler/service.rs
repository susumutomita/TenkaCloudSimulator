service! {
    name: "cloudscheduler",
    requires: &[],
    owns: |_: &str| false,
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::gcp::OWNER,
    capabilities: |_, out| {
        out["gcpCloudScheduler"] = tenka_sim_gcp::scheduler_locations::capabilities();
    },
    before: None,
    handle: |_, actor, request, db| {
        use tenka_sim_gcp::scheduler_locations;
        if !scheduler_locations::handles(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        // Keep the normal provider connection guard and fail closed on a poisoned state.
        // The location inventory itself needs no SQL.
        db.get()?;
        Ok(Some(scheduler_locations::handle(&actor.selected, request)))
    },
}
