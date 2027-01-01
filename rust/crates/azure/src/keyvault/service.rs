service! {
    name: "keyvault",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_keyvault_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        let data = &mut out["azureData"];
        data["services"]["azure-keyvault"] = tenka_sim_azure::keyvault::capabilities();
        tenka_sim_azure::dataplane::about(data);
    },
    before: None,
    handle: |sim, actor, request, db| {
        // A console scope never is the owner of the vaults.
        let subject = if actor.console_scope.is_some() { "console" } else { &actor.selected };
        Ok(Some(tenka_sim_azure::keyvault::handle(db.release(), &sim.host, subject, request)))
    },
}
