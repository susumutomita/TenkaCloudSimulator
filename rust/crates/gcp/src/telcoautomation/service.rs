service! {
    name: "telcoautomation",
    requires: &[],
    owns: |name: &str| name.starts_with("gcp_telco_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::gcp::OWNER,
    capabilities: |sim, out| {
        use tenka_sim_gcp::telcoautomation;
        if sim._state.lock().is_ok_and(|db| telcoautomation::enabled(&db).unwrap_or(false)) {
            out["gcpTelcoAutomation"] = telcoautomation::capabilities();
        }
    },
    before: None,
    handle: |_, actor, request, db| {
        use tenka_sim_gcp::telcoautomation;
        if !request.uri().path().starts_with("/telcoautomation/") {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        let enabled = telcoautomation::enabled(db.get()?).map_err(|_| ())?;
        Ok(Some(telcoautomation::handle(enabled, &actor.selected, request)))
    },
}
