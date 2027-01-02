service! {
    name: "eventarc",
    requires: &[],
    owns: |_: &str| false,
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_gcp::OWNER,
    capabilities: |_, out| {
        out["gcpEventarc"] = tenka_sim_gcp::eventarc::capabilities();
    },
    before: None,
    handle: |_, actor, request, db| {
        use tenka_sim_gcp::eventarc;
        if !eventarc::handles(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        // Keep the normal provider connection guard and fail closed on a poisoned state.
        // The location inventory itself needs no SQL.
        db.get()?;
        Ok(Some(eventarc::handle(&actor.selected, request)))
    },
}
