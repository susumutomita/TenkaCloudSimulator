service! {
    name: "appconfig",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_appconfig_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        let data = &mut out["azureData"];
        data["services"]["azure-appconfig"] = tenka_sim_azure::appconfig::capabilities();
        tenka_sim_azure::dataplane::about(data);
    },
    before: None,
    handle: |sim, actor, request, db| {
        // A console scope never is the owner of a store.
        let subject = if actor.console_scope.is_some() { "console" } else { &actor.selected };
        Ok(Some(tenka_sim_azure::appconfig::handle(db.get()?, &sim.host, subject, request)))
    },
}
