service! {
    name: "table",
    requires: &[],
    owns: |name: &str| name == "azure_tables" || name.starts_with("azure_table_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        out["azureData"]["services"]["azure-table"] = tenka_sim_azure::table::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || actor.selected != tenka_sim_rules::azure::OWNER {
            return Ok(Some(tenka_sim_azure::table::refused(&sim.host)));
        }
        Ok(Some(tenka_sim_azure::table::handle(db.get()?, &sim.host, &actor.selected, request)))
    },
}
