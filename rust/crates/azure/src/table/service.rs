service! {
    name: "table",
    requires: &[],
    owns: |name: &str| name == "azure_tables" || name.starts_with("azure_table_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        let data = &mut out["azureData"];
        data["services"]["azure-table"] = tenka_sim_azure::table::capabilities();
        tenka_sim_azure::dataplane::about(data);
    },
    before: None,
    handle: |sim, actor, request, db| {
        // A console scope never is the owner of the account.
        let subject = if actor.console_scope.is_some() { "" } else { &actor.selected };
        Ok(Some(tenka_sim_azure::table::handle(db.get()?, &sim.host, subject, request)))
    },
}
